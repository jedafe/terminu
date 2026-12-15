#!/usr/bin/env bash
# Ref: .teos/sections/15-remote-node-daemon.md — artifact distribution.
# Builds the optional terminu-node Linux companions, hashes them, and
# writes the digest manifest central embeds at build time. The pipeline
# ordering is load-bearing: node artifacts exist and are hashed BEFORE
# the central build embeds the manifest — central cannot serve trust for
# artifacts that do not exist yet.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DIST="${1:-$ROOT/dist}"
VERSION="$(scripts/release/build-version.sh)"
case "$DIST" in
	/*) ;;
	*) DIST="$PWD/$DIST" ;;
esac
mkdir -p "$DIST"

cd "$ROOT"
LDFLAGS="-s -w -X github.com/jedafe/terminu/internal/node/buildinfo.Version=$VERSION"

# protocol ranges are compile-time constants of one codebase — identical
# across architectures — so the amd64 binary's self-report is the honest
# source for both; bytes/hashes differ per artifact and are measured
FACTS_AMD64=""
for arch in amd64 arm64; do
	OUT="$DIST/terminu-node-linux-$arch"
	TMP_OUT="$OUT.tmp.$$"
	trap 'rm -f "$TMP_OUT"' EXIT
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
		-ldflags="$LDFLAGS" -o "$TMP_OUT" ./cmd/terminu-node
	mv "$TMP_OUT" "$OUT"
	trap - EXIT
	(cd "$DIST" && sha256sum "terminu-node-linux-$arch" > "terminu-node-linux-$arch.sha256")
	if [[ "$arch" == "amd64" ]]; then
		FACTS_AMD64="$("$OUT" build-facts)"
	fi
done

CONTROL_PROTO="$(printf '%s' "$FACTS_AMD64" | python3 -c 'import json,sys; f=json.load(sys.stdin); print(json.dumps(f["control_protocol"]))')"
HOST_PROTO="$(printf '%s' "$FACTS_AMD64" | python3 -c 'import json,sys; f=json.load(sys.stdin); print(json.dumps(f["host_protocol"]))')"

python3 - "$DIST" "$VERSION" "$CONTROL_PROTO" "$HOST_PROTO" <<'PYEOF'
import json, sys, hashlib, os

dist, version, control_proto, host_proto = sys.argv[1], sys.argv[2], json.loads(sys.argv[3]), json.loads(sys.argv[4])
artifacts = []
for arch in ("amd64", "arm64"):
    name = f"terminu-node-linux-{arch}"
    path = os.path.join(dist, name)
    with open(path, "rb") as fh:
        digest = hashlib.sha256(fh.read()).hexdigest()
    artifacts.append({
        "name": name,
        "release": version,
        "goos": "linux",
        "goarch": arch,
        "bytes": os.path.getsize(path),
        "sha256": digest,
        "control_protocol": control_proto,
        "host_protocol": host_proto,
    })

manifest = {"release": version, "artifacts": artifacts}
out = os.path.join("internal/nodedist/embedded/manifest.json")
with open(out, "w") as fh:
    json.dump(manifest, fh)
print(f"node digest manifest written for {version}: " +
      ", ".join(a["name"] for a in artifacts))
PYEOF
