// Package modeledit holds the model edits whose side effects on stored data
// must be the same whichever door they come through — the developer
// console's endpoints and the AI Developer's tools.
//
// Each function here used to live in internal/gateway, where the AI
// Developer (internal/aiassistant, which gateway imports) could not call it.
// The assistant then either had no tool for the edit or wrote its own copy
// without the side effects: deleting a member without moving its facts to
// history, renaming a code without re-keying the facts filed under it, giving
// a leaf its first child without moving the leaf's values down to it. A
// validator shared through internal/metricformula stops the two paths
// disagreeing about what is allowed; this package stops them disagreeing
// about what an allowed edit does.
//
// Recalculation, audit and HTTP status codes stay with the callers: the
// console recalculates after each edit, while the assistant's edits land in
// a draft revision that is recalculated when it is promoted.
package modeledit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/timedim"
)

// DB is what the edits need. The gateway's tenant handle and a pgxpool.Pool
// both satisfy it.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Affected is one (revision, metric) pair whose stored inputs an edit moved,
// for the caller to recalculate.
type Affected = struct{ RevisionID, MetricID string }

// MemberPeriod checks a member's period dates against its dimension. isTime
// reports a time dimension; dated a leaf period (both dates) as opposed to an
// aggregate period such as H1 or FY26 (no dates). Dates on a standard
// dimension's member are refused.
func MemberPeriod(ctx context.Context, q timedim.Querier, dimID, start, end string) (p timedim.Period, isTime, dated bool, err error) {
	cfg, err := timedim.LoadConfig(ctx, q, dimID)
	if err != nil {
		return timedim.Period{}, false, false, fmt.Errorf("dimension not found")
	}
	if cfg.Type != timedim.TypeTime {
		if start != "" || end != "" {
			return timedim.Period{}, false, false, &timedim.Error{Code: timedim.CodeInvalidTimeMember,
				Message: "period_start/period_end apply only to a time dimension's members"}
		}
		return timedim.Period{}, false, false, nil
	}
	if start == "" && end == "" {
		return timedim.Period{}, true, false, nil // aggregate period
	}
	if start == "" || end == "" {
		return timedim.Period{}, true, true, &timedim.Error{Code: timedim.CodeInvalidTimeMember,
			Message: "a leaf period needs both period_start and period_end (leave both empty for an aggregate period such as H1 or FY26)"}
	}
	ps, err := timedim.ParseDate(start)
	if err != nil {
		return timedim.Period{}, true, true, err
	}
	pe, err := timedim.ParseDate(end)
	if err != nil {
		return timedim.Period{}, true, true, err
	}
	p = timedim.Period{Start: ps, End: pe}
	if err := timedim.ValidatePeriod(cfg, p); err != nil {
		return timedim.Period{}, true, true, err
	}
	return p, true, true, nil
}

// WriteTimeMember inserts (memberID == "") or updates one time member — a
// dated leaf period (dated=true) or an aggregate period (no dates, no
// ordinal) — and re-validates and re-indexes the whole dimension in the same
// transaction, so an invalid period rolls the write back.
func WriteTimeMember(ctx context.Context, db DB, dimID, memberID, code, label string, p timedim.Period, dated bool, parentID *string) (string, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	var start, end *time.Time
	var idx *int
	if dated {
		start, end = &p.Start, &p.End
		zero := 0
		idx = &zero
	}
	id := memberID
	if memberID == "" {
		if err := tx.QueryRow(ctx, `
			INSERT INTO model.dimension_member (dimension_id, code, label, period_start, period_end, time_index, parent_member_id)
			VALUES ($1::uuid, $2, $3, $4::date, $5::date, $6, $7::uuid) RETURNING id::text
		`, dimID, code, label, start, end, idx, parentID).Scan(&id); err != nil {
			return "", err
		}
	} else if _, err := tx.Exec(ctx, `
		UPDATE model.dimension_member SET code=$2, label=$3, period_start=$4::date, period_end=$5::date, time_index=$6, parent_member_id=$7::uuid
		WHERE id=$1::uuid AND dimension_id=$8::uuid
	`, memberID, code, label, start, end, idx, parentID, dimID); err != nil {
		return "", err
	}
	if err := timedim.ValidateAndReindex(ctx, tx, dimID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// PeriodLabel is the label a generated period gets.
func PeriodLabel(granularity string, p timedim.Period) string {
	switch granularity {
	case timedim.GranMonth:
		return p.Start.Format("Jan 2006")
	case timedim.GranDay, timedim.GranWeek:
		return p.Start.Format("2 Jan 2006")
	default:
		return p.Code
	}
}

// InsertPeriods adds generated periods to a time dimension inside tx —
// codes the dimension already has are skipped — and re-validates and
// re-indexes the dimension. It returns how many were added.
func InsertPeriods(ctx context.Context, tx pgx.Tx, dimID, granularity string, periods []timedim.Period, parentID *string) (int, error) {
	created := 0
	for _, p := range periods {
		tag, err := tx.Exec(ctx, `
			INSERT INTO model.dimension_member (dimension_id, code, label, period_start, period_end, time_index, parent_member_id)
			VALUES ($1::uuid, $2, $3, $4::date, $5::date, 0, $6::uuid)
			ON CONFLICT (dimension_id, code) DO NOTHING
		`, dimID, p.Code, PeriodLabel(granularity, p), p.Start, p.End, parentID)
		if err != nil {
			return 0, err
		}
		created += int(tag.RowsAffected())
	}
	if err := timedim.ValidateAndReindex(ctx, tx, dimID); err != nil {
		return 0, err
	}
	return created, nil
}

// DeleteMember deletes a member and, for a time dimension, closes the gap in
// time_index so positions stay dense from zero.
func DeleteMember(ctx context.Context, db DB, dimID, memberID string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	// The member's input facts go with it, kept in fact_input_history with
	// the reason 'member_deleted' (the re-parent path does the same). Left
	// behind, they were still served as cells for a code no row shows and
	// counted by every reader that sums fact rows. dim_members is keyed by
	// dimension ID and a dimension row belongs to one revision, so only the
	// member's own revision is touched. A parent's children are not deleted
	// (ON DELETE SET NULL), so their facts stay.
	var code, modelID string
	err = tx.QueryRow(ctx, `
		SELECT m.code, d.model_id::text
		FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id
		WHERE m.id=$1::uuid AND m.dimension_id=$2::uuid
	`, memberID, dimID).Scan(&code, &modelID)
	if err == nil {
		// A pick-list cell holding the member would name nothing.
		if perr := CheckMemberDeletable(ctx, tx, dimID, code); perr != nil {
			return perr
		}
	}
	switch {
	case err == nil:
		filter, _ := json.Marshal(map[string]string{dimID: code})
		if _, err := tx.Exec(ctx, `SET LOCAL mvx.delete_reason = 'member_deleted'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM runtime.fact_input WHERE model_id=$1::uuid AND dim_members @> $2::jsonb
		`, modelID, string(filter)); err != nil {
			return err
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM model.dimension_member WHERE id=$1::uuid AND dimension_id=$2::uuid`, memberID, dimID); err != nil {
		return err
	}
	cfg, err := timedim.LoadConfig(ctx, tx, dimID)
	if err != nil {
		return err
	}
	if cfg.Type == timedim.TypeTime {
		// Removing a period may open a gap in a regular calendar; the
		// remaining members still reindex densely so time functions keep a
		// consistent order. The gap itself is reported when the next member
		// is written.
		if _, err := tx.Exec(ctx, `
			WITH ordered AS (
				SELECT id, row_number() OVER (ORDER BY period_start, period_end, code) - 1 AS idx
				FROM model.dimension_member WHERE dimension_id=$1::uuid AND period_start IS NOT NULL
			)
			UPDATE model.dimension_member m SET time_index = o.idx FROM ordered o
			WHERE o.id = m.id AND m.time_index IS DISTINCT FROM o.idx
		`, dimID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// RekeyMemberCode carries a member's code change into everything that files
// data under the code rather than the member id. runtime.fact_input and
// calc_result key dim_members by {dimension_id: member CODE}: a rename left
// alone would orphan every existing row under the old code — not deleted,
// just unreachable by any current-code query. widget_props holds member codes
// in three places (SYNC-02: facts were re-keyed but widgets kept the old
// code, so a chart's saved context or a pinned KPI fell back to defaults), and
// a dashboard's selector bar holds one as each selector's default.
// Paths are keyed by dimension id, so no other model's rows can match.
//
// Each statement is attempted; the errors of those that failed are joined.
// The rename itself is not undone by a failure here.
func RekeyMemberCode(ctx context.Context, db DB, dimID, oldCode, newCode string) error {
	if newCode == "" || newCode == oldCode {
		return nil
	}
	var errs []error
	for _, s := range []struct{ q, tag string }{
		{`UPDATE runtime.fact_input
		  SET dim_members = jsonb_set(dim_members, ARRAY[$1::text], to_jsonb($2::text))
		  WHERE dim_members->>$1 = $3`, "fact_input"},
		{`UPDATE runtime.calc_result
		  SET dim_members = jsonb_set(dim_members, ARRAY[$1::text], to_jsonb($2::text))
		  WHERE dim_members->>$1 = $3`, "calc_result"},
		{`UPDATE model.dashboard_widget
		  SET widget_props = jsonb_set(widget_props, ARRAY['default_view','filter_sel',$1::text], to_jsonb($2::text))
		  WHERE widget_props #>> ARRAY['default_view','filter_sel',$1::text] = $3`, "widget default_view.filter_sel"},
		{`UPDATE model.dashboard_widget
		  SET widget_props = jsonb_set(widget_props, ARRAY['chart','context_defaults',$1::text], to_jsonb($2::text))
		  WHERE widget_props #>> ARRAY['chart','context_defaults',$1::text] = $3`, "widget chart.context_defaults"},
		{`UPDATE model.dashboard_widget
		  SET widget_props = jsonb_set(widget_props, ARRAY['kpi_scope','member_code'], to_jsonb($2::text))
		  WHERE widget_props->'kpi_scope'->>'dimension_id' = $1 AND widget_props->'kpi_scope'->>'member_code' = $3`, "widget kpi_scope"},
		{`UPDATE model.dashboard_widget
		  SET widget_props = jsonb_set(widget_props, ARRAY['kpi_compare','member_code'], to_jsonb($2::text))
		  WHERE widget_props->'kpi_compare'->>'dimension_id' = $1 AND widget_props->'kpi_compare'->>'member_code' = $3`, "widget kpi_compare"},
		{`UPDATE model.dashboard_widget
		  SET widget_props = jsonb_set(widget_props, ARRAY['show_members',$1::text],
		      (SELECT jsonb_agg(CASE WHEN e = to_jsonb($3::text) THEN to_jsonb($2::text) ELSE e END ORDER BY o)
		       FROM jsonb_array_elements(widget_props->'show_members'->$1::text) WITH ORDINALITY AS x(e, o)))
		  WHERE jsonb_typeof(widget_props->'show_members'->$1::text) = 'array'
		    AND widget_props->'show_members'->$1::text ? $3`, "widget show_members"},
		{`UPDATE model.dashboard_def
		  SET selector_bar = (SELECT jsonb_agg(CASE WHEN e->>'dimension_id' = $1 AND e->>'default' = $3
		                                            THEN jsonb_set(e, '{default}', to_jsonb($2::text)) ELSE e END ORDER BY o)
		                      FROM jsonb_array_elements(selector_bar) WITH ORDINALITY AS x(e, o))
		  WHERE selector_bar @> jsonb_build_array(jsonb_build_object('dimension_id', $1::text, 'default', $3::text))`, "dashboard selector_bar"},
		// The members a selector offers, and a chart plots, by code.
		{`UPDATE model.dashboard_def
		  SET selector_bar = (SELECT jsonb_agg(CASE WHEN e->>'dimension_id' = $1 AND jsonb_typeof(e->'members') = 'array' AND e->'members' ? $3
		                                            THEN jsonb_set(e, '{members}', (SELECT jsonb_agg(CASE WHEN m = to_jsonb($3::text) THEN to_jsonb($2::text) ELSE m END ORDER BY mo)
		                                                                            FROM jsonb_array_elements(e->'members') WITH ORDINALITY AS y(m, mo)))
		                                            ELSE e END ORDER BY o)
		                      FROM jsonb_array_elements(selector_bar) WITH ORDINALITY AS x(e, o))
		  WHERE jsonb_typeof(selector_bar) = 'array'
		    AND EXISTS (SELECT 1 FROM jsonb_array_elements(selector_bar) e
		                WHERE e->>'dimension_id' = $1 AND jsonb_typeof(e->'members') = 'array' AND e->'members' ? $3)`, "dashboard selector_bar members"},
		{`UPDATE model.dashboard_widget
		  SET widget_props = jsonb_set(widget_props, '{chart,plotted_members}',
		      (SELECT jsonb_agg(CASE WHEN m = to_jsonb($3::text) THEN to_jsonb($2::text) ELSE m END ORDER BY o)
		       FROM jsonb_array_elements(widget_props->'chart'->'plotted_members') WITH ORDINALITY AS x(m, o)))
		  WHERE widget_props->'chart'->>'dimension_id' = $1
		    AND jsonb_typeof(widget_props->'chart'->'plotted_members') = 'array'
		    AND widget_props->'chart'->'plotted_members' ? $3`, "widget chart plotted_members"},
		// A highlight rule names the members it colours by code — of its
		// dimension (by name), or of any when it names none.
		{`UPDATE model.metric_def md
		  SET highlight_rules = (SELECT jsonb_agg(CASE WHEN jsonb_typeof(r->'members') = 'array' AND r->'members' ? $3
		                                                AND lower(COALESCE(r->>'dimension', '')) IN ('', lower(d.name))
		                                           THEN jsonb_set(r, '{members}', (SELECT jsonb_agg(CASE WHEN m = to_jsonb($3::text) THEN to_jsonb($2::text) ELSE m END ORDER BY mo)
		                                                                          FROM jsonb_array_elements(r->'members') WITH ORDINALITY AS y(m, mo)))
		                                           ELSE r END ORDER BY o)
		                         FROM jsonb_array_elements(md.highlight_rules) WITH ORDINALITY AS x(r, o))
		  FROM model.dimension_def d
		  WHERE d.id = $1::uuid AND md.model_id = d.model_id AND md.revision_id IS NOT DISTINCT FROM d.revision_id
		    AND jsonb_typeof(md.highlight_rules) = 'array'
		    AND EXISTS (SELECT 1 FROM jsonb_array_elements(md.highlight_rules) r WHERE jsonb_typeof(r->'members') = 'array' AND r->'members' ? $3)`, "metric highlight_rules"},
	} {
		if _, err := db.Exec(ctx, s.q, dimID, newCode, oldCode); err != nil {
			errs = append(errs, fmt.Errorf("re-key %s: %w", s.tag, err))
		}
	}
	// Pick-list cells holding the member store its code's key.
	if err := rekeyPicklistValues(ctx, db, dimID, oldCode, newCode); err != nil {
		errs = append(errs, err)
	}
	// The dimension's calculated members name it in their formulas.
	if err := RewriteMemberFormulas(ctx, db, dimID, oldCode, newCode); err != nil {
		errs = append(errs, fmt.Errorf("re-key calculated member formulas: %w", err))
	}
	// Metric formulas and data exports name it by its code too.
	if _, err := metricformula.RenameMemberInFormulas(ctx, db, dimID, oldCode, newCode); err != nil {
		errs = append(errs, fmt.Errorf("re-key metric formulas and exports: %w", err))
	}
	// Records, their postings and the postings' row filters, and the
	// workflow runs holding the member: left on the old code, a record
	// reposted to a code that no longer existed, a row filter stopped
	// matching, and a run's condition and lock lost the member (2026-11-09).
	if err := rekeyRecordsAndRuns(ctx, db, dimID, oldCode, newCode); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// rekeyRecordsAndRuns carries a member's code change into the records of
// tables with a field of its dimension (a record holds the code), each
// posting's coordinates, the row filters that name the code for such a
// field, and the "Dimension member" fields of workflow runs.
func rekeyRecordsAndRuns(ctx context.Context, db DB, dimID, oldCode, newCode string) error {
	var errs []error
	for _, s := range []struct{ q, tag string }{
		{`UPDATE runtime.form_record r
		  SET data = r.data || (
		      SELECT jsonb_object_agg(fe->>'name', to_jsonb($2::text))
		      FROM jsonb_array_elements(fd.fields) fe
		      WHERE fe->>'type' = 'dimension' AND fe->>'dimension_id' = $1 AND r.data->>(fe->>'name') = $3)
		  FROM model.form_def fd
		  WHERE fd.id = r.form_id AND jsonb_typeof(fd.fields) = 'array'
		    AND EXISTS (SELECT 1 FROM jsonb_array_elements(fd.fields) fe
		                WHERE fe->>'type' = 'dimension' AND fe->>'dimension_id' = $1 AND r.data->>(fe->>'name') = $3)`, "records"},
		{`UPDATE runtime.form_record_posting
		  SET dim_members = jsonb_set(dim_members, ARRAY[$1::text], to_jsonb($2::text))
		  WHERE dim_members->>$1 = $3`, "record postings"},
	} {
		if _, err := db.Exec(ctx, s.q, dimID, newCode, oldCode); err != nil {
			errs = append(errs, fmt.Errorf("re-key %s: %w", s.tag, err))
		}
	}
	if err := rekeyRowFilters(ctx, db, dimID, oldCode, newCode); err != nil {
		errs = append(errs, err)
	}
	var modelID, revisionID string
	if err := db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text, '') FROM model.dimension_def WHERE id=$1::uuid`,
		dimID).Scan(&modelID, &revisionID); err != nil {
		errs = append(errs, fmt.Errorf("re-key workflow runs: the dimension: %w", err))
	} else if _, err := metricformula.RenameWorkflowRunValues(ctx, db, modelID, revisionID, "Dimension member", dimID, oldCode, newCode); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// rekeyRowFilters replaces oldCode with newCode in the values of each
// posting row filter's condition on a field of dimension dimID.
func rekeyRowFilters(ctx context.Context, db DB, dimID, oldCode, newCode string) error {
	rows, err := db.Query(ctx, `
		SELECT m.id::text, m.row_filter,
		       COALESCE((SELECT jsonb_agg(fe->>'name') FROM jsonb_array_elements(fd.fields) fe
		                 WHERE fe->>'type' = 'dimension' AND fe->>'dimension_id' = $1), '[]'::jsonb)
		FROM model.form_metric_mapping m JOIN model.form_def fd ON fd.id = m.form_id
		WHERE jsonb_typeof(m.row_filter) = 'array' AND m.row_filter <> '[]'::jsonb AND jsonb_typeof(fd.fields) = 'array'
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(fd.fields) fe WHERE fe->>'type' = 'dimension' AND fe->>'dimension_id' = $1)`, dimID)
	if err != nil {
		return fmt.Errorf("re-key row filters: %w", err)
	}
	type mapping struct {
		id     string
		filter []crudapp.RowCondition
		fields []string
	}
	var found []mapping
	for rows.Next() {
		var m mapping
		var rawFilter, rawFields []byte
		if err := rows.Scan(&m.id, &rawFilter, &rawFields); err != nil {
			rows.Close()
			return fmt.Errorf("re-key row filters: %w", err)
		}
		if json.Unmarshal(rawFilter, &m.filter) == nil && json.Unmarshal(rawFields, &m.fields) == nil {
			found = append(found, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("re-key row filters: %w", err)
	}
	swap := func(list []string) bool {
		changed := false
		for i, v := range list {
			if strings.EqualFold(strings.TrimSpace(v), oldCode) {
				list[i] = newCode
				changed = true
			}
		}
		return changed
	}
	for _, m := range found {
		changed := false
		for i := range m.filter {
			if !slices.Contains(m.fields, m.filter[i].Field) {
				continue
			}
			changed = swap(m.filter[i].Is) || changed
			changed = swap(m.filter[i].IsNot) || changed
		}
		if !changed {
			continue
		}
		b, err := json.Marshal(m.filter)
		if err != nil {
			return err
		}
		if _, err := db.Exec(ctx, `UPDATE model.form_metric_mapping SET row_filter = $2::jsonb WHERE id = $1::uuid`, m.id, string(b)); err != nil {
			return fmt.Errorf("re-key row filters: %w", err)
		}
	}
	return nil
}

// SplitParentFacts moves existing fact_input rows from a parent member to its
// first child when that parent gains its very first child. The parent's
// stored values transfer in full to the sole child so the aggregate (rollup)
// remains identical. It returns the distinct (revision_id, metric_id) pairs
// that were affected so the caller can recalculate.
func SplitParentFacts(ctx context.Context, db DB, dimID, parentMemberID, childCode, modelID string) ([]Affected, error) {
	var parentCode string
	if err := db.QueryRow(ctx,
		`SELECT code FROM model.dimension_member WHERE id=$1::uuid`, parentMemberID,
	).Scan(&parentCode); err != nil {
		return nil, err
	}

	filterBytes, _ := json.Marshal(map[string]string{dimID: parentCode})
	parentFilter := string(filterBytes)

	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// The parent's values move to the child: carried, not entered, so the
	// metrics' input rules (migration 173) do not refuse them.
	if _, err = tx.Exec(ctx, `SELECT set_config('mvx.skip_input_rules', 'on', true)`); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value, entered_by, text_value)
		SELECT model_id, revision_id, metric_id,
		       jsonb_set(dim_members, ARRAY[$1::text], to_jsonb($2::text)),
		       value::float8,
		       entered_by, text_value
		FROM (
			SELECT DISTINCT ON (revision_id, metric_id, dim_members)
			    model_id, revision_id, metric_id, dim_members, value, entered_by, text_value
			FROM runtime.fact_input
			WHERE model_id=$3::uuid AND dim_members @> $4::jsonb
			ORDER BY revision_id, metric_id, dim_members, entered_at DESC, id DESC
		) latest
	`, dimID, childCode, modelID, parentFilter)
	if err != nil {
		return nil, err
	}

	// Collect affected (revision_id, metric_id) pairs before deleting.
	affRows, err := tx.Query(ctx, `
		SELECT DISTINCT revision_id::text, metric_id::text
		FROM runtime.fact_input
		WHERE model_id=$1::uuid AND dim_members @> $2::jsonb AND revision_id IS NOT NULL
	`, modelID, parentFilter)
	if err != nil {
		return nil, err
	}
	var affected []Affected
	for affRows.Next() {
		var r, m string
		if scanErr := affRows.Scan(&r, &m); scanErr == nil {
			affected = append(affected, Affected{RevisionID: r, MetricID: m})
		}
	}
	affRows.Close()

	_, _ = tx.Exec(ctx, `SET LOCAL mvx.delete_reason = 'member_reparented'`)
	_, err = tx.Exec(ctx, `
		DELETE FROM runtime.fact_input
		WHERE model_id=$1::uuid AND dim_members @> $2::jsonb
	`, modelID, parentFilter)
	if err != nil {
		return nil, err
	}

	return affected, tx.Commit(ctx)
}

// SplitIfFirstChild runs SplitParentFacts when parentMemberID has exactly one
// child — the member just placed under it. It reports whether a split ran.
func SplitIfFirstChild(ctx context.Context, db DB, dimID, parentMemberID, childCode string) ([]Affected, string, bool, error) {
	var childCount int
	_ = db.QueryRow(ctx,
		`SELECT COUNT(*) FROM model.dimension_member WHERE dimension_id=$1::uuid AND parent_member_id=$2::uuid`,
		dimID, parentMemberID).Scan(&childCount)
	if childCount != 1 {
		return nil, "", false, nil
	}
	var modelID string
	_ = db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&modelID)
	affected, err := SplitParentFacts(ctx, db, dimID, parentMemberID, childCode, modelID)
	return affected, modelID, err == nil, err
}

// DropWidgetsReferencing removes the dashboard widgets that point at a
// deleted metric, grid or integration. ref_id has no foreign key, so a widget
// over a deleted resource showed a confident 0 or failed to load forever.
// A chart names its metrics inside widget_props, not in ref_id: the id is
// dropped from every chart's list, and a chart left plotting nothing is
// removed; a grid widget's chosen metric_ids lose it too, and a grid widget
// sorted by it its row_sort. The errors of the statements that failed are joined.
func DropWidgetsReferencing(ctx context.Context, db DB, refID string) error {
	if refID == "" {
		return nil
	}
	var errs []error
	if _, err := db.Exec(ctx, `DELETE FROM model.dashboard_widget WHERE ref_id = $1`, refID); err != nil {
		errs = append(errs, fmt.Errorf("drop widgets referencing %s: %w", refID, err))
	}
	// Two statements, not one CTE: Postgres will not update and delete the
	// same row in one statement (only one of the two silently happens).
	rows, err := db.Query(ctx, `
		UPDATE model.dashboard_widget
		SET widget_props = jsonb_set(widget_props, '{chart,metric_ids}', (widget_props->'chart'->'metric_ids') - $1::text)
		WHERE widget_props->'chart'->'metric_ids' ? $1::text
		RETURNING id::text, jsonb_array_length(widget_props->'chart'->'metric_ids')`, refID)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("drop %s from chart widgets: %w", refID, err))...)
	}
	var emptied []string
	for rows.Next() {
		var id string
		var left int
		if rows.Scan(&id, &left) == nil && left == 0 {
			emptied = append(emptied, id)
		}
	}
	rows.Close()
	// A grid widget's chosen metrics lose the id too; one left with none
	// shows all of its grid's again.
	if _, err := db.Exec(ctx, `
		UPDATE model.dashboard_widget
		SET widget_props = CASE WHEN jsonb_array_length((widget_props->'metric_ids') - $1::text) = 0
		                        THEN widget_props - 'metric_ids'
		                        ELSE jsonb_set(widget_props, '{metric_ids}', (widget_props->'metric_ids') - $1::text) END
		WHERE jsonb_typeof(widget_props->'metric_ids') = 'array' AND widget_props->'metric_ids' ? $1::text`, refID); err != nil {
		errs = append(errs, fmt.Errorf("drop %s from grid widgets: %w", refID, err))
	}
	// A grid widget sorted by it keeps its members' order.
	if _, err := db.Exec(ctx, `UPDATE model.dashboard_widget SET widget_props = widget_props - 'row_sort'
		WHERE widget_props->'row_sort'->>'metric_id' = $1`, refID); err != nil {
		errs = append(errs, fmt.Errorf("drop %s from sorted grid widgets: %w", refID, err))
	}
	if len(emptied) > 0 {
		if _, err := db.Exec(ctx, `DELETE FROM model.dashboard_widget WHERE id::text = ANY($1)`, emptied); err != nil {
			errs = append(errs, fmt.Errorf("drop charts left without metrics: %w", err))
		}
	}
	return errors.Join(errs...)
}

// DropGridRowSort is what taking metricID off gridID leaves of the grid's
// widgets sorted by it: their members' order (widget_props.row_sort goes, as
// a grid widget sorts only by its grid's metrics — CheckGridRowSort).
func DropGridRowSort(ctx context.Context, db DB, gridID, metricID string) error {
	if _, err := db.Exec(ctx, `UPDATE model.dashboard_widget SET widget_props = widget_props - 'row_sort'
		WHERE widget_type = 'grid' AND ref_id = $1 AND widget_props->'row_sort'->>'metric_id' = $2`, gridID, metricID); err != nil {
		return fmt.Errorf("drop the row order by the metric taken off the grid: %w", err)
	}
	return nil
}
