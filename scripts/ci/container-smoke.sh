#!/usr/bin/env bash
# Ref: .teos/sections/12-deployment-operations.md — container release smoke.
# Runs the OCI artifact with only the three required boot envs, checks the
# public probe + UI route + idle RSS, then exercises input/resync through
# the container's published port.
set -euo pipefail

if [[ $# -lt 2 ]]; then
	echo "usage: $0 <image> <tu-budget-binary>" >&2
	exit 2
fi
IMAGE="$1"
CLIENT_BIN="$(realpath "$2")"
EXPECTED_VERSION="${TERMINU_EXPECT_VERSION:-${TERMINU_VERSION:-}}"
[[ -x "$CLIENT_BIN" ]] || { echo "not executable: $CLIENT_BIN" >&2; exit 2; }
command -v docker >/dev/null || { echo "docker is required" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }

source_label="$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.source"}}' "$IMAGE" 2>/dev/null || true)"
if [[ "$source_label" != "https://github.com/jedafe/terminu" ]]; then
	echo "image org.opencontainers.image.source label is missing or wrong: '$source_label'" >&2
	exit 1
fi

TMP="$(mktemp -d)"
CID=""
cleanup() {
	if [[ -n "$CID" ]]; then
		docker rm -f "$CID" >/dev/null 2>&1 || true
	fi
	rm -rf "$TMP"
}
trap cleanup EXIT

port_open() {
	(exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}
PORT=""
for _ in $(seq 1 40); do
	candidate=$((22000 + RANDOM % 20000))
	if ! port_open "$candidate"; then
		PORT="$candidate"
		break
	fi
done
[[ -n "$PORT" ]] || { echo "could not find a free loopback port" >&2; exit 1; }

start_ms=$(date +%s%3N)
CID="$(docker run -d \
	--publish "127.0.0.1:$PORT:7700" \
	-e TU_SESSION_SECRET=ci-container-session-secret \
	-e TU_ADMIN_USER=ci-admin \
	-e TU_ADMIN_PASSWORD=ci-budget-password \
	"$IMAGE")"

ready=0
for _ in $(seq 1 500); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/api/system/health" >"$TMP/health.json" 2>/dev/null; then
		ready=1
		break
	fi
	if [[ -z "$(docker ps -q --filter "id=$CID")" ]]; then
		break
	fi
	sleep 0.01
done
end_ms=$(date +%s%3N)
if [[ "$ready" != 1 ]]; then
	echo "container did not answer /api/system/health" >&2
	docker logs "$CID" >&2 || true
	exit 1
fi

cold_ms=$((end_ms - start_ms))
ui_status=$(curl -sS -o "$TMP/index.html" -w '%{http_code}' --max-time 2 "http://127.0.0.1:$PORT/")
if [[ "$ui_status" != 200 ]]; then
	echo "UI route returned HTTP $ui_status, want 200" >&2
	exit 1
fi
if ! grep -qi '<div id="app"' "$TMP/index.html" && ! grep -qi 'terminu' "$TMP/index.html"; then
	echo "UI route did not look like the embedded SPA shell" >&2
	exit 1
fi

sleep 0.1
rss_kb=""
cpid="$(docker inspect --format '{{.State.Pid}}' "$CID" 2>/dev/null || true)"
if [[ -n "$cpid" && "$cpid" != "0" && -r "/proc/$cpid/status" ]]; then
	rss_kb=$(awk '/^VmRSS:/ {print $2}' "/proc/$cpid/status" 2>/dev/null || true)
fi
if [[ -z "$rss_kb" ]]; then
	# Rootless Docker can hide the host pid. docker stats reports MiB/GiB;
	# convert it rather than skipping the hard budget silently.
	mem="$(docker stats --no-stream --format '{{.MemUsage}}' "$CID" 2>/dev/null | awk '{print $1}')"
	case "$mem" in
		*GiB) rss_kb=$(awk -v v="${mem%GiB}" 'BEGIN {printf "%d", v*1024*1024}') ;;
		*MiB) rss_kb=$(awk -v v="${mem%MiB}" 'BEGIN {printf "%d", v*1024}') ;;
		*KiB) rss_kb=$(awk -v v="${mem%KiB}" 'BEGIN {printf "%d", v}') ;;
		*B) rss_kb=$(awk -v v="${mem%B}" 'BEGIN {printf "%d", v/1024}') ;;
	esac
fi
if [[ -z "$rss_kb" || "$rss_kb" == 0 ]]; then
	echo "could not measure container RSS" >&2
	exit 1
fi

echo "container cold_start_ms=$cold_ms idle_rss_kb=$rss_kb ui_status=$ui_status"
if (( cold_ms >= 3000 )); then
	echo "container cold-start budget exceeded: ${cold_ms}ms >= 3000ms" >&2
	exit 1
fi
if (( rss_kb >= 153600 )); then
	echo "container idle RSS budget exceeded: ${rss_kb}kB >= 153600kB" >&2
	exit 1
fi
if ! grep -q '"ok":true' "$TMP/health.json"; then
	echo "health payload did not contain ok:true: $(cat "$TMP/health.json")" >&2
	exit 1
fi
if [[ -n "$EXPECTED_VERSION" ]] && ! grep -Fq "\"version\":\"$EXPECTED_VERSION\"" "$TMP/health.json"; then
	echo "health payload did not report expected version $EXPECTED_VERSION: $(cat "$TMP/health.json")" >&2
	exit 1
fi

if ! "$CLIENT_BIN" \
	-url "http://127.0.0.1:$PORT" \
	-user ci-admin \
	-pass ci-budget-password \
	-shell /bin/sh; then
	echo "--- container log ---" >&2
	docker logs "$CID" >&2 || true
	exit 1
fi
