-- A tenant administrator stops a person's API token in their own tenant
-- (O140). A token acts as its person in every tenant that holds them, and a
-- person can belong to several tenants, each with its own database: one
-- tenant's administrator revoking the token outright would end it in the
-- others too. A row here stops it in one tenant; the token goes on working
-- in the person's other tenants, and the person still sees and revokes it
-- themselves. With one shared database a person belongs to one tenant, and
-- the administrator's revoke ends the token (platform.api_token.revoked_at).
CREATE TABLE IF NOT EXISTS platform.api_token_tenant_block (
    token_id    UUID        NOT NULL REFERENCES platform.api_token(id) ON DELETE CASCADE,
    customer_id UUID        NOT NULL,
    blocked_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    blocked_by  TEXT        NOT NULL,   -- the administrator's identity-provider subject
    PRIMARY KEY (token_id, customer_id)
);
