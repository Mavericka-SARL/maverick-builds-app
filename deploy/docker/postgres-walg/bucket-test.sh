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
  docker rm -f -v "$N-pg" "$N-store" "$N-down" >/dev/null 2>&1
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

echo "== storage that does not answer"
docker run -d --name "$N-down" -e POSTGRES_PASSWORD=t -e WALG_S3_PREFIX=s3://walg-test/wal \
  -e AWS_ENDPOINT=http://nothing-here.invalid:9000 -e AWS_ACCESS_KEY_ID=x -e AWS_SECRET_ACCESS_KEY=y -e AWS_REGION=us-east-1 "$IMG" postgres >/dev/null
for i in $(seq 1 60); do docker exec "$N-down" pg_isready -q -h 127.0.0.1 -U postgres 2>/dev/null && break; sleep 1; done
docker exec "$N-down" pg_isready -q -h 127.0.0.1 -U postgres && ok "the database starts anyway" || bad "the database did not start"
grep -q "starting postgres anyway" <<<"$(docker logs "$N-down" 2>&1)" && ok "and says why archiving will fail" || bad "no warning in the log"

[ "$F" = 0 ] && echo "database image bucket test: passed" || { echo "database image bucket test: FAILED"; exit 1; }
