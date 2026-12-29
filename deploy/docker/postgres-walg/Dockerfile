# postgres-walg — postgres:16-alpine plus the wal-g binary, built from
# source (wal-g has no first-party Docker image, only unofficial
# community ones — building from a pinned git tag via the Go toolchain
# matches how this repo already trusts Go module sources over
# third-party binaries everywhere else). This becomes the actual
# database server's own image (archive_command/restore_command need the
# binary local to the postgres process) as well as the base-backup
# sidecar's image — deliberately minimal, no unrelated tooling, unlike
# deploy/docker/pg-backup/ (logical pg_dump/pg_restore backups, a
# separate, complementary mechanism).
FROM golang:1.27 AS walg-builder
ARG WALG_VERSION=v3.0.11
RUN git clone --depth 1 --branch ${WALG_VERSION} https://github.com/wal-g/wal-g.git /src
# Raised for its security fixes until a wal-g release carries it.
RUN cd /src && go get golang.org/x/net@v0.64.0 && go mod tidy
WORKDIR /src/main/pg
# wal-g's own Makefile sets this (export GOEXPERIMENT=jsonv2) — without
# it, cmd/common/internal's use of the experimental encoding/json/v2
# stdlib package fails to build ("build constraints exclude all Go
# files").
ENV GOEXPERIMENT=jsonv2
# CGO_ENABLED=0 (matches deploy/docker/Dockerfile's own convention): the
# builder stage is glibc-based (golang:1.27) but the final image is
# musl-based (postgres:16-alpine) — a CGO-linked binary built here would
# fail with a misleading "no such file or directory" at runtime (missing
# glibc dynamic loader, not actually a missing file).
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /wal-g .
# wal-g is Apache-2.0: the image carries its LICENSE and the licence and
# notice files of every module it vendors, listed in modules.txt.
RUN mkdir -p /out/licenses \
 && cp /src/LICENSE* /out/licenses/ \
 && cd /src && go mod vendor \
 && cp vendor/modules.txt /out/licenses/modules.txt \
 && find vendor -type f \( -iname 'LICEN[CS]E*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) \
      -exec sh -c 'mkdir -p "/out/licenses/$(dirname "$1")" && cp "$1" "/out/licenses/$1"' _ {} \;

# rclone, the client for the backup storage, built from its tagged source
# with only what these scripts use: the S3 and local backends and the commands
# in main.go below. The whole of rclone links several hundred modules for
# some seventy storage services; this links 82, so the image scan has that
# much less to look at, and the binary is 27 MB instead of 77. It replaced
# MinIO's client, mc, which is archived and AGPLv3 (2026-12-23). rclone is MIT.
# The same stage is in deploy/docker/pg-backup/Dockerfile: keep the two alike.
# CGO_ENABLED=0 for the same reason as every other builder stage here: this
# is glibc, the final image is musl.
FROM golang:1.27 AS rclone
ARG RCLONE_VERSION=v1.76.1
RUN git clone --depth 1 --branch ${RCLONE_VERSION} https://github.com/rclone/rclone.git /src
WORKDIR /src
# Modules with a known vulnerability that rclone's release is still behind on,
# raised here: only go.mod and go.sum change.
ARG MODULES="golang.org/x/net@v0.64.0"
RUN go get ${MODULES} && go mod tidy
# rclone.go is rclone's own main, which imports every backend and command.
RUN rm rclone.go && cat > main.go <<'GOEOF'
package main

import (
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/s3"
	"github.com/rclone/rclone/cmd"
	_ "github.com/rclone/rclone/cmd/cat"
	_ "github.com/rclone/rclone/cmd/check"
	_ "github.com/rclone/rclone/cmd/copy"
	_ "github.com/rclone/rclone/cmd/copyto"
	_ "github.com/rclone/rclone/cmd/delete"
	_ "github.com/rclone/rclone/cmd/deletefile"
	_ "github.com/rclone/rclone/cmd/lsd"
	_ "github.com/rclone/rclone/cmd/lsf"
	_ "github.com/rclone/rclone/cmd/lsjson"
	_ "github.com/rclone/rclone/cmd/mkdir"
	_ "github.com/rclone/rclone/cmd/size"
	_ "github.com/rclone/rclone/cmd/sync"
	_ "github.com/rclone/rclone/cmd/version"
)

func main() { cmd.Main() }
GOEOF
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags="-s -w -X github.com/rclone/rclone/fs.Version=${RCLONE_VERSION}" -o /usr/bin/rclone .
# The licence of rclone and of every module the binary links, found from the
# build itself (go list -deps), so the list is the one that was linked.
RUN mkdir -p /out/licenses/modules \
 && cp COPYING /out/licenses/ \
 && go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' . | sort -u > /tmp/modules \
 && while read -r mod dir; do \
      mkdir -p "/out/licenses/modules/${mod%@*}"; \
      find "$dir" -maxdepth 1 -type f \( -iname 'LICEN[CS]E*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) \
        -exec cp {} "/out/licenses/modules/${mod%@*}/" \; ; \
    done < /tmp/modules \
 && cut -d' ' -f1 /tmp/modules > /out/licenses/modules.txt \
 && printf '%s\n' \
      "rclone ${RCLONE_VERSION} (/usr/local/bin/rclone), licensed under the MIT licence (COPYING)." \
      "Source: https://github.com/rclone/rclone at tag ${RCLONE_VERSION}, commit $(git rev-parse HEAD)." \
      "Built with rclone's main file replaced by one that links only the S3 and local backends and the" \
      "commands these scripts use, and go.mod and go.sum changed to raise these modules for security fixes:" \
      "${MODULES}" \
      "rclone's own code is not modified. Build recipe: build.Dockerfile here." \
      "The modules it links are in modules.txt, their licences under modules/." \
      > /out/licenses/SOURCE.txt

# pg_repack, built from its tagged source against this same base image, so
# the extension (in the server's image, deploy/docker/postgres-walg) and the
# client (in the backup image, deploy/docker/pg-backup, which runs
# pg-repack.sh) are one version and match the server's PostgreSQL. It
# rewrites a table online, where VACUUM FULL locked it for the whole rewrite
# (owner's decision I9, 2026-11-10). BSD-licensed; its licence ships in
# /licenses/pg_repack. with_llvm=no: no JIT bitcode, so no clang.
FROM postgres:16-alpine AS repack
ARG PG_REPACK_VERSION=1.5.2
RUN apk add --no-cache build-base gawk git lz4-dev zstd-dev zlib-dev readline-dev openssl-dev
RUN git clone --depth 1 --branch ver_${PG_REPACK_VERSION} https://github.com/reorg/pg_repack.git /src
WORKDIR /src
RUN make with_llvm=no && make with_llvm=no install DESTDIR=/out \
 && mkdir -p /out/licenses && cp COPYRIGHT /out/licenses/ \
 && echo "pg_repack ${PG_REPACK_VERSION} - https://github.com/reorg/pg_repack, tag ver_${PG_REPACK_VERSION}, unmodified" > /out/licenses/SOURCE.txt

FROM postgres:16-alpine

# The base's system packages with every fix Alpine has today: the base itself may
# have been built weeks ago. REFRESH differs in every CI run, so that the build
# cache does not keep an earlier one's (scripts/scan-images.sh looks at them).
ARG REFRESH=
RUN echo "packages as of ${REFRESH:-this build}" && apk upgrade --no-cache

COPY --from=repack /out/usr/local/ /usr/local/
COPY --from=repack /out/licenses/ /licenses/pg_repack/

COPY --from=walg-builder /wal-g /usr/local/bin/wal-g
COPY --from=walg-builder /out/licenses/ /licenses/wal-g/
COPY --from=rclone /usr/bin/rclone /usr/local/bin/rclone
COPY --from=rclone /out/licenses/ /licenses/rclone/
COPY Dockerfile /licenses/rclone/build.Dockerfile
COPY basebackup-loop.sh docker-entrypoint-walg.sh ensure-bucket.sh walg-test.sh /usr/local/bin/
RUN chmod +x /usr/local/bin/basebackup-loop.sh /usr/local/bin/docker-entrypoint-walg.sh /usr/local/bin/ensure-bucket.sh /usr/local/bin/walg-test.sh

ENTRYPOINT ["docker-entrypoint-walg.sh"]
CMD ["postgres"]
