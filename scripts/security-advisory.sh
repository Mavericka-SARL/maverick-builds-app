#!/usr/bin/env bash
# A GitHub security advisory for a release that fixes security problems
# (SECURITY.md, "Knowing when to upgrade"). Whoever watches the public
# repository for security alerts gets it by e-mail; the release's notes carry
# the security-fixes marker that the console's update check reads.
#
#   scripts/security-advisory.sh draft 2026.12.27 advisory.md   # a draft, private to the maintainers
#   scripts/security-advisory.sh publish GHSA-xxxx-xxxx-xxxx    # once the release is out
#   DRY_RUN=1 scripts/security-advisory.sh draft ...            # print what would be sent
#
# advisory.md: a few header lines, a blank line, then the description in
# Markdown — what was wrong, who could use it, what the release changes, what
# to do (upgrade; anything else):
#
#   Summary: A notification webhook could reach the server's own network
#   Severity: high          (critical, high, medium or low)
#   CWE: CWE-918            (optional, comma-separated)
#   Fixed: 2026.12.27       (optional; the release named on the command line otherwise)
#
# Needs gh, signed in as an administrator of the public repository.
set -euo pipefail

REPO="${PUBLIC_REPO:-Mavericka-SARL/maverick-builds-app}"
PACKAGE="maverick-builds-app"

die() { echo "security-advisory: $*" >&2; exit 1; }

case "${1:-}" in
draft)
  release="${2:?name the release that fixes it, e.g. 2026.12.27}"
  file="${3:?name the advisory file}"
  [[ "$release" =~ ^[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]+)?$ ]] || die "$release is not a release name"
  [ -r "$file" ] || die "cannot read $file"
  payload="$(python3 - "$release" "$file" "$PACKAGE" <<'PY'
import json, re, sys
release, path, package = sys.argv[1:4]
head, _, body = open(path, encoding="utf-8").read().partition("\n\n")
fields = {}
for line in head.splitlines():
    key, sep, value = line.partition(":")
    if not sep:
        sys.exit(f"header line without a colon: {line!r}")
    fields[key.strip().lower()] = value.strip()
summary, severity = fields.get("summary", ""), fields.get("severity", "").lower()
if not summary or len(summary) > 1024:
    sys.exit("Summary: is required, at most 1,024 characters")
if severity not in ("critical", "high", "medium", "low"):
    sys.exit("Severity: is critical, high, medium or low")
if not body.strip():
    sys.exit("the description after the header lines is empty")
fixed = fields.get("fixed") or release
if not re.fullmatch(r"\d{4}\.\d{2}\.\d{2}(\.\d+)?", fixed):
    sys.exit(f"Fixed: {fixed} is not a release name")
cwes = [c.strip() for c in fields.get("cwe", "").split(",") if c.strip()]
for c in cwes:
    if not re.fullmatch(r"CWE-\d+", c):
        sys.exit(f"CWE: {c} is not a CWE id")
out = {
    "summary": summary,
    "description": body.strip() + f"\n\nFixed in release {fixed}: upgrade with `./setup.sh upgrade`, or the upgrade steps of the self-hosting guide on Kubernetes.",
    "severity": severity,
    "vulnerabilities": [{
        "package": {"ecosystem": "other", "name": package},
        "vulnerable_version_range": f"< {fixed}",
        "patched_versions": fixed,
    }],
}
if cwes:
    out["cwe_ids"] = cwes
print(json.dumps(out))
PY
)" || die "the advisory file is not right (above)"
  if [ -n "${DRY_RUN:-}" ]; then
    printf '%s\n' "$payload" | python3 -m json.tool
    exit 0
  fi
  printf '%s' "$payload" | gh api -X POST "repos/$REPO/security-advisories" --input - \
    --jq '"draft " + .ghsa_id + " " + .html_url'
  ;;
publish)
  id="${2:?name the advisory, GHSA-…}"
  [[ "$id" =~ ^GHSA(-[23456789cfghjmpqrvwx]{4}){3}$ ]] || die "$id is not an advisory id"
  if [ -n "${DRY_RUN:-}" ]; then
    echo "would publish $id in $REPO"
    exit 0
  fi
  gh api -X PATCH "repos/$REPO/security-advisories/$id" -f state=published --jq '"published " + .ghsa_id + " " + .html_url'
  ;;
*)
  sed -n '2,23p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
  ;;
esac
