# ==========================================
# 1. DOWNLOAD CURL (Native Intel Execution)
# ==========================================
FROM --platform=$BUILDPLATFORM curlimages/curl:8.23.0 AS download-curl

# renovate: datasource=github-releases depName=stunnel/static-curl packageName=stunnel/static-curl
ENV CURL_VERSION=8.22.0

# Explicitly pull target arch since platform is pinned to host
ARG TARGETARCH

RUN set -eux ; \
case "$TARGETARCH" in \
  amd64) ARCHIVE_ARCH="x86_64" ;; \
  arm64) ARCHIVE_ARCH="aarch64" ;; \
esac ; \
curl \
  --connect-timeout 10 \
  --fail \
  --location \
  --max-time 300 \
  --output /tmp/curl.tar.xz \
  --proto '=https' \
  --show-error \
  --silent \
  --tlsv1.2 \
  "https://github.com/stunnel/static-curl/releases/download/${CURL_VERSION}/curl-linux-${ARCHIVE_ARCH}-glibc-${CURL_VERSION}.tar.xz" \
; \
tar -xJf /tmp/curl.tar.xz -C /tmp ; \
chmod +x /tmp/curl ;

# ==========================================
# 2. DOWNLOAD PMTILES (Native Intel Execution)
# ==========================================
FROM --platform=$BUILDPLATFORM curlimages/curl:8.23.0 AS download-pmtiles

ENV PMTILES_VERSION=1.28.0
ARG TARGETARCH

RUN set -eux ; \
case "$TARGETARCH" in \
  amd64) ARCHIVE_ARCH="x86_64" ;; \
  arm64) ARCHIVE_ARCH="arm64" ;; \
esac ; \
curl \
  --connect-timeout 10 \
  --fail \
  --location \
  --max-time 300 \
  --output /tmp/pmtiles.tar.gz \
  --proto '=https' \
  --show-error \
  --silent \
  --tlsv1.2 \
  "https://github.com/protomaps/go-pmtiles/releases/download/v${PMTILES_VERSION}/go-pmtiles_${PMTILES_VERSION}_Linux_${ARCHIVE_ARCH}.tar.gz" \
; \
tar -xzf /tmp/pmtiles.tar.gz -C /tmp pmtiles ; \
chmod +x /tmp/pmtiles ;

# ==========================================
# 3. BUILD POCKETBASE (Native Intel Cross-Compilation)
# ==========================================
FROM --platform=$BUILDPLATFORM golang:1.26@sha256:9d2f36f06329b2a141b9db99ffa32765cf695ee57b813ca29e245e8670bcbfff AS build

WORKDIR /app
ENV GOENV=off GOWORK=off GOTOOLCHAIN=local

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH
RUN install -d -m 1777 /rootfs/tmp

ARG WANDERER_VERSION
# Match the version characters allowed by geocoding.NewClient.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    export LC_ALL=C; \
    case "$WANDERER_VERSION" in \
      *[!A-Za-z0-9.+_-]*) \
        printf '%s\n' 'Invalid WANDERER_VERSION: use only [A-Za-z0-9.+_-] characters or omit it for wanderer/dev.' >&2; \
        exit 1 ;; \
    esac; \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -mod=readonly -ldflags="-s -w -X pocketbase/routes.wandererVersion=${WANDERER_VERSION}" -o /app/pocketbase

# ==========================================
# 4. BUILD PHOTO WORKER (native target CGO)
# ==========================================
FROM golang:1.26-trixie@sha256:b2c8c53becd3d01a624909c470eb30447fd04bbdd6785b24dfc6ec9842f73045 AS photo-toolchain
ENV GOENV=off GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=1
RUN apt-get update && apt-get install -y --no-install-recommends libvips-dev pkg-config \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app/photo-worker

FROM photo-toolchain AS photo-build
COPY photo-worker/go.mod photo-worker/go.sum ./
RUN go mod download && go mod verify
COPY photo-worker/ ./
ARG TARGETOS
ARG TARGETARCH
RUN --network=none \
    --mount=type=cache,id=split-photo-build-${TARGETARCH},target=/root/.cache/go-build \
    test "$(go env GOOS)/$(go env GOARCH)" = "${TARGETOS}/${TARGETARCH}" \
    && GOPROXY=off go build -mod=readonly -trimpath -ldflags="-s -w" -o /photo-worker .

# ==========================================
# 5. FINAL IMAGE (native Debian runtime)
# ==========================================
FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

RUN apt-get update && apt-get install -y --no-install-recommends libvips42t64 \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /

COPY --from=build /rootfs/ /
COPY --from=build /app/pocketbase /pocketbase
COPY --from=photo-build /photo-worker /usr/local/bin/photo-worker
COPY --from=build /etc/ssl/certs /etc/ssl/certs
COPY --from=download-curl /tmp/curl /curl
COPY --from=download-pmtiles /tmp/pmtiles /usr/local/bin/pmtiles
COPY migrations ./migrations
COPY templates ./templates

ENV MEILI_URL=http://localhost:7700 \
    MEILI_MASTER_KEY= \
    POCKETBASE_ENCRYPTION_KEY=

EXPOSE 8090

ENTRYPOINT ["/pocketbase", "serve", "--http=0.0.0.0:8090", "--dir=/pb_data"]
