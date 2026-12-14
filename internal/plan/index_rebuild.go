package plan

import (
	"context"
	"fmt"
	"time"
)

// An index of a calculated-results part is rebuilt when it holds at least
// indexRebuildRatio times what a fresh build of it would, and at least
// indexRebuildMinExcess more.
const (
	indexRebuildRatio     = 1.5
	indexRebuildMinExcess = 16 << 20
	// IndexRebuildEvery is how often one index is rebuilt at most. A
	// recalculation writes a changed result as a delete and an insert, so
	// a rebuilt index grows again where results change; a model
	// recalculated in full would qualify at every sweep.
	IndexRebuildEvery = 24 * time.Hour
)

// IndexRebuild is one index RebuildBloatedIndexes rebuilt: its size before
// and after.
type IndexRebuild struct {
	Index         string
	Before, After int64
}

// RebuildBloatedIndexes rebuilds online (REINDEX CONCURRENTLY: reads and
// writes go on meanwhile) each btree index of runtime.calc_result's parts
// that has grown well past what a fresh build of it would hold
// (indexRebuildRatio, indexRebuildMinExcess). Recalculation replaces
// results, and the index pages the old ones held stay with the index: on a
// planning model of 773,000 calculated cells the main index held 360 MB
// where a fresh build holds 178 MB, and the workspace's storage counted
// the difference (O003, 2026-12-14). VACUUM frees those pages for later
// entries but does not give them back; the weekly pg_repack does, which
// left a workspace near its limit a week of bloat to carry.
//
// A fresh build's size is estimated from the part's row count and its
// columns' average widths (pg_stats): an entry's header and key, aligned,
// plus its line pointer, at the 90% fill a build leaves. An index that
// deduplicates (one key for many rows) is smaller than that and never
// qualifies. Left alone: the default part (its rows move into their
// revision's own part), the parts of deleted revisions (dropped next),
// expression indexes and parts not analysed yet.
//
// A rebuild interrupted (a shutdown) leaves an invalid copy of the index;
// the next call drops it first. Runs from the usage sweep's own loop in a
// tenant's own database, never in a request: a large index takes minutes.
// skip, when set, names indexes to leave alone this time (rebuilt lately).
func RebuildBloatedIndexes(ctx context.Context, db DB, skip func(index string) bool) ([]IndexRebuild, error) {
	var ready bool
	if err := db.QueryRow(ctx, `SELECT to_regprocedure('runtime.gone_revision_parts()') IS NOT NULL`).Scan(&ready); err != nil || !ready {
		return nil, err
	}
	leftovers, err := names(ctx, db, `
		SELECT quote_ident(n.nspname) || '.' || quote_ident(ic.relname)
		FROM pg_index i
		JOIN pg_inherits p ON p.inhrelid = i.indrelid AND p.inhparent = 'runtime.calc_result'::regclass
		JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_namespace n ON n.oid = ic.relnamespace
		WHERE NOT i.indisvalid AND ic.relname ~ '_ccnew[0-9]*$' AND pg_has_role(ic.relowner, 'MEMBER')`)
	if err != nil {
		return nil, err
	}
	for _, name := range leftovers {
		if _, err := db.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+name); err != nil {
			return nil, fmt.Errorf("drop the leftover %s: %w", name, err)
		}
	}
	candidates, err := names(ctx, db, `
		WITH parts AS (
			SELECT p.inhrelid AS relid FROM pg_inherits p JOIN pg_class c ON c.oid = p.inhrelid
			WHERE p.inhparent = 'runtime.calc_result'::regclass AND c.relkind = 'r'
			  AND pg_get_expr(c.relpartbound, c.oid) <> 'DEFAULT'
			  AND p.inhrelid NOT IN (SELECT part FROM runtime.gone_revision_parts())),
		idx AS (
			SELECT ic.oid AS index_oid, quote_ident(n.nspname) || '.' || quote_ident(ic.relname) AS name,
			       pg_relation_size(ic.oid) AS size, t.reltuples,
			       cardinality(i.indkey::int2[]) AS keys,
			       (SELECT count(*) FROM unnest(i.indkey::int2[]) k
			        JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k
			        JOIN pg_stats s ON s.schemaname = n.nspname AND s.tablename = t.relname AND s.attname = a.attname AND NOT s.inherited) AS measured,
			       (SELECT sum(s.avg_width * (1 - s.null_frac)) FROM unnest(i.indkey::int2[]) k
			        JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k
			        JOIN pg_stats s ON s.schemaname = n.nspname AND s.tablename = t.relname AND s.attname = a.attname AND NOT s.inherited) AS width
			FROM pg_index i
			JOIN parts p ON p.relid = i.indrelid
			JOIN pg_class t ON t.oid = i.indrelid
			JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_namespace n ON n.oid = ic.relnamespace
			JOIN pg_am am ON am.oid = ic.relam
			WHERE am.amname = 'btree' AND i.indisvalid AND i.indexprs IS NULL AND t.reltuples > 0
			  AND pg_has_role(ic.relowner, 'MEMBER')),
		fresh AS (
			SELECT name, size, index_oid, reltuples * (ceil((8 + width) / 8.0) * 8 + 4) / 0.9 AS bytes
			FROM idx WHERE measured = keys)
		SELECT name FROM fresh
		WHERE size >= $1 * bytes AND size - bytes >= $2
		  AND NOT EXISTS (SELECT 1 FROM pg_stat_progress_create_index pr WHERE pr.index_relid = fresh.index_oid)
		ORDER BY size - bytes DESC`, indexRebuildRatio, indexRebuildMinExcess)
	if err != nil {
		return nil, err
	}
	var done []IndexRebuild
	for _, name := range candidates {
		if skip != nil && skip(name) {
			continue
		}
		r := IndexRebuild{Index: name}
		if err := db.QueryRow(ctx, `SELECT pg_relation_size($1::regclass)`, name).Scan(&r.Before); err != nil {
			return done, err
		}
		if _, err := db.Exec(ctx, `REINDEX INDEX CONCURRENTLY `+name); err != nil {
			return done, fmt.Errorf("rebuild %s: %w", name, err)
		}
		if err := db.QueryRow(ctx, `SELECT pg_relation_size($1::regclass)`, name).Scan(&r.After); err != nil {
			return done, err
		}
		done = append(done, r)
	}
	return done, nil
}

// names runs a query that returns one text column.
func names(ctx context.Context, db DB, sql string, args ...any) ([]string, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
