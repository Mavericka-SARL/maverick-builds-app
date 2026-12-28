#!/usr/bin/env bash
# Give an existing platform realm the sign-in defaults a new install has: a
# password policy, two-step sign-in (OTP) people may set up, a record of
# sign-ins and administrator changes, the page where people set up the
# second step in the look of the sign-in page, and sign-in tokens that carry
# only the roles of their client.
#
# Keycloak reads the realm file only when it creates the realm, so an install
# from before these defaults keeps what it had until this runs. The values come
# from that same file (deploy/compose/keycloak/mavericks-realm.json). What an
# administrator has already configured is kept: a password policy that exists,
# events that are already recorded (the kinds this release reads are added to
# them), and an account or sign-in theme of your own. Idempotent.
#
#   KEYCLOAK_URL=https://auth.example.com \
#   KEYCLOAK_ADMIN_PASSWORD=... \
#   bash scripts/keycloak-realm-hardening.sh
#
# Nobody is signed out or asked for a new password: the policy applies the next
# time a password is set.
set -euo pipefail

KEYCLOAK_URL="${KEYCLOAK_URL:?set KEYCLOAK_URL, e.g. https://auth.example.com}"
REALM="${KEYCLOAK_REALM:-mavericks}"
ADMIN_USER="${KEYCLOAK_ADMIN:-admin}"
ADMIN_PASS="${KEYCLOAK_ADMIN_PASSWORD:?set KEYCLOAK_ADMIN_PASSWORD}"
DEFAULTS="$(cd "$(dirname "$0")/.." && pwd)/deploy/compose/keycloak/mavericks-realm.json"
[ -f "$DEFAULTS" ] || { echo "not found: $DEFAULTS" >&2; exit 1; }

log() { echo "  $*" >&2; }

# CURL_OPTS: see scripts/keycloak-master-hardening.sh.
curl() { command curl ${CURL_OPTS:-} "$@"; }

T="$(curl -sf --max-time 30 -X POST "${KEYCLOAK_URL}/realms/master/protocol/openid-connect/token" \
  -d client_id=admin-cli -d grant_type=password \
  --data-urlencode "username=${ADMIN_USER}" --data-urlencode "password=${ADMIN_PASS}" \
  | python3 -c 'import sys,json; print(json.load(sys.stdin)["access_token"])')"
api() { curl -sf --max-time 30 -H "Authorization: Bearer $T" -H "Content-Type: application/json" "$@"; }
BASE="${KEYCLOAK_URL}/admin/realms/${REALM}"

CHANGES="$(api "$BASE" | python3 -c '
import json, sys
now, want, out = json.load(sys.stdin), json.load(open(sys.argv[1])), {}
def say(text): print("  " + text, file=sys.stderr)
def take(*keys): out.update({k: want[k] for k in keys})
if now.get("passwordPolicy"):
    say("password policy kept: " + now["passwordPolicy"])
else:
    take("passwordPolicy")
if now.get("eventsEnabled"):
    # The kinds this release reads that the realm does not record yet are
    # added (a passkey removed: REMOVE_CREDENTIAL, 2026-12-28); the ones an
    # administrator added are kept. An empty list records every kind.
    have = now.get("enabledEventTypes") or []
    missing = [t for t in want["enabledEventTypes"] if have and t not in have]
    if missing:
        out["enabledEventTypes"] = have + missing
        say("sign-in events: now recorded as well: " + ", ".join(missing))
    else:
        say("sign-in events are already recorded: kept as they are")
else:
    take("eventsEnabled", "eventsExpiration", "enabledEventTypes")
if now.get("adminEventsEnabled"):
    say("administrator events are already recorded: kept as they are")
else:
    take("adminEventsEnabled", "adminEventsDetailsEnabled")
    # The whole map: Keycloak drops the attributes an update leaves out.
    out["attributes"] = {**now.get("attributes", {}), **want["attributes"]}
if now.get("accountTheme"):
    say("account page theme kept: " + now["accountTheme"])
elif now.get("loginTheme") != want["loginTheme"]:
    say("the sign-in page has a theme of its own (" + str(now.get("loginTheme")) + "): the account page is left as it is")
else:
    take("accountTheme")
print(json.dumps(out))' "$DEFAULTS")"
[ "$CHANGES" = "{}" ] || api -o /dev/null -X PUT "$BASE" -d "$CHANGES"

# A sign-in token carries only the roles in its client's scope, not every
# role the person holds ("Full scope allowed" off, as in the realm file). The
# gateway reads roles from its own database, not from the token; the
# provisioning account's client is set by keycloak-provisioning-setup.sh.
for CLIENT in $(python3 -c 'import sys,json; print(" ".join(c["clientId"] for c in json.load(open(sys.argv[1]))["clients"] if c.get("fullScopeAllowed") is False and not c.get("serviceAccountsEnabled")))' "$DEFAULTS"); do
  C="$(api "$BASE/clients?clientId=$CLIENT" | python3 -c 'import sys,json; d=json.load(sys.stdin); print(json.dumps(d[0]) if d else "")')"
  [ -n "$C" ] || continue
  if [ "$(printf '%s' "$C" | python3 -c 'import sys,json; print(json.load(sys.stdin).get("fullScopeAllowed", True))')" != "False" ]; then
    api -o /dev/null -X PUT "$BASE/clients/$(printf '%s' "$C" | python3 -c 'import sys,json; print(json.load(sys.stdin)["id"])')" \
      -d "$(printf '%s' "$C" | python3 -c 'import sys,json; c=json.load(sys.stdin); c["fullScopeAllowed"]=False; print(json.dumps(c))')"
    log "$CLIENT: its tokens carry only the roles in its scope"
  fi
done

# Setting up an authenticator app is possible, and asked of nobody.
OTP="$BASE/authentication/required-actions/CONFIGURE_TOTP"
ACTION="$(api "$OTP")"
if [ "$(printf '%s' "$ACTION" | python3 -c 'import sys,json; print(json.load(sys.stdin)["enabled"])')" != "True" ]; then
  api -o /dev/null -X PUT "$OTP" \
    -d "$(printf '%s' "$ACTION" | python3 -c 'import sys,json; a=json.load(sys.stdin); a["enabled"]=True; print(json.dumps(a))')"
fi

api "$BASE" | python3 -c '
import json, sys
r, otp = json.load(sys.stdin), json.loads(sys.argv[1])
missing = [name for name, ok in (
    ("a password policy", r.get("passwordPolicy")), ("sign-in events", r.get("eventsEnabled")),
    ("administrator events", r.get("adminEventsEnabled")), ("OTP set-up", otp["enabled"])) if not ok]
if missing: sys.exit("the realm still has no: " + ", ".join(missing))
print("  password policy: " + r["passwordPolicy"], file=sys.stderr)
print("  sign-in and administrator events recorded; OTP can be set up", file=sys.stderr)
if r.get("adminEventsDetailsEnabled"):
    print("  note: administrator events include the data sent, which can hold secrets (Realm settings > Events)", file=sys.stderr)
' "$(api "$OTP")"
