#!/usr/bin/env bash
set -euo pipefail

GHOSTTY_WEB_COMMIT=835eb2749f640a139693bb64fd67de3c1b50a598
GHOSTTY_COMMIT=5714ed07a1012573261b7b7e3ed2add9c1504496
ZIG_VERSION=0.15.2
EXPECTED_SHA256=0789394612a79e22abc37ecf952e360aecfa7ec737d416ef3d664d1b9277fdbd
ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=${1:-$(mktemp -d)}

if ! command -v zig >/dev/null 2>&1 || [ "$(zig version)" != "$ZIG_VERSION" ]; then
  ZIGDIR="$WORK/zig-x86_64-linux-$ZIG_VERSION"
  curl -L --fail -o "$WORK/zig.tar.xz" "https://ziglang.org/download/$ZIG_VERSION/zig-x86_64-linux-$ZIG_VERSION.tar.xz"
  tar -C "$WORK" -xf "$WORK/zig.tar.xz"
  export PATH="$ZIGDIR:$PATH"
fi

git clone https://github.com/coder/ghostty-web.git "$WORK/repo"
cd "$WORK/repo"
git checkout "$GHOSTTY_WEB_COMMIT"
git submodule update --init ghostty
cd ghostty
test "$(git rev-parse HEAD)" = "$GHOSTTY_COMMIT"
git apply "$ROOT/patches/ghostty-wasm-zero-pages.patch"
cd ..
./scripts/build-wasm.sh
cp ghostty-vt.wasm "$ROOT/static/ghostty-vt.wasm"
ACTUAL=$(sha256sum "$ROOT/static/ghostty-vt.wasm" | awk '{print $1}')
echo "sha256: $ACTUAL"
test "$ACTUAL" = "$EXPECTED_SHA256"
