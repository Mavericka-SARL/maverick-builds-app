-- What each backup run did, as the backup job reports it (pg-backup.sh, and
-- backup-watchdog.sh where it runs beside the database): the Security check's
-- backup row reads it, since the gateway cannot see the backup job or its
-- storage. In the control database. It holds no credentials: the storage is
-- named by its host only.
CREATE TABLE platform.backup_report (
    id          BIGSERIAL PRIMARY KEY,
    job         TEXT NOT NULL CHECK (job IN ('backup', 'watchdog')),
    finished_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ok          BOOLEAN NOT NULL,
    -- the run's last word: what failed, or what it did
    detail      TEXT NOT NULL DEFAULT '' CHECK (length(detail) <= 500),
    databases   INT,     -- dumps uploaded
    bytes       BIGINT,  -- their size, as uploaded
    encrypted   BOOLEAN, -- to an age public key (BACKUP_AGE_RECIPIENT)
    target      TEXT NOT NULL DEFAULT '' CHECK (length(target) <= 255),
    alerts      BOOLEAN  -- ALERT_EMAIL is set: someone is told when it fails
);
CREATE INDEX backup_report_latest_idx ON platform.backup_report (job, ok, finished_at DESC);
