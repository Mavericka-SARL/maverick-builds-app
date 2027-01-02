-- The optional services, the Forecasting Engine and the AI Advisor, and what
-- they keep (docs/ADVISOR_FORECASTING_PLAN.md, stages 1 to 10). One migration
-- for the whole feature and two fixes made with it (at the end: a blank that
-- counts as 0, and workflow activity that answers grid reads afresh only
-- where it can lock cells): built as thirteen while unreleased and folded
-- into this one before release.

-- The optional services, the Forecasting Engine and the AI Advisor
-- (docs/ADVISOR_FORECASTING_PLAN.md): the work the gateway gives them, and
-- whether they are there to take it.
--
-- Neither service has a database. A worker asks the gateway for the next job,
-- reads the job's data through the gateway as the person who asked for it,
-- and gives its result back; the gateway keeps all of it here. A tenant's jobs
-- are in the tenant's own database, so deletion, backups, storage figures and
-- dedicated databases treat them as they treat the tenant's other data.

CREATE SCHEMA IF NOT EXISTS service;

-- One piece of work for a service. The person it runs for is requested_by
-- (subject: the sign-in identity every read of it is made as, so their
-- access rules apply at every read, as they are at that moment). A worker
-- holds a job while its lease lasts; one that stops loses it when the lease
-- runs out, another takes it, and only the holder's result is kept.
CREATE TABLE service.job (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    service          TEXT NOT NULL CHECK (service IN ('forecasting', 'advisor')),
    kind             TEXT NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_]{0,40}$'),
    application_id   UUID NOT NULL,
    model_id         UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    -- The revision read; NULL: the model's active revision at each read.
    revision_id      UUID,
    requested_by     UUID NOT NULL,
    subject          TEXT NOT NULL CHECK (subject <> ''),
    -- What the run may do as that person: 'read' for now.
    actions          TEXT[] NOT NULL DEFAULT '{read}',
    trigger_type     TEXT NOT NULL DEFAULT 'api' CHECK (trigger_type ~ '^[a-z_]{1,40}$'),
    input            JSONB NOT NULL DEFAULT '{}',
    status           TEXT NOT NULL DEFAULT 'queued'
                     CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    cancel_requested BOOLEAN NOT NULL DEFAULT false,
    claimed_by       TEXT,
    lease_until      TIMESTAMPTZ,
    attempt_count    INT NOT NULL DEFAULT 0,
    max_attempts     INT NOT NULL DEFAULT 3 CHECK (max_attempts BETWEEN 1 AND 10),
    -- What the worker says while it runs ({"stage": "...", "done": 3, "of": 10}).
    progress         JSONB,
    result           JSONB,
    error_code       TEXT,
    error            TEXT CHECK (length(error) <= 2000),
    -- The caller's own key for this request: the same person asking again
    -- with the same key gets this job, not a second one.
    idempotency_key  TEXT CHECK (idempotency_key ~ '^[A-Za-z0-9._:-]{1,200}$'),
    -- The dashboard widget it was started from (a Forecast or Optimisation
    -- widget), if any.
    -- No foreign key: the job and its result outlive the widget's revision.
    source_widget_id UUID,
    -- The methods, reconciliations and solvers it needs: only a worker whose
    -- library holds every one of them claims it (stage 5b: a pretrained
    -- method runs only on the engine that has it).
    requires TEXT[] NOT NULL DEFAULT '{}',
    -- Where its result was saved, each time: who, when, the destination, the
    -- cells written and the audit event (AUT-03).
    applications     JSONB NOT NULL DEFAULT '[]',
    -- What the gateway does once the job ends, for a job an automation
    -- started (stage 4): save the result, move its workflow on, finish its
    -- rule's run, start the rules waiting for a finished forecast. Kept with
    -- the job, so a gateway that stops in between does it when it is back.
    -- follow_up_state: '' none, 'pending' to do once the job ends, 'running'
    -- taken (since follow_up_at), 'done' or 'failed' (follow_up_note says).
    follow_up        JSONB,
    follow_up_state  TEXT NOT NULL DEFAULT '' CHECK (follow_up_state IN ('', 'pending', 'running', 'done', 'failed')),
    follow_up_at     TIMESTAMPTZ,
    follow_up_note   TEXT CHECK (length(follow_up_note) <= 2000),
    -- The job's worker's last read of the model's values: when, what it
    -- asked, the read's tag and a digest of the values it answered. A save
    -- checks again whether those values changed and warns if they did; it is
    -- never run again for that (owner, 2026-12-23). Values, not the tag,
    -- decide: the tag also moves with what is not a value (a workflow's
    -- step, a definition, someone's access).
    data_read_at     TIMESTAMPTZ,
    read_spec        JSONB,
    read_tag         TEXT,
    read_digest      TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at       TIMESTAMPTZ,
    finished_at      TIMESTAMPTZ
);
-- The claim: the oldest job of a service that is waiting, or whose holder's
-- lease ran out.
CREATE INDEX job_open_idx ON service.job (service, created_at) WHERE status IN ('queued', 'running');
CREATE INDEX job_model_idx ON service.job (model_id, created_at DESC);
CREATE INDEX job_requested_idx ON service.job (model_id, requested_by, created_at DESC);
CREATE INDEX job_follow_up_idx ON service.job (created_at) WHERE follow_up_state IN ('pending', 'running');
CREATE UNIQUE INDEX job_idempotency_idx ON service.job (requested_by, service, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

-- When each tenant last had a job of a service handed out. In one shared
-- database a claim serves the tenant served longest ago first, so one
-- tenant's queue never makes another's later job wait behind all of it (the
-- standing rule that a tenant must not affect another). In a tenant's own
-- database it has one row.
CREATE TABLE service.job_turn (
    service         TEXT NOT NULL,
    customer_id     UUID NOT NULL,
    last_claimed_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (service, customer_id)
);

-- Control database only: which tenant databases hold open jobs of a service,
-- so a worker's claim opens only those. Written after the job is stored, and
-- removed only when the tenant's database has none open, so a job is never
-- left without its hint. Used only with a database per tenant, whose tenants
-- the control database knows from its directory (a dedicated tenant's
-- core.customer row is in its own database).
CREATE TABLE platform.service_job_hint (
    customer_id UUID NOT NULL REFERENCES platform.tenant_database(customer_id) ON DELETE CASCADE,
    service     TEXT NOT NULL,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (customer_id, service)
);

-- Control database only: the workers that asked for work lately. A service
-- with none seen for a minute is reported as stopped, never waited on in
-- silence.
CREATE TABLE platform.service_worker (
    service       TEXT NOT NULL,
    worker_id     TEXT NOT NULL CHECK (worker_id ~ '^[A-Za-z0-9._:-]{1,120}$'),
    version       TEXT NOT NULL DEFAULT '' CHECK (length(version) <= 80),
    info          JSONB NOT NULL DEFAULT '{}',
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (service, worker_id)
);

-- Control database only: what a service's workers say they can do (the
-- Forecasting Engine's method library), kept once per distinct content. A
-- worker's info names the digest of its own; callers discover the methods of
-- the workers running now.
CREATE TABLE platform.service_catalogue (
    service       TEXT NOT NULL,
    digest        TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    catalogue     JSONB NOT NULL,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (service, digest)
);

-- A model's settings of the Forecasting Engine's methods (LIB-02): a method
-- the developer turned off is offered to nobody, and a pinned one runs only on
-- that version. Kept with the model, not a revision: they name the engine's
-- versions, which belong to the installation, not to the model's logic, and a
-- model taken to another installation starts with that one's library. A method
-- without a row is on and unpinned.
CREATE TABLE service.method_setting (
    model_id       UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    service        TEXT NOT NULL CHECK (service IN ('forecasting', 'advisor')),
    method_id      TEXT NOT NULL CHECK (method_id ~ '^[a-z][a-z0-9_]{0,60}$'),
    enabled        BOOLEAN NOT NULL DEFAULT true,
    pinned_version TEXT CHECK (length(pinned_version) BETWEEN 1 AND 200),
    updated_by     UUID,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (model_id, service, method_id)
);

-- A person's saved settings of a Forecast widget (MAN-02), by the identity
-- metrics and dimensions keep across revisions (lineage), so they survive a
-- new revision of the model.
CREATE TABLE service.forecast_preset (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_id   UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL,
    name       TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 120),
    settings   JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (model_id, user_id, name)
);

-- How a saved forecast compares with the actuals that came in since (QAL-01):
-- the latest measurement of each run, made as the person it ran for, by
-- method. Kept with the model, as the run is.
CREATE TABLE service.forecast_accuracy (
    job_id      UUID PRIMARY KEY REFERENCES service.job(id) ON DELETE CASCADE,
    model_id    UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    measured_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The tag of the actuals read: an unchanged read is not measured again.
    read_etag   TEXT,
    measurement JSONB NOT NULL
);
CREATE INDEX forecast_accuracy_model_idx ON service.forecast_accuracy (model_id, measured_at DESC);

-- What an automation rule does when it fires (G3): start its workflow, as
-- before, run a forecast (forecast: the forecast's settings, in the shape
-- of a Forecast widget's, with the grid it reads and where it saves), or run
-- an optimisation (optimisation: its grid, its definition, in the shape of an
-- Optimisation widget's, and whether the plan is saved; owner, 2026-12-30).
-- saved_by: the developer who last saved the rule; a forecast or an
-- optimisation that no person started (a schedule's) runs as them.
-- Or (stage 8, TRG-01) ask the AI Advisor to investigate (advisor: the
-- roles whose people it is for, the brief, whether it may research the web
-- and notify). trigger_config holds what a trigger type needs beyond a source
-- column: a KPI threshold's metric, slice, comparison, threshold and
-- cooldown; a workflow event's workflow and events. trigger_state keeps what
-- a KPI threshold saw last, so it fires when the threshold is crossed, not
-- every time it is checked.
ALTER TABLE workflow.automation_rule
    ADD COLUMN action         TEXT NOT NULL DEFAULT 'workflow' CHECK (action IN ('workflow', 'forecast', 'optimise', 'advisor')),
    ADD COLUMN forecast       JSONB,
    ADD COLUMN optimisation   JSONB,
    ADD COLUMN saved_by       UUID,
    ADD COLUMN advisor        JSONB,
    ADD COLUMN trigger_config JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN trigger_state  JSONB NOT NULL DEFAULT '{}';

-- A forecast that ends starts the rules that wait for it (G5); so does an
-- optimisation, a KPI crossing its threshold and a workflow's events (TRG-01).
ALTER TYPE workflow.trigger_type ADD VALUE IF NOT EXISTS 'forecast_finished';
ALTER TYPE workflow.trigger_type ADD VALUE IF NOT EXISTS 'optimisation_finished';
ALTER TYPE workflow.trigger_type ADD VALUE IF NOT EXISTS 'kpi_threshold';
ALTER TYPE workflow.trigger_type ADD VALUE IF NOT EXISTS 'workflow_event';

-- The forecast a rule's run started; the run ends when the forecast does.
ALTER TABLE workflow.execution ADD COLUMN service_job_id UUID;
CREATE INDEX execution_service_job_idx ON workflow.execution (service_job_id) WHERE service_job_id IS NOT NULL;

-- The forecast a "Run forecast" step started (G4), or the optimisation a "Run
-- optimisation" step started; the step goes on when the job ends. NULL on
-- such a step in progress: not started yet (it was reached inside a
-- transaction, and the gateway starts it once committed).
ALTER TABLE workflow.workflow_step ADD COLUMN service_job_id UUID;

-- A step past its due time is told to the rules watching its workflow once.
ALTER TABLE workflow.workflow_step ADD COLUMN overdue_event_at TIMESTAMPTZ;

-- A tenant's own limits on its open (waiting or running) jobs of a service,
-- set by its tenant admin (owner, 2026-12-23). NULL: the installation's
-- (SERVICE_MAX_OPEN_JOBS_PER_USER, SERVICE_MAX_OPEN_JOBS_PER_TENANT; 5 and
-- 50). The tenant's limit is at most the installation's, so one tenant takes
-- no more of a shared engine than the installation allows; one person's is at
-- most the tenant's. Kept where the tenant's jobs are (its own database).
CREATE TABLE service.job_limit (
    customer_id          UUID NOT NULL REFERENCES core.customer(id) ON DELETE CASCADE,
    service              TEXT NOT NULL CHECK (service IN ('forecasting', 'advisor')),
    max_open_per_user    INT CHECK (max_open_per_user IS NULL OR max_open_per_user > 0),
    max_open_per_tenant  INT CHECK (max_open_per_tenant IS NULL OR max_open_per_tenant > 0),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by           UUID,
    PRIMARY KEY (customer_id, service)
);

-- Remote methods (stage 5c, LIB-01, LIB-02): forecasting services outside this
-- server that a developer of the tenant registers, answering the engine's
-- remote protocol (mvx-forecast/1). The gateway alone calls them, with the
-- credential it keeps sealed (never in the library, a job or a result); the
-- engine asks the gateway, job by job. A registration is offered to a model
-- only once a developer of the model turns it on (service.method_setting),
-- and only while its current version passed its test. Kept in the tenant's
-- own database.
CREATE TABLE service.remote_method (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id         UUID NOT NULL REFERENCES core.customer(id) ON DELETE CASCADE,
    method_id           TEXT NOT NULL CHECK (method_id ~ '^remote_[a-z0-9_]{1,52}$'),
    name                TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 120),
    description         TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
    -- Who processes the data, what they keep and on what terms: shown
    -- wherever the method can be chosen (SEC-03).
    provider            TEXT NOT NULL CHECK (length(provider) BETWEEN 1 AND 200),
    retention           TEXT NOT NULL DEFAULT '' CHECK (length(retention) <= 1000),
    licence             TEXT NOT NULL DEFAULT '' CHECK (length(licence) <= 1000),
    endpoint            TEXT NOT NULL CHECK (length(endpoint) <= 2000),
    auth_header         TEXT NOT NULL DEFAULT '' CHECK (auth_header ~ '^[A-Za-z0-9-]{0,64}$'),
    credential          TEXT,
    timeout_seconds     INT NOT NULL DEFAULT 30 CHECK (timeout_seconds BETWEEN 1 AND 120),
    max_series_per_call INT NOT NULL DEFAULT 500 CHECK (max_series_per_call BETWEEN 1 AND 10000),
    max_horizon         INT NOT NULL DEFAULT 24 CHECK (max_horizon BETWEEN 1 AND 120),
    min_history         INT NOT NULL DEFAULT 12 CHECK (min_history BETWEEN 1 AND 1000),
    levels              INT[] NOT NULL DEFAULT '{}',
    -- Whether its forecasts are backtested too (more calls, more data sent).
    backtest            BOOLEAN NOT NULL DEFAULT true,
    -- Bumped when what it is called with changes (endpoint, credential,
    -- limits): a job keeps the version it started with, and a version runs
    -- only once tested.
    version             INT NOT NULL DEFAULT 1,
    tested_version      INT,
    tested_at           TIMESTAMPTZ,
    test_result         JSONB,
    status              TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'retired')),
    created_by          UUID,
    updated_by          UUID,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (customer_id, method_id)
);

-- Every call the gateway made to a remote method: when, for which job (none:
-- a test), how it went and how much was sent and received. What was sent is
-- not kept.
CREATE TABLE service.remote_call (
    id          BIGSERIAL PRIMARY KEY,
    method      UUID NOT NULL REFERENCES service.remote_method(id) ON DELETE CASCADE,
    job_id      UUID REFERENCES service.job(id) ON DELETE SET NULL,
    version     INT NOT NULL,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    status      INT NOT NULL,
    ms          INT NOT NULL,
    bytes_out   BIGINT NOT NULL,
    bytes_in    BIGINT NOT NULL,
    series      INT NOT NULL DEFAULT 0,
    error       TEXT CHECK (length(error) <= 500)
);
CREATE INDEX remote_call_method_idx ON service.remote_call (method, at DESC);
CREATE INDEX remote_call_job_idx ON service.remote_call (job_id) WHERE job_id IS NOT NULL;

-- Custom methods (stage 5d, LIB-01, LIB-03): a tenant's own forecasting code,
-- written by its developers, run only in the sandbox container
-- (forecasting/Dockerfile.sandbox: no network, read-only, its own limits) on
-- a self-hosted server whose operator set CUSTOM_CODE=on; never on the
-- Playground or with public sign-up (D3). A version (its code's digest) runs
-- only once its test in the sandbox passed, and only in a model where a
-- developer turned it on.
CREATE TABLE service.custom_method (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id     UUID NOT NULL REFERENCES core.customer(id) ON DELETE CASCADE,
    method_id       TEXT NOT NULL CHECK (method_id ~ '^custom_[a-z0-9_]{1,52}$'),
    name            TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 120),
    description     TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
    code            TEXT NOT NULL CHECK (length(code) BETWEEN 1 AND 65536),
    timeout_seconds INT NOT NULL DEFAULT 30 CHECK (timeout_seconds BETWEEN 1 AND 300),
    memory_mb       INT NOT NULL DEFAULT 512 CHECK (memory_mb BETWEEN 128 AND 4096),
    max_horizon     INT NOT NULL DEFAULT 24 CHECK (max_horizon BETWEEN 1 AND 120),
    min_history     INT NOT NULL DEFAULT 12 CHECK (min_history BETWEEN 1 AND 1000),
    levels          INT[] NOT NULL DEFAULT '{}',
    backtest        BOOLEAN NOT NULL DEFAULT true,
    version         INT NOT NULL DEFAULT 1,
    tested_version  INT,
    tested_at       TIMESTAMPTZ,
    test_result     JSONB,
    -- The test job in the sandbox, until its result is taken.
    test_job_id     UUID,
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'retired')),
    created_by      UUID,
    updated_by      UUID,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- D19: in this server's sandbox, or in the AI provider's (OpenAI's code
    -- interpreter), chosen when it is registered.
    runs_in         TEXT NOT NULL DEFAULT 'sandbox' CHECK (runs_in IN ('sandbox', 'provider')),
    UNIQUE (customer_id, method_id)
);

-- D19: a custom algorithm's calls to the AI provider, logged like a remote
-- method's.
CREATE TABLE service.provider_call (
    id           BIGSERIAL PRIMARY KEY,
    customer_id  UUID NOT NULL REFERENCES core.customer(id) ON DELETE CASCADE,
    method_id    TEXT NOT NULL,
    job_id       UUID,
    model_id     UUID,
    called_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    status       TEXT NOT NULL CHECK (status IN ('ok', 'failed')),
    series       INT NOT NULL DEFAULT 0,
    bytes_out    INT NOT NULL DEFAULT 0,
    bytes_in     INT NOT NULL DEFAULT 0,
    -- The code the provider ran was exactly the code sent.
    code_matched BOOLEAN NOT NULL DEFAULT false,
    error        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX provider_call_method_idx ON service.provider_call (customer_id, method_id, called_at DESC);

-- What the AI Advisor knows of a model, and what it may do (stage 6 of
-- docs/ADVISOR_FORECASTING_PLAN.md: CTX-01 to CTX-03, ROL-01, ROL-02, ACT-01,
-- SEC-03; decisions D2, D6, D13, D14, D24 to D27). Every table is kept in
-- the tenant's own database, like the services' (above). The model's
-- structure is read live by the Advisor, never copied or reviewed (D27).

-- ROL-01, D6: a business role's description, free text written by a
-- business admin (or a developer) on the existing role card. It guides the
-- Advisor's reasoning and grants nothing (ROL-02).
ALTER TABLE identity.business_role
    ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT ''
        CHECK (length(description) <= 20000);

-- The history of model and role descriptions (CTX-03: "preserve
-- administrator-authored content and revision history"): one row per save,
-- the text as saved.
CREATE TABLE service.description_log (
    id               BIGSERIAL PRIMARY KEY,
    kind             TEXT NOT NULL CHECK (kind IN ('model', 'role')),
    object_id        UUID NOT NULL,
    description      TEXT NOT NULL,
    changed_by       UUID,
    changed_by_name  TEXT NOT NULL DEFAULT '',
    changed_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX description_log_object_idx ON service.description_log (kind, object_id, changed_at DESC);

-- CTX-02, D26: internal documents (strategy, planning methodology,
-- policies) a business admin uploads for the Advisor. A document belongs to
-- the workspace and is linked to models (several, without a second copy);
-- everyone who can open a linked model reads it, unless role_ids narrows it
-- to some business roles or user_ids to some people (D27). Each upload is a version; the one in effect is
-- the latest whose effective date has come.
CREATE TABLE service.document (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES core.workspace(id) ON DELETE CASCADE,
    title        TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
    owner_id     UUID,
    owner_name   TEXT NOT NULL DEFAULT '',
    role_ids     UUID[] NOT NULL DEFAULT '{}',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    user_ids     UUID[] NOT NULL DEFAULT '{}'
);
CREATE INDEX document_workspace_idx ON service.document (workspace_id);

CREATE TABLE service.document_version (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    document_id     UUID NOT NULL REFERENCES service.document(id) ON DELETE CASCADE,
    version         INT NOT NULL CHECK (version > 0),
    filename        TEXT NOT NULL,
    mime_type       TEXT NOT NULL DEFAULT '',
    effective_from  DATE NOT NULL,
    size_bytes      INT NOT NULL,
    content         BYTEA NOT NULL,
    text            TEXT NOT NULL,
    truncated       BOOLEAN NOT NULL DEFAULT false,
    search          TSVECTOR GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED,
    created_by      UUID,
    created_by_name TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (document_id, version)
);
CREATE INDEX document_version_search_idx ON service.document_version USING gin (search);

-- A document's files count toward the workspace's storage like the data it
-- enters (up to 10 MB a file): the storage guard (migrations 135, 209) is put
-- on their table as on the others a workspace fills.
CREATE OR REPLACE FUNCTION runtime.set_storage_guard(want boolean) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    t   regclass;
    has boolean;
BEGIN
    FOREACH t IN ARRAY ARRAY['runtime.fact_input', 'import.import_staging', 'runtime.form_record', 'model.dimension_member',
                             'service.document_version']::regclass[] LOOP
        SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = t AND tgname = 'storage_guard' AND tgparentid = 0) INTO has;
        IF want AND NOT has THEN
            EXECUTE format('CREATE TRIGGER storage_guard AFTER INSERT ON %s REFERENCING NEW TABLE AS new_rows
                            FOR EACH STATEMENT EXECUTE FUNCTION runtime.storage_guard()', t);
        ELSIF has AND NOT want THEN
            EXECUTE format('DROP TRIGGER storage_guard ON %s', t);
        END IF;
    END LOOP;
END $$;

CREATE TABLE service.document_model (
    document_id UUID NOT NULL REFERENCES service.document(id) ON DELETE CASCADE,
    model_id    UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    PRIMARY KEY (document_id, model_id)
);
CREATE INDEX document_model_model_idx ON service.document_model (model_id);

-- D2, SEC-03: the Advisor's AI key. A developer sets one per application
-- (scope 'application'); the tenant admin may set one for the tenant
-- (scope 'tenant') and enforce it, in every edition (D1). Which applies:
-- an enforced tenant key, the application's, an unenforced tenant key, the
-- server's environment key (docs/AI_KEYS.md's order). The key is sealed
-- (internal/secretbox) and never returned. Daily and monthly call limits sit
-- beside it: the lower of the application's and the tenant's applies,
-- within the server's on the server's own key.
CREATE TABLE service.advisor_key (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id     UUID NOT NULL REFERENCES core.customer(id) ON DELETE CASCADE,
    scope           TEXT NOT NULL CHECK (scope IN ('application', 'tenant')),
    application_id  UUID REFERENCES core.application(id) ON DELETE CASCADE,
    provider        TEXT NOT NULL DEFAULT '',
    model           TEXT NOT NULL DEFAULT '',
    api_key_enc     TEXT NOT NULL DEFAULT '',
    enforced        BOOLEAN NOT NULL DEFAULT false,
    daily_limit     INT CHECK (daily_limit IS NULL OR daily_limit > 0),
    monthly_limit   INT CHECK (monthly_limit IS NULL OR monthly_limit > 0),
    updated_by      UUID,
    updated_by_name TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((scope = 'application') = (application_id IS NOT NULL)),
    CHECK (scope = 'tenant' OR NOT enforced)
);
CREATE UNIQUE INDEX advisor_key_application_idx ON service.advisor_key (application_id) WHERE scope = 'application';
CREATE UNIQUE INDEX advisor_key_tenant_idx ON service.advisor_key (customer_id) WHERE scope = 'tenant';

-- The Advisor's model calls, counted per application and UTC day, for the
-- limits above.
CREATE TABLE service.advisor_usage (
    application_id UUID NOT NULL REFERENCES core.application(id) ON DELETE CASCADE,
    day            DATE NOT NULL,
    calls          INT NOT NULL DEFAULT 0,
    PRIMARY KEY (application_id, day)
);

-- ACT-01, D25: what the Advisor may do, per model, business role and action.
-- role_id NULL is every role of the model; a role's own row comes before it.
-- A person holding several roles gets the most cautious of theirs. An action
-- with no row takes the default of the SOW's table (section 18), and
-- "configurable" ones are off until a developer sets them. Nothing here
-- grants beyond the model's access rules.
CREATE TABLE service.action_policy (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_id        UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    role_id         UUID REFERENCES identity.business_role(id) ON DELETE CASCADE,
    action          TEXT NOT NULL CHECK (action ~ '^[a-z_]{1,40}$'),
    mode            TEXT NOT NULL CHECK (mode IN ('automatic', 'approval', 'limited', 'off')),
    limits          JSONB NOT NULL DEFAULT '{}',
    updated_by      UUID,
    updated_by_name TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX action_policy_key_idx ON service.action_policy
    (model_id, COALESCE(role_id, '00000000-0000-0000-0000-000000000000'::uuid), action);

-- Every change to the action policy, with before and after (as method
-- settings are logged, D16).
CREATE TABLE service.action_policy_log (
    id              BIGSERIAL PRIMARY KEY,
    model_id        UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    role_id         UUID,
    role_name       TEXT NOT NULL DEFAULT '',
    action          TEXT NOT NULL,
    before_mode     TEXT NOT NULL DEFAULT '',
    after_mode      TEXT NOT NULL DEFAULT '',
    before_limits   JSONB NOT NULL DEFAULT '{}',
    after_limits    JSONB NOT NULL DEFAULT '{}',
    changed_by      UUID,
    changed_by_name TEXT NOT NULL DEFAULT '',
    changed_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX action_policy_log_model_idx ON service.action_policy_log (model_id, changed_at DESC);

-- Stage 7 (docs/ADVISOR_FORECASTING_PLAN.md): the AI Advisor's chat, memory,
-- proposals and insights. Everything here belongs to one person in one model:
-- nobody else's Advisor reads it (SEC-01, MEM-01).

-- What a developer sets per model: whether the chat is on (S7-1), the
-- destinations proposed values may be saved into (S7-6, "the grids set for
-- them"; any other input cell is official planning data), and whether the
-- Advisor's notifications are on (stage 8, apart from the chat).
CREATE TABLE service.advisor_settings (
    model_id      UUID PRIMARY KEY REFERENCES core.model(id) ON DELETE CASCADE,
    chat_enabled  BOOLEAN NOT NULL DEFAULT false,
    destinations  JSONB NOT NULL DEFAULT '[]',
    updated_by    UUID,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    notify_enabled BOOLEAN NOT NULL DEFAULT false
);

CREATE TABLE service.advisor_conversation (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id UUID NOT NULL REFERENCES core.application(id) ON DELETE CASCADE,
    model_id       UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id        UUID NOT NULL,
    title          TEXT NOT NULL DEFAULT '' CHECK (length(title) <= 200),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX advisor_conversation_user_idx ON service.advisor_conversation (model_id, user_id, updated_at DESC);

-- A message. An answer the gateway held back (S7-3) keeps its text in
-- held_text for the record; content then says why it was held back.
CREATE TABLE service.advisor_message (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id UUID NOT NULL REFERENCES service.advisor_conversation(id) ON DELETE CASCADE,
    role            TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    content         TEXT NOT NULL CHECK (length(content) <= 40000),
    status          TEXT NOT NULL DEFAULT 'done' CHECK (status IN ('done', 'pending', 'held_back', 'failed')),
    job_id          UUID REFERENCES service.job(id) ON DELETE SET NULL,
    context         JSONB,
    held_text       TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX advisor_message_conversation_idx ON service.advisor_message (conversation_id, created_at);
CREATE INDEX advisor_message_job_idx ON service.advisor_message (job_id) WHERE job_id IS NOT NULL;

-- Every tool result of a turn, in order: what the answer's figures are checked
-- against, and what the person is shown as its evidence. Deleted with its
-- conversation (S7-2).
CREATE TABLE service.advisor_evidence (
    job_id          UUID NOT NULL REFERENCES service.job(id) ON DELETE CASCADE,
    seq             INT NOT NULL,
    conversation_id UUID REFERENCES service.advisor_conversation(id) ON DELETE CASCADE,
    tool            TEXT NOT NULL,
    arguments       JSONB NOT NULL DEFAULT '{}',
    result          JSONB,
    error           TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (job_id, seq)
);
CREATE INDEX advisor_evidence_conversation_idx ON service.advisor_evidence (conversation_id) WHERE conversation_id IS NOT NULL;

-- MEM-01: what the Advisor keeps about one person in one model. The person
-- sees, corrects and removes it; a follow-up can be stopped. A preference the
-- Advisor suggests from their feedback (QAL-01) is used only once the person
-- keeps it; one they decline is not suggested again, and they see it until
-- they forget it. why says what feedback it comes from.
CREATE TABLE service.advisor_memory (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_id          UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL,
    kind              TEXT NOT NULL CHECK (kind IN ('objective', 'preference', 'responsibility', 'decision', 'feedback', 'finding', 'follow_up')),
    text              TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 2000),
    state             TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'stopped', 'suggested', 'declined')),
    source_message_id UUID REFERENCES service.advisor_message(id) ON DELETE SET NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    why               TEXT NOT NULL DEFAULT '' CHECK (length(why) <= 1000)
);
CREATE INDEX advisor_memory_user_idx ON service.advisor_memory (model_id, user_id, kind);

-- PLN-03, PLN-04, PLN-05, ACT-02..04: a proposal. "values" names exact cells
-- with their value when proposed (before) and the value proposed (after);
-- "action" is a standalone recommendation that changes nothing by itself;
-- "run" is a forecast or an optimisation where the model's policy asks the
-- person first: approved, it starts as them.
CREATE TABLE service.advisor_proposal (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id  UUID NOT NULL REFERENCES core.application(id) ON DELETE CASCADE,
    model_id        UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    conversation_id UUID REFERENCES service.advisor_conversation(id) ON DELETE SET NULL,
    job_id          UUID REFERENCES service.job(id) ON DELETE SET NULL,
    kind            TEXT NOT NULL CHECK (kind IN ('values', 'action', 'run')),
    action          TEXT NOT NULL DEFAULT '',
    title           TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 300),
    reason          TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 8000),
    assumptions     JSONB NOT NULL DEFAULT '[]',
    effect          TEXT NOT NULL DEFAULT '' CHECK (length(effect) <= 4000),
    links           JSONB NOT NULL DEFAULT '[]',
    revision_id     UUID,
    cells           JSONB NOT NULL DEFAULT '[]',
    status          TEXT NOT NULL DEFAULT 'proposed'
                    CHECK (status IN ('proposed', 'applied', 'rejected', 'stale', 'failed')),
    policy_mode     TEXT NOT NULL DEFAULT '',
    decided_by      UUID,
    decided_at      TIMESTAMPTZ,
    applied_at      TIMESTAMPTZ,
    result          JSONB,
    error           TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX advisor_proposal_user_idx ON service.advisor_proposal (model_id, user_id, created_at DESC);

-- UX-02: a finding the Advisor keeps for one person, linked to the metrics and
-- members it is about, so an Insights widget showing them lists it.
-- ROL-03: equivalent insights are one within a person's scope (dedupe_key),
-- never across people. source: a chat, an investigation, research, or a
-- developer (D31, added by hand; one a developer withdrew is shown to nobody).
-- sources: a research finding's [{url, title, published}], never the pages;
-- needs_review: the outside name whose link to the model's members the
-- Advisor was not sure of ('' = sure). group_id ties the copies of one
-- addition, or of one finding kept for several people, corrected together;
-- original is what was there before the first correction (kept once).
CREATE TABLE service.advisor_insight (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id  UUID NOT NULL REFERENCES core.application(id) ON DELETE CASCADE,
    model_id        UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    -- A hypothesis is what may be so, with what would confirm it (owner,
    -- 2027-01-01: "there must be more specific hypothesis or conclusions").
    kind            TEXT NOT NULL CHECK (kind IN ('fact', 'forecast', 'hypothesis', 'recommendation', 'risk')),
    title           TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 300),
    body            TEXT NOT NULL DEFAULT '' CHECK (length(body) <= 8000),
    metric_ids      UUID[] NOT NULL DEFAULT '{}',
    members         JSONB NOT NULL DEFAULT '{}',
    evidence        JSONB NOT NULL DEFAULT '[]',
    proposal_id     UUID REFERENCES service.advisor_proposal(id) ON DELETE SET NULL,
    conversation_id UUID REFERENCES service.advisor_conversation(id) ON DELETE SET NULL,
    status          TEXT NOT NULL DEFAULT 'new'
                    CHECK (status IN ('new', 'read', 'acknowledged', 'dismissed', 'resolved', 'withdrawn')),
    as_of           TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    dedupe_key      TEXT NOT NULL DEFAULT '',
    source          TEXT NOT NULL DEFAULT 'chat' CHECK (source IN ('chat', 'investigation', 'research', 'developer')),
    rule_id         UUID,
    sources         JSONB NOT NULL DEFAULT '[]',
    needs_review    TEXT NOT NULL DEFAULT '',
    added_by        UUID,
    group_id        UUID,
    corrected_by    UUID,
    corrected_at    TIMESTAMPTZ,
    original        JSONB,
    -- A finding unsure which of our members an outside name means asks only
    -- about those members (e.g. one product), not every member the finding is
    -- about: a yes once linked "Coca-Cola 1.25 l" to a market, a scenario and
    -- two months as well (demo video 8, 2027-01-01).
    review_members  JSONB NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX advisor_insight_user_idx ON service.advisor_insight (model_id, user_id, status, created_at DESC);
CREATE INDEX advisor_insight_dedupe_idx ON service.advisor_insight (model_id, user_id, dedupe_key) WHERE dedupe_key <> '';
CREATE INDEX advisor_insight_group_idx ON service.advisor_insight (group_id) WHERE group_id IS NOT NULL;

-- Stage 8 (TRG-02): investigations; each person's checkpoint per rule. A failed investigation (a
-- failed search among them) does not move last_success_at.
CREATE TABLE service.advisor_checkpoint (
    rule_id         UUID NOT NULL,
    user_id         UUID NOT NULL,
    last_attempt_at TIMESTAMPTZ,
    last_success_at TIMESTAMPTZ,
    last_status     TEXT NOT NULL DEFAULT '',
    last_job_id     UUID,
    PRIMARY KEY (rule_id, user_id)
);

-- Stage 8 (docs/ADVISOR_FORECASTING_PLAN.md, UX-03/UX-04): the AI Advisor's
-- notifications. A developer turns them on per model, apart from the chat;
-- each person chooses how they hear of the Advisor's findings in a model; and
-- every finding an investigation told a person about is kept, sent at once or
-- waiting for that person's daily digest, so the same finding is not sent twice.

-- How one person hears of the Advisor's findings in one model: as they happen,
-- once a day at their hour in their time zone, or not at all.
CREATE TABLE service.advisor_notify_pref (
    model_id    UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    delivery    TEXT NOT NULL DEFAULT 'now' CHECK (delivery IN ('now', 'digest', 'off')),
    digest_hour SMALLINT NOT NULL DEFAULT 8 CHECK (digest_hour BETWEEN 0 AND 23),
    time_zone   TEXT NOT NULL DEFAULT 'UTC',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (model_id, user_id)
);

-- One finding told to one person: sent at once (due_at NULL), or waiting for
-- their digest until due_at. sent_at is set once it has gone, with the
-- notification it went as; a digest's findings share one notification.
-- sent_by: the developer who sent it; corrected_by/at: the developer who last
-- corrected its text (D31).
CREATE TABLE service.advisor_notice (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id  UUID NOT NULL REFERENCES core.application(id) ON DELETE CASCADE,
    model_id        UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    insight_id      UUID NOT NULL REFERENCES service.advisor_insight(id) ON DELETE CASCADE,
    dedupe_key      TEXT NOT NULL,
    job_id          UUID,
    rule_id         UUID,
    summary         TEXT NOT NULL,
    action          TEXT NOT NULL DEFAULT '',
    due_at          TIMESTAMPTZ,
    sent_at         TIMESTAMPTZ,
    notification_id UUID,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_by         UUID,
    corrected_by    UUID,
    corrected_at    TIMESTAMPTZ
);
CREATE INDEX advisor_notice_dedupe_idx ON service.advisor_notice (user_id, model_id, dedupe_key, created_at DESC);
CREATE INDEX advisor_notice_due_idx ON service.advisor_notice (due_at) WHERE sent_at IS NULL;

-- Stage 8 (docs/ADVISOR_FORECASTING_PLAN.md, EXT-01/EXT-02, D5): the AI
-- Advisor's web research. Every search an investigation sends is kept, with
-- how many tries it took and what it found; a finding kept from research keeps
-- its sources (links and dates, never the pages); and what a person confirmed
-- or rejected about an outside name (a competitor, a product) is kept for
-- their next investigations.

CREATE TABLE service.advisor_search (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    application_id UUID NOT NULL REFERENCES core.application(id) ON DELETE CASCADE,
    model_id       UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    job_id         UUID NOT NULL,
    rule_id        UUID,
    user_id        UUID NOT NULL,
    query          TEXT NOT NULL,
    why            TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL CHECK (status IN ('ok', 'failed')),
    attempts       SMALLINT NOT NULL DEFAULT 1,
    findings       INT NOT NULL DEFAULT 0,
    dropped        INT NOT NULL DEFAULT 0,
    -- What it found: [{fact, source, title, published, limitation}], facts
    -- and links only, never the pages.
    found          JSONB NOT NULL DEFAULT '[]',
    error          TEXT NOT NULL DEFAULT '',
    started_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The findings of an identical search sent in the same model within the
    -- hour, no call made (TRG-02: shared public research may be reused, never
    -- a common analysis; each person's investigation still judges them).
    reused         BOOLEAN NOT NULL DEFAULT false,
    -- What the search cost (owner, 2027-01-01: "test why it is so
    -- expensive"): its input tokens (the pages read count), cached and output
    -- tokens, and the provider's search calls, billed apart.
    input_tokens   BIGINT NOT NULL DEFAULT 0,
    cached_tokens  BIGINT NOT NULL DEFAULT 0,
    output_tokens  BIGINT NOT NULL DEFAULT 0,
    search_calls   INT NOT NULL DEFAULT 0
);
CREATE INDEX advisor_search_model_idx ON service.advisor_search (model_id, started_at DESC);
CREATE INDEX advisor_search_job_idx ON service.advisor_search (job_id);

-- What one person said an outside name means in a model: these members, or
-- not these. Each person's own (one person's answers never steer another's
-- advice); by dimension lineage, so it holds in later revisions.
CREATE TABLE service.advisor_mapping (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_id          UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL,
    external          TEXT NOT NULL,
    dimension_lineage UUID NOT NULL,
    member_code       TEXT NOT NULL,
    status            TEXT NOT NULL CHECK (status IN ('confirmed', 'rejected')),
    insight_id        UUID REFERENCES service.advisor_insight(id) ON DELETE SET NULL,
    decided_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX advisor_mapping_key ON service.advisor_mapping (model_id, user_id, lower(external), dimension_lineage, member_code);

-- Stage 9, MEM-02
-- and QAL-01's personal part: what each person thought of the AI Advisor's
-- advice, kept for them alone. An answer was helpful or not (with what it
-- should have said); a proposal approved or rejected; a finding
-- acknowledged, dismissed or resolved; each with their reason, when they
-- gave one. Their later analysis is fitted to it, never anyone else's.
CREATE TABLE service.advisor_feedback (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_id    UUID NOT NULL REFERENCES core.model(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    message_id  UUID REFERENCES service.advisor_message(id) ON DELETE CASCADE,
    proposal_id UUID REFERENCES service.advisor_proposal(id) ON DELETE CASCADE,
    insight_id  UUID REFERENCES service.advisor_insight(id) ON DELETE CASCADE,
    verdict     TEXT NOT NULL CHECK (verdict IN ('helpful', 'not_helpful', 'approved', 'rejected', 'acknowledged', 'dismissed', 'resolved')),
    reason      TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 1000),
    correction  TEXT NOT NULL DEFAULT '' CHECK (length(correction) <= 2000),
    -- What it was about, kept with it: the question answered, or the
    -- proposal's or finding's title.
    about       TEXT NOT NULL DEFAULT '' CHECK (length(about) <= 300),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (num_nonnulls(message_id, proposal_id, insight_id) = 1)
);
CREATE UNIQUE INDEX advisor_feedback_message ON service.advisor_feedback (user_id, message_id) WHERE message_id IS NOT NULL;
CREATE UNIQUE INDEX advisor_feedback_proposal ON service.advisor_feedback (user_id, proposal_id) WHERE proposal_id IS NOT NULL;
CREATE UNIQUE INDEX advisor_feedback_insight ON service.advisor_feedback (user_id, insight_id) WHERE insight_id IS NOT NULL;
CREATE INDEX advisor_feedback_user_idx ON service.advisor_feedback (model_id, user_id, created_at DESC);

-- A blank counts as 0 (found 2026-12-31; the owner's decision of
-- the same day): an input metric recorded only where something happened (a
-- promotion, a holiday, a stock-out) reads as 0 where it has no value, for
-- the readers that plot, report or learn from it: charts, the AI Advisor's
-- and the chat connector's grid reads, and forecasting. The cell itself
-- stays empty in the grid.
ALTER TABLE model.metric_def ADD COLUMN IF NOT EXISTS blank_as_zero BOOLEAN NOT NULL DEFAULT false;

-- Workflow activity answers a grid read afresh only where it can change what
-- the read shows: a cell's lock (found 2026-12-23). A run
-- locks the cells of the members its context sets — a "Dimension member"
-- variable its workflow declares — while one of its approval steps is open,
-- or after its last decision approved (internal/writeguard/workflowlocks.go,
-- loadWorkflowLocks). So a run counts in the grid's other_generation (211)
-- when it sets such a scope, and a step when it is an approval step of such
-- a run. Any other run or step (a review with no member scope, a task, a
-- notification, an automated forecast's workflow) still counts in
-- runtime.data_generation, so every other ETag and memo is as before, but no
-- longer makes every open dashboard of the model read its grids in full. A
-- run or step whose workflow cannot be found counts: coarser, never stale.

-- workflow_run_scoped: whether a run (its row, as to_jsonb gives it) sets a
-- member its workflow declares as its scope.
CREATE OR REPLACE FUNCTION runtime.workflow_run_scoped(run jsonb) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $$
    SELECT CASE
        WHEN NOT EXISTS (SELECT 1 FROM workflow.workflow_def d WHERE d.id = (run ->> 'workflow_def_id')::uuid) THEN true
        ELSE EXISTS (
            SELECT 1 FROM workflow.workflow_def d,
                 jsonb_array_elements(CASE WHEN jsonb_typeof(d.context_schema) = 'array' THEN d.context_schema ELSE '[]'::jsonb END) v
            WHERE d.id = (run ->> 'workflow_def_id')::uuid
              AND v ->> 'data_type' = 'Dimension member'
              AND coalesce(v ->> 'dimension_id', '') <> ''
              AND coalesce(run -> 'context' ->> (v ->> 'key'), '') <> '')
    END
$$;

-- workflow_step_counts: whether a step (its row) can change a lock: an
-- approval step of a run that sets a scope, read from the definition the run
-- started with (steps_snapshot, else the workflow's steps), its type spelled
-- as the workflow store reads it ("approval", "STEP_TYPE_APPROVAL" or 2).
CREATE OR REPLACE FUNCTION runtime.workflow_step_counts(step jsonb) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    run jsonb;
    steps jsonb;
BEGIN
    SELECT to_jsonb(wi), coalesce(wi.steps_snapshot, d.steps) INTO run, steps
    FROM workflow.workflow_instance wi JOIN workflow.workflow_def d ON d.id = wi.workflow_def_id
    WHERE wi.id = (step ->> 'instance_id')::uuid;
    IF run IS NULL THEN
        RETURN true;
    END IF;
    IF NOT runtime.workflow_run_scoped(run) THEN
        RETURN false;
    END IF;
    RETURN EXISTS (
        SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(steps) = 'array' THEN steps ELSE '[]'::jsonb END) s
        WHERE s ->> 'id' = step ->> 'step_def_id'
          AND lower(s ->> 'type') IN ('approval', 'step_type_approval', '2'));
END $$;

CREATE OR REPLACE FUNCTION runtime.note_row_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    versions jsonb[] := '{}';
    r jsonb;
    m uuid;
    models uuid[] := '{}';
    tbl text := TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME;
    other boolean := NOT runtime.grid_silent(TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME);
    props text[]; -- a member update's changed properties; NULL: anything else
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        PERFORM runtime.note_data_changes(ARRAY[NULL::uuid]);
        PERFORM runtime.note_other_changes(ARRAY[NULL::uuid]);
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN versions := versions || to_jsonb(OLD); END IF;
    IF TG_OP <> 'DELETE' THEN versions := versions || to_jsonb(NEW); END IF;
    IF tbl IN ('runtime.form_record', 'model.dimension_member', 'workflow.workflow_instance', 'workflow.workflow_step') THEN
        other := false;
    END IF;
    -- A member update that changed only its properties logs which ones.
    IF tbl = 'model.dimension_member' AND TG_OP = 'UPDATE'
       AND (versions[1] - '{properties,updated_at}'::text[]) = (versions[2] - '{properties,updated_at}'::text[]) THEN
        SELECT coalesce(array_agg(k ORDER BY k), '{}') INTO props
        FROM jsonb_object_keys(coalesce(versions[1] -> 'properties', '{}') || coalesce(versions[2] -> 'properties', '{}')) AS k
        WHERE versions[1] -> 'properties' -> k IS DISTINCT FROM versions[2] -> 'properties' -> k;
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
            INSERT INTO runtime.member_change (model_id, dimension_id, props) VALUES (m, (r ->> 'dimension_id')::uuid, props)
            ON CONFLICT (txid, dimension_id) DO UPDATE
                SET props = CASE WHEN EXCLUDED.props IS NULL THEN NULL
                                 ELSE ARRAY(SELECT DISTINCT p FROM unnest(runtime.member_change.props || EXCLUDED.props) p ORDER BY p) END
                WHERE runtime.member_change.props IS NOT NULL
                  AND (EXCLUDED.props IS NULL OR NOT EXCLUDED.props <@ runtime.member_change.props);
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
        -- A run counts where it can lock cells; a step where it is one of
        -- that run's approvals (migration 229).
        IF tbl = 'workflow.workflow_instance' AND NOT other THEN
            other := runtime.workflow_run_scoped(r);
        END IF;
        IF tbl = 'workflow.workflow_step' AND NOT other THEN
            other := runtime.workflow_step_counts(r);
        END IF;
    END LOOP;
    PERFORM runtime.note_data_changes(models);
    IF other THEN
        PERFORM runtime.note_other_changes(models);
    END IF;
    RETURN NULL;
END $$;
