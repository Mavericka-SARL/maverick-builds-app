# postgres-backup — pg_dump/pg_restore against a real postgres:16-alpine
# base (ships pg_dump/pg_restore/psql/bash already) plus the MinIO client
# static binary, for backing up to and restoring from MinIO/S3-compatible
# storage. Deliberately NOT built from the shared deploy/docker/Dockerfile
# (distroless, no shell, no Postgres client tools) — this is Postgres
# tooling, not a Go service.
# mc, built from source rather than copied out of MinIO's published image.
# quay.io/minio/mc stopped answering anonymous pulls on 2026-09-24 — 401 on
# every tag, the server image with it — which is the second time MinIO has
# withdrawn a distribution channel under this repo (Docker Hub's copy
# vanished on 2026-09-11, which is why this said quay.io at all). The source
# is still public and MC_VERSION below is the same tag the published image
# carried, so the binary is the one these scripts were verified against.
# CGO_ENABLED=0 for the same reason as every other builder stage here: this
# is glibc, the final image is musl.
FROM golang:1.26 AS mc
ARG MC_VERSION=RELEASE.2025-08-13T08-35-41Z
RUN git clone --depth 1 --branch ${MC_VERSION} https://github.com/minio/mc.git /src
WORKDIR /src
# mc is archived: its last release keeps the modules it was made with, so
# those with known vulnerabilities are raised here. Only go.mod and go.sum
# change, and the source shipped below carries them.
ARG MODULES="github.com/klauspost/compress@v1.20.2 github.com/prometheus/prometheus@v0.311.3 golang.org/x/net@v0.64.0 google.golang.org/grpc@v1.83.2"
RUN go get ${MODULES} && go mod tidy -e
# Stamp the version variables mc's own Makefile stamps, so `mc --version` in a
# running container names the release instead of "DEVELOPMENT.GOGET". These
# scripts have been caught out by a behaviour change between mc versions
# before (see pg-backup.sh on the bucket-region warning), so being able to ask
# the image which one it carries is worth two ldflags. -tags kqueue is what
# upstream's own release build uses.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -tags kqueue \
      -ldflags="-s -w -X github.com/minio/mc/cmd.ReleaseTag=${MC_VERSION} -X github.com/minio/mc/cmd.CommitID=$(git rev-parse HEAD)" \
      -o /usr/bin/mc .

# mc is AGPLv3 and this image is published, so it carries mc's licence and
# notices and its Corresponding Source: the tagged source with every module
# it links (go mod vendor) plus this Dockerfile, the whole build recipe. What
# is modified, the module versions, is said there (docs/LICENSING.md).
RUN mkdir -p /out/licenses \
 && cp LICENSE /out/licenses/LICENSE \
 && for f in CREDITS NOTICE; do if [ -f "$f" ]; then cp "$f" /out/licenses/; fi; done \
 && go mod vendor \
 && tar -C / --exclude=src/.git -czf "/out/licenses/mc-${MC_VERSION}-source.tar.gz" src \
 && printf '%s\n' \
      "MinIO client mc ${MC_VERSION} (/usr/local/bin/mc), licensed under the GNU Affero General Public License v3 (LICENSE)." \
      "" \
      "Corresponding Source: mc-${MC_VERSION}-source.tar.gz in this directory - https://github.com/minio/mc" \
      "at tag ${MC_VERSION}, commit $(git rev-parse HEAD), with its Go module dependencies vendored." \
      "Modified by Mavericka when this image was built: go.mod and go.sum alone, to raise these modules for security fixes:" \
      "${MODULES}" \
      "Build recipe: build.Dockerfile in this directory (the Dockerfile this image was built from)." \
      "Mavericka does not modify mc's own code." \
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

COPY --from=mc /usr/bin/mc /usr/local/bin/mc
COPY --from=mc /out/licenses/ /licenses/mc/
COPY Dockerfile /licenses/mc/build.Dockerfile
COPY pg-backup.sh pg-restore.sh backup-watchdog.sh disk-watchdog.sh node-stats.sh daily-check.sh pg-repack.sh alert-mail.sh /usr/local/bin/
RUN chmod +x /usr/local/bin/pg-backup.sh /usr/local/bin/pg-restore.sh \
    /usr/local/bin/backup-watchdog.sh /usr/local/bin/disk-watchdog.sh /usr/local/bin/node-stats.sh /usr/local/bin/daily-check.sh /usr/local/bin/pg-repack.sh \
    # curl is the watchdog's SMTP client: it is the one thing in this image
    # that has to reach a mail relay, and adding a Go binary or a Python
    # runtime for six lines of message would be worse.
    # age encrypts the dumps (BACKUP_AGE_RECIPIENT) and opens them for a restore.
    && apk add --no-cache curl age \
    # age-inspect only describes an encrypted file: nothing here runs it, and it
    # is the part of Alpine's age the image scan finds a known flaw in.
    && rm /usr/bin/age-inspect

# uid 70 matches infra/postgres.yaml's own runAsUser/runAsGroup (the
# postgres user baked into this same base image) — not the 65534 +
# read-only-rootfs pattern the Go services use, since pg_dump/pg_restore
# need a writable /tmp for dump files.
USER postgres

# The default is the nightly dump; the watchdog CronJob overrides the command
# with backup-watchdog.sh (deploy/k8s/base/infra/postgres-backup.yaml).
ENTRYPOINT ["/usr/local/bin/pg-backup.sh"]
