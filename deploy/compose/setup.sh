#!/usr/bin/env bash
# Set up and check the Compose stack. docs/SELF_HOSTING.md walks through it.
#
#   ./setup.sh install                      start here: choose the simple setup
#                                           or the full installation
#   ./setup.sh simple                       the simple setup: a few questions,
#                                           then everything below up to `check`
#   ./setup.sh upgrade                      after checking out a newer release:
#                                           a backup, then every step to it
#
# The full installation, step by step:
#
#   ./setup.sh env                          create .env; generate every secret
#   ./setup.sh pull                         download the release's images and
#                                           check each one's signature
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
#   ./setup.sh services [forecasting] [pretrained] [gpu] [custom-code] [advisor]
#                                           optional: which of forecasting, its
#                                           pretrained engine (gpu: on the
#                                           machine's NVIDIA GPU), custom code
#                                           and the AI Advisor run (none: no
#                                           one); their tokens in .env
#   ./setup.sh remote-engines HOST ADDRESS... | off
#                                           an engine on another machine reaches
#                                           the services at https://HOST, from
#                                           those addresses only
#   ./setup.sh check                        is everything answering?
#   ./setup.sh backup-key                   encrypt the backups: makes a key
#                                           pair, shows the private key once
#   ./setup.sh restore [RUN|latest]         list the backup runs, or put one
#                                           back: every database it holds (asks
#                                           for the private key of an encrypted
#                                           run, or reads BACKUP_KEY_FILE)
#   ./setup.sh backup-test [RUN|latest]     prove that a backup run opens with
#                                           its private key: reads every dump
#                                           through and changes nothing (asks
#                                           for the key, or reads BACKUP_KEY_FILE)
#   ./setup.sh new-key NAME [--done]        change SECRETS_ENCRYPTION_KEY or
#                                           INTEGRATION_CRED_KEY: the old one is
#                                           kept as NAME_PREVIOUS until --done
#   ./setup.sh reset-two-step EMAIL         a lost phone, when no administrator
#                                           can reset it in the console: removes
#                                           the account's authenticator apps
#                                           and passkeys, lifts any lock
#
# Every step but restore and new-key is safe to repeat. Run it on the server itself: it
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
# "=". In quotes, what is between them; without, up to a comment (a space and
# a #) and without the spaces around it.
env_get() {
  [ -f "$ENV_FILE" ] || return 0
  local v
  v="$(sed -n "s/^$1=//p" "$ENV_FILE" | tail -1)"
  v="${v#"${v%%[![:space:]]*}"}"
  case "$v" in
    \"*) v="${v#\"}"; v="${v%%\"*}" ;;
    \'*) v="${v#\'}"; v="${v%%\'*}" ;;
    \#*) v="" ;;
    *)   v="${v%%[[:space:]]#*}"; v="${v%"${v##*[![:space:]]}"}" ;;
  esac
  printf '%s' "$v"
}

# Compose reads $NAME in a value as another setting, and drops it when there is
# none: a relay password with a $ arrives shortened, and only the mail fails.
warn_dollar() {
  local key
  for key in $(sed -n "s/^\([A-Z0-9_]*\)=[^'].*[$].*/\1/p; s/^\([A-Z0-9_]*\)=[$].*/\1/p" "$ENV_FILE" | sort -u); do
    log "warning: $key in .env has a \$ in it. Put the value in single quotes ($key='...'), or Compose drops the part after it"
  done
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

# The same for Keycloak's admin API: through the entrance the proxy keeps for
# the server itself on its loopback address, because KEYCLOAK_ADMIN_FROM closes
# the public one.
admin_curl_opts() {
  if [ -n "${SETUP_CURL_OPTS:-}" ]; then printf '%s' "$SETUP_CURL_OPTS"; return; fi
  local auth opts
  auth="$(env_get AUTH_HOST)"
  opts="--connect-to ${auth}:443:127.0.0.1:18443"
  [ "$(env_get CADDY_CERTS)" = "local_certs" ] && opts="$opts -k"
  printf '%s' "$opts"
}

# Who may open Keycloak's admin console (KEYCLOAK_ADMIN_FROM). 127.0.0.1 alone:
# the server itself, at LOCAL_ADMIN. A value that is not an address would stop
# the proxy, and everything behind it, so it is refused before it gets there.
LOCAL_ADMIN=https://localhost:18443
# The signature checker ./setup.sh check runs (Sigstore's own image).
# The checker itself is fixed by digest, so the image that checks ours cannot
# be swapped under its name either.
COSIGN_IMAGE="ghcr.io/sigstore/cosign/cosign:v2.4.1@sha256:b03690aa52bfe94054187142fba24dc54137650682810633901767d8a3e15b31"
SIGNER='https://github.com/Mavericka-SARL/maverick-builds-app/.github/workflows/ci.yml@refs/tags/'

admin_is_local() { [ "$(env_get KEYCLOAK_ADMIN_FROM)" = 127.0.0.1 ]; }
need_admin_from() {
  local bad
  bad="$(python3 -c '
import ipaddress, sys
for a in sys.argv[1].split():
    try: ipaddress.ip_network(a, strict=False)
    except ValueError: print(a); break' "$(env_get KEYCLOAK_ADMIN_FROM)")"
  [ -z "$bad" ] || die "KEYCLOAK_ADMIN_FROM in .env takes addresses and networks separated by spaces, e.g. 203.0.113.7 198.51.100.0/24, not: ${bad}"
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
  # Until 2026.12.23 this stack's object storage was MinIO, at minio:9000;
  # since then it is Versity S3 Gateway, the service storage
  # (./setup.sh upgrade moves MinIO's data across).
  if [ "$(env_get BACKUP_S3_URL)" = "http://minio:9000" ]; then
    env_set BACKUP_S3_URL "http://storage:9000"
    log "backups go to this stack's new object storage, storage:9000"
  fi
  if [ -z "$(env_get BACKUP_S3_SECRET_KEY)" ] \
     && [ "$(env_get BACKUP_S3_URL)" = "http://storage:9000" ]; then
    env_set BACKUP_S3_SECRET_KEY "$(env_get MINIO_ROOT_PASSWORD)"
    log "backups go to this stack's own object storage"
  fi
  cat >&2 <<EOF

Next:
  1. Edit $ENV_FILE: CONSOLE_HOST, AUTH_HOST and the SMTP_* lines at least,
     before the first start. To try it on this computer alone:
     mavericks.localhost, auth.mavericks.localhost, CADDY_CERTS=local_certs and
     TEMPORARY_PASSWORDS=true.
  2. Save a copy of it in a password manager — backups are useless without it.
  3. ./setup.sh pull && docker compose up -d
  4. ./setup.sh backup-key, which encrypts the backups. It shows their private
     key once: put that in the password manager too.
  5. ./setup.sh keycloak
  6. ./setup.sh admin you@example.com "Your Name"
  7. ./setup.sh check
EOF
}

# ── The simple setup ────────────────────────────────────────────────────────
# One question after another, then every step of the full installation that a
# first use needs. It leaves out what matters once other people rely on the
# platform (docs/SELF_HOSTING.md, "From simple to full"): e-mail, backups kept
# elsewhere and encrypted, two-step sign-in. What costs nobody anything stays:
# HTTPS, random secrets, the password rules, a closed Keycloak admin console.

# ask VARIABLE "Question" "default": the environment's value when it is set
# (for an installation without a terminal), else the answer.
ask() {
  local answer="${!1:-}"
  if [ -z "$answer" ]; then
    [ -t 0 ] || die "there is no terminal to ask in: set $1 ($2)"
    if [ -n "${3:-}" ]; then read -r -p "$2 [$3]: " answer; else read -r -p "$2: " answer; fi
    answer="${answer:-${3:-}}"
  fi
  printf -v "$1" '%s' "$answer"
}

# offer_update_check: whether the gateway may ask GitHub once a day for the
# newest release (UPDATE_CHECK, off until chosen). Asked at a terminal; an
# installation without one keeps it off unless UPDATE_CHECK is set.
offer_update_check() {
  if [ -z "${UPDATE_CHECK:-}" ] && [ -t 0 ]; then
    cat >&2 <<'EOF'

Should the platform look once a day whether a newer release is out? It asks
GitHub, which sees only this server's address. The Security check then says
when a release with security fixes is waiting, and platform administrators see
a red banner until it is installed. UPDATE_CHECK in .env changes it later.
EOF
    ask UPDATE_CHECK "y or n" y
  fi
  case "${UPDATE_CHECK:-}" in y|Y|yes|true) UPDATE_CHECK=true ;; *) UPDATE_CHECK=false ;; esac
}

need_machine() {
  local tool version memory port where
  for tool in docker curl openssl python3; do
    command -v "$tool" > /dev/null 2>&1 || die "$tool is missing (docs/SELF_HOSTING.md, Requirements)"
  done
  if ! docker info > /dev/null 2>&1; then
    case "$(docker info 2>&1 || true)" in
      *ermission\ denied*) die "your user may not use Docker. Run: sudo usermod -aG docker \$USER   then log out, log in again, and repeat this command" ;;
    esac
    if [ "$(uname -s)" = Linux ] && ! grep -qi microsoft /proc/version 2> /dev/null; then
      die "Docker does not answer. Start it: sudo systemctl start docker"
    fi
    die "Docker does not answer. Open Docker Desktop, wait until it says it is running, and repeat this command"
  fi
  version="$(docker compose version --short 2> /dev/null | sed 's/^v//')"
  [ -n "$version" ] || die "the Docker Compose plugin is missing: 'docker compose version' must answer"
  if [ "$(printf '%s\n2.24\n' "$version" | sort -t. -k1,1n -k2,2n | head -1)" != "2.24" ]; then
    die "Docker Compose $version is too old: 2.24 or later is needed"
  fi
  # A second copy of the code shares the first one's containers and volumes (the
  # project is called mavericks in both): new secrets here would lock the
  # platform out of the database that is already there.
  if [ ! -f "$ENV_FILE" ] && [ -n "$(docker volume ls -q --filter name='^mavericks_postgres')" ]; then
    where="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}' \
      "$(docker ps -aq --filter label=com.docker.compose.project=mavericks | head -1)" 2> /dev/null || true)"
    die "this machine has an installation already${where:+, set up in $where}. Use that folder. If its .env is lost, restore .env from your password manager: new secrets cannot open the database that is there"
  fi
  memory="$(docker info --format '{{.MemTotal}}' 2> /dev/null || echo 0)"
  if [ "${memory:-0}" -gt 0 ] && [ "$memory" -lt 3700000000 ]; then
    log "warning: Docker has $((memory / 1000000)) MB of memory, and the platform needs 4 GB (Docker Desktop: Settings › Resources)"
  fi
  if [ -z "$(docker compose ps -q proxy 2> /dev/null)" ]; then
    for port in 80 443 18443; do
      if (exec 3<> "/dev/tcp/127.0.0.1/$port") 2> /dev/null; then
        die "port $port is in use by another program on this machine. Stop it first: the platform needs 80, 443 and, on this machine only, 18443"
      fi
    done
  fi
}

cmd_install() {
  if [ -n "$(env_get CONSOLE_HOST)" ]; then
    die "this folder is set up already, for https://$(env_get CONSOLE_HOST). Check it with ./setup.sh check; to change it, see docs/SELF_HOSTING.md, Changing settings"
  fi
  cat >&2 <<'EOF'
How do you want to install the platform?

  1  Simple   One command and a few questions, ready in minutes. To try it, or
              for a small team on one server. People get their first password
              from you, and backups stay on this machine, encrypted.
  2  Full     Step by step, for a company that relies on it: e-mail
              invitations, encrypted backups kept elsewhere, two-step sign-in
              and a security checklist. Under an hour.

You can start with 1 and add the rest later; nothing is installed twice.
EOF
  ask INSTALL_KIND "1 or 2" 1
  case "$INSTALL_KIND" in
    1|simple) cmd_simple ;;
    2|full)
      offer_update_check
      cmd_env
      env_set UPDATE_CHECK "$UPDATE_CHECK"
      log "the steps in full: docs/SELF_HOSTING.md, \"Full installation\", from Step 3 on" ;;
    *) die "answer 1 or 2" ;;
  esac
}

cmd_simple() {
  local console auth certs where again
  need_machine

  console="$(env_get CONSOLE_HOST)"
  if [ -n "$console" ]; then
    auth="$(env_get AUTH_HOST)"; certs="$(env_get CADDY_CERTS)"
    log "going on with the host names in .env: $console and $auth"
  else
    cat >&2 <<'EOF'

Where will people open it?

  1  Only on this computer
  2  From other computers, under a name of your own (two DNS names that point here)
EOF
    ask INSTALL_WHERE "1 or 2" 1
    where="$INSTALL_WHERE"
    case "$where" in
      1|computer)
        console=mavericks.localhost; auth=auth.mavericks.localhost; certs=local_certs ;;
      2|server)
        ask CONSOLE_HOST "Name of the console, e.g. planning.yourcompany.com" ""
        console="$CONSOLE_HOST"
        ask AUTH_HOST "Name of the sign-in page" "auth.$console"
        auth="$AUTH_HOST"
        ask INSTALL_PUBLIC "Can the internet reach this server on ports 80 and 443? y or n" y
        case "$INSTALL_PUBLIC" in
          y|Y|yes) certs="" ;;
          n|N|no)  certs=local_certs ;;
          *) die "answer y or n" ;;
        esac ;;
      *) die "answer 1 or 2" ;;
    esac
  fi
  for again in "$console" "$auth"; do
    case "$again" in
      ""|*://*|*/*|*:*|*' '*) die "a host name is needed, without https:// or a path, not: '$again'" ;;
      example.com|*.example.com|*.yourcompany.com) die "$again is the example: use your own name" ;;
    esac
    if [ -z "$certs" ] && ! python3 -c 'import socket, sys; socket.getaddrinfo(sys.argv[1], 443)' "$again" 2> /dev/null; then
      die "$again has no DNS record yet. Create one that points at this server, wait until it answers, and run this again: without it there is no certificate"
    fi
  done
  [ "$console" != "$auth" ] || die "the console and the sign-in page need two different names"

  echo >&2
  ask ADMIN_EMAIL "Your e-mail address (you sign in with it)" ""
  case "$ADMIN_EMAIL" in *' '*|*"'"*|"") die "that is not an e-mail address" ;; ?*@?*.?*) ;; *) die "that is not an e-mail address: $ADMIN_EMAIL" ;; esac
  ask ADMIN_NAME "Your first and last name" ""
  [ -n "$ADMIN_NAME" ] || die "a name is needed"
  if [ -z "${ADMIN_PASSWORD:-}" ]; then
    [ -t 0 ] || die "there is no terminal to ask in: set ADMIN_PASSWORD (12 characters or more)"
    while :; do
      read -r -s -p "Choose a password, 12 characters or more: " ADMIN_PASSWORD; echo >&2
      if [ "${#ADMIN_PASSWORD}" -lt 12 ]; then echo "  Too short." >&2; continue; fi
      if [ "$ADMIN_PASSWORD" = "$ADMIN_EMAIL" ]; then echo "  Not your e-mail address, please." >&2; continue; fi
      read -r -s -p "The same again: " again; echo >&2
      [ "$ADMIN_PASSWORD" = "$again" ] && break
      echo "  The two differ." >&2
    done
  fi
  [ "${#ADMIN_PASSWORD}" -ge 12 ] || die "the password needs 12 characters or more"
  [ "$ADMIN_PASSWORD" != "$ADMIN_EMAIL" ] || die "the password cannot be the e-mail address"

  offer_update_check
  echo >&2
  log "1 of 5: settings and random secrets (.env)"
  cmd_env 2> /dev/null
  env_set CONSOLE_HOST "$console"; env_set AUTH_HOST "$auth"; env_set CADDY_CERTS "$certs"
  env_set UPDATE_CHECK "$UPDATE_CHECK"
  [ -n "$(env_get SMTP_HOST)" ] || env_set TEMPORARY_PASSWORDS true
  # Set above for this run, or by whoever runs it: .env is what counts from here.
  unset CONSOLE_HOST AUTH_HOST
  log "2 of 5: downloading the platform (about 1 GB the first time), and the backups' key"
  download simple
  verify_images || die "$(unsigned_message simple)"
  # Backups are encrypted from the first one on. Only the public key stays
  # here; the private one is shown once, at the end.
  local backup_key=""
  if [ -z "$(env_get BACKUP_AGE_RECIPIENT)" ]; then
    backup_key="$(cmd_backup_key 2> /dev/null)" || die "the backups' key could not be made. Run ./setup.sh simple again: what is here already is kept"
  fi
  log "3 of 5: starting it"
  docker compose up -d --quiet-pull 2>&1 | grep -iE 'error|failed' >&2 || true
  [ -n "$(docker compose ps -q gateway)" ] || die "it did not start — see 'docker compose ps' and 'docker compose logs'"
  log "4 of 5: sign-in, and your account (a minute or two)"
  quietly keycloak
  ADMIN_PASSWORD="$ADMIN_PASSWORD" quietly admin "$ADMIN_EMAIL" "$ADMIN_NAME"
  log "5 of 5: checking"
  local i
  for i in $(seq 1 60); do bash "$HERE/setup.sh" check > /dev/null 2>&1 && break; sleep 3; done
  bash "$HERE/setup.sh" check >&2 || die "not everything answers yet (above). Wait a minute and run ./setup.sh check again"

  cat >&2 <<EOF

Ready: https://${console}
Sign in as ${ADMIN_EMAIL} with the password you chose. Then:
  1. Applications › New tenant: give your organisation's name.
  2. Users › Invite user: the console shows a first password for you to hand over.
EOF
  if [ "$certs" = local_certs ]; then
    docker compose cp proxy:/data/caddy/pki/authorities/local/root.crt "$HERE/root.crt" > /dev/null 2>&1 || true
    cat >&2 <<EOF

The browser warns about the certificate the first time, because this machine
made it itself. Choose "Advanced", then go on to the page; or trust it for good:
  $(trust_command)
EOF
  fi
  if [ -n "$backup_key" ]; then
    cat >&2 <<EOF

Backups are encrypted. This is their private key. It is shown only now, and
this server does not keep it:

$backup_key
EOF
  fi
  cat >&2 <<EOF

Put a copy of $ENV_FILE and the backups' private key in a
password manager: without both, a backup cannot be used. Before other people
rely on the platform, go through "From simple to full" in docs/SELF_HOSTING.md.
EOF
}

# The images, tried three times: one dropped connection is not the end of it.
download() { # the command to run again
  local attempt
  for attempt in 1 2 3; do
    docker compose pull -q && return 0
    [ "$attempt" = 3 ] || { log "the download was interrupted; trying again"; sleep 5; }
  done
  die "the download did not finish. Check the internet connection and run ./setup.sh $1 again: what is here already is kept"
}

# signed IMAGE RELEASE: the release workflow of the public repository signed
# it, at that release's tag and no other (docs/SELF_HOSTING.md, "Checking the
# images are ours"): an older release's image under the new name is refused.
signed() {
  docker run --rm "$COSIGN_IMAGE" verify --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-identity "$SIGNER$2" "$1" > /dev/null 2>&1 < /dev/null
}

# Every image of ours that the stack names, as downloaded, checked against the
# release workflow's signature before anything new runs: the digest pulled is
# the one checked, so what is checked is what starts. Third-party images
# (Keycloak) are not ours to sign. On a refusal nothing new has started.
verify_images() { # the command to run again
  if [ "${SKIP_SIGNATURE_CHECK:-}" = 1 ]; then
    log "signatures not checked (SKIP_SIGNATURE_CHECK=1)"
    return 0
  fi
  local image ref n=0
  UNSIGNED=""
  for image in $(docker compose config --images 2> /dev/null | sort -u); do
    case "$image" in ghcr.io/mavericka-sarl/*) ;; *) continue ;; esac
    n=$((n + 1))
    ref="$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image" 2> /dev/null | grep -m1 "^${image%:*}@" || true)"
    # The release is the image's tag: the name the stack asked for.
    if [ -z "$ref" ] || ! signed "$ref" "${image##*:}"; then UNSIGNED="$UNSIGNED ${image##*/}"; fi
  done
  if [ -z "$UNSIGNED" ]; then
    [ "$n" = 0 ] || log "all $n images are signed by the release workflow"
    return 0
  fi
  return 1
}

# The release's images, downloaded and checked; nothing is started.
cmd_pull() {
  need_env
  download pull
  verify_images || die "$(unsigned_message pull)"
}

unsigned_message() { # the command to run again
  echo "not signed by the release workflow of github.com/Mavericka-SARL/maverick-builds-app:${UNSIGNED}. Nothing new was started. Releases before 2026.12.26 are not signed, and a server that cannot reach Sigstore (rekor.sigstore.dev) cannot check: to go on without the check, run SKIP_SIGNATURE_CHECK=1 ./setup.sh $1 (docs/SELF_HOSTING.md, Checking the images are ours)"
}

# From one release to the next, in the order that cannot be got wrong: the
# secrets the release added (its files refuse every command without them), the
# backup while the old version still runs, the images the checked-out release
# names, and the sign-in service's own step.
cmd_upgrade() {
  need_env
  need_hosts
  local from to i
  from="$(env_get MAVERICKS_RELEASE)"
  to="$(sed -n 's/^MAVERICKS_RELEASE=//p' "$HERE/.env.example" | head -1)"
  log "1 of 5: settings the release added"
  cmd_env 2> /dev/null
  [ -n "$(docker compose ps -q postgres)" ] || die "the platform is not running here. Start it (docker compose up -d), then upgrade: the backup needs it"
  if [ -n "$from" ]; then
    if [ "$from" = "$to" ]; then
      log "this is ${to} already; going through the steps again"
    elif ! python3 -c 'import sys; n = lambda v: [int(x) for x in v.split(".")]; sys.exit(n(sys.argv[1]) > n(sys.argv[2]))' "$from" "$to" 2> /dev/null; then
      die "the code here is release ${to}, older than the ${from} that runs. Check out a newer one. To go back, restore the backup made before the upgrade (docs/SELF_HOSTING.md, Restoring)"
    else
      log "from ${from} to ${to}"
    fi
  fi
  log "2 of 5: a backup, to come back to"
  docker compose exec -T backup backup-schedule.sh now > /dev/null 2>&1 < /dev/null \
    || die "the backup failed, so the old release goes on running. See: docker compose logs backup"
  if [ -n "$from" ]; then
    env_set MAVERICKS_RELEASE "$to"
    log "3 of 5: downloading ${to}"
    download upgrade
    # .env goes back to the release that runs: a later `docker compose up`
    # must not start what was refused.
    verify_images || { env_set MAVERICKS_RELEASE "$from"; die "$(unsigned_message upgrade) ${from} goes on running."; }
    # Releases do not publish the GPU image: it is built from this release.
    if [ -n "$(env_get PRETRAINED_GPU)" ]; then
      case ",$(env_get COMPOSE_PROFILES)," in
        *",pretrained,"*) log "building the pretrained engine's GPU image from ${to} (several minutes)"; docker compose build pretrained ;;
      esac
    fi
    log "4 of 5: starting it"
    docker compose up -d --quiet-pull 2>&1 | grep -iE 'error|failed' >&2 || true
  else
    log "3 and 4 of 5: building from this source and starting it (several minutes)"
    docker compose up -d --build
  fi
  move_from_minio
  quietly keycloak
  log "5 of 5: checking"
  for i in $(seq 1 60); do bash "$HERE/setup.sh" check > /dev/null 2>&1 && break; sleep 3; done
  bash "$HERE/setup.sh" check >&2 || die "not everything answers yet (above). Wait a minute and run ./setup.sh check again"
  [ -z "$from" ] || [ "$from" = "$to" ] || remove_old_images "$from"
  log "done${from:+: this is ${to}}"
}

# Every upgrade downloads the release's images, and Docker deletes none by
# itself: each release left a few GB behind (2026-12-29). Once the new release
# answers, the images of the stack's repositories that neither it nor the
# release it replaced names are removed. The one replaced stays, to go back to
# quickly; an image a container still uses, this stack's or another's, is
# kept, since Docker refuses to remove it.
remove_old_images() {
  local was="$1" keep repos ref n=0
  keep="$( { docker compose config --images; MAVERICKS_RELEASE="$was" docker compose config --images; } 2> /dev/null | sort -u)"
  [ -n "$keep" ] || return 0
  repos="$(sed -E 's/:[^:/]+$//' <<< "$keep" | sort -u)"
  for ref in $(docker image ls --format '{{.Repository}}:{{.Tag}}' | grep -v ':<none>$'); do
    grep -qxF -- "${ref%:*}" <<< "$repos" || continue
    grep -qxF -- "$ref" <<< "$keep" && continue
    docker image rm "$ref" > /dev/null 2>&1 && n=$((n + 1))
  done
  [ "$n" = 0 ] || log "removed ${n} image(s) of earlier releases; ${was}'s stay, to go back to"
}

# Releases until 2026.12.23 kept the object storage in MinIO (volume
# mavericks_minio); since then it is Versity S3 Gateway (service storage, volume
# mavericks_storage). The first upgrade copies every bucket across, with its
# objects' metadata, and compares each copy with its original byte for byte.
# Only then is MinIO stopped. Its volume stays, with a note saying so, until
# you remove it: docker volume rm mavericks_minio.
MINIO_LAST_IMAGE=ghcr.io/mavericka-sarl/mavericks/minio:2026.12.23
MOVED_NOTE=MOVED-TO-STORAGE.txt
move_from_minio() {
  local volume=mavericks_minio old started="" note tool
  [ -n "$(docker volume ls -q --filter name="^${volume}\$")" ] || return 0
  # The note is read and written with the backup image, which is here already.
  tool="$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -q backup)" 2> /dev/null)" \
    || die "the backup container is not running, so MinIO's data cannot be moved: start it (docker compose up -d), then ./setup.sh upgrade again"
  note="$(docker run --rm -u 0 --entrypoint sh -v "$volume":/old:ro "$tool" -c "cat /old/$MOVED_NOTE 2>/dev/null" 2>/dev/null || true)"
  [ -z "$note" ] || return 0
  log "4 of 5: moving the object storage from MinIO to the new storage"
  old="$(docker ps -aq --filter label=com.docker.compose.project=mavericks --filter label=com.docker.compose.service=minio | head -1)"
  if [ -n "$old" ]; then
    docker start "$old" > /dev/null
  else
    # MinIO's container is gone (docker compose up --remove-orphans, say) and
    # its volume is not: start the last release's MinIO on it for the copy.
    old="$(MINIO_ROOT_PASSWORD="$(env_get MINIO_ROOT_PASSWORD)" docker run -d --name mavericks-minio-move \
      --network mavericks_default --network-alias minio -v "$volume":/data \
      -e MINIO_ROOT_USER=mavericks -e MINIO_ROOT_PASSWORD "$MINIO_LAST_IMAGE" server /data)" || die "MinIO could not be started on ${volume} to move its data: nothing was moved"
    started=yes
  fi
  # storage-move.sh (deploy/docker/pg-backup) copies every bucket with its
  # metadata and compares each copy with its original; the key goes in by the
  # environment, not on a command line.
  if ! MOVE_KEY="$(env_get MINIO_ROOT_PASSWORD)" docker compose exec -T -e MOVE_KEY backup storage-move.sh < /dev/null; then
    [ -z "$started" ] || docker rm -f "$old" > /dev/null
    die "MinIO's data could not be copied whole (above). MinIO and its volume are left as they were; once that is put right, run ./setup.sh upgrade again"
  fi
  docker rm -f "$old" > /dev/null
  docker run --rm -u 0 --entrypoint sh -v "$volume":/old "$tool" -c "printf '%s\n' \
    'Moved to the object storage of release $(env_get MAVERICKS_RELEASE) (service storage, volume mavericks_storage) on $(date -u +%Y-%m-%d):' \
    'every object was copied and compared byte for byte. Remove this volume when you no longer need it: docker volume rm ${volume}' \
    > /old/$MOVED_NOTE" || log "warning: the note in ${volume} could not be written; the next upgrade copies again (nothing is lost)"
  log "  moved and compared; MinIO's volume ${volume} stays until you remove it: docker volume rm ${volume}"
}

# Runs a step of this script and shows its output only when it fails. A process
# of its own: inside an `if` the shell would go on after a step's own errors.
quietly() {
  local out
  out="$(mktemp)"
  if ! bash "$HERE/setup.sh" "$@" > "$out" 2>&1; then
    cat "$out" >&2; rm -f "$out"
    die "this step failed (above). Once it is put right, run the same command again: it goes on from here"
  fi
  rm -f "$out"
}

trust_command() {
  case "$(uname -s)" in
    Darwin) echo "sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain \"$HERE/root.crt\"" ;;
    *)
      if grep -qi microsoft /proc/version 2> /dev/null; then
        echo "explorer.exe .   (then double-click root.crt: Install Certificate › Local Machine › Trusted Root Certification Authorities)"
      else
        echo "sudo cp \"$HERE/root.crt\" /usr/local/share/ca-certificates/caddy-local.crt && sudo update-ca-certificates"
      fi ;;
  esac
}

cmd_keycloak() {
  need_env
  need_hosts
  need_admin_from
  warn_dollar
  local auth_host console_host curl_opts url secret admin_url=""
  auth_host="$(env_get AUTH_HOST)"
  console_host="$(env_get CONSOLE_HOST)"
  curl_opts="$(admin_curl_opts)"
  url="https://${auth_host}"
  if admin_is_local; then admin_url="$LOCAL_ADMIN"; fi

  # With the host names and KEYCLOAK_ADMIN_FROM as .env has them now, and with
  # this release's Caddyfile: a proxy that goes on running keeps the old one.
  docker compose up -d --no-deps --force-recreate proxy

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

  log "Keycloak's administrators: brute-force protection, and where their console is"
  KEYCLOAK_URL="$url" KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
    ADMIN_CONSOLE_URL="$admin_url" \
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

  # Recreated even when its settings are the same: the pass to Keycloak it
  # holds may be from before its account was given more above.
  log "restarting the gateway with the new secret"
  docker compose up -d --force-recreate gateway
  # Ready before this ends, so that the next step or a check finds it.
  for i in $(seq 1 150); do
    # shellcheck disable=SC2046
    [ "$(curl -s $(proxy_curl_opts) -o /dev/null -w '%{http_code}' --max-time 5 "https://${console_host}/api/me" || true)" = 401 ] && break
    [ "$i" = 150 ] && die "the gateway did not come back within five minutes — see 'docker compose logs gateway'"
    sleep 2
  done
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
  # shellcheck disable=SC2046
  curl -sf $(admin_curl_opts) -o /dev/null --max-time 15 "https://$(env_get AUTH_HOST)/realms/mavericks" \
    || die "the sign-in service does not answer. Is everything running? See docker compose ps, then run ./setup.sh keycloak first"

  KEYCLOAK_URL="https://$(env_get AUTH_HOST)" \
  KEYCLOAK_ADMIN_PASSWORD="$(env_get KEYCLOAK_ADMIN_PASSWORD)" \
  CURL_OPTS="$(admin_curl_opts)" \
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

# Whether the gateway's service account gets into Keycloak's admin API: it
# signs in and asks for one user, as the gateway does to add somebody.
admin_api_answers() {
  local opts token
  opts="$(admin_curl_opts)"
  # shellcheck disable=SC2086
  token="$(curl -s $opts --max-time 15 "$1/realms/mavericks/protocol/openid-connect/token" -d grant_type=client_credentials -d client_id=mavericks-admin \
    --data-urlencode "client_secret=$(env_get KEYCLOAK_ADMIN_CLIENT_SECRET)" | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p')"
  # shellcheck disable=SC2086
  [ -n "$token" ] && [ "$(curl -s $opts -o /dev/null -w '%{http_code}' --max-time 15 -H "Authorization: Bearer $token" "$1/admin/realms/mavericks/users?max=1")" = 200 ]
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
  warn_dollar
  if [ -n "$(env_get KEYCLOAK_ADMIN_CLIENT_SECRET)" ]; then
    if admin_api_answers "$auth"; then
      echo "  ok    user provisioning configured"
    else
      echo "  FAIL  Keycloak refuses the gateway's account, so nobody can be added — run ./setup.sh keycloak (once after an upgrade to Keycloak 26)"; failed=1
    fi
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

  # Asked as anybody on the network would, and as somebody on this server.
  local page="/admin/master/console/"
  case "$(env_get KEYCLOAK_ADMIN_FROM)" in
    ""|*0.0.0.0/0*)
      echo "  warn  Keycloak's admin console answers everybody who reaches the sign-in host — in .env set KEYCLOAK_ADMIN_FROM=127.0.0.1, then run ./setup.sh keycloak (docs/SELF_HOSTING.md, Keycloak's admin console)" ;;
    127.0.0.1)
      check "Keycloak's admin console is closed to the network" 403 "$auth$page"
      if [ "$(curl -sk -o /dev/null -w '%{http_code}' --max-time 15 "$LOCAL_ADMIN$page" || true)" = 200 ]; then
        echo "  ok    and opens on this server, at $LOCAL_ADMIN/admin"
      else
        echo "  FAIL  Keycloak's admin console does not open at $LOCAL_ADMIN/admin on this server — run ./setup.sh keycloak"; failed=1
      fi ;;
    *) echo "  ok    Keycloak's admin console answers only $(env_get KEYCLOAK_ADMIN_FROM)" ;;
  esac

  if [ "$(env_get MCP_ENABLED)" = "true" ]; then
    check "Claude and ChatGPT connector (refuses an anonymous call)" 401 "$console/mcp"
  fi

  echo "Versions:"
  local id image
  for svc in gateway keycloak; do
    id="$(docker compose ps -q "$svc" 2>/dev/null | head -1)"
    image="$( [ -n "$id" ] && docker inspect --format '{{.Config.Image}}' "$id" 2>/dev/null || true)"
    printf '  %-6s%s: %s\n' "$( [ -n "$image" ] && echo ok || echo FAIL)" "$svc" "${image:-not running}"
    [ -n "$image" ] || failed=1
  done
  echo "  ok    database: $(docker compose exec -T postgres postgres --version </dev/null 2>/dev/null | tr -d '\r' || echo unknown)"
  # Signed by the release workflow of the public repository (docs/SELF_HOSTING.md,
  # "Checking the images are ours"); releases before the first signed one, and
  # images built here, have no signature.
  id="$(docker compose ps -q gateway 2>/dev/null | head -1)"
  image="$( [ -n "$id" ] && docker inspect --format '{{.Config.Image}}' "$id" 2>/dev/null || true)"
  case "$image" in
    ghcr.io/mavericka-sarl/*)
      if signed "$image" "${image##*:}"; then
        echo "  ok    the gateway image is signed by the release workflow"
      else
        echo "  warn  no signature of ours found on $image (none before the first signed release; see Checking the images are ours)"
      fi ;;
    "") ;;
    *) echo "  ok    the gateway image is built here ($image): nothing to check a signature against" ;;
  esac

  # The installation's Security check, as platform administrators see it in
  # the console. A gateway image without its release label is from an earlier
  # release, which has no such command: /app would start a second server.
  echo "Security check (the console shows the same, and asks there what only a person can confirm):"
  id="$(docker compose ps -q gateway 2>/dev/null | head -1)"
  image="$( [ -n "$id" ] && docker inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$id" 2>/dev/null || true)"
  if [ -n "$image" ] && [ "$image" != "<no value>" ]; then
    docker compose exec -T gateway /app security-check </dev/null || failed=1
  else
    echo "  warn  the gateway is from an earlier release — run ./setup.sh upgrade"
  fi

  echo "Backups:"
  if [ -n "$(env_get BACKUP_AGE_RECIPIENT)" ]; then
    echo "  ok    encrypted: only your private key opens them"
  else
    echo "  warn  not encrypted: whoever can read the bucket can read them — run ./setup.sh backup-key"
  fi
  local listing
  listing="$(in_backup 'rclone lsf --files-only --format tsp --separator "  " "backup:$BACKUP_BUCKET/pg/" | sort' 2>/dev/null || true)"
  if old_backup_image; then
    echo "  warn  the backup container is from an earlier release — run ./setup.sh upgrade"
  elif [ -n "$listing" ]; then
    echo "$listing" | tail -3 | sed 's/^/  ok    /'
  else
    echo "  none yet — the first runs at $(env_get BACKUP_HOUR):00 UTC; take one now with:"
    echo "        docker compose exec backup backup-schedule.sh now"
  fi

  [ "$failed" = 0 ] || exit 1
}

# Runs commands in the backup container, where rclone reaches the backup
# storage as "backup:" (deploy/docker/pg-backup/rclone.sh).
in_backup() {
  docker compose exec -T backup sh -c "$1" </dev/null
}

# Whether the backup container runs without rclone: those of 2026.12.23 and
# earlier had MinIO's client instead, and this script no longer speaks it.
old_backup_image() {
  local out
  out="$(in_backup 'command -v rclone >/dev/null || echo missing' 2>/dev/null)" || return 1
  [ "$out" = missing ]
}

# Object names under pg/ in the backup bucket, one per line.
backup_objects() {
  ! old_backup_image || die "the backup container is from an earlier release — run ./setup.sh upgrade first"
  in_backup 'rclone lsf --files-only "backup:$BACKUP_BUCKET/pg/"'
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

# Proves that a backup run opens with its private key (backup-test.sh, in the
# backup container): every dump of the run is decrypted and read through to
# its end, and nothing is changed. The result goes to the Security check's
# Backups row, which asks for a new test after 90 days. Nothing on this server
# holds the private key: only this shows that the backups can be restored.
cmd_backup_test() {
  need_env
  local run="${1:-latest}" objects runs files key=""
  objects="$(backup_objects)"
  in_backup 'command -v backup-test.sh' > /dev/null \
    || die "the backup container is from an earlier release — run ./setup.sh upgrade first"
  runs="$(echo "$objects" | sed -nE 's/^backup-.+-([0-9]{8}T[0-9]{6}Z)\.dump(\.age)?$/\1/p' | sort -u)"
  [ -n "$runs" ] || die "no backups found — see 'docker compose logs backup'"
  [ "$run" = "latest" ] && run="$(echo "$runs" | tail -1)"
  files="$(echo "$objects" | grep -E -- "-${run}\.dump(\.age)?$" || true)"
  [ -n "$files" ] || die "no backup run ${run}: ./setup.sh restore lists them"
  if echo "$files" | grep -qE '\.age$'; then
    if [ -n "${BACKUP_KEY_FILE:-}" ]; then
      key="$(sed -n '/^AGE-SECRET-KEY-/p' "$BACKUP_KEY_FILE")" || die "cannot read ${BACKUP_KEY_FILE}"
    else
      read -r -s -p "The run ${run} is encrypted. Paste its private key (AGE-SECRET-KEY-...): " key
      echo >&2
    fi
  fi
  printf '%s\n' "$key" | docker compose exec -T -e BACKUP_TEST_KEY_PIPED=1 backup backup-test.sh "$run" >&2 \
    || die "the backup run ${run} did not open: see above. The Security check shows it too"
  log "the backup run ${run} opens; the Security check's Backups row shows it"
}

# Changes a key stored values are sealed under (docs/SELF_HOSTING.md, Changing
# a key). The current value becomes NAME_PREVIOUS, NAME gets a new one, and the
# gateway, restarted, seals everything again under it. With --done, once the
# console's Security check shows nothing under the previous key, NAME_PREVIOUS
# is emptied.
cmd_new_key() {
  need_env
  local name="${1:-}" current previous
  case "$name" in
    SECRETS_ENCRYPTION_KEY|INTEGRATION_CRED_KEY) ;;
    *) die "usage: ./setup.sh new-key SECRETS_ENCRYPTION_KEY|INTEGRATION_CRED_KEY [--done]" ;;
  esac
  previous="$(env_get "${name}_PREVIOUS")"
  if [ "${2:-}" = "--done" ]; then
    [ -n "$previous" ] || die "${name}_PREVIOUS is already empty: there is no previous key to remove"
    env_set "${name}_PREVIOUS" ""
    docker compose up -d gateway integration >&2
    log "${name}_PREVIOUS is empty again. Remove the old value from your password manager too"
    return
  fi
  [ -z "$previous" ] || die "${name}_PREVIOUS is still set from the last change. Once the console's Security check shows nothing under the previous key, run ./setup.sh new-key $name --done first"
  current="$(env_get "$name")"
  [ -n "$current" ] || die "$name is empty: run ./setup.sh env first"
  env_set "${name}_PREVIOUS" "$current"
  env_set "$name" "$(openssl rand -hex 32)"
  docker compose up -d gateway integration >&2
  log "$name has a new value, and the old one is ${name}_PREVIOUS."
  log "Put the new value in your password manager now: grep ^$name= .env"
  log "The gateway seals what is stored again under the new key as it starts. Once the console's"
  log "Security check shows nothing under the previous key: ./setup.sh new-key $name --done"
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
      [ "$(rclone cat "backup:$BACKUP_BUCKET/pg/$OBJECT" | age -d -i "$BACKUP_AGE_IDENTITY_FILE" 2>/dev/null | head -c 5)" = PGDMP ]' \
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

# ── Optional services ───────────────────────────────────────────────────────
# The Forecasting Engine and the AI Advisor: each one Compose profile, and one
# token the gateway and the service share. A service turned off has no token,
# so the gateway reports it as not installed rather than stopped.
cmd_services() {
  need_env
  local want="" s key gpu="" files stripped was_gpu
  for s in "$@"; do
    case "$s" in
      forecasting|pretrained|custom-code|advisor) case ",$want," in *",$s,"*) ;; *) want="${want:+$want,}$s" ;; esac ;;
      gpu) gpu=on; case ",$want," in *",pretrained,"*) ;; *) want="${want:+$want,}pretrained" ;; esac ;;
      none|off) ;;
      *) die "unknown service: $s (forecasting, pretrained, gpu, custom-code, advisor, or none)" ;;
    esac
  done
  # The pretrained engine and the custom-code sandbox are parts of forecasting.
  case ",$want," in
    *",pretrained,"*|*",custom-code,"*) case ",$want," in *",forecasting,"*) ;; *) want="forecasting,$want" ;; esac ;;
  esac
  case ",$want," in
    *",custom-code,"*)
      [ "$(env_get SIGNUP_ENABLED)" != "true" ] \
        || die "custom code is not for an installation with public sign-up (SIGNUP_ENABLED=true): its tenants do not trust one another"
      env_set CUSTOM_CODE on ;;
    *)
      env_set CUSTOM_CODE ""
      docker compose --profile custom-code rm -sf sandbox > /dev/null 2>&1 || true ;;
  esac
  case ",$want," in
    *",pretrained,"*) ;;
    *) docker compose --profile pretrained rm -sf pretrained > /dev/null 2>&1 || true ;;
  esac
  # gpu: the pretrained engine's GPU image, given the machine's NVIDIA GPU
  # (docker-compose.gpu.yml). Its image is built for x86-64 Linux only.
  was_gpu="$(env_get PRETRAINED_GPU)"
  # An empty COMPOSE_FILE (Compose's own files, an override included) is left
  # so unless the GPU's file is added.
  files="$(env_get COMPOSE_FILE)"
  stripped="$(printf '%s' "$files" | sed 's/:docker-compose\.gpu\.yml//g')"
  if [ -n "$gpu" ]; then
    [ "$(uname -m)" = x86_64 ] || die "the GPU image is built for x86-64 Linux; this machine is $(uname -m)"
    command -v nvidia-smi > /dev/null 2>&1 \
      || log "warning: nvidia-smi is not found: the engine needs the NVIDIA driver and the NVIDIA Container Toolkit (see the guide)"
    env_set PRETRAINED_GPU on
    env_set COMPOSE_FILE "${stripped:-docker-compose.yml}:docker-compose.gpu.yml"
  else
    env_set PRETRAINED_GPU ""
    [ "$stripped" = "$files" ] || env_set COMPOSE_FILE "$stripped"
  fi
  # The pretrained image is built again when it changes between the CPU and
  # the GPU one: from source (no release images) either way, and the GPU one
  # always, as releases do not publish it (docker-compose.gpu.yml).
  if [ "$was_gpu" != "$(env_get PRETRAINED_GPU)" ] && { [ -n "$gpu" ] || [ "${files#*docker-compose.release.yml}" = "$files" ]; }; then
    case ",$want," in *",pretrained,"*) log "building the pretrained engine's ${gpu:+GPU }image (several minutes)"; docker compose build pretrained ;; esac
  fi
  for s in forecasting advisor; do
    key="$(printf '%s' "$s" | tr '[:lower:]' '[:upper:]')_TOKEN"
    case ",$want," in
      *",$s,"*)
        if [ -z "$(env_get "$key")" ]; then env_set "$key" "$(openssl rand -hex 32)"; log "generated $key"; fi ;;
      *)
        env_set "$key" ""
        docker compose --profile "$s" rm -sf "$s" > /dev/null 2>&1 || true ;;
    esac
  done
  env_set COMPOSE_PROFILES "$want"
  log "optional services: ${want:-none}${gpu:+, the pretrained engine on the GPU}"
  docker compose up -d --quiet-pull 2>&1 | grep -iE 'error|failed' >&2 || true
  log "the gateway reports their state at https://$(env_get CONSOLE_HOST)/api/services/status"
}

# ── An engine on another machine ───────────────────────────────────────────
# The services' listener over HTTPS on HOST, open only to the addresses (or
# ranges) named: the proxy's sites/services.caddy, from its .example. Each
# engine still signs in with its token. "off" closes it again.
cmd_remote_engines() {
  need_env
  local host="${1:-}"
  [ -n "$host" ] || die "usage: ./setup.sh remote-engines HOST ADDRESS... | off"
  shift
  if [ "$host" = "off" ]; then
    rm -f "$HERE/sites/services.caddy"
    env_set SERVICES_HOST ""
    env_set SERVICES_FROM ""
    docker compose up -d --force-recreate proxy 2>&1 | grep -iE 'error|failed' >&2 || true
    log "the services' listener is closed to other machines"
    return
  fi
  [ $# -ge 1 ] || die "name the engine machines' addresses: ./setup.sh remote-engines $host 203.0.113.7"
  case "$host" in
    "$(env_get CONSOLE_HOST)"|"$(env_get AUTH_HOST)") die "$host is the console's or the sign-in's name: give the services a name of their own" ;;
  esac
  env_set SERVICES_HOST "$host"
  env_set SERVICES_FROM "$*"
  cp "$HERE/sites/services.caddy.example" "$HERE/sites/services.caddy"
  docker compose up -d --force-recreate proxy 2>&1 | grep -iE 'error|failed' >&2 || true
  log "engines at $* reach the services at https://$host (their GATEWAY_SERVICE_URL), each with its token"
}

case "${1:-}" in
  install)  cmd_install ;;
  services) shift; cmd_services "$@" ;;
  remote-engines) shift; cmd_remote_engines "$@" ;;
  simple)   cmd_simple ;;
  upgrade)  cmd_upgrade ;;
  env)      cmd_env ;;
  keycloak) cmd_keycloak ;;
  admin)    shift; cmd_admin "$@" ;;
  connector) cmd_connector ;;
  check)    cmd_check ;;
  backup-key) shift; cmd_backup_key "$@" ;;
  restore)  shift; cmd_restore "$@" ;;
  backup-test) shift; cmd_backup_test "$@" ;;
  new-key)  shift; cmd_new_key "$@" ;;
  pull)     cmd_pull ;;
  reset-two-step) shift; [ $# -eq 1 ] || die "usage: ./setup.sh reset-two-step EMAIL"
            docker compose exec -T gateway /app reset-two-step "$1" </dev/null ;;
  *)        sed -n '2,60p' "$HERE/setup.sh" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
