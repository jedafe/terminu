# syntax=docker/dockerfile:1
# Ref: .teos/sections/12 — single-artifact deploy: SPA embedded via go:embed.

FROM oven/bun:1 AS web
WORKDIR /build
COPY apps/web/package.json apps/web/bun.lock ./
COPY apps/web/patches ./patches
COPY apps/web/svelte.config.js apps/web/vite.config.ts apps/web/tsconfig.json ./
COPY apps/web/src/app.html ./src/app.html
RUN bun install --frozen-lockfile
COPY apps/web ./
RUN bun run build

FROM golang:1-bookworm AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /build/build ./internal/server/web
ARG TERMINU_VERSION=
# .gz siblings — static.go serves them when the client accepts gzip.
RUN bash scripts/release/precompress-web.sh
RUN version="$(TERMINU_VERSION="$TERMINU_VERSION" scripts/release/build-version.sh)" \
    && CGO_ENABLED=0 go build -trimpath \
       -ldflags="-s -w -X github.com/jedafe/terminu/internal/server.Version=${version}" \
       -o /out/terminu-server ./cmd/terminu-server

# util-linux ships nsenter — required for TU_LOCAL_TARGET_MODE=nsenter
# (ADR-006 host-access path; needs privileged + pid:host at runtime).
FROM debian:bookworm-slim
# GHCR auto-links pushed packages to this repository through the OCI source
# label; the link is what grants the release workflow's GITHUB_TOKEN write
# access to the package. Required before the first push of any new package
# name — asserted in scripts/ci/container-smoke.sh.
LABEL org.opencontainers.image.source="https://github.com/jedafe/terminu"
RUN apt-get update \
    && apt-get install -y --no-install-recommends util-linux ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --home-dir /data --shell /usr/sbin/nologin terminu \
    && mkdir -p /data && chown terminu:terminu /data
COPY --from=go /out/terminu-server /usr/local/bin/terminu-server
# §12: default `container` — least privilege; the process runs unprivileged.
# Host access (ADR-006) is opt-in at deploy time:
#   nsenter → docker run --user root --privileged --pid host \
#               -e TU_LOCAL_TARGET_MODE=nsenter -e TU_HOST_USER=<user>
ENV TU_PORT=7700 \
    TU_BIND=0.0.0.0 \
    TU_DATA_DIR=/data \
    TU_LOCAL_TARGET_MODE=container
USER terminu
VOLUME /data
EXPOSE 7700
ENTRYPOINT ["terminu-server"]
