#!/usr/bin/env bash
# storage-move.sh — copies every bucket of one S3 store into another, with
# each object's metadata (the dumps' sha256 among it), then reads both and
# compares every object byte for byte. It exists to move an installation's
# data from MinIO, the object storage of releases until 2026.12.23, to the
# one that replaced it (Versity S3 Gateway); ./setup.sh upgrade runs it on
# Compose, and docs/SELF_HOSTING.md says how on Kubernetes.
#
# It only adds to the destination and never deletes, so it can run again: what
# arrived whole is skipped, what did not is copied again. Exit status 0 means
# every object of the source is in the destination, identical.
#
#   MOVE_FROM   default http://minio:9000
#   MOVE_TO     default http://storage:9000
#   MOVE_USER   the access key of both; default MINIO_ROOT_USER, else mavericks
#   MOVE_KEY    the secret key of both; default MINIO_ROOT_PASSWORD
set -euo pipefail
log() { echo "[storage-move] $(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }

from="${MOVE_FROM:-http://minio:9000}"
to="${MOVE_TO:-http://storage:9000}"
user="${MOVE_USER:-${MINIO_ROOT_USER:-mavericks}}"
key="${MOVE_KEY:-${MINIO_ROOT_PASSWORD:-}}"
[ -n "$key" ] || { log "MOVE_KEY (or MINIO_ROOT_PASSWORD) is not set: nothing was copied" >&2; exit 1; }

# Both stores by their environment alone: no config file, no key on a command
# line. A copy keeps its original's time (RCLONE_USE_SERVER_MODTIME=false).
export RCLONE_CONFIG=/dev/null RCLONE_USE_SERVER_MODTIME=false
for r in FROM TO; do
  export "RCLONE_CONFIG_${r}_TYPE=s3" "RCLONE_CONFIG_${r}_PROVIDER=Other" "RCLONE_CONFIG_${r}_ENV_AUTH=false" \
    "RCLONE_CONFIG_${r}_ACCESS_KEY_ID=$user" "RCLONE_CONFIG_${r}_SECRET_ACCESS_KEY=$key"
done
export RCLONE_CONFIG_FROM_ENDPOINT="$from" RCLONE_CONFIG_TO_ENDPOINT="$to"
rclone=/usr/local/libexec/rclone

for side in from to; do
  for i in $(seq 1 30); do
    "$rclone" lsd "$side:" > /dev/null 2>&1 && break
    [ "$i" = 30 ] && { log "${side} (${!side}) does not answer: nothing was copied" >&2; exit 1; }
    sleep 2
  done
done

count="$("$rclone" size --json from: | sed -nE 's/.*"count":([0-9]+).*/\1/p')"
log "copying ${count:-?} object(s) from ${from} to ${to}"
"$rclone" copy -M --checksum from: to:
log "comparing every object with its original, byte for byte"
"$rclone" check --download --one-way from: to:
log "done: ${count:-?} object(s) in ${to}, each identical to its original"
