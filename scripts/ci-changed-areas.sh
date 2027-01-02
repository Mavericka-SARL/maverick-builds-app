#!/usr/bin/env bash
# What the CI gates read, in one place. CI's "Detect changed areas" job uses it
# to decide which gates a push or pull request runs, and whether a
# publish-and-deploy run may rely on gates an earlier run already passed.
#
#   scripts/ci-changed-areas.sh BASE HEAD
#       go=, web=, docs=, backup=, forecasting= (true or false), one per line: the areas the
#       files that differ between BASE and HEAD belong to. The files are
#       listed on stderr.
#   scripts/ci-changed-areas.sh --fingerprint REV
#       One hash of every file a gate reads in REV (the go, web, backup and
#       forecasting areas and the workflow; not the documents, which the docs tests cover
#       on their own). Two commits with the same fingerprint differ only in
#       files no gate reads, so the gates one passed hold for the other.
set -euo pipefail

# The Go gates cover more than *.go: ogen reads the OpenAPI spec and fails the
# drift check if it moves without the generated output following, tests read
# the migrations, and Go test runs through go-test-split.sh.
GO_RE='^(cmd/|internal/|pkg/|migrations/|api/|proto/|deploy/docker/)|^scripts/go-test-split\.sh$|(^|/)(go\.mod|go\.sum)$|\.go$'
# The e2e suite fetches the manuals through the dev server (web/vite.config.ts
# serves them from docs/).
WEB_RE='^(web/|docs/(formulas|developer)-manual/)'
# Some Go tests read the documents (docs-test in ci.yml); a change touching
# only documents runs those, not the whole Go gate (decided 2026-10-06).
DOCS_RE='^docs/|\.md$'
# The backup and database images build their tools from source, so their
# tests run only when the images or their scripts change.
BACKUP_RE='^deploy/docker/(pg-backup|postgres-walg)/'
# The forecasting engine is Python, in images of its own: its tests run in
# them (forecasting/test-images.sh) when anything under forecasting/ changes.
FORECASTING_RE='^forecasting/'
# A workflow edit can change any gate, and this file decides which run.
WORKFLOW_RE='^\.github/workflows/|^scripts/ci-changed-areas\.sh$'

if [ "${1:-}" = "--fingerprint" ] && [ $# -eq 2 ]; then
  # ENVIRON, not awk -v: -v would turn the regex's backslashes into escapes.
  git ls-tree -r "$2" \
    | GATE_RE="$GO_RE|$WEB_RE|$BACKUP_RE|$FORECASTING_RE|$WORKFLOW_RE" awk -F'\t' '$2 ~ ENVIRON["GATE_RE"]' \
    | git hash-object --stdin
  exit 0
fi
if [ $# -ne 2 ]; then
  echo "usage: $0 BASE HEAD | --fingerprint REV" >&2
  exit 2
fi

files=$(git diff --name-only "$1" "$2")
echo "changed files between $1 and $2:" >&2
echo "$files" >&2
area() { if grep -qE "$1" <<<"$files"; then echo true; else echo false; fi; }
go=$(area "$GO_RE")
web=$(area "$WEB_RE")
docs=$(area "$DOCS_RE")
backup=$(area "$BACKUP_RE")
forecasting=$(area "$FORECASTING_RE")
if [ "$(area "$WORKFLOW_RE")" = true ]; then
  go=true web=true backup=true forecasting=true
fi
printf 'go=%s\nweb=%s\ndocs=%s\nbackup=%s\nforecasting=%s\n' "$go" "$web" "$docs" "$backup" "$forecasting"
