-- A recalculation pass logs the results it updates itself (50 people on one
-- model, owner, 2026-12-15: a save's figures in a second).
--
-- note_statement_change (migrations 211, 216) logs every statement's writes
-- into runtime.calc_result member by member (runtime.value_change): for an
-- update of 1,000 results about 15 ms of its 26, grouping each row's members
-- in SQL. A pass updates some 4,400 results for a cost line's save, one
-- statement after another on its one transaction, and once its metrics were
-- worked out those writes were what the pass waited for: 66 ms of a 198 ms
-- pass (development-programme copy, 2026-12-16).
--
-- The pass knows each cell it updates, grouped as the trigger groups them,
-- and logs them in the statement that updates them, together with setting
-- mavericks.values_logged for the transaction. The trigger of that statement
-- sees the setting, clears it and logs nothing more; the data generation is
-- noted as before. Every other statement, and an update that did not set
-- it, is logged as in migration 216. A gateway from before this migration
-- does not set it; one from after, on a database before it, logs twice
-- (harmless: a reader takes the union).

CREATE OR REPLACE FUNCTION runtime.note_statement_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    models uuid[];
    tbl text := TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME;
    src text;
    logged boolean := false;
BEGIN
    -- A recalculation pass logs its own updates of results and says so for
    -- the next update of runtime.calc_result only (Go: passWrites.flush).
    IF TG_OP = 'UPDATE' AND tbl = 'runtime.calc_result'
       AND current_setting('mavericks.values_logged', true) = 'on' THEN
        logged := true;
        PERFORM set_config('mavericks.values_logged', 'off', true);
    END IF;
    IF TG_ARGV[0] = 'model' THEN
        IF TG_OP = 'INSERT' THEN
            SELECT array_agg(DISTINCT model_id) INTO models FROM new_rows;
        ELSIF TG_OP = 'DELETE' THEN
            SELECT array_agg(DISTINCT model_id) INTO models FROM old_rows;
        ELSE
            SELECT array_agg(DISTINCT model_id) INTO models
            FROM (SELECT model_id FROM old_rows UNION SELECT model_id FROM new_rows) u;
        END IF;
    ELSE
        IF TG_OP = 'INSERT' THEN
            SELECT array_agg(DISTINCT rv.model_id) INTO models
            FROM (SELECT DISTINCT revision_id FROM new_rows) x LEFT JOIN model.revision rv ON rv.id = x.revision_id;
        ELSIF TG_OP = 'DELETE' THEN
            SELECT array_agg(DISTINCT rv.model_id) INTO models
            FROM (SELECT DISTINCT revision_id FROM old_rows) x LEFT JOIN model.revision rv ON rv.id = x.revision_id;
        ELSE
            SELECT array_agg(DISTINCT rv.model_id) INTO models
            FROM (SELECT revision_id FROM old_rows UNION SELECT revision_id FROM new_rows) x
            LEFT JOIN model.revision rv ON rv.id = x.revision_id;
        END IF;
    END IF;
    IF models IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM runtime.note_data_changes(models);
    IF tbl IN ('runtime.calc_result', 'runtime.fact_input') THEN
        IF logged THEN
            RETURN NULL;
        END IF;
        src := CASE TG_OP
            WHEN 'INSERT' THEN 'SELECT model_id, revision_id, metric_id, dim_members FROM new_rows'
            WHEN 'DELETE' THEN 'SELECT model_id, revision_id, metric_id, dim_members FROM old_rows'
            -- An update's old row counts only where its cell differs from
            -- the new row's: a value rewritten in place is one cell, not two.
            ELSE 'SELECT model_id, revision_id, metric_id, dim_members FROM new_rows
                  UNION ALL SELECT o.model_id, o.revision_id, o.metric_id, o.dim_members FROM old_rows o
                  WHERE NOT EXISTS (SELECT 1 FROM new_rows n WHERE n.id = o.id
                      AND n.model_id IS NOT DISTINCT FROM o.model_id
                      AND n.revision_id IS NOT DISTINCT FROM o.revision_id
                      AND n.metric_id IS NOT DISTINCT FROM o.metric_id
                      AND n.dim_members = o.dim_members)' END;
        EXECUTE format($q$
            WITH ch AS (%s),
            cnt AS (SELECT model_id, revision_id, metric_id, count(*) AS n FROM ch GROUP BY 1, 2, 3),
            kv AS (
                SELECT ch.model_id, ch.revision_id, ch.metric_id,
                       ARRAY(SELECT jsonb_object_keys(ch.dim_members) ORDER BY 1) AS keys, e.key, e.value
                FROM ch
                JOIN cnt c ON c.model_id = ch.model_id AND c.metric_id = ch.metric_id
                          AND c.revision_id IS NOT DISTINCT FROM ch.revision_id
                LEFT JOIN LATERAL jsonb_each_text(ch.dim_members) e ON true
                WHERE c.n <= 5000),
            perkey AS (
                SELECT model_id, revision_id, metric_id, keys, key, jsonb_agg(DISTINCT value) AS codes
                FROM kv GROUP BY 1, 2, 3, 4, 5),
            pergroup AS (
                SELECT model_id, revision_id, metric_id,
                       jsonb_build_object('k', to_jsonb(keys),
                                          'c', coalesce(jsonb_object_agg(key, codes) FILTER (WHERE key IS NOT NULL), '{}'::jsonb)) AS g
                FROM perkey GROUP BY 1, 2, 3, keys)
            INSERT INTO runtime.value_change (model_id, revision_id, metric_id, scope)
            SELECT c.model_id, c.revision_id, c.metric_id,
                   CASE WHEN c.n > 5000 THEN NULL
                        ELSE (SELECT jsonb_agg(p.g) FROM pergroup p
                              WHERE p.model_id = c.model_id AND p.metric_id = c.metric_id
                                AND p.revision_id IS NOT DISTINCT FROM c.revision_id) END
            FROM cnt c
            WHERE c.model_id IS NOT NULL AND c.metric_id IS NOT NULL
              -- A model being deleted takes its values with it: nothing to log.
              AND EXISTS (SELECT 1 FROM core.model mo WHERE mo.id = c.model_id)
        $q$, src);
    ELSIF NOT runtime.grid_silent(tbl) THEN
        PERFORM runtime.note_other_changes(models);
    END IF;
    RETURN NULL;
END $$;
