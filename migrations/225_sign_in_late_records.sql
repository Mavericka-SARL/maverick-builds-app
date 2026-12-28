-- Sign-in records that arrive late (internal/gateway/sign_ins.go): the copy
-- of the realm's events can fall behind (a flood of failed sign-ins, Keycloak
-- or the gateway down for a while), and an event then reaches this table long
-- after it happened. The alerts look at what was copied recently, whatever
-- its time, and the export's cursor follows the order of the copy.
--
-- copied_at: when the copy kept the row. Rows already here keep their own
-- time, so nothing old is told again as if it were new.
ALTER TABLE platform.sign_in_event ADD COLUMN copied_at TIMESTAMPTZ;
UPDATE platform.sign_in_event SET copied_at = at;
ALTER TABLE platform.sign_in_event ALTER COLUMN copied_at SET DEFAULT now();
ALTER TABLE platform.sign_in_event ALTER COLUMN copied_at SET NOT NULL;
CREATE INDEX sign_in_event_copied_idx ON platform.sign_in_event (copied_at);

-- seq: the order of the copy, for the export's cursor. A collector that has
-- read up to a row gets every row copied after it, a late one too.
ALTER TABLE platform.sign_in_event ADD COLUMN seq BIGSERIAL;
CREATE UNIQUE INDEX sign_in_event_seq_idx ON platform.sign_in_event (seq);

-- A second step removed with the server's own command (/app reset-two-step,
-- for an administrator locked out): the command cannot reach a tenant's own
-- database, so it leaves the reset here, and the tenant's security watch
-- writes it to the audit log and tells the person and the administrators.
CREATE TABLE platform.server_two_step_reset (
    id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    user_sub TEXT NOT NULL,
    email    TEXT NOT NULL,
    removed  INT NOT NULL,
    -- why it stopped part of the way; '' when it went through
    error    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX server_two_step_reset_at_idx ON platform.server_two_step_reset (at);

ALTER TABLE platform.security_seen DROP CONSTRAINT security_seen_kind_check;
ALTER TABLE platform.security_seen ADD CONSTRAINT security_seen_kind_check
    CHECK (kind IN ('start', 'role', 'token', 'sign_in_failures', 'address_attempts', 'second_step_removed', 'new_network',
                    'server_two_step_reset'));

-- The platform administrators are told of each such reset too: whoever ran
-- the command holds the installation.
ALTER TABLE platform.installation_seen DROP CONSTRAINT installation_seen_kind_check;
ALTER TABLE platform.installation_seen ADD CONSTRAINT installation_seen_kind_check
    CHECK (kind IN ('address_attempts', 'server_two_step_reset'));
