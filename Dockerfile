# syntax=docker/dockerfile:1.7

# The manager is built for the requested target while the Go toolchain remains
# in this stage only. The current manager is intentionally fail-closed until
# FreshRSS process integration is complete.
FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm AS manager-build
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    test "$TARGETOS" = linux && \
    case "$TARGETARCH" in amd64|arm64) ;; *) exit 1 ;; esac && \
    mkdir -p /out && \
    CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -trimpath -ldflags='-s -w' -o /out/freshrss-manager ./cmd/freshrss-manager

FROM --platform=$BUILDPLATFORM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS litestream-download
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
ARG TARGETOS
ARG TARGETARCH
# hadolint ignore=DL3008
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /download
# v0.5.21 checksums.txt is an official release asset. Its own SHA is pinned,
# then the selected architecture asset is checked against that file.
RUN set -eu; \
    test "$TARGETOS" = linux; \
    case "$TARGETARCH" in amd64) arch=x86_64 ;; arm64) arch=arm64 ;; *) echo 'Unsupported TARGETARCH' >&2; exit 1 ;; esac; \
    asset="litestream-0.5.21-linux-${arch}.tar.gz"; \
    release='https://github.com/benbjohnson/litestream/releases/download/v0.5.21'; \
    curl --fail --show-error --silent --location --proto '=https' --tlsv1.2 --retry 3 \
      --output checksums.txt "${release}/checksums.txt"; \
    echo '2fe433d72a0902e5c46fd19299320937656143d85841922fe19c53ea36d8ca75  checksums.txt' | sha256sum --check --strict; \
    awk -v asset="$asset" ' \
      NF != 2 || length($1) != 64 || $1 ~ /[^0-9a-fA-F]/ || $2 !~ /^[A-Za-z0-9][A-Za-z0-9_.-]*$/ { bad=1; next } \
      seen[$2]++ { bad=1 } \
      $2 == asset { count++; print $1 "  " $2 } \
      END { if (bad || count != 1) exit 1 } \
    ' checksums.txt > selected.sha256; \
    curl --fail --show-error --silent --location --proto '=https' --tlsv1.2 --retry 3 \
      --output "$asset" "${release}/${asset}"; \
    sha256sum --check --strict selected.sha256; \
    mkdir /out; \
    tar -xzf "$asset" -C /out --no-same-owner litestream; \
    test -f /out/litestream && test ! -L /out/litestream; \
    chmod 0755 /out/litestream

# FreshRSS 1.31.0 is the official Debian image. The digest is the multi-platform
# index digest; buildx selects its linux/amd64 or linux/arm64 child manifest.
FROM freshrss/freshrss:1.31.0@sha256:31b0acfcb8e11600aa6ce697ff8d9d7ea620c85d766e5e764f487b433d20d066 AS runtime
# The manager must remain root until it can safely drop privileges per child.
# hadolint ignore=DL3002
USER 0
# hadolint ignore=DL3008
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl sqlite3 tzdata \
    && rm -rf /var/lib/apt/lists/*
COPY --from=litestream-download /out/litestream /usr/local/bin/litestream
COPY --from=manager-build /out/freshrss-manager /usr/local/bin/freshrss-manager
WORKDIR /var/www/FreshRSS
ENV TZ=Asia/Shanghai \
    PORT=8080 \
    LISTEN=127.0.0.1:8081 \
    CRON_MIN="*/15"
LABEL io.freshrss-litestream-pass.freshrss.version="1.31.0" \
      io.freshrss-litestream-pass.litestream.version="0.5.21"
EXPOSE 8080
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD ["sh", "-c", "curl --fail --silent --show-error --max-time 3 \"http://127.0.0.1:${PORT:-8080}/health/live\" >/dev/null"]
# The manager must call the upstream entrypoint only after restore/install
# preparation and must supervise exactly one Apache, cron, and Litestream.
ENTRYPOINT ["/usr/local/bin/freshrss-manager"]
# Explicitly clear the upstream CMD so cron/Apache are not passed to manager.
CMD []
