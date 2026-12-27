-- Sign-in records (docs/SECURITY_CHECK.md): Keycloak's sign-in events, copied
-- by the gateway every minute, so a tenant's administrators see their own
-- people's sign-ins and the security watch can tell of repeated failures. In
-- the installation's control database, kept as long as the realm keeps its
-- events (90 days). user_sub is NULL for a failed sign-in to an account that
-- does not exist; username is what was typed.
CREATE TABLE platform.sign_in_event (
    id         TEXT PRIMARY KEY,
    at         TIMESTAMPTZ NOT NULL,
    type       TEXT NOT NULL,
    user_sub   TEXT,
    username   TEXT NOT NULL DEFAULT '',
    client_id  TEXT NOT NULL DEFAULT '',
    ip_address TEXT NOT NULL DEFAULT '',
    error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX sign_in_event_user_idx ON platform.sign_in_event (user_sub, at DESC);
CREATE INDEX sign_in_event_at_idx ON platform.sign_in_event (at DESC);

-- An account whose failed sign-ins its tenant's administrators were told of:
-- told again an hour later at the soonest.
ALTER TABLE platform.security_seen DROP CONSTRAINT security_seen_kind_check;
ALTER TABLE platform.security_seen ADD CONSTRAINT security_seen_kind_check
    CHECK (kind IN ('start', 'role', 'token', 'sign_in_failures'));

-- A notification its recipient gets by e-mail whatever their tenant chose for
-- e-mail: the security watch's alerts.
ALTER TABLE notification.notification ADD COLUMN urgent BOOLEAN NOT NULL DEFAULT false;
