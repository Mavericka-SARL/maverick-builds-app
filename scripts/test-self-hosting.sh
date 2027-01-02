#!/usr/bin/env bash
# Follow docs/SELF_HOSTING.md on this machine, with the commands taken from the
# guide itself, and check that each part ends where the guide says it does:
#
#   the simple setup › from simple to full › the full installation › upgrading
#
#   scripts/test-self-hosting.sh            the committed state of this clone
#   KEEP=1 scripts/test-self-hosting.sh     leave the last installation running
#   FROM=2026.12.18.2 scripts/...           the published release to upgrade from
#                                           (the one before the guide's, if not set)
#   PARTS=34 scripts/...                    only the full installation and upgrading
#   SKIP_SIGNATURE_CHECK=1 scripts/...      images built here, before the release
#                                           is published (they carry no signature)
#
# It needs Docker, ports 80, 443 and 18443, and no installation of the platform
# on this machine (it stops if there is one, and removes only its own). The
# images are the published ones of the release the guide names. Two things
# differ from a reader's installation: the code comes from this clone, and the
# certificates are always Caddy's own, because Let's Encrypt cannot reach here.
set -uo pipefail
SRC="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"; GUIDE="$SRC/docs/SELF_HOSTING.md"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/self-hosting.XXXXXX")"; FAILED=0; HERE=""
ok() { echo "  ok    $1"; }
bad() { echo "  FAIL  $1"; FAILED=1; }
is() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got [$2], wanted [$3]"; fi; }
# signed NAME: the last command checked every image's signature (images built
# here, before a release is published, need SKIP_SIGNATURE_CHECK=1).
signed() { [ "${SKIP_SIGNATURE_CHECK:-}" = 1 ] || is "$1" "$(grep -c 'images are signed by the release workflow' "$WORK/out")" 1; }
remove() { [ -z "$HERE" ] || (cd "$HERE" && docker compose down -v --remove-orphans > /dev/null 2>&1); docker rm -f mvx-guide-mail > /dev/null 2>&1; }
finish() { [ "${KEEP:-}" = 1 ] && { echo "left running in $HERE"; return; }; remove; rm -rf "$WORK"; }
[ -z "$(docker volume ls -q --filter name='^mavericks_postgres')" ] || { echo "this machine has an installation already: nothing done"; exit 2; }
trap finish EXIT

# block HEADING N [text]: the N-th bash (or text) block under the guide's heading.
block() {
  awk -v h="$1" -v n="$2" -v kind="${3:-bash}" '$0 == h { f = 1; next } f && /^#+ / && !code { exit }
    f && /^ *```/ && !code { code = 1; if ($0 !~ "```" kind "$") next; if (++c == n) { p = 1; next } next } /^ *```/ { if (p) exit; code = 0 } p { sub(/^   /, ""); print }' "$GUIDE"
}
# follow NAME HEADING N [sed]: runs that block here, line by line, as a reader pastes it.
follow() {
  local text; text="$(block "$2" "$3" | sed -E "${4:-}")"
  [ -n "$text" ] || { bad "$1: the guide has no such block ($2, $3)"; return 1; }
  if bash -e -c "$text" > "$WORK/out" 2>&1 < /dev/null; then ok "$1"; else bad "$1"; tail -12 "$WORK/out" | sed 's/^/        /'; return 1; fi
}
setting() { if grep -q "^$1=" .env; then sed -i.old "s|^$1=.*|$1=$2|" .env && rm -f .env.old; else echo "$1=$2" >> .env; fi; }
value() { sed -n "s/^$1=//p" .env | tail -1; }
sql() { docker compose exec -T postgres psql -U mavericks -d mavericks -Atqc "$1" < /dev/null; }

# api EMAIL PASSWORD METHOD PATH [JSON]: signs in through the sign-in page, as a
# browser does, and calls the platform as that person. Prints status and body.
api() {
  CONSOLE="$(value CONSOLE_HOST)" AUTH="$(value AUTH_HOST)" python3 - "$@" 2> /dev/null <<'PY'
import base64, hashlib, html, http.cookiejar, json, os, re, secrets, socket, ssl, sys, urllib.error, urllib.parse, urllib.request
console, auth = os.environ["CONSOLE"], os.environ["AUTH"]; real = socket.getaddrinfo
socket.getaddrinfo = lambda h, p, *a, **k: real("127.0.0.1" if h in (console, auth) else h, p, *a, **k)
ctx = ssl.create_default_context(); ctx.check_hostname = False; ctx.verify_mode = ssl.CERT_NONE
class Stay(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a): return None
jar = http.cookiejar.CookieJar(); o = urllib.request.build_opener(urllib.request.HTTPSHandler(context=ctx), urllib.request.HTTPCookieProcessor(jar), Stay)
def call(url, data=None, headers={}, method=None):
    try: r = o.open(urllib.request.Request(url, data=data, headers=headers, method=method), timeout=60)
    except urllib.error.HTTPError as e: r = e
    return r.status, r.headers, r.read().decode(errors="replace")
email, password, method, path = sys.argv[1:5]; body = sys.argv[5].encode() if len(sys.argv) > 5 else None
proof = secrets.token_urlsafe(48); back = f"https://{console}/"
q = dict(client_id="mavericks-web", redirect_uri=back, response_type="code", scope="openid", state="x", code_challenge_method="S256", code_challenge=base64.urlsafe_b64encode(hashlib.sha256(proof.encode()).digest()).rstrip(b"=").decode())
base = f"https://{auth}/realms/mavericks/protocol/openid-connect"; s, _, page = call(f"{base}/auth?" + urllib.parse.urlencode(q))
form = re.search(r'action="([^"]+)"', page)
if not form: sys.exit(print("no sign-in page:", s))
s, h, page = call(html.unescape(form[1]), urllib.parse.urlencode(dict(username=email, password=password)).encode())
if s != 302 or "code=" not in h.get("Location", ""): sys.exit(print("refused" if "password-new" not in page and "UPDATE_PASSWORD" not in h.get("Location", "") else "must choose a password"))
code = urllib.parse.parse_qs(urllib.parse.urlparse(h["Location"]).query)["code"][0]
s, _, t = call(f"{base}/token", urllib.parse.urlencode(dict(grant_type="authorization_code", client_id="mavericks-web", redirect_uri=back, code=code, code_verifier=proof)).encode())
s, _, out = call(f"https://{console}{path}", body, {"Authorization": "Bearer " + json.loads(t)["access_token"], "Content-Type": "application/json"}, method); print(s, out)
PY
}
want() { [[ "${PARTS:-1234}" == *"$1"* ]]; }
signs_in() { is "$1" "$(api "$2" "$3" GET /api/me | cut -c1-3)" 200; }
# Keycloak's admin console: as the network reaches it, and at the server's own
# entrance, where its administrator signs in and is sent back to localhost.
admin() { curl -sk -o /dev/null --max-time 10 -w '%{http_code}' --resolve "$(value AUTH_HOST):443:127.0.0.1" "https://$(value AUTH_HOST)$1"; }
closed() { for _ in $(seq 1 40); do [ "$(admin /admin/)" = 403 ] && break; sleep .5; done; is "$1" "$(admin /admin/) $(admin /admin/master/console/) $(admin /admin/realms/mavericks) $(admin /realms/master)" "403 403 403 403"; }
opens_here() { is "$1" "$(python3 - "$(value KEYCLOAK_ADMIN_PASSWORD)" <<'PY'
import base64, hashlib, html, http.cookiejar, json, re, secrets, ssl, sys, urllib.parse, urllib.request
class Stay(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a): return None
here = "https://localhost:18443"; tls = urllib.request.HTTPSHandler(context=ssl._create_unverified_context()); jar = urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar())
b = urllib.request.build_opener(tls, jar); stay = urllib.request.build_opener(tls, jar, Stay)
r = b.open(here + "/admin", timeout=30); page = r.read().decode()
if not r.geturl().startswith(here + "/admin/master/console") or f'"authServerUrl": "{here}"' not in page: sys.exit(print("it led to", r.geturl()))
proof = secrets.token_urlsafe(48); back = here + "/admin/master/console/"
q = dict(client_id="security-admin-console", redirect_uri=back, response_type="code", scope="openid", state="x", code_challenge_method="S256", code_challenge=base64.urlsafe_b64encode(hashlib.sha256(proof.encode()).digest()).rstrip(b"=").decode())
form = re.search(r'action="([^"]+)"', b.open(here + "/realms/master/protocol/openid-connect/auth?" + urllib.parse.urlencode(q), timeout=30).read().decode())
if not form or not html.unescape(form[1]).startswith(here): sys.exit(print("the sign-in form leads elsewhere"))
try: stay.open(html.unescape(form[1]), urllib.parse.urlencode(dict(username="admin", password=sys.argv[1])).encode(), timeout=30); sys.exit(print("refused"))
except urllib.error.HTTPError as e: to = e.headers.get("Location", "")
if not to.startswith(back): sys.exit(print("sent to", to[:80]))
code = urllib.parse.parse_qs(urllib.parse.urlparse(to).query)["code"][0]
t = json.load(b.open(here + "/realms/master/protocol/openid-connect/token", urllib.parse.urlencode(dict(grant_type="authorization_code", client_id="security-admin-console", redirect_uri=back, code=code, code_verifier=proof)).encode(), timeout=30))
u = json.load(b.open(urllib.request.Request(here + "/admin/realms/mavericks/users", headers={"Authorization": "Bearer " + t["access_token"]}), timeout=30)); print("people listed" if u else "nobody listed")
PY
)" "people listed"; }

ME=anna@northwind.test; PW=guide-Test-2026-anna
if want 1; then
echo "1. The simple setup"
cd "$WORK" || exit 1; export INSTALL_KIND=1 INSTALL_WHERE=1 ADMIN_EMAIL=$ME ADMIN_NAME="Anna Berg" ADMIN_PASSWORD=$PW
HERE="$WORK/maverickbuilds/deploy/compose"
follow "the commands under \"2. Install\"" "### 2. Install" 1 "s#https://github.com/[^ ]+#$SRC#; s#^git checkout [^ ]+#git checkout -q $(git -C "$SRC" rev-parse HEAD)#" || { finish; exit 1; }
signed "it checked every image's signature"
unset INSTALL_KIND INSTALL_WHERE ADMIN_EMAIL ADMIN_NAME ADMIN_PASSWORD; cd "$HERE" || exit 1
grep -q "^Ready: https://mavericks.localhost" "$WORK/out" && ok "it ends with Ready: and the address" || bad "no Ready: line"
grep -hoE '^AGE-SECRET-KEY-[A-Z0-9-]+' "$WORK/out" > "$WORK/key"; [ -s "$WORK/key" ] && ok "it shows the backups' private key, once" || bad "no private key shown"
is "backups are encrypted from the start" "$(value BACKUP_AGE_RECIPIENT | cut -c1-4)" age1
is "the private key is not kept on the server" "$(grep -rlF "$(cat "$WORK/key")" . 2> /dev/null | wc -l | tr -d ' ')" 0
is "nine containers run" "$(docker compose ps --status running -q | wc -l | tr -d ' ')" 9
signs_in "the account it made signs in" $ME "$PW"
is "a colleague added in the console gets a first password" "$(api $ME "$PW" POST /api/admin/users '{"email":"carl@northwind.test","first_name":"Carl","last_name":"Lund","role":"developer"}' | grep -c temporary_password)" 1
is "git sees nothing it would stumble over at the next upgrade" "$(git status --porcelain)" ""
is "no token carries roles beyond its client's (Full scope allowed off)" "$(docker compose logs keycloak 2> /dev/null | grep -c full-scope-allowed)" 0
closed "the admin console is closed to the network"; opens_here "and opens on this computer"

fi; if want 2; then
echo "2. From simple to full"
setting CONSOLE_HOST plan.mvx.test; setting AUTH_HOST auth.plan.mvx.test
follow "names of your own" "### From simple to full" 1
signs_in "sign-in under the new name" $ME "$PW"
docker run -d --name mvx-guide-mail --network mavericks_default --network-alias relay.mvx.test -e MP_SMTP_BIND_ADDR=0.0.0.0:25 axllent/mailpit > /dev/null 2>&1
mails() { docker exec mvx-guide-mail wget -qO- http://127.0.0.1:8025/api/v1/messages | python3 -c 'import json,sys; print(" ".join(sorted({a["Address"] for m in json.load(sys.stdin)["messages"] for a in m["To"]})))'; }
setting SMTP_HOST relay.mvx.test; setting SMTP_PORT 25; setting SMTP_FROM no-reply@mvx.test; setting TEMPORARY_PASSWORDS false
follow "e-mail, with a test message" "### From simple to full" 2 "s#you@example.com#$ME#"
is "the test message arrived" "$(mails)" "$ME"
api $ME "$PW" POST /api/admin/users '{"email":"dora@northwind.test","first_name":"Dora","last_name":"Holm","role":"developer"}' > "$WORK/invite"; is "a new colleague is invited by e-mail" "$(cut -c1-3 "$WORK/invite") $(mails)" "200 $ME dora@northwind.test"
follow "backups: take one now" "### Backups" 2
is "encrypted already: backup-key keeps the key it has" "$(./setup.sh backup-key 2>&1 < /dev/null | grep -c 'already encrypted')" 1
follow "an encrypted backup, and the check lists it" "### Backups" 2
before="$(sql 'SELECT count(*) FROM identity.user')"; api $ME "$PW" POST /api/admin/users '{"email":"late@northwind.test","first_name":"Late","last_name":"Comer","role":"developer"}' > /dev/null
export BACKUP_KEY_FILE="$WORK/key" CONFIRM_RESTORE=yes
follow "a backup opens with its private key" "### Testing a backup" 1
security() { api $ME "$PW" GET /api/admin/security-check | python3 -c 'import json,sys; t=sys.stdin.read(); c=[c for c in json.loads(t[t.index("{"):])["checks"] if c["key"]=="backups"][0]; print(c["status"], " ".join(i["label"]+": "+i["detail"] for i in c.get("items") or []))'; }
is "and the Security check shows it" "$(security | grep -c 'Last key test: .*opened with the private key and read through')" 1
docker compose run --rm --no-deps -T --entrypoint age-keygen backup 2> /dev/null | grep '^AGE-SECRET-KEY-' > "$WORK/wrong-key"
BACKUP_KEY_FILE="$WORK/wrong-key" ./setup.sh backup-test > "$WORK/out" 2>&1 < /dev/null && bad "another private key opened the backup" || ok "and another private key does not"
is "which the Security check fails" "$(security | grep -cE '^failed .*Last key test: .*failed, .*did not open with the key given')" 1
follow "a backup opens with its private key, again" "### Testing a backup" 1
follow "restoring: the list" "### Restoring" 1 '/latest/d'
./setup.sh restore latest > "$WORK/out" 2>&1 < /dev/null && ok "restoring the latest run" || { bad "restoring"; tail -5 "$WORK/out"; }
unset BACKUP_KEY_FILE CONFIRM_RESTORE; for _ in $(seq 1 60); do ./setup.sh check > /dev/null 2>&1 && break; sleep 2; done
is "what came after the backup is gone" "$(sql 'SELECT count(*) FROM identity.user')" "$before"; signs_in "everyone from before signs in" $ME "$PW"
closed "under the new name the admin console is closed too"; opens_here "and opens on this computer"
setting KEYCLOAK_ADMIN_FROM "$(block "### Keycloak's admin console" 1 text | sed 's/^[^=]*=//')"
follow "the admin console for fixed addresses" "### Keycloak's admin console" 2
closed "it is closed to other addresses"; signs_in "sign-in is not" $ME "$PW"
setting KEYCLOAK_ADMIN_FROM "203.0.113.7,198.51.100.0/24"
./setup.sh keycloak > "$WORK/out" 2>&1 < /dev/null; is "a typing mistake is refused, and stops nothing" "$? $(grep -c "takes addresses" "$WORK/out")" "1 1"; signs_in "people sign in all the while" $ME "$PW"
setting KEYCLOAK_ADMIN_FROM 127.0.0.1; ./setup.sh keycloak > "$WORK/out" 2>&1 < /dev/null && ok "closed again" || { bad "closing it again"; tail -4 "$WORK/out"; }; opens_here "and it opens on this computer again"
./setup.sh check > "$WORK/out" 2>&1 < /dev/null; is "./setup.sh check finds nothing wrong" "$? $(grep -c FAIL "$WORK/out")" "0 0"

fi; if want 3; then
echo "3. The full installation"
HERE="${HERE:-$WORK/maverickbuilds/deploy/compose}"; [ -d "$HERE" ] && remove; cd "$WORK" && rm -rf maverickbuilds
follow "Step 2" "### Step 2 — Get the code" 1 "s#https://github.com/[^ ]+#$SRC#; s#^git checkout [^ ]+#git checkout -q $(git -C "$SRC" rev-parse HEAD)#"; cd "$HERE" || exit 1
follow "Step 3" "### Step 3 — Configure" 1
block "### Trying it on your own computer" 1 >> .env
# The guide says to run it again when a download breaks off.
(follow "Step 4" "### Step 4 — Start" 1) > "$WORK/step4" && cat "$WORK/step4" || { sleep 15; follow "Step 4, the second time" "### Step 4 — Start" 1; }
signed "./setup.sh pull checked every image's signature"
follow "Step 4: encrypting the backups" "### Step 4 — Start" 3
grep -qE '^AGE-SECRET-KEY-' "$WORK/out" && ok "it shows the backups' private key" || bad "Step 4 showed no private key"
follow "Step 5" "### Step 5 — Finish setting up sign-in" 1
export ADMIN_PASSWORD=$PW; follow "Step 6" "### Step 6 — Create the first administrator" 1 "s#you@example.com#$ME#"; unset ADMIN_PASSWORD
for _ in $(seq 1 60); do ./setup.sh check > /dev/null 2>&1 && break; sleep 2; done
follow "Step 7" "### Step 7 — Check" 1; signs_in "the administrator signs in" $ME "$PW"
closed "the admin console is closed to the network"; opens_here "and opens on this computer"
is "the tenant of Step 8" "$(api $ME "$PW" POST /api/admin/tenants '{"name":"Northwind Trading","getting_started":true,"join":true}' | cut -c1-3)" 200
follow "the optional services" "### Forecasting and the AI Advisor (optional)" 1
services() { api $ME "$PW" GET /api/services/status | python3 -c 'import json,sys; t=sys.stdin.read(); d=json.loads(t[t.index("{"):]); print(d["forecasting"]["state"], d["advisor"]["state"])' 2> /dev/null; }
for _ in $(seq 1 60); do [ "$(services)" = "running running" ] && break; sleep 5; done
is "forecasting and the AI Advisor run" "$(services)" "running running"
# An engine on another machine: the services' listener over HTTPS, for the addresses named only.
svc() { curl -sk -o /dev/null --max-time 10 -w '%{http_code}' --resolve "services.mavericks.localhost:443:127.0.0.1" -X POST "https://services.mavericks.localhost$1"; }
./setup.sh remote-engines services.mavericks.localhost 0.0.0.0/0 ::/0 > /dev/null 2>&1
for _ in $(seq 1 30); do [ "$(svc /v1/claim)" = 401 ] && break; sleep 2; done
is "an engine elsewhere reaches the services over HTTPS, and must sign in" "$(svc /v1/claim)" 401
./setup.sh remote-engines services.mavericks.localhost 203.0.113.7 > /dev/null 2>&1
for _ in $(seq 1 30); do [ "$(svc /v1/claim)" = 403 ] && break; sleep 2; done
is "and only from the addresses named" "$(svc /v1/claim)" 403
./setup.sh remote-engines off > /dev/null 2>&1
fi; if want 4; then
# From the release just before, because only what changed is started anew: from an
# older one everything is, and what breaks between two like releases stays hidden.
PUBLIC=https://github.com/Mavericka-SARL/maverick-builds-app.git
FROM="${FROM:-$(git ls-remote --tags "$PUBLIC" | sed -nE 's#.*refs/tags/(20[0-9.]+)$#\1#p' | sort -V | awk -v to="$(sed -n 's/^MAVERICKS_RELEASE=//p' "$SRC/deploy/compose/.env.example")" '$0 == to { print was; exit } { was = $0 }')}"
echo "4. Upgrading from $FROM"
HERE="${HERE:-$WORK/maverickbuilds/deploy/compose}"; [ -d "$HERE" ] && remove; cd "$WORK" && rm -rf maverickbuilds
git clone -q "$PUBLIC" maverickbuilds && cd maverickbuilds && git checkout -q "$FROM" && cd "$HERE" || { bad "the published $FROM"; exit 1; }
./setup.sh env > /dev/null 2>&1; setting CONSOLE_HOST mavericks.localhost; setting AUTH_HOST auth.mavericks.localhost; setting CADDY_CERTS local_certs; setting TEMPORARY_PASSWORDS true
docker compose pull -q > /dev/null 2>&1; docker compose up -d > "$WORK/out" 2>&1 && ./setup.sh keycloak >> "$WORK/out" 2>&1 && ADMIN_PASSWORD=$PW ./setup.sh admin $ME "Anna Berg" >> "$WORK/out" 2>&1 || { bad "installing $FROM"; tail -5 "$WORK/out"; exit 1; }
signs_in "signs in on $FROM" $ME "$PW"; was="$(value MAVERICKS_RELEASE)"; scoped="$(docker compose logs keycloak 2> /dev/null | grep -c full-scope-allowed)"
# An image of an older release, as an earlier upgrade leaves it: the upgrade removes it, and keeps $FROM's.
gw="$(docker compose config --images 2> /dev/null | grep /gateway:)"; old="$(sed -nE 's#^ *image: (.*/gateway):.*#\1#p' "$SRC/deploy/compose/docker-compose.release.yml" | head -1):2026.01.01"
docker tag "$gw" "$old" 2> /dev/null
follow "the guide's commands" "### Upgrading" 1 "s#^git fetch --tags#git fetch -q $SRC HEAD#; s#^git checkout .*#git checkout -q FETCH_HEAD#"
signed "the upgrade checked every image's signature"
since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
is "the images are the new release's" "$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -q gateway)" | sed 's/.*://')" "$(sed -n 's/^MAVERICKS_RELEASE=//p' .env.example)"
[ "$was" != "$(value MAVERICKS_RELEASE)" ] && ok "from $was to $(value MAVERICKS_RELEASE)" || bad "still on $was"
is "a backup was taken first" "$(./setup.sh restore 2> /dev/null < /dev/null | grep -cE '[0-9]{8}T[0-9]{6}Z')" 1
is "an older release's image is removed, $FROM's stay" "$(docker image ls -q "$old" | wc -l | tr -d ' ') $(docker image ls -q "$gw" | wc -l | tr -d ' ')" "0 1"
signs_in "signs in afterwards, with the same password" $ME "$PW"
rules() { docker compose exec -T proxy "$@" 2> /dev/null < /dev/null | python3 -c 'import json, sys; print(json.dumps(json.load(sys.stdin), sort_keys=True))'; }
is "the proxy runs with the new release's rules" "$(rules wget -qO- http://127.0.0.1:2019/config/ | cksum)" "$(rules caddy adapt --config /etc/caddy/Caddyfile | cksum)"
is "and adds a colleague" "$(api $ME "$PW" POST /api/admin/users '{"email":"carl@northwind.test","first_name":"Carl","last_name":"Lund","role":"developer"}' | grep -c temporary_password)" 1
if [ "$scoped" -gt 0 ]; then
  is "tokens no longer carry every role, as they did on $FROM" "$(docker compose logs --since "$since" keycloak 2> /dev/null | grep -c full-scope-allowed)" 0
else
  is "no token carries roles beyond its client's" "$(docker compose logs --since "$since" keycloak 2> /dev/null | grep -c full-scope-allowed)" 0
fi
if ! grep -q '^KEYCLOAK_ADMIN_FROM=127' .env; then
  is "an admin console that was open stays open, and the check warns" "$(admin /admin/master/console/) $(./setup.sh check 2> /dev/null < /dev/null | grep -c "warn  Keycloak's admin console answers everybody")" "200 1"
  setting KEYCLOAK_ADMIN_FROM "$(block "### Upgrading" 1 text | sed 's/^[^=]*=//')"; ./setup.sh keycloak > "$WORK/out" 2>&1 < /dev/null || { bad "closing it as the guide says"; tail -4 "$WORK/out"; }
fi
closed "closed as the guide says"; opens_here "and it opens on this computer"
# The upgrade brought the realm the kinds of event this release reads: a
# passkey removed is recorded (2026.12.28).
kinds="$(docker compose exec -T keycloak sh -c '/opt/keycloak/bin/kcadm.sh config credentials --server http://localhost:8080 --realm master \
  --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$KC_BOOTSTRAP_ADMIN_PASSWORD" > /dev/null 2>&1 && /opt/keycloak/bin/kcadm.sh get events/config -r mavericks' 2> /dev/null < /dev/null \
  | python3 -c 'import json, sys; c = json.load(sys.stdin); print(" ".join(t for t in ("REMOVE_CREDENTIAL", "UPDATE_CREDENTIAL") if t in c["enabledEventTypes"]))' 2> /dev/null)"
is "the realm records a passkey removed" "$kinds" "REMOVE_CREDENTIAL UPDATE_CREDENTIAL"
# A lost phone, the only administrator's: the guide's command on the server.
./setup.sh reset-two-step $ME > "$WORK/out" 2>&1 < /dev/null
is "a lost phone is reset on the server, and it is recorded" "$(grep -c '^  ok ' "$WORK/out") $(grep -c 'recorded: ' "$WORK/out")" "1 1"
# Sign-in attempts per address, on the sign-in form, on the pages after it,
# and their links, such as the e-mail check's "send the e-mail again" (last:
# this address waits a minute afterwards).
tries() { for i in $(seq 1 45); do case $((i % 3)) in
    1) page=authenticate; how="-X POST -d username=nobody -d password=wrong" ;;
    2) page=required-action; how="-X POST -d username=nobody -d password=wrong" ;;
    0) page=resend; how="" ;;
  esac
  url="https://$(value AUTH_HOST)/realms/mavericks/login-actions/${page/resend/required-action?execution=VERIFY_EMAIL}"
  printf '%s ' $page; curl -sk -o /dev/null --max-time 10 -w '%{http_code}\n' --resolve "$(value AUTH_HOST):443:127.0.0.1" $how "$url"; done; }
tries > "$WORK/tries"
n=$(grep -c '^authenticate 429$' "$WORK/tries"); is "sign-in attempts are limited per address" "$([ "$n" -ge 2 ] && echo yes || echo "$n refused")" yes
n=$(grep -c '^required-action 429$' "$WORK/tries"); is "and so are the pages after the sign-in form" "$([ "$n" -ge 2 ] && echo yes || echo "$n refused")" yes
n=$(grep -c '^resend 429$' "$WORK/tries"); is "and their links, such as sending the e-mail check again" "$([ "$n" -ge 2 ] && echo yes || echo "$n refused")" yes
fi
echo; [ $FAILED = 0 ] && echo "The guide is right." || echo "The guide, or what it installs, is wrong (above)."; exit $FAILED
