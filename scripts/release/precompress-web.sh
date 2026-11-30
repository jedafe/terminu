#!/usr/bin/env bash
# Ref: .teos/sections/12 — single-artifact deploy. Emits ".gz" siblings for
# the compressible assets in the embed dir; internal/server/static.go serves
# them when the client accepts gzip. Idempotent — gzip -k keeps originals,
# -f refreshes stale siblings. Run after rsyncing apps/web/build into
# internal/server/web, before `go build`.
set -euo pipefail

WEB="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/internal/server/web"
[[ -d "$WEB" ]] || { echo "no web dir at $WEB — rsync the SPA build first" >&2; exit 1; }

find "$WEB" -type f \( -name '*.js' -o -name '*.css' -o -name '*.html' \
	-o -name '*.wasm' -o -name '*.json' -o -name '*.webmanifest' \
	-o -name '*.svg' \) -exec gzip -kf9 {} +
echo "precompressed $(find "$WEB" -name '*.gz' | wc -l) assets under $WEB"
