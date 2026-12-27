-- Two-step sign-in required (docs/SECURITY_CHECK.md): a tenant's
-- administrators require it of the tenant's people, in the tenant's own
-- database; a platform administrator of everyone, in the row without a tenant
-- in the control database. The gateway refuses a person who signs in with a
-- password and has no authenticator app or passkey until they set one up. No
-- row is "not required", what every tenant had before.
CREATE TABLE platform.sign_in_policy (
    customer_id      UUID REFERENCES core.customer(id) ON DELETE CASCADE,
    require_two_step BOOLEAN NOT NULL DEFAULT false,
    updated_by       UUID,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX sign_in_policy_customer_idx ON platform.sign_in_policy (customer_id) NULLS NOT DISTINCT;
