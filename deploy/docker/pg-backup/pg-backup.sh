#!/usr/bin/env bash
# pg-backup.sh — dumps the Mavericks Postgres database and uploads it to
# MinIO/S3-compatible object storage, pruning anything older than the
# configured retention window.
#
# Connects DIRECTLY to postgres:5432, not pgbouncer:5433 — pgbouncer here
# runs in transaction-pooling mode, which is unsafe for pg_dump's need for
# one consistent, session-scoped connection (the same reason pkg/migrate.Run
# holds its advisory lock on one dedicated connection rather than going
# through the pool).
#
# Env vars:
#   DATABASE_URL          postgres://user:pass@postgres:5432/mavericks (required)
#   MINIO_URL              e.g. http://minio:9000 (required)
#   MINIO_ROOT_USER        (required)
#   MINIO_ROOT_PASSWORD    (required)
#   BACKUP_BUCKET          default: mavericks-backups
#   BACKUP_REGION          region used only when the bucket has to be created
#                          (the provider's region name); unset is fine
#                          when the bucket already exists
#   BACKUP_RETENTION_DAYS  default: 14
#   BACKUP_DATABASES       default: the one in DATABASE_URL. "all" also dumps
#                          every tenant_* database (see docs/TENANT_DATABASES.md),
#                          one object per database, so a single tenant can be
#                          restored without touching another. Other names,
#                          comma-separated, are dumped as well — "all,keycloak"
#                          adds the identity provider's database, which holds
#                          every sign-in account and is otherwise only in the
#                          WAL-G stream.
#   BACKUP_AGE_RECIPIENT   an age public key (age1...). Every dump is encrypted
#                          to it before it is uploaded, as <name>.dump.age, and
#                          only the private key opens it; this server has no
#                          copy of that one. Unset, dumps are uploaded as they
#                          are.
#
# Usage:
#   pg-backup.sh

set -euo pipefail

: "${DATABASE_URL:?DATABASE_URL is required}"
: "${MINIO_URL:?MINIO_URL is required}"
: "${MINIO_ROOT_USER:?MINIO_ROOT_USER is required}"
: "${MINIO_ROOT_PASSWORD:?MINIO_ROOT_PASSWORD is required}"
BACKUP_BUCKET="${BACKUP_BUCKET:-mavericks-backups}"
BACKUP_RETENTION_DAYS="${BACKUP_RETENTION_DAYS:-14}"

# last is the run's last word, for the report when it stops early.
last=""
log() { last="$*"; echo "[pg-backup] $(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }

# shellcheck source=backup-report.sh
. "$(dirname "$0")/backup-report.sh"
dumps=0
bytes=0

timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
BACKUP_DATABASES="${BACKUP_DATABASES:-}"
BACKUP_AGE_RECIPIENT="${BACKUP_AGE_RECIPIENT:-}"

# Whatever ends the run, no dump is left behind in the container.
umask 077
workdir="$(mktemp -d)"
# Every run is reported, the one that stops early too (backup-report.sh).
finish() {
  local rc=$?
  rm -rf "$workdir"
  if [ "$rc" -eq 0 ]; then
    backup_report backup true "${dumps} dump(s) uploaded" "$dumps" "$bytes"
  else
    backup_report backup false "stopped (exit ${rc}) at: ${last}" "$dumps" "$bytes"
  fi
}
trap finish EXIT

if [ -z "$BACKUP_AGE_RECIPIENT" ]; then
  log "dumps are not encrypted (BACKUP_AGE_RECIPIENT is not set)"
elif printf x | age -r "$BACKUP_AGE_RECIPIENT" >/dev/null 2>&1; then
  log "dumps are encrypted to ${BACKUP_AGE_RECIPIENT:0:24}..."
else
  log "BACKUP_AGE_RECIPIENT is not an age public key (age1...): nothing was dumped" >&2
  exit 1
fi

# The storage is rclone's remote "backup:" (/usr/local/bin/rclone sets it up
# from MINIO_URL, MINIO_ROOT_USER, MINIO_ROOT_PASSWORD and BACKUP_REGION).
#
# Create the bucket only when it is genuinely missing. A provider whose region
# differs from the one asked for can refuse a CreateBucket on the location
# constraint rather than answer "already exists"; with set -e that once aborted
# every run, and backups failed silently.
log "ensuring bucket ${BACKUP_BUCKET} exists"
if rclone lsf --max-depth 1 "backup:${BACKUP_BUCKET}" >/dev/null 2>&1; then
  log "bucket ${BACKUP_BUCKET} is present"
else
  rclone mkdir "backup:${BACKUP_BUCKET}"
fi

# The DSN with its database name replaced, so every database on the same
# server is reached with the same credentials.
dsn_for() {
  echo "$DATABASE_URL" | sed -E "s#(://[^/]+)/[^?]*#\1/$1#"
}

dump_one() {
  # Two statements, not one: bash expands every word of a `local` before it
  # assigns any of them, so "${db}" in a second assignment reads an unset
  # variable and `set -u` aborts the run.
  local db="$1"
  local file="${workdir}/backup-${db}-${timestamp}.dump"
  local meta=()
  log "dumping ${db} (custom format)"
  pg_dump -Fc --no-owner --no-acl "$(dsn_for "$db")" -f "$file"
  if [ -n "$BACKUP_AGE_RECIPIENT" ]; then
    # Nobody but the key's holder can read the dump once it is encrypted, the
    # watchdog included. So it is read to the end here, and the watchdog
    # compares the stored object with this checksum.
    pg_restore --file=/dev/null "$file"
    age -r "$BACKUP_AGE_RECIPIENT" -o "${file}.age" "$file"
    rm -f "$file"
    file="${file}.age"
    # Stored as the object's x-amz-meta-sha256, where mc stored it too.
    meta=(-M --metadata-set "sha256=$(sha256sum "$file" | cut -d' ' -f1)")
  fi
  log "uploading $(basename "$file")"
  rclone copyto ${meta[@]+"${meta[@]}"} "$file" "backup:${BACKUP_BUCKET}/pg/$(basename "$file")"
  dumps=$((dumps + 1))
  bytes=$((bytes + $(stat -c %s "$file")))
  rm -f "$file"
}

control_db="$(echo "$DATABASE_URL" | sed -E 's#.*://[^/]+/([^?]*).*#\1#')"
dump_one "$control_db"

for entry in $(echo "$BACKUP_DATABASES" | tr ',' ' '); do
  case "$entry" in
    all)
      # Every tenant database, listed from the server itself so a tenant
      # created since the last run is included without configuration.
      tenants="$(psql -Atqc "SELECT datname FROM pg_database WHERE datname LIKE 'tenant\\_%' AND datallowconn ORDER BY datname" "$DATABASE_URL")"
      count="$(echo "$tenants" | grep -c . || true)"
      log "dumping ${count} tenant database(s)"
      for db in $tenants; do
        dump_one "$db"
      done
      ;;
    "$control_db") ;; # dumped above
    *) dump_one "$entry" ;;
  esac
done

log "pruning backups older than ${BACKUP_RETENTION_DAYS} days"
rclone delete --min-age "${BACKUP_RETENTION_DAYS}d" "backup:${BACKUP_BUCKET}/pg/" || true

log "backup complete"
