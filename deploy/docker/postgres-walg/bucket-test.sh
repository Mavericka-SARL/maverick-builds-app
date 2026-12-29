#!/usr/bin/env bash
# The database image's bucket step (ensure-bucket.sh) and WAL-G, against the
# platform's own object storage (deploy/docker/versitygw): the bucket is made
# once and then left alone, WAL is archived, a base backup is pushed and
# listed, and storage that does not answer does not keep the database down.
# CI runs it with the backup round trip.
#
#   bash deploy/docker/postgres-walg/bucket-test.sh
#
# IMAGE          the database image to test; default: built from this directory
# STORAGE_IMAGE  the object storage; default: built from ../versitygw
set -uo pipefail
cd "$(dirname "$0")"

IMG="${IMAGE:-}"
STORAGE_IMAGE="${STORAGE_IMAGE:-}"
if [ -z "$IMG" ]; then
  IMG=mavericks-test-walg:local
  docker build -t "$IMG" . || exit 1
fi
if [ -z "$STORAGE_IMAGE" ]; then
  STORAGE_IMAGE=mavericks-test-versitygw:local
  docker build -t "$STORAGE_IMAGE" ../versitygw || exit 1
fi
N="wgt-$$"; F=0
ok() { echo "  ok    $1"; }
bad() { echo "  FAIL  $1"; F=1; }
cleanup() {
  docker rm -f -v "$N-pg" "$N-store" "$N-down" "$N-enc" >/dev/null 2>&1
  docker network rm "$N" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker network create "$N" >/dev/null
docker run -d --name "$N-store" --network "$N" --network-alias store -v /data \
  -e ROOT_ACCESS_KEY=walguser -e ROOT_SECRET_KEY=walgsecret123 "$STORAGE_IMAGE" >/dev/null
envs=(-e POSTGRES_PASSWORD=t -e WALG_S3_PREFIX=s3://walg-test/wal -e AWS_ENDPOINT=http://store:9000
  -e AWS_ACCESS_KEY_ID=walguser -e AWS_SECRET_ACCESS_KEY=walgsecret123 -e AWS_S3_FORCE_PATH_STYLE=true
  -e AWS_REGION=us-east-1 -e WALG_COMPRESSION_METHOD=lz4 -e PGHOST=/var/run/postgresql -e PGUSER=postgres)
for i in $(seq 1 30); do docker exec "$N-store" wget -q -O /dev/null http://127.0.0.1:9000/health 2>/dev/null && break; sleep 1; done
docker run -d --name "$N-pg" --network "$N" "${envs[@]}" "$IMG" \
  postgres -c wal_level=replica -c archive_mode=on -c "archive_command=wal-g wal-push %p" >/dev/null
# Over TCP: on its first start the image runs a server on the socket only,
# for initdb, then stops it and starts the real one; asking the socket can
# catch the first and then the gap between the two (CI, 2026-12-26).
for i in $(seq 1 60); do docker exec "$N-pg" pg_isready -q -h 127.0.0.1 -U postgres 2>/dev/null && break; sleep 1; done
sleep 2

logs="$(docker logs "$N-pg" 2>&1)"
grep -q "ensuring the bucket in s3://walg-test/wal exists" <<<"$logs" && ok "the entrypoint makes sure of the bucket" || bad "no bucket step in the log"
if grep -q "starting postgres anyway" <<<"$logs"; then bad "the bucket step failed: $(grep -iE 'error|fail' <<<"$logs" | head -2)"; else ok "and it did not fail"; fi
buckets() {
  docker exec -e RCLONE_CONFIG=/dev/null -e RCLONE_CONFIG_W_TYPE=s3 -e RCLONE_CONFIG_W_PROVIDER=Other \
    -e RCLONE_CONFIG_W_ENDPOINT=http://store:9000 -e RCLONE_CONFIG_W_ACCESS_KEY_ID=walguser \
    -e RCLONE_CONFIG_W_SECRET_ACCESS_KEY=walgsecret123 "$N-pg" rclone lsd w: 2>/dev/null | awk '{print $NF}' | tr '\n' ' '
}
[ "$(buckets)" = "walg-test " ] && ok "the bucket exists" || bad "buckets: [$(buckets)]"
docker exec "$N-pg" ensure-bucket.sh && ok "a second run changes nothing" || bad "a second run failed"
docker exec -u postgres "$N-pg" psql -qAtc "CREATE TABLE t AS SELECT generate_series(1,100000) i; SELECT pg_switch_wal();" >/dev/null
a="0 0"
for i in $(seq 1 30); do a=$(docker exec -u postgres "$N-pg" psql -qAtc "select archived_count||' '||failed_count from pg_stat_archiver"); [ "${a%% *}" -ge 1 ] && break; sleep 1; done
[ "${a#* }" = 0 ] && [ "${a%% *}" -ge 1 ] && ok "WAL is archived ($a)" || bad "archiver: $a"
docker exec -u postgres "${envs[@]}" "$N-pg" wal-g backup-push /var/lib/postgresql/data >/dev/null 2>&1 && ok "a base backup is pushed" || bad "backup-push failed"
[ "$(docker exec -u postgres "${envs[@]}" "$N-pg" wal-g backup-list 2>/dev/null | grep -c base_)" = 1 ] && ok "and listed" || bad "backup-list"
docker exec "$N-pg" sh -c 'test -e /usr/local/bin/mc' && bad "mc is still in the image" || ok "no mc in the image"

echo "== the archive test (walg-test.sh)"
# The installation's report table, as migrations 220 and 226 make it.
docker exec -u postgres "$N-pg" psql -qc "CREATE SCHEMA platform; CREATE TABLE platform.backup_report (id BIGSERIAL PRIMARY KEY,
  job TEXT NOT NULL CHECK (job IN ('backup', 'watchdog', 'restore_test', 'archive_test')), finished_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  ok BOOLEAN NOT NULL, detail TEXT NOT NULL DEFAULT '', databases INT, bytes BIGINT, encrypted BOOLEAN, target TEXT NOT NULL DEFAULT '', alerts BOOLEAN)" >/dev/null
reports() { docker exec -u postgres "$1" psql -qAtc "SELECT ok || ' ' || coalesce(encrypted::text, '-') FROM platform.backup_report WHERE job = 'archive_test' ORDER BY id" | tr '\n' ','; }
out="$(docker exec -i -u postgres "${envs[@]}" "$N-pg" walg-test.sh < /dev/null 2>&1)" && grep -q "read back (not encrypted)" <<<"$out" \
  && ok "an archive that is not encrypted reads back, with no key" || bad "walg-test: $(tail -2 <<<"$out")"
[ "$(reports "$N-pg")" = "true false," ] && ok "and it is reported" || bad "reports: $(reports "$N-pg")"
# Two PGP pairs, made in the image itself: WAL-G encrypts to the first.
keys="$(mktemp -d)"
docker run --rm --entrypoint sh -v "$keys:/k" "$IMG" -c 'apk add -q gnupg >/dev/null 2>&1 && export GNUPGHOME=$(mktemp -d) &&
  for k in right wrong; do gpg -q --batch --passphrase "" --quick-gen-key "$k" rsa3072 encrypt never 2>/dev/null &&
  gpg -q --armor --export "$k" > /k/$k-public.asc && gpg -q --armor --export-secret-keys "$k" > /k/$k-private.asc; done; chmod 644 /k/*'
encs=("${envs[@]/s3:\/\/walg-test\/wal/s3://walg-test/enc}" -e WALG_PGP_KEY="$(cat "$keys/right-public.asc")")
docker run -d --name "$N-enc" --network "$N" "${encs[@]}" "$IMG" \
  postgres -c wal_level=replica -c archive_mode=on -c "archive_command=wal-g wal-push %p" >/dev/null
for i in $(seq 1 60); do docker exec "$N-enc" pg_isready -q -h 127.0.0.1 -U postgres 2>/dev/null && break; sleep 1; done
sleep 2
docker exec -u postgres "$N-enc" psql -qc "CREATE SCHEMA platform; CREATE TABLE platform.backup_report (id BIGSERIAL PRIMARY KEY,
  job TEXT NOT NULL, finished_at TIMESTAMPTZ NOT NULL DEFAULT now(), ok BOOLEAN NOT NULL, detail TEXT NOT NULL DEFAULT '',
  databases INT, bytes BIGINT, encrypted BOOLEAN, target TEXT NOT NULL DEFAULT '', alerts BOOLEAN)" >/dev/null
docker exec -u postgres "${encs[@]}" "$N-enc" wal-g backup-push /var/lib/postgresql/data >/dev/null 2>&1 && ok "an encrypted base backup is pushed" || bad "encrypted backup-push failed"
out="$(docker exec -i -u postgres "${encs[@]}" "$N-enc" walg-test.sh < "$keys/right-private.asc" 2>&1)" && grep -q "opened with the private key" <<<"$out" \
  && ok "an encrypted archive opens with its private key" || bad "walg-test, right key: $(tail -2 <<<"$out")"
out="$(docker exec -i -u postgres "${encs[@]}" "$N-enc" walg-test.sh < "$keys/wrong-private.asc" 2>&1)" \
  && bad "another private key opened it: $(tail -1 <<<"$out")" || ok "and not with another private key"
out="$(docker exec -i -u postgres "${encs[@]}" "$N-enc" walg-test.sh < /dev/null 2>&1)" \
  && bad "it opened with no key: $(tail -1 <<<"$out")" || ok "nor with none"
[ "$(reports "$N-enc")" = "true true,false true,false true," ] && ok "each is reported, encrypted" || bad "reports: $(reports "$N-enc")"
left="$(docker exec "$N-enc" sh -c 'ls /dev/shm | grep walg-test || true')"
[ -z "$left" ] && ok "no key or segment is left in memory" || bad "left in /dev/shm: $left"
rm -rf "$keys"

echo "== storage that does not answer"
docker run -d --name "$N-down" -e POSTGRES_PASSWORD=t -e WALG_S3_PREFIX=s3://walg-test/wal \
  -e AWS_ENDPOINT=http://nothing-here.invalid:9000 -e AWS_ACCESS_KEY_ID=x -e AWS_SECRET_ACCESS_KEY=y -e AWS_REGION=us-east-1 "$IMG" postgres >/dev/null
for i in $(seq 1 60); do docker exec "$N-down" pg_isready -q -h 127.0.0.1 -U postgres 2>/dev/null && break; sleep 1; done
docker exec "$N-down" pg_isready -q -h 127.0.0.1 -U postgres && ok "the database starts anyway" || bad "the database did not start"
grep -q "starting postgres anyway" <<<"$(docker logs "$N-down" 2>&1)" && ok "and says why archiving will fail" || bad "no warning in the log"

[ "$F" = 0 ] && echo "database image bucket test: passed" || { echo "database image bucket test: FAILED"; exit 1; }
