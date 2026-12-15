-- A grid read's check follows the metrics and members a change wrote
-- (owner, 2026-12-15: "recalculations must touch only relevant metrics,
-- dimension changes, records, totals"; fifty product managers each entering
-- their own product must not refresh each other's dashboards).
--
-- Migration 198 counts every committed transaction that changed anything a
-- read of a model can answer (runtime.data_generation), and a grid read's
-- ETag carried that one number: one manager's typed cell made every grid
-- widget of the model work its read out again at its next poll. This
-- migration splits what a grid read's check follows in two:
--
--   - runtime.value_change: what a statement wrote into the values and
--     results a grid reads (runtime.fact_input, runtime.calc_result), one
--     row per metric and statement, with the members it wrote: groups of
--     rows by the dimensions they name ({"k": [dimension ids], "c":
--     {dimension id: [codes]}}), or NULL for "every cell" (a statement
--     writing more than 5,000 rows of one metric, a truncate). A read
--     compares them with the metrics and members it answers for
--     (internal/gateway/grid_change_scope.go), by transaction ID, so a
--     change committing after the read's tag was taken is never missed.
--   - runtime.member_change: the dimensions whose members a transaction
--     added, removed or changed (a record a table keeps as a member changes
--     its member with it). A read answers such a change afresh when it shows
--     members (a meta or full read), is narrowed along the dimension, reads a
--     metric on it, or names it in a formula; a widget showing one project's
--     figures does not when a cost line changes.
--   - runtime.other_change / runtime.other_generation: migration 198's count
--     for everything else (definitions, people, access, workflow, the
--     records whose person field decides who edits a member), which still
--     answers every grid read of the model afresh.
--
-- Some tables changed alongside values no grid read reads: the history of
-- entered values, a table's postings, a record's field history and code
-- counter, a metric's calculation state, the pending-recalculation counter
-- (its own scope below), automation runs, and the records of a table that
-- names no editor field. They still count in runtime.data_generation (every
-- other ETag and memo is unchanged) but not in the grid's other_generation.
--
-- runtime.recalc_request: each pending recalculation with the cells the
-- write that asked for it wrote (NULL: the revision), and once its pass
-- starts the pass's own plan of what it may write, so a grid read reports
-- "recalculating" only where that pass can reach what it shows.

CREATE TABLE IF NOT EXISTS runtime.value_change (
    seq         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    model_id    uuid        NOT NULL,
    revision_id uuid,
    metric_id   uuid        NOT NULL,
    scope       jsonb,                                  -- NULL: every cell of the metric
    txid        xid8        NOT NULL DEFAULT pg_current_xact_id(),
    at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS value_change_model_txid ON runtime.value_change (model_id, txid);
CREATE INDEX IF NOT EXISTS value_change_at ON runtime.value_change (at);

CREATE TABLE IF NOT EXISTS runtime.member_change (
    seq          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    model_id     uuid        NOT NULL,
    dimension_id uuid        NOT NULL,
    txid         xid8        NOT NULL DEFAULT pg_current_xact_id(),
    at           timestamptz NOT NULL DEFAULT now(),
    UNIQUE (txid, dimension_id)
);
CREATE INDEX IF NOT EXISTS member_change_model_txid ON runtime.member_change (model_id, txid);
CREATE INDEX IF NOT EXISTS member_change_at ON runtime.member_change (at);

CREATE TABLE IF NOT EXISTS runtime.other_change (
    model_id uuid NOT NULL, -- the nil UUID: every model
    txid     xid8 NOT NULL,
    PRIMARY KEY (model_id, txid)
);
CREATE TABLE IF NOT EXISTS runtime.other_generation (
    model_id uuid PRIMARY KEY,
    pruned   bigint NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS runtime.recalc_request (
    revision_id uuid        NOT NULL,
    seq         bigint      NOT NULL,
    scope       jsonb,                                  -- NULL: the whole revision
    -- planned: scope is the pass's own plan (the cells of every metric it
    -- may write, published as it starts), not the cells the write wrote.
    planned     boolean     NOT NULL DEFAULT false,
    at          timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (revision_id, seq)
);

-- grid_silent: a table whose changes leave every grid read's answer as it is
-- (or, for the two value tables, are followed member by member instead).
CREATE OR REPLACE FUNCTION runtime.grid_silent(tbl text) RETURNS boolean
LANGUAGE sql IMMUTABLE AS $$
    SELECT tbl = ANY (ARRAY[
        'runtime.calc_result', 'runtime.fact_input',
        'runtime.fact_input_history', 'runtime.metric_partition_state', 'runtime.form_record_posting',
        'runtime.record_field_history', 'runtime.record_code_counter', 'runtime.revision_recalc_state',
        'workflow.execution'])
$$;

-- note_other_changes is note_data_changes (198) for runtime.other_change.
CREATE OR REPLACE FUNCTION runtime.note_other_changes(models uuid[]) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    tx text := pg_current_xact_id()::text;
    noted text := current_setting('mavericks.other_change', true);
    m uuid;
    added boolean := false;
BEGIN
    IF noted IS NULL OR split_part(noted, '|', 1) IS DISTINCT FROM tx THEN
        noted := tx || '|';
        added := true;
    END IF;
    FOREACH m IN ARRAY coalesce(models, '{}') LOOP
        m := coalesce(m, '00000000-0000-0000-0000-000000000000');
        IF position(m::text IN noted) = 0 THEN
            IF m = '00000000-0000-0000-0000-000000000000' OR EXISTS (SELECT 1 FROM core.model WHERE id = m) THEN
                INSERT INTO runtime.other_change (model_id, txid) VALUES (m, pg_current_xact_id()) ON CONFLICT DO NOTHING;
            END IF;
            noted := noted || m::text || ',';
            added := true;
        END IF;
    END LOOP;
    IF added THEN
        PERFORM set_config('mavericks.other_change', noted, true);
    END IF;
END $$;

-- other_generation is data_generation (198) over runtime.other_change.
CREATE OR REPLACE FUNCTION runtime.other_generation(model uuid) RETURNS bigint
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $$
    SELECT coalesce((SELECT sum(g.pruned) FROM runtime.other_generation g
                     WHERE g.model_id IN (model, '00000000-0000-0000-0000-000000000000')), 0)::bigint
         + (SELECT count(*) FROM runtime.other_change c
            WHERE c.model_id IN (model, '00000000-0000-0000-0000-000000000000'))
$$;

-- note_row_change (198), noting runtime.other_change too unless the table is
-- grid-silent; a record counts there only when its table names an editor
-- field (who edits a member: migration 200's person-field rules), and a
-- member is logged by its dimension instead (runtime.member_change).
CREATE OR REPLACE FUNCTION runtime.note_row_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    versions jsonb[] := '{}';
    r jsonb;
    m uuid;
    models uuid[] := '{}';
    tbl text := TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME;
    other boolean := NOT runtime.grid_silent(TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME);
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        PERFORM runtime.note_data_changes(ARRAY[NULL::uuid]);
        PERFORM runtime.note_other_changes(ARRAY[NULL::uuid]);
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN versions := versions || to_jsonb(OLD); END IF;
    IF TG_OP <> 'DELETE' THEN versions := versions || to_jsonb(NEW); END IF;
    IF tbl IN ('runtime.form_record', 'model.dimension_member') THEN
        other := false;
    END IF;
    FOREACH r IN ARRAY versions LOOP
        m := NULL;
        CASE TG_ARGV[0]
            WHEN 'model' THEN m := (r ->> 'model_id')::uuid;
            WHEN 'self' THEN m := (r ->> 'id')::uuid;
            WHEN 'revision' THEN
                SELECT rv.model_id INTO m FROM model.revision rv WHERE rv.id = (r ->> 'revision_id')::uuid;
            WHEN 'parent' THEN
                IF r ->> TG_ARGV[1] IS NOT NULL THEN
                    EXECUTE TG_ARGV[2] INTO m USING (r ->> TG_ARGV[1])::uuid;
                END IF;
            ELSE m := NULL; -- 'database'
        END CASE;
        models := models || m;
        IF tbl = 'model.dimension_member' AND m IS NOT NULL AND r ->> 'dimension_id' IS NOT NULL
           AND EXISTS (SELECT 1 FROM core.model WHERE id = m) THEN
            INSERT INTO runtime.member_change (model_id, dimension_id) VALUES (m, (r ->> 'dimension_id')::uuid)
            ON CONFLICT (txid, dimension_id) DO NOTHING;
        END IF;
        IF tbl = 'runtime.form_record' AND NOT other THEN
            other := EXISTS (SELECT 1 FROM model.form_def f
                             WHERE f.id = (r ->> 'form_id')::uuid AND coalesce(f.editor_field, '') <> '');
        END IF;
    END LOOP;
    PERFORM runtime.note_data_changes(models);
    IF other THEN
        PERFORM runtime.note_other_changes(models);
    END IF;
    RETURN NULL;
END $$;

-- note_statement_change (198), logging the two value tables' changes member
-- by member (runtime.value_change) and noting runtime.other_change for every
-- other table that is not grid-silent.
CREATE OR REPLACE FUNCTION runtime.note_statement_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    models uuid[];
    tbl text := TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME;
    src text;
BEGIN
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
        src := CASE TG_OP
            WHEN 'INSERT' THEN 'SELECT model_id, revision_id, metric_id, dim_members FROM new_rows'
            WHEN 'DELETE' THEN 'SELECT model_id, revision_id, metric_id, dim_members FROM old_rows'
            ELSE 'SELECT model_id, revision_id, metric_id, dim_members FROM new_rows
                  UNION ALL SELECT model_id, revision_id, metric_id, dim_members FROM old_rows' END;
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

-- A truncate of a value table answers every grid read afresh (198's
-- truncate trigger runs note_row_change, which now notes other_change too).

-- prune_data_changes (198) also folds runtime.other_change into its counts
-- and drops value changes older than 30 minutes: a grid read's tag is
-- worked out again at least every 10 (readTagBucket), and a tag older than
-- the value changes kept is answered in full (grid_change_scope.go).
CREATE OR REPLACE FUNCTION runtime.prune_data_changes() RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog AS $$
    WITH d AS (DELETE FROM runtime.data_change RETURNING model_id),
    c AS (SELECT model_id, count(*) AS n FROM d GROUP BY model_id),
    u AS (INSERT INTO runtime.data_generation AS g (model_id, pruned) SELECT model_id, n FROM c
          ON CONFLICT (model_id) DO UPDATE SET pruned = g.pruned + EXCLUDED.pruned RETURNING 1),
    od AS (DELETE FROM runtime.other_change RETURNING model_id),
    oc AS (SELECT model_id, count(*) AS n FROM od GROUP BY model_id),
    ou AS (INSERT INTO runtime.other_generation AS g (model_id, pruned) SELECT model_id, n FROM oc
           ON CONFLICT (model_id) DO UPDATE SET pruned = g.pruned + EXCLUDED.pruned RETURNING 1),
    vd AS (DELETE FROM runtime.value_change WHERE at < now() - interval '30 minutes' RETURNING 1),
    md AS (DELETE FROM runtime.member_change WHERE at < now() - interval '30 minutes' RETURNING 1)
    -- Every data-modifying part runs whether or not the answer reads it; the
    -- answer is 198's, the models whose count was folded.
    SELECT count(*) FROM u
$$;

-- A model's rows here go with it, as its data_change rows do (198).
CREATE OR REPLACE FUNCTION runtime.forget_data_changes() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
    DELETE FROM runtime.data_change WHERE model_id = OLD.id;
    DELETE FROM runtime.data_generation WHERE model_id = OLD.id;
    DELETE FROM runtime.other_change WHERE model_id = OLD.id;
    DELETE FROM runtime.other_generation WHERE model_id = OLD.id;
    DELETE FROM runtime.value_change WHERE model_id = OLD.id;
    DELETE FROM runtime.member_change WHERE model_id = OLD.id;
    RETURN NULL;
END $$;

-- The new tables are bookkeeping of changes, not data a read answers from.
CREATE OR REPLACE FUNCTION runtime.unwatched_data_tables() RETURNS SETOF text
LANGUAGE sql STABLE AS $$
    SELECT n.nspname || '.' || c.relname
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition
      AND n.nspname IN ('core', 'identity', 'model', 'runtime', 'security', 'workflow')
      AND n.nspname || '.' || c.relname <> ALL (ARRAY[
          'runtime.data_change', 'runtime.data_generation',
          'runtime.value_change', 'runtime.member_change', 'runtime.other_change', 'runtime.other_generation',
          'runtime.recalc_request',
          'runtime.calc_engine_state', 'runtime.model_storage', 'runtime.storage_mark', 'runtime.table_compaction',
          'model.integration_attempt', 'model.integration_connection', 'model.integration_def',
          'model.integration_oauth_state', 'model.integration_run', 'model.integration_schedule',
          'core.branding', 'core.integration_template', 'core.schema_version', 'core.starter_model',
          'core.tenant_credential', 'identity.api_key', 'identity.refused_invitation', 'identity.scim_token',
          'identity.sso_provider'])
      AND NOT EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgrelid = c.oid AND t.tgname = 'data_change')
    ORDER BY 1
$$;
