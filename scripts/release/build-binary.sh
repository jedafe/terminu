#!/usr/bin/env bash
# Ref: .teos/sections/12-deployment-operations.md — one artifact pipeline.
# Builds the production SPA, embeds it in internal/server/web, and produces
# the static single-binary release artifact atomically.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT="${1:-$ROOT/dist/terminu-server}"
case "$OUT" in
	/*) ;;
	*) OUT="$PWD/$OUT" ;;
esac
mkdir -p "$(dirname "$OUT")"

cd "$ROOT/apps/web"
bun install --frozen-lockfile
bun run build

cd "$ROOT"
mkdir -p internal/server/web
rsync -a --delete --exclude='/.keep' apps/web/build/ internal/server/web/

VERSION="$(scripts/release/build-version.sh)"
LDFLAGS="-s -w -X github.com/jedafe/terminu/internal/server.Version=$VERSION"

TMP_OUT="$OUT.tmp.$$"
trap 'rm -f "$TMP_OUT"' EXIT
CGO_ENABLED=0 go build -trimpath -ldflags="$LDFLAGS" -o "$TMP_OUT" ./cmd/terminu-server
mv "$TMP_OUT" "$OUT"
trap - EXIT

echo "terminu version: $VERSION"
sha256sum "$OUT"
