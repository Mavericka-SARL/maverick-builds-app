-- Three more things the security watch and the Security check keep
-- (docs/SECURITY_CHECK.md, 2026-12-28):
--
-- credential_type: what kind of sign-in method an event added or removed, as
-- Keycloak 26 names it (password, otp, webauthn, webauthn-passwordless); ''
-- for the other events and for rows copied before this. The alert of a
-- method added names it from this.
ALTER TABLE platform.sign_in_event ADD COLUMN credential_type TEXT NOT NULL DEFAULT '';

-- sign_in_method_added: an administrator's password changed, or an
-- authenticator app or passkey added, told once each. spread_attempts:
-- failed sign-ins to many accounts from many addresses, none of which tried
-- enough accounts to be told of on its own, told once while it lasts.
ALTER TABLE platform.security_seen DROP CONSTRAINT security_seen_kind_check;
ALTER TABLE platform.security_seen ADD CONSTRAINT security_seen_kind_check
    CHECK (kind IN ('start', 'role', 'token', 'sign_in_failures', 'address_attempts', 'second_step_removed', 'new_network',
                    'server_two_step_reset', 'sign_in_method_added', 'spread_attempts'));

ALTER TABLE platform.installation_seen DROP CONSTRAINT installation_seen_kind_check;
ALTER TABLE platform.installation_seen ADD CONSTRAINT installation_seen_kind_check
    CHECK (kind IN ('address_attempts', 'server_two_step_reset', 'spread_attempts'));

-- restore_test: a backup run's dumps opened with their private key and read
-- through (backup-test.sh); archive_test: WAL-G's continuous archive read back,
-- with its PGP private key where it is encrypted (walg-test.sh). Both on the
-- owner's command: nothing on the server holds those keys, so only such a
-- test proves that the backups can be restored. The Security check says when
-- the last ones were.
ALTER TABLE platform.backup_report DROP CONSTRAINT backup_report_job_check;
ALTER TABLE platform.backup_report ADD CONSTRAINT backup_report_job_check
    CHECK (job IN ('backup', 'watchdog', 'restore_test', 'archive_test'));
