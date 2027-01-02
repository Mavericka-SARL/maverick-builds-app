#!/usr/bin/env bash
# Build every image the Kubernetes manifests run, from this checkout, and
# optionally push it to your own registry (docs/SELF_HOSTING.md).
#
#   scripts/build-images.sh REGISTRY TAG [--push] [--platform PLATFORM] [--gpu]
#
#   scripts/build-images.sh registry.example.com/mavericks 2026-09-25 --push
#
# REGISTRY is the prefix the images are named under: the gateway becomes
# REGISTRY/gateway:TAG. The list is read from deploy/k8s/base and the optional
# components (deploy/k8s/components), so it is always the set the manifests
# run: the Go services (one generic Dockerfile), the web console, the two
# Postgres images (WAL-G, backups), the object storage (Versity S3 Gateway,
# deploy/docker/versitygw), and the forecasting engines (forecasting/).
#
# Build on a machine of the cluster's CPU architecture. --platform works, but
# a foreign architecture runs every compiler under emulation and takes hours.
# --gpu also builds the pretrained engine's GPU image (components/
# pretrained-gpu; linux/amd64, 6 GB installed), which is left out otherwise.
#
# Prints, at the end, the `images:` block that points an overlay's copies of
# the base manifests at what was just built.
set -euo pipefail
cd "$(dirname "$0")/.."

usage() { sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }
[ $# -ge 2 ] || usage
REGISTRY="${1%/}"; TAG="$2"; shift 2
PUSH=""; PLATFORM=""; GPU=""
while [ $# -gt 0 ]; do
  case "$1" in
    --push) PUSH=1 ;;
    --gpu) GPU=1 ;;
    --platform) PLATFORM="${2:?--platform needs a value, e.g. linux/amd64}"; shift ;;
    *) usage ;;
  esac
  shift
done

BASE=deploy/k8s/base
# The placeholder prefix the base manifests name their own images under
# (registry.example.com/mavericks) — what the overlay's images: entries must
# match. Exactly one, or the printed images: block would miss some.
BASE_PREFIX="$(grep -rhoE 'image: *[^ /]+/mavericks/' "$BASE" | sed 's/^image: *//' | sort -u)"
[ -n "$BASE_PREFIX" ] && [ "$(printf '%s\n' "$BASE_PREFIX" | wc -l)" -eq 1 ] \
  || { echo "expected one <registry>/mavericks/ image prefix under $BASE, found: ${BASE_PREFIX:-none}" >&2; exit 1; }
BASE_PREFIX="${BASE_PREFIX%/}"
NAMES="$(grep -rhoE "${BASE_PREFIX//./\\.}/[a-z0-9-]+" "$BASE" deploy/k8s/components | sed 's#.*/##' | sort -u)"
[ -n "$GPU" ] || NAMES="$(printf '%s\n' "$NAMES" | grep -vx forecasting-pretrained-gpu)"

build() { # name, context, dockerfile, extra docker build args...
  local name="$1" context="$2" file="$3"; shift 3
  local ref="${REGISTRY}/${name}:${TAG}"
  echo "==> building ${ref}" >&2
  docker build ${PLATFORM:+--platform "$PLATFORM"} -f "$file" -t "$ref" "$@" "$context"
  if [ -n "$PUSH" ]; then
    echo "==> pushing ${ref}" >&2
    docker push "$ref"
  fi
}

# The release the Go services say they are, for the Security check: the
# checkout's tag when it names a release, else its branch and commit.
VERSION="$(git describe --tags --exact-match 2>/dev/null || true)"
if ! [[ "$VERSION" =~ ^[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]+)?$ ]]; then
  VERSION="$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo dev)-$(git rev-parse HEAD 2>/dev/null || echo unknown)"
fi

for name in $NAMES; do
  case "$name" in
    web)             build web web web/Dockerfile --build-context docs=docs --build-context legal=. ;; # the manuals it serves at /docs/, the licences at /licenses/
    postgres-backup) build postgres-backup deploy/docker/pg-backup deploy/docker/pg-backup/Dockerfile ;;
    postgres-walg)   build postgres-walg deploy/docker/postgres-walg deploy/docker/postgres-walg/Dockerfile ;;
    versitygw)       build versitygw deploy/docker/versitygw deploy/docker/versitygw/Dockerfile ;;
    forecasting)     build forecasting . forecasting/Dockerfile ;;
    forecasting-pretrained) build forecasting-pretrained . forecasting/Dockerfile.pretrained ;;
    forecasting-pretrained-gpu) PLATFORM=linux/amd64 build forecasting-pretrained-gpu . forecasting/Dockerfile.pretrained --build-arg TORCH=cuda ;;
    *)
      [ -d "cmd/$name" ] || { echo "base names image '$name' but there is no cmd/$name to build it from" >&2; exit 1; }
      build "$name" . deploy/docker/Dockerfile --build-arg "SERVICE=$name" --build-arg "VERSION=$VERSION"
      ;;
  esac
done

cat <<EOF

# Built${PUSH:+ and pushed}. For the overlay's kustomization.yaml:
images:
EOF
for name in $NAMES; do
  printf '  - name: %s/%s\n    newName: %s/%s\n    newTag: "%s"\n' "$BASE_PREFIX" "$name" "$REGISTRY" "$name" "$TAG"
done
