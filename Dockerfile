# syntax=docker/dockerfile:1
# Multi-arch OSS container build for github.com/hanzoai/cloud (ghcr.io/hanzoai/cloud-oss:main).
#
# Ships the light-host router (/cloud) plus one static pure-Go binary per OSS
# subsystem in /, using ONLY unauthenticated public Go modules verified against sum.golang.org.
# Pure-Go CGO_ENABLED=0 links github.com/hanzoai/sqlite's pure-Go SQLCipher VFS
# (-tags "sqlite_fts5 sqlite_math_functions") so at-rest encryption works out of
# the box with CLOUD_KMS_MASTER_KEY_REF and zero C shared libraries.

ARG ALPINE_BASE=docker.io/library/alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown

ENV GOTOOLCHAIN=auto \
    GOENV=off \
    GOWORK=off \
    GOPROXY=https://proxy.golang.org,direct \
    GOSUMDB=sum.golang.org \
    GOFLAGS=-mod=readonly \
    CGO_ENABLED=0

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,id=cloud-oss-gomod,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,id=cloud-oss-gomod,target=/go/pkg/mod \
    --mount=type=cache,id=cloud-oss-gobuild,target=/root/.cache/go-build \
    set -eu; \
    mkdir -p /out; \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -tags "sqlite_fts5 sqlite_math_functions" \
      -ldflags="-s -w -X github.com/hanzoai/cloud/sdk/env.version=${VERSION} -X github.com/hanzoai/cloud/sdk/env.revision=${REVISION}" \
      -o /out/cloud ./cmd/cloud; \
    spawned="$(sed -n '/Coresident: *true/d; s/.*{Name: "\([^"]*\)".*/\1/p' manifest/apps.go)"; \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -tags "sqlite_fts5 sqlite_math_functions" \
      -ldflags="-s -w" \
      -o /out/ ./cmd/kmsfetch ./plugin/smoke $(printf './plugin/%s ' $spawned); \
    touch -d @0 /out/*

# ── runtime rootfs: distroless Alpine package closure (no shell, no apk) ───────
FROM ${ALPINE_BASE} AS rootfs
RUN set -eu; \
    apk add --no-cache --root /rootfs --initdb \
      --keys-dir /etc/apk/keys --repositories-file /etc/apk/repositories \
      ca-certificates-bundle tzdata git tini alpine-release; \
    mkdir -p /rootfs/var/lib/cloud/run; \
    chown -R 65532:65532 /rootfs/var/lib/cloud; \
    test -x /rootfs/sbin/tini; \
    test -x /rootfs/usr/bin/git; \
    test -s /rootfs/etc/os-release; \
    test -s /rootfs/lib/apk/db/installed
RUN set -eu; \
    back="$(apk info --root /rootfs | grep -xE 'busybox|busybox-binsh|apk-tools|libapk2|ssl_client' || true)"; \
    [ -z "$back" ] || { echo "DISTROLESS-GATE FAIL: runtime rootfs pulled back $back"; exit 1; }; \
    [ ! -e /rootfs/bin/sh ] || { echo "DISTROLESS-GATE FAIL: /bin/sh is in runtime rootfs"; exit 1; }

# ── runtime: base image for `make local` (`cmd/pack` lays local binaries on top) ─
# Includes gcompat so purego consumers (`ai`) resolve glibc loader symbols when
# compiled on the workstation with CGO_ENABLED=0.
FROM rootfs AS shimmed
RUN set -eu; \
    apk add --no-cache --root /rootfs \
      --keys-dir /etc/apk/keys --repositories-file /etc/apk/repositories gcompat; \
    [ ! -e /rootfs/bin/sh ] || { echo "LOCAL-RUNTIME FAIL: gcompat pulled a shell into runtime"; exit 1; }

FROM scratch AS runtime
ENV PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CLOUD_LISTEN=:8080 \
    CLOUD_DATA_DIR=/var/lib/cloud \
    ZIP_RUNTIME_DIR=/var/lib/cloud/run
COPY --link --from=shimmed /rootfs/ /

# ── release image (`docker build .`) ───────────────────────────────────────────
FROM ${ALPINE_BASE}
RUN apk add --no-cache ca-certificates tzdata git tini && \
    addgroup -g 65532 -S nonroot && \
    adduser -u 65532 -S nonroot -G nonroot && \
    mkdir -p /var/lib/cloud/run && \
    chown -R 65532:65532 /var/lib/cloud

LABEL org.opencontainers.image.source="https://github.com/hanzoai/cloud" \
      org.opencontainers.image.title="Hanzo Cloud (OSS)" \
      org.opencontainers.image.description="Light-host ZAP plugin router and OSS Cloud fleet (HIP-0106)" \
      org.opencontainers.image.licenses="Apache-2.0 OR MIT"

COPY --from=build --chown=65532:65532 /out/ /

ENV CLOUD_LISTEN=:8080 \
    CLOUD_DATA_DIR=/var/lib/cloud \
    ZIP_RUNTIME_DIR=/var/lib/cloud/run

EXPOSE 8080 9090 9653 9092 5672
USER 65532:65532
ENTRYPOINT ["/sbin/tini", "--", "/cloud"]
