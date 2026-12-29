# backup-report.sh — sourced by pg-backup.sh and backup-watchdog.sh: what a run
# did, written to platform.backup_report in the control database
# (DATABASE_URL), where the Security check reads it (docs/SECURITY_CHECK.md).
# The gateway cannot see this job or its storage; this is how it knows.
#
# Nothing secret goes in: the storage is named by its host alone. A report
# that cannot be written never fails the run — it is logged — and a run with
# no DATABASE_URL (the watchdog on Kubernetes, which never touches the
# database) reports nothing.

# backup_report <job: backup|watchdog|restore_test> <ok: true|false> <detail> [dumps] [bytes]
# (restore_test: backup-test.sh, which says in BACKUP_TEST_ENCRYPTED whether
# the dumps it opened were encrypted)
backup_report() {
  [ -n "${DATABASE_URL:-}" ] || return 0
  local target encrypted="" alerts=false err
  target="$(printf '%s' "${MINIO_URL:-}" | sed -E 's#^[a-zA-Z][a-zA-Z0-9+.-]*://##; s#^[^@/]*@##; s#[/:?].*$##')"
  if [ "$1" = backup ]; then
    encrypted=false
    [ -n "${BACKUP_AGE_RECIPIENT:-}" ] && encrypted=true
  elif [ "$1" = restore_test ]; then
    encrypted="${BACKUP_TEST_ENCRYPTED:-}"
  fi
  [ -n "${ALERT_EMAIL:-}" ] && alerts=true
  if ! err="$(PGCONNECT_TIMEOUT=10 psql -X -q -v ON_ERROR_STOP=1 \
      -v job="$1" -v ok="$2" -v detail="${3:0:500}" -v dumps="${4:-}" -v bytes="${5:-}" \
      -v encrypted="$encrypted" -v target="${target:0:255}" -v alerts="$alerts" \
      "$DATABASE_URL" 2>&1 >/dev/null <<'SQL'
INSERT INTO platform.backup_report (job, ok, detail, databases, bytes, encrypted, target, alerts)
VALUES (:'job', :'ok', :'detail', NULLIF(:'dumps', '')::int, NULLIF(:'bytes', '')::bigint,
        NULLIF(:'encrypted', '')::boolean, :'target', :'alerts');
DELETE FROM platform.backup_report WHERE finished_at < now() - interval '400 days';
SQL
  )"; then
    echo "[backup-report] the run was not recorded for the Security check: $(printf '%s' "$err" | head -1)" >&2
  fi
}
