#!/usr/bin/env bash
# Ref: .teos/sections/12-deployment-operations.md — CI budget gates.
# Boots the single binary exactly as an operator would, asserts cold-start
# and idle-RSS lines, then delegates input/resync assertions to tu-budget.
set -euo pipefail

if [[ $# -lt 2 ]]; then
	echo "usage: $0 <terminu-server-binary> <tu-budget-binary>" >&2
	exit 2
fi
SERVER_BIN="$(realpath "$1")"
CLIENT_BIN="$(realpath "$2")"
EXPECTED_VERSION="${TERMINU_EXPECT_VERSION:-${TERMINU_VERSION:-}}"
[[ -x "$SERVER_BIN" ]] || { echo "not executable: $SERVER_BIN" >&2; exit 2; }
[[ -x "$CLIENT_BIN" ]] || { echo "not executable: $CLIENT_BIN" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }

TMP="$(mktemp -d)"
PID=""
cleanup() {
	if [[ -n "$PID" ]] && kill -0 "$PID" 2>/dev/null; then
		kill "$PID" 2>/dev/null || true
		wait "$PID" 2>/dev/null || true
	fi
	rm -rf "$TMP"
}
trap cleanup EXIT

port_open() {
	(exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}
PORT=""
for _ in $(seq 1 40); do
	candidate=$((18000 + RANDOM % 20000))
	if ! port_open "$candidate"; then
		PORT="$candidate"
		break
	fi
done
[[ -n "$PORT" ]] || { echo "could not find a free loopback port" >&2; exit 1; }

start_ms=$(date +%s%3N)
env \
	TU_SESSION_SECRET=ci-budget-session-secret \
	TU_ADMIN_USER=ci-admin \
	TU_ADMIN_PASSWORD=ci-budget-password \
	TU_DATA_DIR="$TMP/data" \
	TU_BIND=127.0.0.1 \
	TU_PORT="$PORT" \
	TU_LOCAL_TARGET_MODE=container \
	"$SERVER_BIN" >"$TMP/server.log" 2>&1 &
PID=$!

ready=0
for _ in $(seq 1 400); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/api/system/health" >"$TMP/health.json" 2>/dev/null; then
		ready=1
		break
	fi
	if ! kill -0 "$PID" 2>/dev/null; then
		break
	fi
	sleep 0.01
done
end_ms=$(date +%s%3N)
if [[ "$ready" != 1 ]]; then
	echo "server did not answer /api/system/health" >&2
	cat "$TMP/server.log" >&2 || true
	exit 1
fi

cold_ms=$((end_ms - start_ms))
# Give boot-time background work a beat to settle, then measure the daemon's
# own RSS. 150 MB = 153600 kB (Rule 13 hard line).
sleep 0.1
rss_kb=$(awk '/^VmRSS:/ {print $2}' "/proc/$PID/status" 2>/dev/null || true)
if [[ -z "$rss_kb" ]]; then
	echo "could not read server RSS from /proc/$PID/status" >&2
	exit 1
fi

echo "binary cold_start_ms=$cold_ms idle_rss_kb=$rss_kb"
if (( cold_ms >= 3000 )); then
	echo "cold-start budget exceeded: ${cold_ms}ms >= 3000ms" >&2
	exit 1
fi
if (( rss_kb >= 153600 )); then
	echo "idle RSS budget exceeded: ${rss_kb}kB >= 153600kB" >&2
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
	echo "--- server log ---" >&2
	cat "$TMP/server.log" >&2 || true
	exit 1
fi
