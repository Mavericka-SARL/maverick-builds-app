# Caddy, the Compose stack's proxy: the same release as Caddy's own image,
# built again here with the newest Go and with raised modules.
#
# Caddy faces the internet, and its releases come at Caddy's pace: 2.11.9 came
# out on 2026-11-05 built with Go 1.27.3, and the fixes Go 1.27.5 and two modules
# have since made reach a running proxy (parsing request headers, compressed
# bodies). Building the tagged release with them is what Caddy's own xcaddy does
# for a custom build: a main package that imports Caddy's standard modules.
# When a Caddy release already has them, CADDY_VERSION and MODULES follow it,
# and MODULES may end up empty.
#
#   docker build -t mavericks-caddy deploy/docker/caddy
#
# The self-hosted Compose stack (deploy/compose) builds it from source; a
# release publishes it (CI's docker-publish-extra).
FROM golang:1.27-alpine AS build
ARG CADDY_VERSION=v2.11.9
ARG MODULES="github.com/klauspost/compress@v1.20.2 golang.org/x/net@v0.64.0"
WORKDIR /src
RUN printf '%s\n' 'package main' '' 'import (' \
      '	caddycmd "github.com/caddyserver/caddy/v2/cmd"' \
      '	_ "github.com/caddyserver/caddy/v2/modules/standard"' \
      ')' '' 'func main() { caddycmd.Main() }' > main.go \
 && go mod init caddy \
 && go get "github.com/caddyserver/caddy/v2@${CADDY_VERSION}" \
 && for m in ${MODULES}; do \
      # Only ever up: a lower version than Caddy needs would be a downgrade.
      have="$(go list -m -f '{{.Version}}' "${m%@*}" 2>/dev/null || true)"; \
      if [ -z "$have" ] || [ "$(printf '%s\n%s\n' "$have" "${m#*@}" | sort -V | tail -1)" != "$have" ]; then go get "$m"; fi; \
    done \
 && go mod tidy \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/caddy . \
 && /out/caddy version \
 && go version -m /out/caddy | grep -E '^\s*(path|dep\s+github.com/klauspost/compress|dep\s+golang.org/x/net)|go1' \
 && mkdir -p /out/licenses \
 && cp "$(go env GOMODCACHE)/github.com/caddyserver/caddy/v2@${CADDY_VERSION}/LICENSE" /out/licenses/LICENSE \
 && cp go.mod go.sum main.go /out/licenses/ \
 && go version -m /out/caddy | awk '$1 == "dep" {print $2 "@" $3}' > /out/licenses/modules.txt \
 && while read -r m; do \
      # The licence and notice files of every module linked into the binary.
      dir="$(go mod download -json "$m" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')"; \
      mkdir -p "/out/licenses/modules/$m"; \
      find "$dir" -maxdepth 1 -type f \( -iname 'LICEN[CS]E*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) -exec cp {} "/out/licenses/modules/$m/" \; ; \
      [ -n "$(ls "/out/licenses/modules/$m")" ] || { echo "no licence file in $m"; exit 1; }; \
    done < /out/licenses/modules.txt \
 && printf '%s\n' \
      "Caddy ${CADDY_VERSION} (/usr/bin/caddy), licensed under the Apache License 2.0 (LICENSE) - https://github.com/caddyserver/caddy" \
      "Built by Mavericka from the tagged release with $(go version | cut -d' ' -f3), as a main package importing Caddy's standard modules (main.go)." \
      "Modules raised for security fixes (go.mod and go.sum here say exactly what was built):" \
      "${MODULES}" \
      "Mavericka does not modify Caddy's own code. Build recipe: build.Dockerfile in this directory." \
      > /out/licenses/SOURCE.txt

# Caddy's own image, with its binary replaced: the same directories, settings
# and command, so the stack runs it exactly as before.
FROM caddy:2.11.9-alpine
# The base's system packages with every fix Alpine has today (as in the other
# images here; scripts/scan-images.sh looks at them).
ARG REFRESH=
RUN echo "packages as of ${REFRESH:-this build}" && apk upgrade --no-cache
COPY --from=build /out/caddy /usr/bin/caddy
# Caddy's image lets the binary bind ports 80 and 443 without root; a copied
# file loses that, so it is given again.
RUN setcap cap_net_bind_service=+ep /usr/bin/caddy && caddy version
COPY --from=build /out/licenses/ /licenses/caddy/
COPY Dockerfile /licenses/caddy/build.Dockerfile
