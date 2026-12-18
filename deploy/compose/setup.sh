#!/usr/bin/env bash
# Set up and check the Compose stack. docs/SELF_HOSTING.md walks through it.
#
#   ./setup.sh env                          create .env; generate every secret
#   ./setup.sh keycloak                     after `docker compose up -d`: the
#                                           provisioning account, the console's
#                                           address, sign-in hardening and
#                                           Keycloak's e-mail
#   ./setup.sh admin EMAIL "First Last"     the first platform administrator
#                                           (asks for a password, or reads
#                                           ADMIN_PASSWORD)
#   ./setup.sh connector                    optional: Claude and ChatGPT at
#                                           https://CONSOLE_HOST/mcp (their
#                                           clients in Keycloak, their secrets
#                                           in .env, the connector on)
#   ./setup.sh check                        is everything answering?
#   ./setup.sh backup-key                   encrypt the backups: makes a key
#                                           pair, shows the private key once
#   ./setup.sh restore [RUN|latest]         list the backup runs, or put one
#                                           back: every database it holds (asks
#                                           for the private key of an encrypted
#                                           run, or reads BACKUP_KEY_FILE)
#
# Every step but restore is safe to repeat. Run it on the server itself: it
# reaches the stack through the proxy on 127.0.0.1, with the real host names,
# so it works before DNS does and still exercises TLS and routing.
#
# Needs bash, curl, openssl and python3 (the Keycloak scripts use python3 to
# read JSON), and the docker compose plugin.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
ENV_FILE="$HERE/.env"
cd "$HERE"

log() { echo "==> $*" >&2; }
die() { echo "error: $*" >&2; exit 1; }

# The value of KEY in .env, as Compose reads it: everything after the first
# "=", with one pair of surrounding quotes removed.
env_get() {
  [ -f "$ENV_FILE" ] || return 0
  local v
  v="$(sed -n "s/^$1=//p" "$ENV_FILE" | tail -1)"
  v="${v%\"}"; v="${v#\"}"; v="${v%\'}"; v="${v#\'}"
  printf '%s' "$v"
}

# Replace KEY's line in .env, or append one. awk rather than sed -i, which
# differs between GNU and BSD.
env_set() {
  local tmp
  tmp="$(mktemp "$ENV_FILE.XXXXXX")"
  awk -v k="$1" -v v="$2" '
    BEGIN { done = 0 }
    index($0, k "=") == 1 { print k "=" v; done = 1; next }
    { print }
    END { if (!done) print k "=" v }' "$ENV_FILE" > "$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$ENV_FILE"
}

need_env() {
  [ -f "$ENV_FILE" ] || die ".env not found — run ./setup.sh env first"
}

# Both host names set, bare, and not the documentation's examples: a stack
# started with mavericks.example.com gets no certificate, and its sign-in
# service keeps that name until ./setup.sh keycloak is run again.
need_hosts() {
  local key host
  for key in CONSOLE_HOST AUTH_HOST; do
    host="$(env_get "$key")"
    [ -n "$host" ] || die "$key is empty — set CONSOLE_HOST and AUTH_HOST in .env (docs/SELF_HOSTING.md, Step 3)"
    case "$host" in
      *://*|*/*) die "$key is a host name, without https:// or a path: $host" ;;
      example.com|*.example.com|example.org|*.example.org|example.net|*.example.net)
        die "$key is still the example ($host) — set your own host names in .env, then docker compose up -d" ;;
    esac
  done
}

# curl through the local proxy, with the real host name in the URL, the SNI
# and the Host header. A certificate from Caddy's local CA is not trusted
# here, so it is not verified in that mode.
proxy_curl_opts() {
  local opts=""
  for host in "$(env_get CONSOLE_HOST)" "$(env_get AUTH_HOST)"; do
    opts="$opts --resolve ${host}:443:127.0.0.1"
  done
  [ "$(env_get CADDY_CERTS)" = "local_certs" ] && opts="$opts -k"
  printf '%s' "${SETUP_CURL_OPTS:-$opts}"
}

cmd_env() {
  if [ -f "$ENV_FILE" ]; then
    log ".env exists; filling in only the secrets that are still empty"
  else
    cp "$HERE/.env.example" "$ENV_FILE"
    chmod 600 "$ENV_FILE"
    log "created .env from .env.example"
  fi
  # Hex: safe inside a connection URL and in every config syntax involved.
  local key
  for key in POSTGRES_PASSWORD KEYCLOAK_ADMIN_PASSWORD MINIO_ROOT_PASSWORD \
             INTEGRATION_CRED_KEY SECRETS_ENCRYPTION_KEY TOKEN_HASH_KEY; do
    if [ -z "$(env_get "$key")" ]; then
      env_set "$key" "$(openssl rand -hex 32)"
      log "generated $key"
    fi
  done
  if [ -z "$(env_get BACKUP_S3_SECRET_KEY)" ] \
     && [ "$(env_get BACKUP_S3_URL)" = "http://minio:9000" ]; then
    env_set BACKUP_S3_SECRET_KEY "$(env_get MINIO_ROOT_PASSWORD)"
    log "backups go to this stack's own object storage"
  fi
  cat >&2 <<EOF

Next:
  1. Edit $ENV_FILE: CONSOLE_HOST, AUTH_HOST and the SMTP_* lines at least,
     before the first start. To try it on this computer alone:
     mavericks.localhost, auth.mavericks.localhost and CADDY_CERTS=local_certs.
  2. Save a copy of it in a password manager — backups are useless without it.
  3. docker compose up -d --build
  4. ./setup.sh keycloak
EOF
}

cmd_keycloak() {
  need_env
  need_hosts
  local auth_host console_host curl_opts url secret
  auth_host="$(env_get AUTH_HOST)"
  console_host="$(env_get CONSOLE_HOST)"
  curl_opts="$(proxy_curl_opts)"
  url="https://${auth_host}"

  log "waiting for Keycloak at ${url}"
  local i rc tls=0
  for i in $(seq 1 60); do
    rc=0
    # shellcheck disable=SC2086
    curl -sf $curl_opts -o /dev/null "${url}/realms/mavericks/.well-known/openid-configuration" || rc=$?
    [ "$rc" = 0 ] && break
    # 35 and 60: the proxy answers but has no certificate for the name. Once
    # Keycloak itself is up, waiting longer rarely helps: say why now.
    if [ "$rc" = 35 ] || [ "$rc" = 60 ]; then tls=$((tls + 1)); else tls=0; fi
    if [ "$tls" -ge 24 ] && docker compose ps keycloak 2>/dev/null | grep -q '(healthy)'; then
      die "the proxy has no certificate for ${auth_host} after 2 minutes. With Let's Encrypt (CADDY_CERTS empty) both names must resolve to this server and ports 80 and 443 be open — 'docker compose logs proxy' says what failed. On a private network or for a trial, set CADDY_CERTS=local_certs in .env and run docker compose up -d"
    fi
    [ "$i" = 60 ] && die "Keycloak did not answer at ${url} within 5 minutes — see 'docker compose logs keycloak proxy'"
    sleep 5
  done

  log "the console's address (${console_host}) on its sign-in client"
  KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
    CURL_OPTS="$curl_opts" CONSOLE_HOST="$console_host" bash "$ROOT/scripts/keycloak-console-client.sh"

  log "provisioning service account"
  secret="$(KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
    CURL_OPTS="$curl_opts" bash "$ROOT/scripts/keycloak-provisioning-setup.sh")"
  [ -n "$secret" ] || die "the provisioning script returned no client secret"
  env_set KEYCLOAK_ADMIN_CLIENT_SECRET "$secret"
  log "stored KEYCLOAK_ADMIN_CLIENT_SECRET in .env"

  log "enabling brute-force protection on the master realm"
  KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
    CURL_OPTS="$curl_opts" bash "$ROOT/scripts/keycloak-master-hardening.sh"

  log "password policy, two-step sign-in and sign-in records"
  KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
    CURL_OPTS="$curl_opts" bash "$ROOT/scripts/keycloak-realm-hardening.sh"

  log "the invitation mail's words (email theme and account attributes)"
  KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
    CURL_OPTS="$curl_opts" bash "$ROOT/scripts/keycloak-invitation-mail.sh"

  if [ -n "$(env_get SMTP_HOST)" ]; then
    log "configuring Keycloak's e-mail (invitations, password resets)"
    KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
      CURL_OPTS="$curl_opts" \
      SMTP_HOST="$(env_get SMTP_HOST)" SMTP_PORT="$(env_get SMTP_PORT)" \
      SMTP_USER="$(env_get SMTP_USERNAME)" SMTP_PASSWORD="$(env_get SMTP_PASSWORD)" \
      SMTP_FROM="$(env_get SMTP_FROM)" SMTP_FROM_NAME="${SMTP_FROM_NAME:-maverickbuilds.app}" \
      SMTP_TEST_TO="${SMTP_TEST_TO:-}" \
      bash "$ROOT/scripts/keycloak-smtp-setup.sh"
  elif [ "$(env_get TEMPORARY_PASSWORDS)" = "true" ]; then
    log "SMTP_HOST is empty: new users get a temporary password to hand over (TEMPORARY_PASSWORDS)"
  else
    log "SMTP_HOST is empty: Keycloak cannot send invitations, so the console cannot add users yet" \
      "(set the SMTP_* lines, or TEMPORARY_PASSWORDS=true)"
  fi

  if [ -n "$(env_get GOOGLE_CLIENT_ID)" ]; then
    log "offering Sign in with Google"
    KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
      CURL_OPTS="$curl_opts" \
      GOOGLE_CLIENT_ID="$(env_get GOOGLE_CLIENT_ID)" GOOGLE_CLIENT_SECRET="$(env_get GOOGLE_CLIENT_SECRET)" \
      bash "$ROOT/scripts/keycloak-google-setup.sh"
  fi

  log "restarting the gateway with the new secret"
  docker compose up -d gateway
  log "done — next: ./setup.sh admin you@example.com \"Your Name\" (sign in at https://${console_host})"
}

cmd_admin() {
  need_env
  need_hosts
  local email="${1:-}" name="${2:-Platform Administrator}" password="${ADMIN_PASSWORD:-}"
  [ -n "$email" ] || die "usage: ./setup.sh admin EMAIL \"First Last\""
  if [ -z "$password" ]; then
    local again
    read -r -s -p "Password for ${email}: " password; echo >&2
    read -r -s -p "Again: " again; echo >&2
    [ "$password" = "$again" ] || die "the passwords differ"
  fi
  [ "${#password}" -ge 12 ] || die "use at least 12 characters"

  KEYCLOAK_URL="https://$(env_get AUTH_HOST)" \
  KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
  CURL_OPTS="$(proxy_curl_opts)" \
  ADMIN_EMAIL="$email" ADMIN_PASSWORD="$password" ADMIN_NAME="$name" \
  PSQL="docker compose exec -T postgres psql -q -v ON_ERROR_STOP=1 -U mavericks -d mavericks" \
    bash "$ROOT/scripts/bootstrap-platform-admin.sh"
  log "sign in at https://$(env_get CONSOLE_HOST) as ${email}, then Applications › New tenant:"
  log "name your organisation; it gets the Getting started application, and you every role in it"
}

# The Claude and ChatGPT connector (docs/SELF_HOSTING.md, "Claude and
# ChatGPT"). The gateway image registers the two hosts' clients in Keycloak
# (connector-clients: cmd/connector-clients, run from the image so no Go is
# needed here), signing in as Keycloak's administrator; their secrets go to
# .env, where the gateway shows them to signed-in people for their chat
# app's connector settings. Safe to repeat: the clients are updated, their
# secrets kept.
cmd_connector() {
  need_env
  need_hosts
  [ -n "$(env_get KEYCLOAK_ADMIN_CLIENT_SECRET)" ] || die "sign-in is not set up yet — run ./setup.sh keycloak first"
  local console_host line curl_opts metadata i name out pid
  console_host="$(env_get CONSOLE_HOST)"
  curl_opts="$(proxy_curl_opts)"

  log "registering the Claude and ChatGPT clients in Keycloak"
  # A gateway image from before connector-clients ignores the word and
  # starts a gateway, which never exits: wait three minutes at most (the
  # registration itself gives up after two), then say why.
  name="mavericks-connector-clients-$$"
  out="$(mktemp)"
  KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" docker compose run --rm --no-deps -T --name "$name" \
      -e KEYCLOAK_ADMIN=admin -e KEYCLOAK_ADMIN_PASSWORD \
      gateway connector-clients -keycloak http://keycloak:8080 \
      -resource "https://${console_host}/mcp" -secrets-env > "$out" &
  pid=$!
  for i in $(seq 1 90); do
    kill -0 "$pid" 2>/dev/null || break
    sleep 2
  done
  if kill -0 "$pid" 2>/dev/null; then
    docker rm -f "$name" >/dev/null 2>&1 || true
    wait "$pid" 2>/dev/null || true
    rm -f "$out"
    die "the gateway image has no 'connector-clients' (it started a gateway instead): upgrade to a newer release first (docs/SELF_HOSTING.md, Upgrading)"
  fi
  if ! wait "$pid"; then
    rm -f "$out"
    die "registering the connector's clients failed (above)"
  fi
  line="$(cat "$out")"
  rm -f "$out"
  case "$line" in
    MCP_CLIENT_SECRETS=*=*) ;;
    *) die "the gateway image printed no client secrets — is it a release with 'connector-clients'?" ;;
  esac
  env_set MCP_CLIENT_SECRETS "${line#MCP_CLIENT_SECRETS=}"
  env_set MCP_ENABLED true
  log "stored MCP_CLIENT_SECRETS and MCP_ENABLED=true in .env"

  log "restarting the gateway with the connector on"
  docker compose up -d gateway
  for i in $(seq 1 30); do
    # shellcheck disable=SC2086
    metadata="$(curl -sf $curl_opts --max-time 5 "https://${console_host}/.well-known/oauth-protected-resource/mcp" || true)"
    case "$metadata" in *"https://${console_host}/mcp"*) break ;; esac
    [ "$i" = 30 ] && die "the connector did not answer at https://${console_host}/.well-known/oauth-protected-resource/mcp within a minute — see 'docker compose logs gateway proxy'"
    sleep 2
  done
  cat >&2 <<EOF

The connector answers at https://${console_host}/mcp.

Each person adds it in their chat app once, and signs in there with their own
account:
  - Claude: Settings › Connectors › Add custom connector; the URL above, and
    under Advanced settings the claude-connector client id and secret.
  - ChatGPT: Settings › Apps & Connectors (developer mode) › Create; the URL
    above, OAuth, and the chatgpt-connector client id and secret.
The console shows both, with the URL, under the account menu's
"Connect ChatGPT or Claude". Claude and ChatGPT reach this server from the
internet: the connector works only where both host names do.
EOF
}

cmd_check() {
  need_env
  need_hosts
  local curl_opts console auth failed=0
  curl_opts="$(proxy_curl_opts)"
  console="https://$(env_get CONSOLE_HOST)"
  auth="https://$(env_get AUTH_HOST)"

  check() { # description, expected HTTP status, URL
    local code
    # shellcheck disable=SC2086
    code="$(curl -s $curl_opts -o /dev/null -w '%{http_code}' --max-time 15 "$3" || true)"
    if [ "$code" = "$2" ]; then
      printf '  ok    %s\n' "$1"
    else
      printf '  FAIL  %s (%s answered %s, expected %s)\n' "$1" "$3" "${code:-nothing}" "$2"
      failed=1
    fi
  }
  hsts() { # description, host, path
    local value
    if [[ "$2" == localhost || "$2" == *.localhost ]]; then
      printf '  ok    %s: no HSTS header on a localhost trial\n' "$1"
      return
    fi
    # shellcheck disable=SC2086
    value="$(curl -s $curl_opts -o /dev/null -D - --max-time 15 "https://$2$3" | tr -d '\r' \
      | sed -nE 's/^[Ss]trict-[Tt]ransport-[Ss]ecurity: *//p' || true)"
    if [ -n "$value" ]; then
      printf '  ok    %s: HSTS header present (%s)\n' "$1" "$value"
    else
      printf '  FAIL  %s: no HSTS header from https://%s (see deploy/compose/Caddyfile)\n' "$1" "$2"
      failed=1
    fi
  }
  echo "Through the proxy:"
  check "console"                             200 "$console/"
  check "gateway (refuses an anonymous call)" 401 "$console/api/me"
  check "sign-in service"                     200 "$auth/realms/mavericks/.well-known/openid-configuration"
  hsts "console" "$(env_get CONSOLE_HOST)" /
  hsts "sign-in service" "$(env_get AUTH_HOST)" /realms/mavericks/.well-known/openid-configuration

  echo "Configuration:"
  if [ -n "$(env_get KEYCLOAK_ADMIN_CLIENT_SECRET)" ]; then
    echo "  ok    user provisioning configured"
  else
    echo "  FAIL  KEYCLOAK_ADMIN_CLIENT_SECRET is empty — run ./setup.sh keycloak"; failed=1
  fi
  if [ -n "$(env_get SMTP_HOST)" ]; then
    echo "  ok    e-mail relay set ($(env_get SMTP_HOST))"
  elif [ "$(env_get TEMPORARY_PASSWORDS)" = "true" ]; then
    echo "  ok    no e-mail relay: new users get a temporary password (TEMPORARY_PASSWORDS); nothing is e-mailed"
  else
    echo "  FAIL  SMTP_HOST is empty — the console cannot invite users (set SMTP_* or TEMPORARY_PASSWORDS=true)"; failed=1
  fi

  if [ "$(env_get MCP_ENABLED)" = "true" ]; then
    check "Claude and ChatGPT connector (refuses an anonymous call)" 401 "$console/mcp"
  fi

  echo "Backups:"
  if [ -n "$(env_get BACKUP_AGE_RECIPIENT)" ]; then
    echo "  ok    encrypted: only your private key opens them"
  else
    echo "  warn  not encrypted: whoever can read the bucket can read them — run ./setup.sh backup-key"
  fi
  local listing
  listing="$(docker compose exec -T backup sh -c \
    'mc alias set b "$MINIO_URL" "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD" >/dev/null && mc ls "b/$BACKUP_BUCKET/pg/"' 2>/dev/null || true)"
  if [ -n "$listing" ]; then
    echo "$listing" | tail -3 | sed 's/^/  ok    /'
  else
    echo "  none yet — the first runs at $(env_get BACKUP_HOUR):00 UTC; take one now with:"
    echo "        docker compose exec backup backup-schedule.sh now"
  fi

  [ "$failed" = 0 ] || exit 1
}

# Object names under pg/ in the backup bucket, one per line.
backup_objects() {
  docker compose exec -T backup sh -c \
    'mc alias set b "$MINIO_URL" "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD" >/dev/null && mc ls --json "b/$BACKUP_BUCKET/pg/"' </dev/null \
    | python3 -c 'import sys, json; [print(json.loads(l)["key"]) for l in sys.stdin if l.strip()]'
}

# A key pair for encrypting backups. The public key goes into .env; the private
# one is shown once and kept nowhere on this server.
cmd_backup_key() {
  need_env
  local current pair public private
  current="$(env_get BACKUP_AGE_RECIPIENT)"
  if [ -n "$current" ] && [ "${1:-}" != "--replace" ]; then
    die "backups are already encrypted, to ${current:0:24}... './setup.sh backup-key --replace' makes a new pair; keep the old private key as long as you keep backups made with it"
  fi
  pair="$(docker compose run --rm --no-deps -T --entrypoint age-keygen backup 2>/dev/null)" \
    || die "the backup image could not make a key — get this release's image first: docker compose pull backup (or docker compose build backup)"
  public="$(printf '%s\n' "$pair" | tr -d '\r' | sed -n 's/^# public key: //p')"
  private="$(printf '%s\n' "$pair" | tr -d '\r' | sed -n '/^AGE-SECRET-KEY-/p')"
  if [[ "$public" != age1* || -z "$private" ]]; then die "the backup image returned no key"; fi
  env_set BACKUP_AGE_RECIPIENT "$public"
  if [ -n "$(docker compose ps -q backup 2>/dev/null)" ]; then
    docker compose up -d --no-deps backup >&2
  fi
  log "backups are encrypted from the next run on (BACKUP_AGE_RECIPIENT in .env)"
  cat >&2 <<EOF

This is the private key. It is shown only now and is not stored on this server.
Put it in your password manager: without it nobody can restore these backups.

EOF
  printf '%s\n' "$private"
}

# Runs commands in the backup container with the private key in a file in
# memory, which is removed when they end. The key goes in on standard input, so
# it is in no command line, no environment and on no disk.
with_backup_key() { # private key, commands, docker options...
  local key="$1" commands="$2"
  shift 2
  printf '%s\n' "$key" | docker compose exec -T "$@" backup sh -c '
    umask 077
    export BACKUP_AGE_IDENTITY_FILE="/dev/shm/restore-key.$$"
    trap "rm -f $BACKUP_AGE_IDENTITY_FILE" EXIT
    trap "exit 1" INT TERM
    cat > "$BACKUP_AGE_IDENTITY_FILE"
    '"$commands"
}

# A run is one pass of pg-backup.sh: every database it dumped carries the same
# timestamp, so restoring a run restores the platform, its tenants and the
# sign-in accounts as they were at the same moment.
cmd_restore() {
  need_env
  local run="${1:-}" objects runs files f db answer encrypted key="" restore
  objects="$(backup_objects)"
  runs="$(echo "$objects" | sed -nE 's/^backup-.+-([0-9]{8}T[0-9]{6}Z)\.dump(\.age)?$/\1/p' | sort -u)"
  [ -n "$runs" ] || die "no backups found — see 'docker compose logs backup'"
  if [ -z "$run" ]; then
    echo "Backup runs (UTC), oldest first:"
    echo "$runs" | sed 's/^/  /'
    echo "Restore one with: ./setup.sh restore <run>   (or: ./setup.sh restore latest)"
    return
  fi
  [ "$run" = "latest" ] && run="$(echo "$runs" | tail -1)"
  files="$(echo "$objects" | grep -E -- "-${run}\.dump(\.age)?$" || true)"
  [ -n "$files" ] || die "no backup run ${run}"

  encrypted="$(echo "$files" | grep -E '\.age$' | head -1 || true)"
  if [ -n "$encrypted" ]; then
    if [ -n "${BACKUP_KEY_FILE:-}" ]; then
      key="$(sed -n '/^AGE-SECRET-KEY-/p' "$BACKUP_KEY_FILE")" || die "cannot read ${BACKUP_KEY_FILE}"
    else
      read -r -s -p "This run is encrypted. Paste its private key (AGE-SECRET-KEY-...): " key
      echo >&2
    fi
    # Tried on one dump before anything is stopped or replaced.
    with_backup_key "$key" '
      mc alias set b "$MINIO_URL" "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD" >/dev/null
      [ "$(mc cat "b/$BACKUP_BUCKET/pg/$OBJECT" | age -d -i "$BACKUP_AGE_IDENTITY_FILE" 2>/dev/null | head -c 5)" = PGDMP ]' \
      -e OBJECT="$encrypted" 2>/dev/null || die "this private key does not open ${encrypted} — nothing was changed"
  fi

  echo "This replaces the current data with the backup run ${run}:" >&2
  echo "$files" | sed 's/^/  /' >&2
  echo "Everything written since then is lost. The console is offline meanwhile." >&2
  if [ "${CONFIRM_RESTORE:-}" != "yes" ]; then
    read -r -p "Type RESTORE to continue: " answer
    [ "$answer" = "RESTORE" ] || die "nothing was changed"
  fi

  restore='RESTORE_DATABASE_URL="$(echo "$DATABASE_URL" | sed -E "s#(://[^/]+)/[^?]*#\1/$DB#")" pg-restore.sh "$OBJECT"'
  log "stopping everything that writes to the databases"
  docker compose stop proxy gateway integration keycloak
  for f in $files; do
    db="${f%.age}"; db="${db#backup-}"; db="${db%-${run}.dump}"
    log "restoring ${db}"
    with_backup_key "$key" "$restore" -e CONFIRM_RESTORE=yes -e OBJECT="$f" -e DB="$db"
  done
  log "starting the stack again"
  docker compose up -d
  log "restored ${run}; run ./setup.sh check"
}

case "${1:-}" in
  env)      cmd_env ;;
  keycloak) cmd_keycloak ;;
  admin)    shift; cmd_admin "$@" ;;
  connector) cmd_connector ;;
  check)    cmd_check ;;
  backup-key) shift; cmd_backup_key "$@" ;;
  restore)  shift; cmd_restore "$@" ;;
  *)        sed -n '2,29p' "$HERE/setup.sh" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
