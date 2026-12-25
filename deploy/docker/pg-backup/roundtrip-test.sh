#!/usr/bin/env bash
# Backs a database up, encrypted and not, restores it, and compares the rows —
# with the image's own scripts against a real PostgreSQL and the platform's own
# object storage (deploy/docker/versitygw). CI runs it when these scripts
# change (backup-roundtrip in ci.yml).
#
#   bash deploy/docker/pg-backup/roundtrip-test.sh
#
# IMAGE          the backup image to test; default: built from this directory
# STORAGE_IMAGE  the object storage; default: built from ../versitygw
# MINIO_IMAGE    what storage-move.sh moves from: the last release's MinIO
set -euo pipefail
cd "$(dirname "$0")"

IMAGE="${IMAGE:-}"
STORAGE_IMAGE="${STORAGE_IMAGE:-}"
MINIO_IMAGE="${MINIO_IMAGE:-ghcr.io/mavericka-sarl/mavericks/minio:2026.12.23}"
if [ -z "$IMAGE" ]; then
  IMAGE=mavericks-test-pg-backup:local
  docker build -t "$IMAGE" .
fi
if [ -z "$STORAGE_IMAGE" ]; then
  STORAGE_IMAGE=mavericks-test-versitygw:local
  docker build -t "$STORAGE_IMAGE" ../versitygw
fi

N="mvx-backup-roundtrip-$$"
cleanup() {
  docker rm -f -v "$N-pg" "$N-store" "$N-backup" "$N-minio" >/dev/null 2>&1 || true
  docker network rm "$N" >/dev/null 2>&1 || true
}
trap cleanup EXIT
failed=0
ok() { echo "  ok    $1"; }
bad() { echo "  FAIL  $1"; failed=1; }
is() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got [$2], want [$3]"; fi; }
refused() { # description, words the message must hold, command...
  local what="$1" words="$2" out
  shift 2
  if out="$("$@" 2>&1)"; then bad "$what: it ran"; elif [[ "$out" == *"$words"* ]]; then ok "$what"; else bad "$what: $(echo "$out" | tail -2)"; fi
}

docker network create "$N" >/dev/null
docker run -d --name "$N-pg" --network "$N" --network-alias postgres \
  -e POSTGRES_USER=mavericks -e POSTGRES_PASSWORD=test -e POSTGRES_DB=mavericks postgres:16-alpine >/dev/null
docker run -d --name "$N-store" --network "$N" --network-alias storage -v /data \
  -e ROOT_ACCESS_KEY=mavericks -e ROOT_SECRET_KEY=roundtrip-test "$STORAGE_IMAGE" >/dev/null
docker run -d --name "$N-backup" --network "$N" --entrypoint sleep \
  -e DATABASE_URL='postgres://mavericks:test@postgres:5432/mavericks?sslmode=disable' -e BACKUP_DATABASES=all \
  -e MINIO_URL=http://storage:9000 -e MINIO_ROOT_USER=mavericks -e MINIO_ROOT_PASSWORD=roundtrip-test \
  -e BACKUP_MIN_SIZE=1KB "$IMAGE" infinity >/dev/null
for i in $(seq 1 60); do
  docker exec "$N-pg" pg_isready -q -h 127.0.0.1 -U mavericks -d mavericks \
    && docker exec "$N-backup" rclone lsd backup: >/dev/null 2>&1 && break
  [ "$i" = 60 ] && { echo "PostgreSQL or the object storage did not start"; docker logs "$N-pg" 2>&1 | tail -5; docker logs "$N-store" 2>&1 | tail -5; exit 1; }
  sleep 1
done

sql() { docker exec "$N-pg" psql -U mavericks -d "$1" -Atqc "$2"; }
rows() { echo "$(sql mavericks 'SELECT count(*), sum(id), min(note) FROM facts') $(sql tenant_one 'SELECT count(*) FROM orders')"; }
objects() { docker exec "$N-backup" rclone lsf --files-only backup:mavericks-backups/pg/ 2>/dev/null | sort; }
backup() { docker exec "$@" "$N-backup" pg-backup.sh >/dev/null; }
restore() { # database, docker options...
  local db="$1"; shift
  docker exec -e CONFIRM_RESTORE=yes -e RESTORE_DATABASE_URL="postgres://mavericks:test@postgres:5432/$db?sslmode=disable" "$@" "$N-backup" pg-restore.sh latest
}
change() { sql mavericks "DELETE FROM facts WHERE id > 10; INSERT INTO facts VALUES (99999, 'since the backup')"; sql tenant_one 'DROP TABLE orders'; }

sql mavericks "CREATE TABLE facts (id int PRIMARY KEY, note text); INSERT INTO facts SELECT i, 'readable-marker-' || i FROM generate_series(1, 5000) i"
sql mavericks 'CREATE DATABASE tenant_one'
sql tenant_one 'CREATE TABLE orders (id int); INSERT INTO orders SELECT generate_series(1, 300)'
before="$(rows)"

echo "Encrypted"
pair="$(docker exec "$N-backup" age-keygen 2>/dev/null)"
public="$(sed -n 's/^# public key: //p' <<<"$pair")"
docker exec -i "$N-backup" sh -c 'cat > /dev/shm/key' <<<"$pair"
docker exec "$N-backup" sh -c 'age-keygen > /dev/shm/other 2>/dev/null'
refused "a key that is not one stops the run" "not an age public key" backup -e BACKUP_AGE_RECIPIENT=nonsense
is "and nothing was uploaded" "$(objects)" ""
backup -e BACKUP_AGE_RECIPIENT="$public"
is "every database, encrypted" "$(objects | sed -E 's/[0-9]{8}T[0-9]{6}Z/TIME/')" "$(printf 'backup-mavericks-TIME.dump.age\nbackup-tenant_one-TIME.dump.age')"
is "the stored object is an age file" "$(docker exec "$N-backup" sh -c 'rclone cat "backup:mavericks-backups/pg/$(rclone lsf --include "backup-mavericks-*" backup:mavericks-backups/pg/)" | head -c 21')" "age-encryption.org/v1"
is "no dump left in the container" "$(docker exec "$N-backup" find /tmp -type f)" ""
if docker exec -e BACKUP_AGE_RECIPIENT="$public" "$N-backup" backup-watchdog.sh >/dev/null; then ok "the watchdog accepts it"; else bad "the watchdog refuses it"; fi
change; changed="$(sql mavericks 'SELECT count(*) FROM facts')"
refused "no restore without the private key" "is encrypted" restore mavericks
refused "no restore with another key" "does not open" restore mavericks -e BACKUP_AGE_IDENTITY_FILE=/dev/shm/other
is "and the database was left alone" "$(sql mavericks 'SELECT count(*) FROM facts')" "$changed"
for db in mavericks tenant_one; do restore "$db" -e BACKUP_AGE_IDENTITY_FILE=/dev/shm/key >/dev/null; done
is "restored: the same rows" "$(rows)" "$before"
is "no dump left after the restore" "$(docker exec "$N-backup" find /tmp -type f)" ""

echo "Not encrypted"
sleep 1 # a run is named by the second
backup
is "dumps as before" "$(objects | grep -c '\.dump$')" 2
if docker exec "$N-backup" backup-watchdog.sh >/dev/null; then ok "the watchdog accepts it"; else bad "the watchdog refuses it"; fi
change
for db in mavericks tenant_one; do restore "$db" >/dev/null; done # latest: the plain one is newer
is "restored: the same rows" "$(rows)" "$before"

echo "Damaged"
sleep 1
backup -e BACKUP_AGE_RECIPIENT="$public"
docker exec "$N-backup" sh -c '
  o="backup:mavericks-backups/pg/$(rclone lsf --include "backup-mavericks-*.age" backup:mavericks-backups/pg/ | sort | tail -1)"
  sum="$(rclone cat "$o" | sha256sum | cut -d" " -f1)"
  rclone cat "$o" | head -c 4000 > /dev/shm/cut && rclone copyto -M --metadata-set "sha256=$sum" /dev/shm/cut "$o"'
refused "the watchdog reports a cut-off object" "is damaged" docker exec "$N-backup" backup-watchdog.sh

echo "The watchdog's other answers"
refused "a size it cannot read stops it" "is not a size" docker exec -e BACKUP_MIN_SIZE=lots "$N-backup" backup-watchdog.sh
refused "a floor above every dump: no backup" "no database backup" docker exec -e BACKUP_MIN_SIZE=1GB "$N-backup" backup-watchdog.sh
refused "a bucket that is not there" "does not exist" docker exec -e BACKUP_BUCKET=no-such-bucket "$N-backup" backup-watchdog.sh
refused "a wrong key" "would not accept the credentials" docker exec -e MINIO_ROOT_PASSWORD=wrong-secret "$N-backup" backup-watchdog.sh
refused "storage that cannot be reached" "could not be reached" docker exec -e MINIO_URL=http://nothing-here.invalid:9000 "$N-backup" backup-watchdog.sh

echo "Moving from MinIO (storage-move.sh)"
docker run -d --name "$N-minio" --network "$N" --network-alias minio \
  -e MINIO_ROOT_USER=mavericks -e MINIO_ROOT_PASSWORD=roundtrip-test "$MINIO_IMAGE" server /data >/dev/null
# What a MinIO of the earlier releases holds: dumps with their sha256, one of
# them uploaded in parts (its ETag is then no MD5), and another bucket.
docker exec "$N-backup" sh -c '
  export RCLONE_CONFIG_M_TYPE=s3 RCLONE_CONFIG_M_PROVIDER=Other RCLONE_CONFIG_M_ENDPOINT=http://minio:9000 \
    RCLONE_CONFIG_M_ACCESS_KEY_ID=mavericks RCLONE_CONFIG_M_SECRET_ACCESS_KEY=roundtrip-test
  for i in $(seq 1 30); do rclone lsd m: >/dev/null 2>&1 && break; sleep 1; done
  head -c 12000000 /dev/urandom > /dev/shm/big; head -c 3000 /dev/urandom > /dev/shm/small
  rclone mkdir m:mavericks-backups && rclone mkdir m:mavericks
  rclone copyto -M --metadata-set "sha256=$(sha256sum /dev/shm/big | cut -c1-64)" --s3-upload-cutoff 5M --s3-chunk-size 5M \
    /dev/shm/big m:mavericks-backups/pg/backup-mavericks-20261201T030000Z.dump.age
  rclone copyto /dev/shm/small m:mavericks/packages/old.json
  sha256sum /dev/shm/big | cut -c1-64 > /dev/shm/big.sum; rm /dev/shm/big /dev/shm/small' >/dev/null 2>&1
moved() { docker exec -e MOVE_KEY=roundtrip-test "$N-backup" storage-move.sh 2>&1; }
out="$(moved)" && ok "everything moves, and compares equal" || bad "the move: $(echo "$out" | tail -3)"
is "the dump in parts arrived whole" "$(docker exec "$N-backup" sh -c 'rclone cat backup:mavericks-backups/pg/backup-mavericks-20261201T030000Z.dump.age | sha256sum | cut -c1-64')" "$(docker exec "$N-backup" cat /dev/shm/big.sum)"
is "with its sha256" "$(docker exec "$N-backup" sh -c 'rclone lsjson -M backup:mavericks-backups/pg/backup-mavericks-20261201T030000Z.dump.age' | tr -d ' \n' | sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p')" "$(docker exec "$N-backup" cat /dev/shm/big.sum)"
is "and the other bucket too" "$(docker exec "$N-backup" rclone lsf -R backup:mavericks 2>/dev/null | grep -c old.json)" 1
out="$(moved)" && ok "a second move finds nothing to do, and passes" || bad "the second move: $(echo "$out" | tail -3)"
refused "with the wrong key it copies nothing" "does not answer" docker exec -e MOVE_KEY=wrong-key "$N-backup" storage-move.sh

[ "$failed" = 0 ] && echo "backup round trip: passed" || { echo "backup round trip: FAILED"; exit 1; }
