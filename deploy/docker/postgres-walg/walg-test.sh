#!/usr/bin/env bash
# walg-test.sh — proves that the database's continuous archive (WAL-G) can be
# read back, with its PGP private key where it is encrypted, and changes
# nothing (docs/SELF_HOSTING.md, Testing a backup). The newest base backup's
# first WAL segment is fetched and decrypted into memory, then removed: WAL-G
# encrypts everything it uploads to the one key, so a segment that opens shows
# that the key is the right one. Runs in the postgres container, beside
# WAL-G's own settings:
#
#   kubectl -n mavericks exec -i postgres-0 -c postgres -- walg-test.sh < walg-private.asc
#   kubectl -n mavericks exec -i postgres-0 -c postgres -- walg-test.sh < /dev/null    (not encrypted)
#
# The key: WAL-G's armored PGP private key (walg-private.asc) on standard
# input, kept in memory (/dev/shm) while the test runs. The
# result is reported to the installation (platform.backup_report, job
# archive_test) through this server, and the Security check's Backups row
# shows it.
set -euo pipefail
log() { echo "[walg-test] $(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }

encrypted=false
[ -n "${WALG_PGP_KEY:-}${WALG_PGP_KEY_PATH:-}" ] && encrypted=true

report() { # ok detail
  psql -X -q -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-${POSTGRES_USER:-postgres}}" \
    -v ok="$1" -v detail="${2:0:500}" -v encrypted="$encrypted" > /dev/null 2>&1 <<'SQL' \
    || log "the test was not recorded for the Security check"
INSERT INTO platform.backup_report (job, ok, detail, encrypted) VALUES ('archive_test', :'ok', :'detail', :'encrypted'::boolean);
SQL
}
fail() {
  log "$1" >&2
  report false "$1"
  exit 1
}

[ -n "${WALG_S3_PREFIX:-}" ] || fail "WAL-G does not archive here (no WALG_S3_PREFIX): there is nothing to test"
list="$(wal-g backup-list --json 2>&1)" || fail "WAL-G could not list its backups: $(printf '%s' "$list" | tail -1)"
name="$(grep -o '"backup_name":"[^"]*"' <<< "$list" | tail -1 | cut -d'"' -f4)"
segment="$(grep -o '"wal_file_name":"[0-9A-F]\{24\}"' <<< "$list" | tail -1 | cut -d'"' -f4)"
[ -n "$name" ] && [ -n "$segment" ] || fail "WAL-G holds no base backup yet: wait for the first (wal-g-basebackup)"

umask 077
key="/dev/shm/walg-test-key.$$"
out="/dev/shm/walg-test-segment.$$"
trap 'rm -f "$key" "$out"' EXIT
trap 'exit 1' INT TERM
if [ "$encrypted" = true ]; then
  [ -t 0 ] && echo "Paste WAL-G's PGP private key, then Enter and Ctrl-D:" >&2
  tr -d '\r' > "$key"
  grep -qE -- '^-----BEGIN PGP [A-Z ]+ BLOCK-----' "$key" \
    || fail "no PGP private key was given on standard input: this archive is encrypted"
  ! grep -q -- 'PUBLIC KEY BLOCK' "$key" \
    || fail "the key given is WAL-G's public key: the test needs the private one, from your password manager"
  err="$(env -u WALG_PGP_KEY WALG_PGP_KEY_PATH="$key" wal-g wal-fetch "$segment" "$out" 2>&1)" \
    || fail "${name}'s first WAL segment ${segment} did not open with the key given: $(printf '%s' "$err" | tail -1)"
  detail="${name}: its first WAL segment opened with the private key"
else
  err="$(wal-g wal-fetch "$segment" "$out" 2>&1)" \
    || fail "${name}'s first WAL segment ${segment} could not be read back: $(printf '%s' "$err" | tail -1)"
  detail="${name}: its first WAL segment read back (not encrypted)"
fi
[ "$(stat -c %s "$out")" -eq 16777216 ] || fail "${name}'s first WAL segment ${segment} came back cut off"
log "$detail"
report true "$detail"
