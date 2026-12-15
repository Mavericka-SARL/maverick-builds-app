-- A records widget's read follows the tables whose records a change wrote
-- (owner, 2026-12-15, after the grid reads of migration 211). A records
-- table, board or Gantt read carries no tag: a table or board was never read
-- again until the page was, so another person's record did not show; a Gantt
-- read its 1,000 records every 20 seconds whether or not one had changed.
--
-- runtime.record_change logs, per transaction, the tables (form_def) whose
-- records it added, changed or deleted. A records read's tag is the model's
-- other generation (211) and the database's snapshot; a poll sending it back
-- is answered 304 unless a record of its table or of a table its records
-- belong to (parent approval) changed since, invisible to that snapshot, or
-- a member of a dimension its fields name (internal/gateway/
-- records_change_scope.go). The console then asks every two seconds.

CREATE TABLE IF NOT EXISTS runtime.record_change (
    seq      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    model_id uuid        NOT NULL,
    form_id  uuid        NOT NULL,
    txid     xid8        NOT NULL DEFAULT pg_current_xact_id(),
    at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (txid, form_id)
);
CREATE INDEX IF NOT EXISTS record_change_form_txid ON runtime.record_change (form_id, txid);
CREATE INDEX IF NOT EXISTS record_change_at ON runtime.record_change (at);

-- note_row_change (211), logging a record's table.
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
        IF tbl = 'runtime.form_record' AND m IS NOT NULL AND r ->> 'form_id' IS NOT NULL
           AND EXISTS (SELECT 1 FROM core.model WHERE id = m) THEN
            INSERT INTO runtime.record_change (model_id, form_id) VALUES (m, (r ->> 'form_id')::uuid)
            ON CONFLICT (txid, form_id) DO NOTHING;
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

-- prune_data_changes (211), dropping record changes older than 30 minutes.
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
    md AS (DELETE FROM runtime.member_change WHERE at < now() - interval '30 minutes' RETURNING 1),
    rd AS (DELETE FROM runtime.record_change WHERE at < now() - interval '30 minutes' RETURNING 1)
    -- Every data-modifying part runs whether or not the answer reads it; the
    -- answer is 198's, the models whose count was folded.
    SELECT count(*) FROM u
$$;

-- forget_data_changes (211): a model's record changes go with it.
CREATE OR REPLACE FUNCTION runtime.forget_data_changes() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
    DELETE FROM runtime.data_change WHERE model_id = OLD.id;
    DELETE FROM runtime.data_generation WHERE model_id = OLD.id;
    DELETE FROM runtime.other_change WHERE model_id = OLD.id;
    DELETE FROM runtime.other_generation WHERE model_id = OLD.id;
    DELETE FROM runtime.value_change WHERE model_id = OLD.id;
    DELETE FROM runtime.member_change WHERE model_id = OLD.id;
    DELETE FROM runtime.record_change WHERE model_id = OLD.id;
    RETURN NULL;
END $$;

-- unwatched_data_tables (211): runtime.record_change is bookkeeping.
CREATE OR REPLACE FUNCTION runtime.unwatched_data_tables() RETURNS SETOF text
LANGUAGE sql STABLE AS $$
    SELECT n.nspname || '.' || c.relname
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition
      AND n.nspname IN ('core', 'identity', 'model', 'runtime', 'security', 'workflow')
      AND n.nspname || '.' || c.relname <> ALL (ARRAY[
          'runtime.data_change', 'runtime.data_generation',
          'runtime.value_change', 'runtime.member_change', 'runtime.record_change', 'runtime.other_change',
          'runtime.other_generation',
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
