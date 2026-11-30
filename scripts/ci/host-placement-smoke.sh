#!/usr/bin/env bash
# Ref: .teos/sections/12-deployment-operations.md — host-placement proof.
# Starts the release binary as a transient systemd service user, then uses
# the real API/websocket path to prove a session crosses sudo into the
# requested operator account. Not part of default CI: it intentionally
# requires systemd, sudo, and two local accounts.
set -euo pipefail

if [[ $# -lt 4 ]]; then
	echo "usage: $0 <terminu-server-binary> <tu-budget-binary> <service-user> <session-user>" >&2
	exit 2
fi
SERVER_BIN="$(realpath "$1")"
CLIENT_BIN="$(realpath "$2")"
SERVICE_USER="$3"
SESSION_USER="$4"
[[ -x "$SERVER_BIN" ]] || { echo "not executable: $SERVER_BIN" >&2; exit 2; }
[[ -x "$CLIENT_BIN" ]] || { echo "not executable: $CLIENT_BIN" >&2; exit 2; }
id "$SERVICE_USER" >/dev/null 2>&1 || { echo "missing service user: $SERVICE_USER" >&2; exit 2; }
id "$SESSION_USER" >/dev/null 2>&1 || { echo "missing session user: $SESSION_USER" >&2; exit 2; }
[[ "$SERVICE_USER" != "$SESSION_USER" ]] || { echo "service and session users must differ for a sudo proof" >&2; exit 2; }
command -v sudo >/dev/null || { echo "sudo is required" >&2; exit 2; }
command -v systemd-run >/dev/null || { echo "systemd-run is required" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }
sudo -n true 2>/dev/null || { echo "passwordless sudo is required for this verification" >&2; exit 2; }

UNIT="terminu-host-smoke-$$"
TMP="/tmp/terminu-host-smoke-$$"
PORT=""
port_open() {
	(exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}
for _ in $(seq 1 40); do
	candidate=$((18000 + RANDOM % 20000))
	if ! port_open "$candidate"; then
		PORT="$candidate"
		break
	fi
done
[[ -n "$PORT" ]] || { echo "could not find a free loopback port" >&2; exit 1; }

cleanup() {
	sudo systemctl stop "$UNIT" >/dev/null 2>&1 || true
	sudo systemctl reset-failed "$UNIT" >/dev/null 2>&1 || true
	sudo rm -rf "$TMP"
}
trap 'status=$?; if [[ $status -ne 0 ]]; then sudo journalctl -u "$UNIT" --no-pager -n 80 >&2 2>/dev/null || true; fi; cleanup; exit $status' EXIT

sudo rm -rf "$TMP"
# 0750 deliberately makes the daemon install path untraversable to the
# session user: host spawn must not depend on executing the daemon binary.
sudo install -d -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0750 "$TMP" "$TMP/data"
sudo install -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0755 "$SERVER_BIN" "$TMP/terminu-server"
sudo systemd-run --unit="$UNIT" --uid="$SERVICE_USER" --gid="$SERVICE_USER" \
	-E TU_SESSION_SECRET=host-smoke-session-secret \
	-E TU_ADMIN_USER=smoke-admin \
	-E TU_ADMIN_PASSWORD=host-smoke-password \
	-E TU_DATA_DIR="$TMP/data" \
	-E TU_BIND=127.0.0.1 \
	-E TU_PORT="$PORT" \
	-E TU_LOCAL_TARGET_MODE=host \
	-E TU_HOST_USER="$SESSION_USER" \
	-E TU_DEFAULT_SHELL=/bin/sh \
	"$TMP/terminu-server" >/dev/null

ready=0
for _ in $(seq 1 200); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/api/system/health" >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 0.05
done
if [[ "$ready" != 1 ]]; then
	echo "host-placement service did not answer health" >&2
	exit 1
fi

"$CLIENT_BIN" \
	-url "http://127.0.0.1:$PORT" \
	-user smoke-admin \
	-pass host-smoke-password \
	-expect-shell-user "$SESSION_USER"

echo "host placement verified: service=$SERVICE_USER session=$SESSION_USER"
