-- Which gateway owns a revision's recalculation passes (stage 3 of the
-- in-memory layer, internal/gateway/pass_owner.go, 2026-12-16).
--
-- A pass is cheapest on the gateway whose memory holds the revision as its
-- own passes left it: nothing is read again before it, and every gateway's
-- requests merge into one queue. A gateway asked for a pass claims the
-- revision here, or sends the pass to the gateway holding the claim (addr,
-- its internal listener). A claim lasts until lease_until and is renewed by
-- its holder while the revision is in use; one not renewed may be taken. It
-- decides where passes run, never their outcome: the pass lock in the
-- database still runs them one at a time, wherever they run.
CREATE TABLE IF NOT EXISTS runtime.revision_owner (
    revision_id uuid        PRIMARY KEY,
    gateway     text        NOT NULL,
    addr        text        NOT NULL,
    lease_until timestamptz NOT NULL
);

-- unwatched_data_tables (212): the claims are bookkeeping of the gateways,
-- not data a read answers from — a renewal must not answer every grid read
-- afresh.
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
          'runtime.recalc_request', 'runtime.revision_owner',
          'runtime.calc_engine_state', 'runtime.model_storage', 'runtime.storage_mark', 'runtime.table_compaction',
          'model.integration_attempt', 'model.integration_connection', 'model.integration_def',
          'model.integration_oauth_state', 'model.integration_run', 'model.integration_schedule',
          'core.branding', 'core.integration_template', 'core.schema_version', 'core.starter_model',
          'core.tenant_credential', 'identity.api_key', 'identity.refused_invitation', 'identity.scim_token',
          'identity.sso_provider'])
      AND NOT EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgrelid = c.oid AND t.tgname = 'data_change')
    ORDER BY 1
$$;
