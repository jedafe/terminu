# Terminu environment reference

Terminu is configured with `TU_*` environment variables. An optional
`terminu.toml` can hold defaults; precedence is:

```text
environment > terminu.toml > built-in default
```

The config file is read from `./terminu.toml` or `$TU_DATA_DIR/terminu.toml`.
Keys are the variable name without `TU_`, lowercased, with the first `_`
changed to a namespace dot:

```toml
port = 7700
bind = "127.0.0.1"
session.secret = "<long random string>"
admin.user = "admin"
default.shell = "/bin/bash"
local.target_mode = "container"
```

Secrets (`*_SECRET`, `*_KEY`, `*_HASH`) must never be committed or logged.
Use a mode-0600 environment file or your secret manager.

## Boot and storage

| Variable | Default | Meaning |
|---|---:|---|
| `TU_PORT` | `7700` | HTTP/websocket listen port |
| `TU_BIND` | `127.0.0.1` | Listen address. Keep loopback/private behind a TLS proxy |
| `TU_PUBLIC_URL` | empty | External HTTPS origin; also enables `Secure` auth cookies when HTTPS |
| `TU_DATA_DIR` | `./data` | SQLite, scrollback, fixture, and workspace state directory |
| `TU_SQLITE_PATH` | `$TU_DATA_DIR/terminu.db` | SQLite database file (WAL mode) |
| `TU_SESSION_SECRET` | required | Cookie/session-token signing secret |
| `TU_ADMIN_USER` | required for first boot | Initial admin username |
| `TU_ADMIN_PASS_HASH` | alternative first boot | Initial admin password as an argon2id PHC hash |
| `TU_ADMIN_PASSWORD` | alternative first boot | Plaintext only for first boot; hashed into SQLite and never stored |
| `TU_ALLOWED_ORIGINS` | same-origin | Comma/space-separated HTTP(S) origins allowed for websockets and mutating browser requests |
| `TU_LOG_LEVEL` | `info` | Log verbosity: `debug`, `info`, `warn`, `error` |

## Sessions and terminal behavior

| Variable | Default | Meaning |
|---|---:|---|
| `TU_DEFAULT_SHELL` | `/bin/sh` | Fallback shell for new terminal sessions |
| `TU_SESSION_BUFFER_KB` | `512` | Per-session output ring/scrollback cap |
| `TU_MAX_SESSIONS` | `50` | Concurrent live-session ceiling |
| `TU_RECONNECT_WINDOW_S` | `300` | Detached overlay threshold after the last client leaves |
| `TU_SCREEN_SCROLLBACK_ROWS` | `1000` | Headless screen-model scrollback bound used by detection |
| `TU_WS_MAX_FRAME_KB` | `64` | Per-frame websocket read cap |
| `TU_WS_COMPRESSION` | `message` | Websocket compression: `off`, `message`, or `context` |

## Detection

| Variable | Default | Meaning |
|---|---:|---|
| `TU_QUIESCENCE_MS` | `400` | Output silence required before the trigger gate scans for waiting prompts |
| `TU_SCAN_BOTTOM_ROWS` | `12` | Bottom-row scan scope for adapters that use the default scope |
| `TU_ALERT_REARM_S` | `5` | Non-waiting dwell required before another waiting alert can be persisted for a session |

## Agent bootstrap gallery

| Variable | Default | Meaning |
|---|---:|---|
| `TU_AGENTS_ENABLED` | `false` | Master switch for the agent/runtime/model bootstrap gallery. When disabled, catalog reads report `enabled:false` and mutating gallery routes behave as absent |
| `TU_AGENTS_CATALOG` | empty | Optional operator YAML catalog path. Its entries extend or replace embedded entries by `id`; it is reloaded per request so catalog fixes do not require a restart |

TOML keys: `agents.enabled`, `agents.catalog`.

Gallery installs and launches are never silent background execution: structured
install recipes open visible terminal sessions through the execution broker,
and copy-only instructions are never executed by Terminu. Operator catalog
metadata such as affiliate links belongs in the YAML file, not in source.

## Prompt builder

| Variable | Default | Meaning |
|---|---:|---|
| `TU_PROMPT_BUILDER_ENABLED` | `false` | Master switch for the copy-only prompt builder. When disabled, the schema route reports `enabled:false`, other prompt-builder routes behave as absent, and the UI hides the affordance |
| `TU_PROMPT_BUILDER_MCP_CONFIG_MAX_KB` | `256` | Per-file size cap in KiB for passive, redacted MCP-config awareness parsing; must be positive |

TOML keys: `prompt.builder_enabled`, `prompt.builder_mcp_config_max_kb`.

The prompt builder composes text for explicit browser-local copy only. It does
not invoke MCP tools, call an LLM, execute commands, write files, paste, or
send composed text to a terminal. MCP awareness parsing reads bounded local
config files only when the surface is opened or refreshed, returns redacted
typed metadata, and never returns raw config, arguments, environment values,
or credentials.

## Rate limiting and proxying

| Variable | Default | Meaning |
|---|---:|---|
| `TU_RATE_READ_PER_MIN` | `300` | Per-client-IP HTTP read tier; websocket data plane is exempt |
| `TU_RATE_MUTATE_PER_MIN` | `120` | Per-client-IP mutating HTTP tier |
| `TU_TRUSTED_PROXY` | empty | Comma-separated proxy IPs/CIDRs, or `loopback`, whose `X-Forwarded-For` is trusted |

Set `TU_TRUSTED_PROXY` correctly behind a reverse proxy. Without it every
user appears to be the proxy and shares one rate-limit/login-throttle
bucket. Do not set it broadly: a client able to reach Terminu directly
could then spoof `X-Forwarded-For`.

## Placement and host access

| Variable | Default | Meaning |
|---|---:|---|
| `TU_LOCAL_TARGET_MODE` | `container` | `container`, `host`, or `nsenter` |
| `TU_HOST_USER` | empty | User sessions become in `host`/`nsenter` mode. Empty means the service account in host mode |

Placement summary:

- `container`: sessions run inside the container/namespace as the service user.
- `host`: sessions run on the host. If `TU_HOST_USER` differs from the
  service account, spawn goes through non-interactive sudo.
- `nsenter`: privileged containers enter host namespaces. This is an
  explicit deployment-time privilege grant, not a default.

## Development server integration

These affect only the Vite dev server or backend dev proxy behavior; they
are not needed for production single-binary/container operation.

| Variable | Default | Meaning |
|---|---:|---|
| `TU_WEB_DEV_PORT` | `5173` | Vite dev-server listen port |
| `TU_WEB_DEV_API_ORIGIN` | `http://127.0.0.1:7700` | Vite proxy target for `/api` and `/ws` |
| `TU_WEB_DEV_ALLOWED_HOSTS` | empty | Extra comma-separated Vite dev-server hostnames |

## SSH targets and secret store

These knobs are active for native SSH targets. Agent auth additionally
uses the process environment's standard `SSH_AUTH_SOCK` (not a `TU_*`
knob); containers normally do not have one unless the operator explicitly
provides it.

| Variable | Default | Meaning |
|---|---:|---|
| `TU_SSH_KNOWN_HOSTS` | `$TU_DATA_DIR/known_hosts` | SSH host-trust store (TOFU) |
| `TU_SSH_CONNECT_TIMEOUT_S` | `10` | SSH dial timeout — bounds unreachable-host failure |
| `TU_SSH_KEEPALIVE_S` | `30` | SSH keepalive probe cadence — with the probe timeout, bounds silent-partition detection |
| `TU_SSH_PS_INTERVAL_S` | `5` | Remote process-scrape interval per active profile |
| `TU_AUDIT_PROBE_RETENTION_DAYS` | `90` | Retention for successful daemon-probe audit rows; `0` = strict append-only |
| `TU_SECRETS_KEY` | required once secrets exist | Base64-encoded 32-byte key (`openssl rand -base64 32`) for the encrypted secret store holding SSH credentials; boot is fatal if secrets exist without it or with the wrong key — never silently dropped |
| `TU_SECRETS_KEY_ROTATE_FROM` | unset | Boot-time master-key rotation: set alongside a NEW `TU_SECRETS_KEY` with the OLD key here — the store is resealed under the new key before serving, audited as `secrets.rotate`. Idempotent: once rotated, boot warns to unset it rather than failing |

## Deferred/post-v1 knobs

These are registered so future phases do not change meaning, but they have
no active consumer in the current release unless noted.

| Variable | Default | Status |
|---|---:|---|
| `TU_LLM_ENABLED` | `false` | Deferred; LLM features are opt-in and absent by default |
| `TU_LLM_PROVIDER` | empty | Deferred |
| `TU_LLM_ENDPOINT` | empty | Deferred |
| `TU_LLM_API_KEY` | empty | Deferred secret |
| `TU_LLM_MODEL` | empty | Deferred |
| `TU_DOCKER_SOCKET` | `/var/run/docker.sock` | Deferred infrastructure pane |
| `TU_SFTP_ENABLED` | `false` | Deferred SFTP endpoint |
| `TU_SFTP_PORT` | `2022` | Deferred SFTP endpoint |
