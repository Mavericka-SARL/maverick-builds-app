#!/usr/bin/env bash
# Known vulnerabilities in the container images an installation runs: the ones
# we build, and the ones we only pull (Keycloak, Caddy, PgBouncer). The Go and
# npm checks in CI read our own code and see nothing of them.
#
#   scripts/scan-images.sh                  every image this checkout's Compose stack and
#                                           Kubernetes example run, from their registries
#   scripts/scan-images.sh --pulled [IMAGE...]
#                                           only those we do not build, and these
#   scripts/scan-images.sh IMAGE...         these (docker:IMAGE reads one from the local Docker)
#
# It fails on a critical or high finding whose fix came out GRACE_DAYS ago or
# earlier (default 14), unless deploy/image-scan-exceptions.txt allows it. A
# newer fix is a warning: the image it has to come in is often not rebuilt yet.
# One without a fix is only counted, as there is nothing to update to.
#
# The scanner is Grype, pinned by digest. It needs Docker, python3 and the
# network; a scan of everything takes a few minutes and up to 3 GB of memory.
#
#   PLATFORM=linux/arm64   the other architecture's images (default linux/amd64)
#   REPORT=file            also write what was found there, as Markdown
#   GRYPE_REGISTRY_AUTH_*  a registry's AUTHORITY, USERNAME and PASSWORD, for private images
set -euo pipefail
ROOT="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
GRYPE="anchore/grype:v0.124.0@sha256:4a04a5aa499cf7b31034a7a64adc098d642ab35b76535db878503dfacf8e9a77"
PLATFORM="${PLATFORM:-linux/amd64}"
CACHE="${GRYPE_CACHE:-mavericks-grype-db}" # a Docker volume: the database is 100 MB to download, once a day

die() { echo "error: $*" >&2; exit 2; }

# What an installation runs, from the files that say so: the Compose stack with
# the release's images, and the images the Kubernetes base names that the
# example overlay does not replace by ours.
stack_images() {
  local env req profiles=() p
  local files=(-f "$ROOT/deploy/compose/docker-compose.yml" -f "$ROOT/deploy/compose/docker-compose.release.yml")
  env="$(mktemp)"
  # Each setting the Compose files require gets a value; none of them is an
  # image. The others keep their defaults: some must be numbers (cpus).
  req="$(grep -ohE '\$\{[A-Z_0-9]+:\?' "$ROOT/deploy/compose/docker-compose.yml" "$ROOT/deploy/compose/docker-compose.release.yml" \
    | sed -E 's/^\$\{([A-Z_0-9]+):\?$/\1/' | sort -u | paste -sd'|' -)"
  sed -E "s/^($req)=\$/\\1=x/" "$ROOT/deploy/compose/.env.example" > "$env"
  # Every optional service too (forecasting, the AI Advisor). Not the GPU
  # image: releases do not publish it (docker-compose.gpu.yml).
  for p in $(docker compose --env-file "$env" "${files[@]}" config --profiles); do profiles+=(--profile "$p"); done
  docker compose --env-file "$env" "${profiles[@]}" "${files[@]}" config --images \
    || { rm -f "$env"; die "the Compose files could not be read"; }
  rm -f "$env"
  python3 - "$ROOT/deploy/k8s" <<'PY'
import pathlib, re, sys
k8s = pathlib.Path(sys.argv[1])
ours = set(re.findall(r"^\s*- name: (\S+)", (k8s / "overlays/prod.example/kustomization.yaml").read_text().split("\nimages:", 1)[1], re.M))
for f in sorted((k8s / "base").rglob("*.yaml")):
    for image in re.findall(r"^\s*image: *[\"']?([^\s\"'#]+)", f.read_text(), re.M):
        if image.rsplit(":", 1)[0] not in ours: print(image)
PY
}

images=()
case "${1:-}" in
  ""|--pulled)
    list="$(stack_images | sort -u)"
    [ -z "${1:-}" ] || list="$(grep -v '/mavericks/' <<< "$list")"
    while IFS= read -r i; do images+=("$i"); done <<< "$list"
    images+=("${@:2}") ;;
  -*) sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
  *) images=("$@") ;;
esac
[ -n "${images[*]}" ] || die "no images to scan"

work="$(mktemp -d)"; trap 'rm -rf "$work"' EXIT
grype() {
  docker run --rm -v "$CACHE:/db" -e GRYPE_DB_CACHE_DIR=/db -e GRYPE_CHECK_FOR_APP_UPDATE=false \
    -e GRYPE_REGISTRY_AUTH_AUTHORITY -e GRYPE_REGISTRY_AUTH_USERNAME -e GRYPE_REGISTRY_AUTH_PASSWORD "$@"
}
docker volume create "$CACHE" > /dev/null
for try in 1 2 3; do
  grype "$GRYPE" db update > "$work/db" 2>&1 && break
  # A scan with an old database finds nothing new and looks like a pass.
  [ "$try" -lt 3 ] || { tail -3 "$work/db" >&2; die "the vulnerability database could not be updated"; }
  sleep 10
done

n=0
for image in "${images[@]}"; do
  n=$((n + 1)); out="$work/$(printf '%03d' $n).json"; from=(-e GRYPE_DB_AUTO_UPDATE=false); what=("registry:$image" --platform "$PLATFORM")
  # One built here is for this machine, whatever PLATFORM says.
  case "$image" in docker:*) what=("$image"); from+=(-v /var/run/docker.sock:/var/run/docker.sock) ;; esac
  for try in 1 2 3; do
    grype "${from[@]}" "$GRYPE" "${what[@]}" -o json > "$out" 2> "$out.err" && break
    [ "$try" -lt 3 ] || { grep -v '^ ' "$out.err" | tail -3 >&2; die "$image could not be scanned"; }
    sleep 10
  done
done

python3 "$ROOT/scripts/scan-images-judge.py" "$ROOT/deploy/image-scan-exceptions.txt" "${GRACE_DAYS:-14}" "${REPORT:-}" "$work"/*.json
