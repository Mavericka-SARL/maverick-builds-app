-- The workspace storage figure leaves runtime.fact_input_history out.
--
-- The history is the audit trail of input values replaced or deleted, not
-- data the workspace works with, and counting it made deleting data raise
-- the figure: deleting four programmes of a planning model wrote 2.5 million
-- rows of former values, and the model, 810 MB when imported, measured
-- 1,562 MB (2026-12-11). The owner decided the history is kept and not
-- counted. plan.ModelStorage and plan.StorageBytes leave it out; so does
-- runtime.storage_used, the room the storage guard measures: rows written to
-- the history since the last measurement no longer count against it.
CREATE OR REPLACE FUNCTION runtime.storage_used() RETURNS numeric
LANGUAGE sql STABLE AS $$
    WITH counted AS (
        SELECT * FROM runtime.live_tables()
        WHERE root IS DISTINCT FROM to_regclass('runtime.fact_input_history')::oid),
    measured AS (
        SELECT c.storage_bytes FROM core.customer c
        WHERE 'tenant_' || replace(c.id::text, '-', '') = current_database()),
    since AS (
        SELECT CASE WHEN s.n_tup_ins >= m.ins THEN s.n_tup_ins - m.ins ELSE s.n_tup_ins END
             - CASE WHEN s.n_tup_del >= m.del THEN s.n_tup_del - m.del ELSE s.n_tup_del END AS rows,
               CASE WHEN l.live >= 1000 THEN l.bytes / l.live ELSE 300 END AS per_row
        FROM pg_stat_user_tables s
        JOIN counted l ON l.relid = s.relid
        LEFT JOIN runtime.storage_mark m ON m.relid = s.relid)
    SELECT CASE WHEN (SELECT storage_bytes FROM measured) IS NULL
                THEN (SELECT COALESCE(sum(bytes), 0) FROM counted)
                ELSE (SELECT storage_bytes FROM measured)
                     + (SELECT COALESCE(sum(rows * per_row) FILTER (WHERE rows <> 0), 0) FROM since)
           END
$$;
