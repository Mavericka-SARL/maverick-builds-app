# MinIO server, built from source.
#
# MinIO no longer publishes an image anyone can pull: Docker Hub's minio/minio
# vanished on 2026-09-11, and quay.io/minio has answered every anonymous pull
# with 401 since 2026-09-24 — the same withdrawal that made
# deploy/docker/pg-backup build mc from source. The source is still public, so
# this builds the release deploy/k8s/base/infra/minio.yaml was pinned to.
#
#   docker build -t mavericks-minio deploy/docker/minio
#
# The self-hosted Compose stack (deploy/compose) builds it for the object store
# behind the nightly database dumps.
FROM golang:1.26 AS build
ARG MINIO_VERSION=RELEASE.2025-10-15T17-29-55Z
RUN git clone --depth 1 --branch ${MINIO_VERSION} https://github.com/minio/minio.git /src
WORKDIR /src
# MinIO is archived: its last release keeps the modules it was made with, so
# those with known vulnerabilities are raised here. Only go.mod and go.sum
# change, and the source shipped below carries them.
ARG MODULES="github.com/apache/thrift@v0.25.0 github.com/go-jose/go-jose/v4@v4.1.6 github.com/go-openapi/swag/yamlutils@v0.27.1 github.com/klauspost/compress@v1.20.2 github.com/prometheus/prometheus@v0.311.3 github.com/rabbitmq/amqp091-go@v1.13.0 golang.org/x/net@v0.64.0 google.golang.org/grpc@v1.83.2"
RUN go get ${MODULES} && go mod tidy -e
# The version variables MinIO's own release build stamps; without them the
# server calls itself DEVELOPMENT.GOGET. Version is the tag's timestamp in
# RFC 3339 (RELEASE.2025-10-15T17-29-55Z → 2025-10-15T17:29:55Z).
RUN version="$(echo "${MINIO_VERSION#RELEASE.}" | sed -E 's/T([0-9]{2})-([0-9]{2})-([0-9]{2})Z$/T\1:\2:\3Z/')" \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -tags kqueue \
      -ldflags="-s -w -X github.com/minio/minio/cmd.Version=${version} -X github.com/minio/minio/cmd.ReleaseTag=${MINIO_VERSION} -X github.com/minio/minio/cmd.CommitID=$(git rev-parse HEAD) -X github.com/minio/minio/cmd.ShortCommitID=$(git rev-parse --short=12 HEAD)" \
      -o /out/minio .

# MinIO is AGPLv3, and the image this builds is published (CI's
# docker-publish-minio), so it carries what that licence asks of a binary
# distribution: the licence and notices, and the Corresponding Source — the
# tagged source with every module it links (go mod vendor) plus this
# Dockerfile, which is the whole build recipe. What is modified, the module
# versions, is said there. Shipping
# it inside the image keeps it available exactly as long as the image is,
# without depending on upstream keeping its tag (docs/LICENSING.md).
RUN mkdir -p /out/licenses \
 && cp LICENSE /out/licenses/LICENSE \
 && for f in CREDITS NOTICE; do if [ -f "$f" ]; then cp "$f" /out/licenses/; fi; done \
 && go mod vendor \
 && tar -C / --exclude=src/.git -czf "/out/licenses/minio-${MINIO_VERSION}-source.tar.gz" src \
 && printf '%s\n' \
      "MinIO server ${MINIO_VERSION} (/usr/bin/minio), licensed under the GNU Affero General Public License v3 (LICENSE)." \
      "" \
      "Corresponding Source: minio-${MINIO_VERSION}-source.tar.gz in this directory - https://github.com/minio/minio" \
      "at tag ${MINIO_VERSION}, commit $(git rev-parse HEAD), with its Go module dependencies vendored." \
      "Modified by Mavericka when this image was built: go.mod and go.sum alone, to raise these modules for security fixes:" \
      "${MODULES}" \
      "Build recipe: build.Dockerfile in this directory (the Dockerfile this image was built from)." \
      "Mavericka does not modify MinIO's own code." \
      > /out/licenses/SOURCE.txt

# Alpine rather than distroless: the Compose health check needs wget.
FROM alpine:3.25
# The base's system packages with every fix Alpine has today: the base itself may
# have been built weeks ago. REFRESH differs in every CI run, so that the build
# cache does not keep an earlier one's (scripts/scan-images.sh looks at them).
ARG REFRESH=
RUN echo "packages as of ${REFRESH:-this build}" && apk upgrade --no-cache
COPY --from=build /out/minio /usr/bin/minio
COPY --from=build /out/licenses/ /licenses/minio/
COPY Dockerfile /licenses/minio/build.Dockerfile
EXPOSE 9000 9001
ENTRYPOINT ["minio"]
CMD ["server", "/data", "--console-address", ":9001"]
