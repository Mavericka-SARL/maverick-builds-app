#!/usr/bin/env bash
# backup-watchdog.sh — answers the only question that matters about a backup
# system: is there a recent, plausible dump in the bucket right now?
#
# It exists because the answer was "no" for three consecutive nights in
# September 2026 and nothing said so. pg-backup.sh failed, the CronJob
# recorded the failure, and the failure sat in `kubectl get jobs` where nobody
# was looking. A backup nobody checks is a belief, not a backup.
#
# Deliberately checks the RESULT rather than the run: it catches a dump that
# failed, a CronJob that was never scheduled, a bucket that was renamed, and
# credentials that stopped working — all of which look identical from here,
# which is the point. Being a separate job from the one it watches is what
# lets it notice the backup not running at all.
#
# Env vars:
#   MINIO_URL               e.g. http://minio:9000 (required)
#   MINIO_ROOT_USER         (required)
#   MINIO_ROOT_PASSWORD     (required)
#   BACKUP_BUCKET           default: mavericks-backups
#   BACKUP_MAX_AGE_HOURS    default: 26. A daily backup plus two hours of
#                           slack, so an ordinary slow night is not an alert
#                           and a missed night always is.
#   BACKUP_DB               default: mavericks. The control database, whose
#                           dump (backup-<db>-<time>.dump) is what must exist:
#                           a tenant or Keycloak dump alone does not count.
#   BACKUP_MIN_SIZE         default: 64KB. Catches an empty or near-empty
#                           object only. Size cannot tell a small real
#                           database from an empty one — a dump of the schema
#                           with no data is already ~290 KiB, and production
#                           after its 2026-09-21 reset dumped to 406 KiB, which
#                           the former 1MB floor reported as "no backup" every
#                           night. Completeness is proven by reading the dump
#                           (below), not by its size.
#   ALERT_EMAIL             where to report. Unset means nobody is told —
#                           the job still fails loudly, which is all it can do.
#   SMTP_HOST/SMTP_PORT/SMTP_USERNAME/SMTP_PASSWORD/SMTP_FROM
#                           the same relay the gateway sends with.
#
# Exit status: 0 when a recent backup exists, 1 otherwise — so the CronJob
# itself carries the verdict even where the mail does not arrive.

set -euo pipefail

: "${MINIO_URL:?MINIO_URL is required}"
: "${MINIO_ROOT_USER:?MINIO_ROOT_USER is required}"
: "${MINIO_ROOT_PASSWORD:?MINIO_ROOT_PASSWORD is required}"
BACKUP_BUCKET="${BACKUP_BUCKET:-mavericks-backups}"
BACKUP_MAX_AGE_HOURS="${BACKUP_MAX_AGE_HOURS:-26}"
BACKUP_DB="${BACKUP_DB:-mavericks}"
BACKUP_MIN_SIZE="${BACKUP_MIN_SIZE:-64KB}"
ALERT_EMAIL="${ALERT_EMAIL:-}"

last=""
log() { last="$*"; echo "[backup-watchdog] $(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }

# shellcheck source=alert-mail.sh
. "$(dirname "$0")/alert-mail.sh"
# shellcheck source=backup-report.sh
. "$(dirname "$0")/backup-report.sh"
# The verdict is reported where the watchdog runs beside the database (the
# Compose backup container); on Kubernetes it has no DATABASE_URL, and
# backup_report does nothing.
trap 'rc=$?; if [ "$rc" -eq 0 ]; then backup_report watchdog true "${last}"; else backup_report watchdog false "${last}"; fi' EXIT

# alert logs the verdict and mails it; it never fails the script: a relay
# that is down must not hide the verdict the exit status carries.
alert() {
  local subject="$1"
  local body="$2"
  log "ALERT: ${subject}"
  echo "${body}" | sed 's/^/  /'
  send_alert_mail "$subject" "$body"
}

# BACKUP_MIN_SIZE in bytes. It keeps the form mc read (64KB, 100KB, 1MiB: a KB
# is 1000 bytes, a KiB 1024), so an existing setting means what it meant;
# rclone itself would read 100K as 100 KiB and refuse 100KB.
bytes_of() {
  local v n u m
  v="$(printf '%s' "$1" | tr -d ' ' | tr '[:upper:]' '[:lower:]')"
  n="${v%%[!0-9.]*}"
  u="${v#"$n"}"
  case "$u" in
    "" | b) m=1 ;;
    k | kb) m=1000 ;;
    ki | kib) m=1024 ;;
    m | mb) m=1000000 ;;
    mi | mib) m=1048576 ;;
    g | gb) m=1000000000 ;;
    gi | gib) m=1073741824 ;;
    *) return 1 ;;
  esac
  [ -n "$n" ] || return 1
  awk -v n="$n" -v m="$m" 'BEGIN { printf "%d", n * m }'
}
if ! min_bytes="$(bytes_of "$BACKUP_MIN_SIZE")"; then
  log "BACKUP_MIN_SIZE=${BACKUP_MIN_SIZE} is not a size (64KB, 100KB, 1MiB): nothing was checked" >&2
  exit 1
fi

log "checking ${BACKUP_BUCKET}/pg for a ${BACKUP_DB} backup newer than ${BACKUP_MAX_AGE_HOURS}h and larger than ${BACKUP_MIN_SIZE}"
# The storage is rclone's remote "backup:" (/usr/local/bin/rclone). The first
# question is answered in seconds, not after rclone's usual retries.
probe=(--retries 1 --low-level-retries 2 --contimeout 15s --timeout 60s)

# Two probes before the real question, because the failures need different
# answers. Storage that does not answer, or refuses the credentials, means the
# check could not be made, which is not the same as a missing backup; a bucket
# that is gone is a missing backup, and saying "check your credentials" about
# it would send someone looking in the wrong place.
if ! reachable="$(rclone lsd backup: "${probe[@]}" 2>&1)"; then
  # Say which it was: a network policy that blocked this job once read as
  # rotated keys, and sent the search to the wrong place.
  case "$reachable" in
    *"dial tcp"* | *"i/o timeout"* | *"connection refused"* | *"no such host"*)
      cause="Object storage could not be reached, so whether a backup exists is
unknown."
      hint="Check that the endpoint is right and reachable from this job: a network
policy on either side (this job's egress, the storage's ingress) blocks it
silently."
      ;;
    *InvalidAccessKeyId* | *SignatureDoesNotMatch* | *AccessDenied* | *"StatusCode: 403"*)
      cause="Object storage would not accept the credentials, so whether a backup
exists is unknown."
      hint="Check MINIO_ROOT_USER / MINIO_ROOT_PASSWORD in mavericks-secrets, and
BACKUP_REGION if the storage has regions of its own."
      ;;
    *)
      cause="Object storage did not answer, so whether a backup exists is unknown."
      hint="Check the credentials in mavericks-secrets and that the endpoint is reachable
from the cluster."
      ;;
  esac
  alert "[mavericks] backup check could not run" "\
${cause}

  endpoint: ${MINIO_URL}

  $(printf '%s\n' "$reachable" | tail -3)

${hint}"
  exit 1
fi

if ! rclone lsf --max-depth 1 "${probe[@]}" "backup:${BACKUP_BUCKET}" >/dev/null 2>&1; then
  alert "[mavericks] the backup bucket does not exist" "\
Object storage is reachable, but there is no bucket ${BACKUP_BUCKET}, so there
are no backups at all.

  endpoint: ${MINIO_URL}
  buckets:  $(printf '%s\n' "$reachable" | awk '{print $NF}' | tr '\n' ' ')

Either BACKUP_BUCKET names the wrong bucket, or the bucket was removed. The
next successful run of the postgres-backup CronJob creates it."
  exit 1
fi

# The latest five by the time they were stored, with their sizes.
recent_objects() {
  rclone lsf --files-only --format tsp --separator "  " "backup:${BACKUP_BUCKET}/pg/" 2>/dev/null | sort | tail -5 || true
}

# Newest last by the timestamp in the name (backup-<db>-YYYYMMDDTHHMMSSZ.dump
# sorts chronologically).
listing="$(rclone lsf --files-only --include "backup-${BACKUP_DB}-*.dump*" \
  --max-age "${BACKUP_MAX_AGE_HOURS}h" --min-size "${min_bytes}B" "backup:${BACKUP_BUCKET}/pg/" 2>/dev/null \
  | grep -E '\.dump(\.age)?$' | sort || true)"
count="$(printf '%s' "$listing" | grep -c . || true)"
if [ "$count" -eq 0 ]; then
  alert "[mavericks] no database backup in the last ${BACKUP_MAX_AGE_HOURS} hours" "\
No ${BACKUP_DB} dump in ${BACKUP_BUCKET}/pg is newer than ${BACKUP_MAX_AGE_HOURS} hours and
larger than ${BACKUP_MIN_SIZE}. Either the nightly dump failed, or it did not run.

The most recent objects in the bucket:
$(recent_objects)

Check the job:
  kubectl -n mavericks get cronjob postgres-backup
  kubectl -n mavericks logs job/\$(kubectl -n mavericks get jobs -l app=postgres-backup \\
    --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[-1:].metadata.name}')

Run one by hand:
  kubectl -n mavericks create job --from=cronjob/postgres-backup backup-manual-\$(date +%s)"
  exit 1
fi

# A present, non-empty object can still be a truncated or corrupt archive.
# Read the newest one end to end, streamed (nothing lands on disk): pg_restore
# walks every entry and fails on an archive that ends early. An encrypted one
# cannot be read here: pg-backup.sh read it before encrypting, and stored the
# checksum the object must still have.
latest="backup:${BACKUP_BUCKET}/pg/$(printf '%s\n' "$listing" | tail -1)"
if [ "${latest%.age}" != "$latest" ]; then
  # rclone names the object's x-amz-meta-sha256 "sha256".
  expected="$(rclone lsjson -M "$latest" 2>/dev/null | tr '[:upper:]' '[:lower:]' | tr -d ' \n' \
    | sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p' || true)"
  stored="$(rclone cat "$latest" 2>/dev/null | sha256sum | cut -d' ' -f1 || true)"
  if [ -z "$expected" ] || [ "$expected" != "$stored" ]; then
    alert "[mavericks] the latest database backup is damaged" "\
The newest ${BACKUP_DB} dump is not the file that was uploaded, so it would
not restore.

  ${latest}

  checksum at upload: ${expected:-none recorded}
  checksum now:       ${stored}

The most recent objects in the bucket:
$(recent_objects)

Run a fresh backup by hand and check its log:
  kubectl -n mavericks create job --from=cronjob/postgres-backup backup-manual-\$(date +%s)"
    exit 1
  fi
  log "ok: ${count} ${BACKUP_DB} backup(s) within the window; the newest is encrypted and is the file that was uploaded"
  printf '%s\n' "$listing" | sed 's/^/  /'
  exit 0
fi
if ! verified="$( { rclone cat "$latest" | pg_restore --file=/dev/null; } 2>&1)"; then
  alert "[mavericks] the latest database backup cannot be read" "\
The newest ${BACKUP_DB} dump exists but pg_restore cannot read it through,
so it would not restore.

  ${latest}

  ${verified}

The most recent objects in the bucket:
$(recent_objects)

Run a fresh backup by hand and check its log:
  kubectl -n mavericks create job --from=cronjob/postgres-backup backup-manual-\$(date +%s)"
  exit 1
fi
log "ok: ${count} ${BACKUP_DB} backup(s) within the window; the newest reads through"
printf '%s\n' "$listing" | sed 's/^/  /'
exit 0
