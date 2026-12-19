-- The Security check page (docs/SECURITY_CHECK.md): what a person confirmed,
-- and each check's last result. A tenant's rows are in the tenant's own
-- database, the installation's (customer_id NULL) in the control database.

-- Something only a person can verify, confirmed with the day it was done. It
-- counts until expires_at; older confirmations stay as the record of who
-- confirmed what. The audit log has each one too.
CREATE TABLE platform.security_confirmation (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id   UUID REFERENCES core.customer(id) ON DELETE CASCADE,
    check_key     TEXT NOT NULL CHECK (check_key <> ''),
    done_on       DATE NOT NULL,
    note          TEXT NOT NULL DEFAULT '' CHECK (length(note) <= 1000),
    confirmed_by  UUID,
    confirmed_name TEXT NOT NULL DEFAULT '',
    confirmed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL
);
CREATE INDEX security_confirmation_latest_idx
    ON platform.security_confirmation (customer_id, check_key, confirmed_at DESC);

-- The last result of each check: what tells a check that has just failed from
-- one that failed yesterday too.
CREATE TABLE platform.security_result (
    customer_id UUID REFERENCES core.customer(id) ON DELETE CASCADE,
    check_key   TEXT NOT NULL CHECK (check_key <> ''),
    status      TEXT NOT NULL CHECK (status IN ('passed', 'attention', 'failed', 'confirm', 'not_applicable')),
    checked_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    changed_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX security_result_key_idx
    ON platform.security_result (customer_id, check_key) NULLS NOT DISTINCT;

-- What the watch over access has seen: the administration roles and the API
-- tokens that administrators were told about, or that were there when it
-- first looked (kind 'start'). Compared with what is there now, so one that
-- was written past the gateway is noticed too.
CREATE TABLE platform.security_seen (
    customer_id UUID NOT NULL REFERENCES core.customer(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL CHECK (kind IN ('start', 'role', 'token')),
    ref         TEXT NOT NULL,
    seen_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (customer_id, kind, ref)
);
