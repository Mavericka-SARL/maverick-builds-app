# versitygw — Versity S3 Gateway, the platform's object storage (the nightly
# dumps on Compose; the dumps and the WAL-G archive on Kubernetes). It serves
# S3 over plain files: an object is a file under /data/buckets/<bucket>/, and
# its metadata (content type, the dumps' sha256) a file under /data/meta, so
# the volume needs no extended attributes. Apache-2.0. It replaced MinIO's
# server, which is archived and AGPLv3 (2026-12-23).
#
# Built from its tagged source with the newest Go, like every Go binary in
# these images. CGO_ENABLED=0: the builder is glibc, the final image musl.
FROM golang:1.27 AS build
ARG VERSITY_VERSION=v1.12.0
RUN git clone --depth 1 --branch ${VERSITY_VERSION} https://github.com/versity/versitygw.git /src
WORKDIR /src
# Modules with a known vulnerability that the release is still behind on,
# raised here: only go.mod and go.sum change.
ARG MODULES="golang.org/x/net@v0.64.0"
RUN go get ${MODULES} && go mod tidy
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags="-s -w -X main.Version=${VERSITY_VERSION} -X main.Build=$(git rev-parse --short HEAD)" \
      -o /out/versitygw ./cmd/versitygw
# The licence of versitygw and of every module the binary links, found from the
# build itself (go list -deps), so the list is the one that was linked.
RUN mkdir -p /out/licenses/modules \
 && cp LICENSE /out/licenses/ \
 && for f in NOTICE; do if [ -f "$f" ]; then cp "$f" /out/licenses/; fi; done \
 && go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/versitygw | sort -u > /tmp/modules \
 && while read -r mod dir; do \
      mkdir -p "/out/licenses/modules/${mod%@*}"; \
      find "$dir" -maxdepth 1 -type f \( -iname 'LICEN[CS]E*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) \
        -exec cp {} "/out/licenses/modules/${mod%@*}/" \; ; \
    done < /tmp/modules \
 && cut -d' ' -f1 /tmp/modules > /out/licenses/modules.txt \
 && printf '%s\n' \
      "Versity S3 Gateway ${VERSITY_VERSION} (/usr/local/bin/versitygw), licensed under the Apache License 2.0 (LICENSE)." \
      "Source: https://github.com/versity/versitygw at tag ${VERSITY_VERSION}, commit $(git rev-parse HEAD)." \
      "Its own code is not modified; go.mod and go.sum are, to raise these modules for security fixes: ${MODULES}" \
      "Build recipe: build.Dockerfile in this directory. The modules it links are in modules.txt, their licences under modules/." \
      > /out/licenses/SOURCE.txt

FROM alpine:3.25
# The base's system packages with every fix Alpine has today: the base itself may
# have been built weeks ago. REFRESH differs in every CI run, so that the build
# cache does not keep an earlier one's (scripts/scan-images.sh looks at them).
ARG REFRESH=
RUN echo "packages as of ${REFRESH:-this build}" && apk upgrade --no-cache \
 && adduser -D -H -u 1000 storage \
 && mkdir -p /data/buckets /data/meta && chown -R storage:storage /data
COPY --from=build /out/versitygw /usr/local/bin/versitygw
COPY --from=build /out/licenses/ /licenses/versitygw/
COPY Dockerfile /licenses/versitygw/build.Dockerfile
COPY storage.sh /usr/local/bin/storage.sh
# A new volume mounted at /data takes this ownership, so the server runs as
# uid 1000 and not as root (Kubernetes: fsGroup 1000).
USER storage
EXPOSE 9000
ENTRYPOINT ["/bin/sh", "/usr/local/bin/storage.sh"]
