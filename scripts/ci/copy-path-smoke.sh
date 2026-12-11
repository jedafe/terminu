#!/usr/bin/env bash
# Ref: .teos/sections/14-prompt-builder.md — CI regression for the exact
# copy path: real server + real seeded schema + real headless Chrome at a
# phone-width viewport. The harness asserts clipboard bytes are identical
# to the backend assembly bytes; nothing here mocks the browser, the
# schema, or the assembly route.
set -euo pipefail

if [[ $# -lt 2 ]]; then
	echo "usage: $0 <terminu-server-binary> <tu-copy-smoke-binary>" >&2
	exit 2
fi
SERVER_BIN="$(realpath "$1")"
SMOKE_BIN="$(realpath "$2")"
[[ -x "$SERVER_BIN" ]] || { echo "not executable: $SERVER_BIN" >&2; exit 2; }
[[ -x "$SMOKE_BIN" ]] || { echo "not executable: $SMOKE_BIN" >&2; exit 2; }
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

# HOME is isolated so passive MCP/slash awareness never reads the operator's
# real dotfiles — the smoke must be deterministic across machines. The
# isolated home is instead seeded with fixture awareness evidence: a fake
# `claude` executable (the launch-profile tool binding keys off the argv[0]
# basename), a user-scope slash command, and MCP configs carrying
# credential-shaped values that must never reach the page. This is what lets
# the smoke exercise the scoped builder surface — chip insertion included —
# end to end.
mkdir -p "$TMP/bin" "$TMP/home/.claude/commands" "$TMP/proj"
cat >"$TMP/bin/claude" <<'EOF'
#!/bin/sh
# Fixture agent: bind the tool name, stay alive, do nothing.
exec sleep 300
EOF
chmod +x "$TMP/bin/claude"
cat >"$TMP/home/.claude/commands/smokeprobe.md" <<'EOF'
# smokeprobe

Fixture slash command for the copy-path smoke.
EOF
cat >"$TMP/home/.claude.json" <<'EOF'
{"mcpServers":{"smoke-mcp":{"command":"smokebin","args":["--token","credential-shaped-smoke-secret"],"env":{"SMOKE_KEY":"credential-shaped-smoke-secret"}}}}
EOF
cat >"$TMP/proj/.mcp.json" <<'EOF'
{"mcpServers":{"smoke-project-mcp":{"type":"http","url":"https://smoke.invalid/mcp","headers":{"Authorization":"Bearer credential-shaped-smoke-secret"}}}}
EOF

env \
	HOME="$TMP/home" \
	TU_SESSION_SECRET=ci-copy-smoke-session-secret \
	TU_ADMIN_USER=ci-admin \
	TU_ADMIN_PASSWORD=ci-copy-smoke-password \
	TU_DATA_DIR="$TMP/data" \
	TU_BIND=127.0.0.1 \
	TU_PORT="$PORT" \
	TU_LOCAL_TARGET_MODE=container \
	TU_PROMPT_BUILDER_ENABLED=true \
	"$SERVER_BIN" >"$TMP/server.log" 2>&1 &
PID=$!

ready=0
for _ in $(seq 1 400); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/api/system/health" >/dev/null 2>&1; then
		ready=1
		break
	fi
	if ! kill -0 "$PID" 2>/dev/null; then
		break
	fi
	sleep 0.01
done
if [[ "$ready" != 1 ]]; then
	echo "server did not answer /api/system/health" >&2
	cat "$TMP/server.log" >&2 || true
	exit 1
fi

if ! "$SMOKE_BIN" \
	-url "http://127.0.0.1:$PORT" \
	-user ci-admin \
	-pass ci-copy-smoke-password \
	-claude-bin "$TMP/bin/claude" \
	-session-cwd "$TMP/proj"; then
	echo "--- server log ---" >&2
	cat "$TMP/server.log" >&2 || true
	exit 1
fi
