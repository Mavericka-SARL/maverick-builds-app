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
#
# The gateway's test binary is built once, before anything else, and every
# part runs it. As three go test calls the parts linked the same binary three
# times at once, beside the other packages' builds: with a cold build cache
# that filled the runners' shared memory for ten minutes, and twice on
# 2026-12-18 the type check beside it stalled past its limit. Built once, the
# build's peak is half (1.9 GB against 3.8) and it is over sooner.
set -euo pipefail
cd "$(dirname "$0")/.."

pkg=./internal/gateway
# Every top-level test of the package, by name (TestMain is the harness).
tests=$(grep -hoE '^func Test[A-Za-z0-9_]*\(t \*testing\.T\)' internal/gateway/*_test.go \
  | sed -E 's/^func ([A-Za-z0-9_]+).*/\1/' | sort -u)
parts=${GATEWAY_PARTS:-3}
part() { echo "$tests" | awk -v k="$1" -v n="$parts" 'NR % n == k' | paste -sd'|' -; }
others=$(go list ./... | grep -v '/internal/gateway$')

# The parts run the binary themselves, so go test's -timeout is passed on.
timeout=10m
prev=
for a in "$@"; do
  case "$a" in -timeout=*) timeout=${a#-timeout=} ;; esac
  [ "$prev" = -timeout ] && timeout=$a
  prev=$a
done
work=$(mktemp -d "${TMPDIR:-/tmp}/go-test-split.XXXXXX")
trap 'rm -rf "$work"' EXIT
go test -c "$@" -o "$work/gateway.test" "$pkg"

# As go test does it: in the package's directory, quiet unless it fails.
gateway_part() {
  local n="part $(($1 + 1)) of $parts" start=$SECONDS
  if (cd "$pkg" && "$work/gateway.test" -test.paniconexit0 -test.timeout="$timeout" -test.run "^($2)\$") > "$work/$1.log" 2>&1; then
    echo "ok  	$pkg ($n)	$((SECONDS - start))s"
  else
    cat "$work/$1.log"
    echo "FAIL	$pkg ($n)	$((SECONDS - start))s"
    return 1
  fi
}

go test -p "${P:-3}" "$@" $others &
pids=($!)
for k in $(seq 0 $((parts - 1))); do
  sel=$(part "$k")
  [ -n "$sel" ] || continue
  gateway_part "$k" "$sel" &
  pids+=($!)
done

failed=0
for p in "${pids[@]}"; do
  wait "$p" || failed=1
done
exit "$failed"
