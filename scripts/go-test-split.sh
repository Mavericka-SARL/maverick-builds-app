#!/usr/bin/env bash
# CI's Go test step: go test ./... with internal/gateway split in parts.
#
# internal/gateway is the suite's long pole: its tests run one after another
# and took about 620 s under -race on the self-hosted runners (2026-10-26),
# against the 20-minute package limit, while every other package finished
# within 3 minutes. Its tests therefore run as GATEWAY_PARTS parts (default
# 3), each a process with its own Postgres container (internal/testdb),
# beside the other packages; together they cover every test once. Two halves
# were enough until 2026-12-15, when the slower half reached 1,200 s and
# timed out in two runs in a row (it had passed at 1,198.6 s the day before).
#
#   scripts/go-test-split.sh -race -timeout 20m
#
# Arguments go to every go test call. P (default 3) caps how many of the
# other packages run at once; the gateway's parts run alongside them.
set -euo pipefail
cd "$(dirname "$0")/.."

pkg=./internal/gateway
# Every top-level test of the package, by name (TestMain is the harness).
tests=$(grep -hoE '^func Test[A-Za-z0-9_]*\(t \*testing\.T\)' internal/gateway/*_test.go \
  | sed -E 's/^func ([A-Za-z0-9_]+).*/\1/' | sort -u)
parts=${GATEWAY_PARTS:-3}
part() { echo "$tests" | awk -v k="$1" -v n="$parts" 'NR % n == k' | paste -sd'|' -; }
others=$(go list ./... | grep -v '/internal/gateway$')

go test -p "${P:-3}" "$@" $others &
pids=($!)
for k in $(seq 0 $((parts - 1))); do
  sel=$(part "$k")
  [ -n "$sel" ] || continue
  go test "$@" -run "^(${sel})\$" "$pkg" &
  pids+=($!)
done

failed=0
for p in "${pids[@]}"; do
  wait "$p" || failed=1
done
exit "$failed"
