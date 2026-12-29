#!/usr/bin/env bash
# backup-test.sh — proves that a backup run can be restored with its private
# key, and changes nothing (docs/SELF_HOSTING.md, Testing a backup). Each dump
# of the run is downloaded, decrypted, and read through to its end by
# pg_restore, which writes the SQL it would run to /dev/null: a wrong key, a
# cut-off or damaged file, or a dump pg_restore cannot read fails it. No
# database is touched.
#
# Nothing on the server holds the private key, so nothing else can prove
# this: the nightly watchdog compares an encrypted dump with its checksum,
# which finds a damaged file but not a lost key. The result is reported to the
# installation (platform.backup_report, job restore_test), and the Security
# check's Backups row shows it, asking for a new test after 90 days.
#
# The key: an age private key (AGE-SECRET-KEY-...) on standard input, or in
# the file BACKUP_AGE_IDENTITY_FILE. It is kept in memory (/dev/shm) while the
# test runs and removed when it ends. Not needed for unencrypted dumps.
#
#   backup-test.sh [RUN|latest]     RUN: a run's timestamp, 20261228T030000Z
#
# Storage and report as pg-backup.sh: rclone's remote "backup:", BACKUP_BUCKET
# (default mavericks-backups), DATABASE_URL for the report.
set -euo pipefail
log() { echo "[backup-test] $(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }
# shellcheck source=backup-report.sh
. "$(dirname "$0")/backup-report.sh"

run="${1:-latest}"
bucket="${BACKUP_BUCKET:-mavericks-backups}"

fail() {
  log "$1" >&2
  backup_report restore_test false "$1"
  exit 1
}

objects="$(rclone lsf --files-only "backup:${bucket}/pg/")" || fail "the backup storage could not be read"
runs="$(printf '%s\n' "$objects" | sed -nE 's/^backup-.+-([0-9]{8}T[0-9]{6}Z)\.dump(\.age)?$/\1/p' | sort -u)"
[ -n "$runs" ] || fail "no backups found in ${bucket}/pg/"
if [ "$run" = latest ]; then
  run="$(printf '%s\n' "$runs" | tail -1)"
elif ! grep -qx "$run" <<< "$runs"; then
  fail "no backup run ${run}: the runs are listed by 'rclone lsf backup:${bucket}/pg/'"
fi
dumps="$(grep -E "^backup-.+-${run}\.dump(\.age)?$" <<< "$objects")"

encrypted=false
if grep -q '\.age$' <<< "$dumps"; then
  encrypted=true
  key="${BACKUP_AGE_IDENTITY_FILE:-}"
  if [ -z "$key" ]; then
    [ -n "${BACKUP_TEST_KEY_PIPED:-}" ] || echo "Paste the backups' private key (AGE-SECRET-KEY-...), then Enter and Ctrl-D:" >&2
    umask 077
    key="/dev/shm/backup-test-key.$$"
    trap 'rm -f "$key"' EXIT
    trap 'exit 1' INT TERM
    tr -d '\r' > "$key"
  fi
  grep -q '^AGE-SECRET-KEY-' "$key" 2>/dev/null || fail "no age private key (AGE-SECRET-KEY-...) was given: the run's dumps are encrypted"
fi
export BACKUP_TEST_ENCRYPTED="$encrypted"

n=0 bytes=0
while IFS= read -r obj <&3; do
  [ -n "$obj" ] || continue
  size="$(rclone size --json "backup:${bucket}/pg/${obj}" | sed -nE 's/.*"bytes":([0-9]+).*/\1/p')"
  if [[ "$obj" == *.age ]]; then
    if ! err="$( { rclone cat "backup:${bucket}/pg/${obj}" | age -d -i "$key" | pg_restore -f /dev/null; } 2>&1)"; then
      fail "${obj} did not open with the key given, or is damaged: $(printf '%s' "$err" | head -1)"
    fi
  elif ! err="$( { rclone cat "backup:${bucket}/pg/${obj}" | pg_restore -f /dev/null; } 2>&1)"; then
    fail "${obj} could not be read through: $(printf '%s' "$err" | head -1)"
  fi
  n=$((n + 1)) bytes=$((bytes + ${size:-0}))
  log "${obj}: read through"
done 3<<< "$dumps"

if [ "$encrypted" = true ]; then
  detail="run ${run}: ${n} dump(s) opened with the private key and read through"
else
  detail="run ${run}: ${n} dump(s) read through (not encrypted)"
fi
log "$detail"
backup_report restore_test true "$detail" "$n" "$bytes"
