#!/usr/bin/env bash
# The forecasting tests, in its images as they ship: the core engine,
# the custom-code sandbox and the pretrained engine (CPU). CI's "Forecasting
# tests" job runs this; so can anyone, from anywhere in the repository:
#
#   forecasting/test-images.sh      build the three images, then test in each
#
# CORE_IMAGE, SANDBOX_IMAGE and PRETRAINED_IMAGE test images built already
# instead (all three, or none). Each image runs as root for the test, with the
# tests mounted read-only and pytest installed into that container only: the
# image itself does not change. The core engine runs every test, and those of
# the sandbox and the pretrained methods skip there, as it has neither; the
# sandbox and the pretrained image run theirs, and may not skip one. The GPU
# image is the pretrained one with another torch: its check runs on a server
# with a GPU (docs/SELF_HOSTING.md, "On an NVIDIA GPU").
set -euo pipefail
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
PYTEST=pytest==9.2.0 # the test extra of forecasting/pyproject.toml

core=${CORE_IMAGE:-} sandbox=${SANDBOX_IMAGE:-} pretrained=${PRETRAINED_IMAGE:-}
if [ -z "$core$sandbox$pretrained" ]; then
  core=mvx-test-forecasting sandbox=mvx-test-forecasting-sandbox pretrained=mvx-test-forecasting-pretrained
  docker buildx build --load -f forecasting/Dockerfile -t "$core" .
  docker buildx build --load -f forecasting/Dockerfile.sandbox -t "$sandbox" .
  docker buildx build --load -f forecasting/Dockerfile.pretrained -t "$pretrained" .
elif [ -z "$core" ] || [ -z "$sandbox" ] || [ -z "$pretrained" ]; then
  echo "error: set CORE_IMAGE, SANDBOX_IMAGE and PRETRAINED_IMAGE together, or none" >&2
  exit 2
fi

# run_tests IMAGE MAY_SKIP PYTEST_ARGS...: the tests in IMAGE. With MAY_SKIP=no
# a skipped test fails the run: that image has what every test it runs needs.
run_tests() {
  local image=$1 may_skip=$2 out
  shift 2
  echo "── $image: pytest $*"
  if ! out=$(docker run --rm --user 0 -e JOB_MEMORY_MB=2048 -v "$PWD/forecasting/tests:/tests:ro" \
    --entrypoint sh "$image" -c \
    "pip install -q --root-user-action=ignore --disable-pip-version-check $PYTEST && cd /tests && python -m pytest -q -rs -p no:cacheprovider $*" 2>&1); then
    echo "$out"
    echo "error: tests failed in $image" >&2
    return 1
  fi
  echo "$out" | tail -12
  if [ "$may_skip" = no ] && grep -qE '[0-9]+ skipped' <<<"$out"; then
    echo "error: tests were skipped in $image, which has what they need" >&2
    return 1
  fi
}
run_tests "$core" yes /tests
run_tests "$sandbox" no /tests/test_sandbox.py
run_tests "$pretrained" no /tests --ignore=/tests/test_sandbox.py
echo "the engine's tests passed in all three images"
