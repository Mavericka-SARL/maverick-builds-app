-- More that a tenant's administrators are told of, once each
-- (internal/gateway/security_watch.go): an address that tried several of the
-- tenant's accounts, an administrator's second step removed, an administrator
-- signing in from a network not seen before (Enterprise).
ALTER TABLE platform.security_seen DROP CONSTRAINT security_seen_kind_check;
ALTER TABLE platform.security_seen ADD CONSTRAINT security_seen_kind_check
    CHECK (kind IN ('start', 'role', 'token', 'sign_in_failures', 'address_attempts', 'second_step_removed', 'new_network'));

-- What the installation's platform administrators were told of once: an
-- address that tried many accounts across the installation. Every replica
-- looks; the row is claimed by one.
CREATE TABLE platform.installation_seen (
    kind    TEXT NOT NULL CHECK (kind IN ('address_attempts')),
    ref     TEXT NOT NULL,
    seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, ref)
);

-- A check that starts to fail is told by e-mail as well, whatever the tenant
-- chose for e-mail, where its administrators asked for it; a platform
-- administrator for the installation's checks, in the row without a tenant.
-- No row is "in the console only", what every tenant had before.
CREATE TABLE platform.security_alert_settings (
    customer_id            UUID REFERENCES core.customer(id) ON DELETE CASCADE,
    failed_checks_by_email BOOLEAN NOT NULL DEFAULT false,
    updated_by             UUID,
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX security_alert_settings_customer_idx ON platform.security_alert_settings (customer_id) NULLS NOT DISTINCT;
