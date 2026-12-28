#!/usr/bin/env bash
# Fails when a security.txt (RFC 9116) expires within DAYS days (60 if not
# given), has expired, has no Expires line, or cannot be read: a scanner
# treats an expired file as stale, and a researcher as a contact that may no
# longer answer. The weekly Vulnerabilities workflow runs it on the website's
# file, so the failure e-mail is the reminder to move Expires a year on.
#
#   bash scripts/check-security-txt.sh https://maverickbuilds.app/.well-known/security.txt [DAYS]
set -euo pipefail

URL="${1:?usage: check-security-txt.sh URL [DAYS]}"
DAYS="${2:-60}"

body="$(curl -fsS --max-time 30 "$URL")" || { echo "::error::cannot read $URL"; exit 1; }
expires="$(printf '%s\n' "$body" | tr -d '\r' | sed -n 's/^Expires:[[:space:]]*//p' | head -1)"
[ -n "$expires" ] || { echo "::error::$URL has no Expires line"; exit 1; }

python3 - "$URL" "$expires" "$DAYS" <<'PY'
import sys
from datetime import datetime, timezone
url, expires, days = sys.argv[1], sys.argv[2], int(sys.argv[3])
try:
    at = datetime.fromisoformat(expires.replace("Z", "+00:00"))
except ValueError:
    print(f"::error::{url}: Expires is not a date: {expires}")
    sys.exit(1)
left = (at - datetime.now(timezone.utc)).days
if left < 0:
    print(f"::error::{url} expired on {at.date()}: move Expires a year on, and check the contacts still answer")
    sys.exit(1)
if left < days:
    print(f"::error::{url} expires on {at.date()}, in {left} days: move Expires a year on, and check the contacts still answer")
    sys.exit(1)
print(f"{url} expires on {at.date()}, in {left} days")
PY
