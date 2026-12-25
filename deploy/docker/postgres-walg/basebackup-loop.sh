#!/usr/bin/env bash
# basebackup-loop.sh — sidecar entrypoint: periodically pushes a WAL-G
# base backup (the starting point WAL replay needs for point-in-time
# recovery — continuous wal-g wal-push archiving alone isn't enough)
# and prunes old ones. Runs in the same pod as postgres, sharing its
# PGDATA volume read-only.
#
# Env vars: standard WAL-G S3 vars (AWS_ENDPOINT, AWS_ACCESS_KEY_ID,
# AWS_SECRET_ACCESS_KEY, AWS_S3_FORCE_PATH_STYLE, AWS_REGION,
# WALG_S3_PREFIX) plus:
#   PGDATA                     (required)
#   PGHOST, PGPORT, PGUSER, PGPASSWORD, PGDATABASE
#                              (required — wal-g backup-push calls
#                              pg_start_backup()/pg_stop_backup() over a
#                              REGULAR SQL connection, not the replication
#                              protocol, confirmed live; this runs in a
#                              separate container from postgres's own, so
#                              it needs real libpq connection env vars,
#                              not OS-user trust — confirmed live that
#                              without these it defaults to OS user "root"
#                              and fails)
#   WALG_BACKUP_RETAIN_COUNT   default: 3
#   WALG_BACKUP_INTERVAL_SECS  default: 86400
#   WALG_BACKUP_RETRY_SECS     after a FAILED push, default: 300

set -euo pipefail

: "${PGDATA:?PGDATA is required}"
: "${PGHOST:?PGHOST is required}"
: "${PGUSER:?PGUSER is required}"
: "${PGPASSWORD:?PGPASSWORD is required}"
: "${PGDATABASE:?PGDATABASE is required}"
: "${WALG_S3_PREFIX:?WALG_S3_PREFIX is required}"
WALG_BACKUP_RETAIN_COUNT="${WALG_BACKUP_RETAIN_COUNT:-3}"
WALG_BACKUP_INTERVAL_SECS="${WALG_BACKUP_INTERVAL_SECS:-86400}"
WALG_BACKUP_RETRY_SECS="${WALG_BACKUP_RETRY_SECS:-300}"

log() { echo "[basebackup] $(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }

# wal-g does not create a missing bucket: ensure-bucket.sh does, every
# iteration (it is idempotent and cheap).
ensure_bucket() {
  ensure-bucket.sh || log "could not make sure the bucket exists (above); trying the push anyway"
}

# This container starts together with postgres, which on a new volume spends
# its first seconds in initdb and on any start refuses connections until it
# has recovered. A push attempted then fails, and the retry used to wait the
# whole interval: a fresh deployment had no base backup — and so no
# point-in-time recovery at all — for its first day, found by installing from
# scratch (docs/SELF_HOSTING.md). Wait for the server, and retry a failure
# after minutes, not a day.
log "waiting for postgres at ${PGHOST}:${PGPORT:-5432}"
until pg_isready -q; do sleep 5; done

while true; do
  ensure_bucket
  log "pushing base backup of ${PGDATA}"
  if wal-g backup-push "$PGDATA"; then
    log "base backup complete"
    log "pruning, retaining last ${WALG_BACKUP_RETAIN_COUNT}"
    wal-g delete retain "$WALG_BACKUP_RETAIN_COUNT" --confirm || log "prune failed (non-fatal)"
    sleep "$WALG_BACKUP_INTERVAL_SECS"
  else
    log "base backup FAILED, retrying in ${WALG_BACKUP_RETRY_SECS}s"
    sleep "$WALG_BACKUP_RETRY_SECS"
  fi
done
