-- A password a platform admin set on an account, for someone who cannot
-- receive e-mail (owner 2026-11-28: a demo account): POST /api/admin/users
-- with temporary_password, or the Users list's key. The person keeps signing
-- in with it, and while it is still the account's password the platform
-- admin may set a new one. Keycloak is the authority on that (the
-- credential's label, which any change of password clears:
-- keycloak.HoldsAdminPassword); this column is only what the user list
-- reads, so it need not ask Keycloak about every row. Empty for every
-- account until then.
ALTER TABLE identity.user ADD COLUMN IF NOT EXISTS password_set_by_admin_at TIMESTAMPTZ;
