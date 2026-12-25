#!/usr/bin/env bash
# docker-entrypoint-walg.sh — wraps the official postgres image's own
# entrypoint to ensure the WAL-G target bucket exists before postgres
# (and therefore archive_command) ever starts. wal-g does NOT auto-create
# a missing S3 bucket — confirmed live: wal-g wal-push/backup-push both
# fail outright against a bucket that doesn't exist yet. Idempotent
# (ensure-bucket.sh looks before it creates), so this is safe to run on
# every container start, not just first-time initialization.
#
# Only runs the bucket-creation step when actually starting postgres
# (this entrypoint's default CMD) — the wal-g-basebackup sidecar
# overrides the container's command directly (basebackup-loop.sh, which
# runs ensure-bucket.sh itself before each backup-push, since k8s pods start all
# containers concurrently with no guaranteed ordering between this
# entrypoint and the sidecar).
#
# deploy/k8s/base/infra/postgres.yaml invokes this via `args:` alone
# (no `command:` override), which starts with "-c", not "postgres" — the
# same "-c ...options" shape the official docker-entrypoint.sh itself
# special-cases (it prepends "postgres" when $1 starts with "-", see its
# own source). Match that convention here too, or this check silently
# never fires against the real k8s config.

set -euo pipefail

if [ "${1:-}" = "postgres" ] || [ "${1:-}" = "" ] || [ "${1:0:1}" = "-" ]; then
  if [ -n "${WALG_S3_PREFIX:-}" ]; then
    echo "[docker-entrypoint-walg] ensuring the bucket in ${WALG_S3_PREFIX} exists"
    # The database starts either way: storage that does not answer must not
    # keep it down. Until the bucket is there, archiving fails, and says so
    # in the log and in pg_stat_archiver.
    if ! ensure-bucket.sh; then
      echo "[docker-entrypoint-walg] could not make sure the bucket exists (above); starting postgres anyway, and WAL archiving fails until it does" >&2
    fi
  fi
fi

exec docker-entrypoint.sh "$@"
