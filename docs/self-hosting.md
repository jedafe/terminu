# Self-hosting Terminu

Terminu is a self-hosted web terminal: one Go binary serves the embedded
web UI, owns the PTYs, detects agent states, and stores state in SQLite.
Detection is observe-and-inform only in v1 — prompt cards show which key
answers a prompt, but no UI action injects it. The terminal itself is
still full shell access by design, so treat every deployment as remote
code execution for the account its sessions run as.

## Release artifacts

Each tagged release publishes:

| Artifact | Name |
|---|---|
| Static Linux binary | `terminu-server-linux-amd64` + `.sha256` on the GitHub release |
| OCI image | `ghcr.io/jedafe/terminu:<tag>` and `ghcr.io/jedafe/terminu:latest` |

The binary embeds the web assets. It needs no Node/Bun runtime, external
database, or asset host.

Verify the binary before first use:

```sh
sha256sum -c terminu-server-linux-amd64.sha256
chmod +x terminu-server-linux-amd64
```

## Required boot configuration

Three values bootstrap a fresh deployment:

```sh
TU_SESSION_SECRET=<long random string>
TU_ADMIN_USER=<admin name>
TU_ADMIN_PASSWORD=<first-boot password>
```

`TU_ADMIN_PASSWORD` is used only when the users table is empty; Terminu
hashes it into SQLite as argon2id and never stores the plaintext. Unset it
after first boot if your environment file is long-lived. You can instead
provide `TU_ADMIN_PASS_HASH` containing an argon2id PHC hash.

Generate a session secret with any CSPRNG, for example:

```sh
openssl rand -base64 32
```

Store it durably in the deployment's environment file. Treat it as stable
operational state: changing it invalidates existing login sessions.

The complete configuration surface is in [environment.md](environment.md).

## Networking and TLS

Terminu speaks plain HTTP/websocket and is designed to sit behind a TLS
terminator such as Caddy, Traefik, or nginx. Do not expose its plain HTTP
port directly to the internet.

Recommended settings behind a public HTTPS reverse proxy:

```sh
TU_BIND=127.0.0.1
TU_PORT=7700
TU_PUBLIC_URL=https://terminal.example.com
TU_ALLOWED_ORIGINS=https://terminal.example.com
TU_TRUSTED_PROXY=loopback
```

- `TU_PUBLIC_URL` makes the auth cookie `Secure` for HTTPS deployments.
- `TU_ALLOWED_ORIGINS` rejects cross-site websocket upgrades and mutating
  browser requests. Include every exact scheme+host users use.
- `TU_TRUSTED_PROXY` is required when clients reach Terminu through a
  reverse proxy; otherwise every user shares the proxy's rate-limit bucket.
  Use `loopback` only when the proxy is local, or list proxy IPs/CIDRs.

The unauthenticated probe is:

```sh
curl -fsS http://127.0.0.1:7700/api/system/health
```

It is intentionally cheap and public for gate/load-balancer health checks.

## Placement 1 — local binary on your own machine

Use this when the machine running Terminu is the machine you want terminal
sessions on. This is the simplest and most honest placement: `local` is
the real filesystem and shell.

```sh
install -m 0755 terminu-server-linux-amd64 ~/.local/bin/terminu-server
mkdir -p ~/.local/share/terminu

TU_SESSION_SECRET="$(openssl rand -base64 32)" \
TU_ADMIN_USER=me \
TU_ADMIN_PASSWORD='choose-a-strong-first-boot-password' \
TU_DATA_DIR="$HOME/.local/share/terminu" \
TU_LOCAL_TARGET_MODE=host \
terminu-server
```

Open `http://127.0.0.1:7700/`, log in, then change or remove the first-boot
password environment value according to your operational practice.

Sessions run as the invoking user. Set `TU_DEFAULT_SHELL` if you do not
want the fallback `/bin/sh` — for example `/bin/bash`, `/bin/zsh`, or
`/bin/fish` when installed.

## Placement 2 — host service under systemd

Use this for an always-available host terminal while keeping the service
itself under a dedicated account. The reference deployment runs the daemon
as `terminu` and spawns sessions as the operator account.

The examples use these names; substitute your own:

- service account: `terminu`
- operator account: `japa`
- deployment root: `/home/terminu`
- private bind: `10.0.25.1:7701`

Create the layout and install the binary:

```sh
sudo useradd --system --create-home --shell /usr/sbin/nologin terminu
sudo install -d -o terminu -g terminu /home/terminu/bin /home/terminu/data
sudo install -m 0755 terminu-server-linux-amd64 /home/terminu/bin/terminu-server
sudo chown terminu:terminu /home/terminu/bin/terminu-server
```

Create `/home/terminu/terminu.env`, mode `0600`, owner `terminu:terminu`:

```sh
TU_SESSION_SECRET=<long random string>
TU_ADMIN_USER=<admin name>
TU_ADMIN_PASSWORD=<first-boot password>
TU_DATA_DIR=/home/terminu/data
TU_LOCAL_TARGET_MODE=host
TU_HOST_USER=japa
TU_DEFAULT_SHELL=/bin/bash
TU_BIND=10.0.25.1
TU_PORT=7701
TU_PUBLIC_URL=https://shell.example.com
TU_ALLOWED_ORIGINS=https://shell.example.com
TU_TRUSTED_PROXY=<proxy ip or cidr>
```

Because sessions are intentionally full operator shells, the service
account needs permission to become `TU_HOST_USER`. A sudoers drop-in such
as `/etc/sudoers.d/terminu` is required:

```sudoers
terminu ALL=(japa) NOPASSWD: ALL
```

Understand what this grants: the `terminu` service can operate as `japa`.
That is the point of host placement. A narrower-looking sudoers rule cannot
meaningfully contain it — a terminal service must be able to execute
arbitrary commands as the target user — so do not treat sudoers syntax as a
security boundary. Isolate the service account and choose container mode if
that privilege grant is unacceptable.

Install `/etc/systemd/system/terminu.service`:

```ini
[Unit]
Description=Terminu web terminal
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=terminu
Group=terminu
WorkingDirectory=/home/terminu
EnvironmentFile=/home/terminu/terminu.env
ExecStart=/home/terminu/bin/terminu-server
Restart=always
RestartSec=2
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

Then:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now terminu
systemctl status terminu
curl -fsS "http://10.0.25.1:7701/api/system/health"
```

Host-mode sessions are spawned through non-interactive sudo as `TU_HOST_USER`,
with structured argv and the requested working directory preserved. The working
directory is entered after the account switch, so private home directories work.
If startup works but spawning fails, check the sudoers entry first — `sudo -n`
cannot prompt.

On a systemd host with separate service/session users, the exact placement can
be smoke-tested without touching the production service:

```sh
scripts/ci/host-placement-smoke.sh \
  dist/terminu-server dist/tu-budget terminu japa
```

## Placement 3 — server container

Use this for the smallest privilege boundary. In container mode `local`
sees only the container filesystem and processes.

```sh
docker run -d --name terminu \
  --restart unless-stopped \
  -p 127.0.0.1:7700:7700 \
  -v terminu-data:/data \
  -e TU_SESSION_SECRET='<long random string>' \
  -e TU_ADMIN_USER='<admin name>' \
  -e TU_ADMIN_PASSWORD='<first-boot password>' \
  ghcr.io/jedafe/terminu:latest
```

Then verify:

```sh
curl -fsS http://127.0.0.1:7700/api/system/health
docker logs terminu
```

Put the published loopback port behind your normal HTTPS proxy when exposing
it beyond the machine. Add `TU_PUBLIC_URL`, `TU_ALLOWED_ORIGINS`, and
`TU_TRUSTED_PROXY` as described above.

Container mode is not a hidden way to manage the host. If the goal is to
manage the host, prefer Placement 1 or 2. The image also contains the
optional `nsenter` path:

```sh
docker run -d --name terminu \
  --user root --privileged --pid host \
  -p 127.0.0.1:7700:7700 \
  -v terminu-data:/data \
  -e TU_SESSION_SECRET='<long random string>' \
  -e TU_ADMIN_USER='<admin name>' \
  -e TU_ADMIN_PASSWORD='<first-boot password>' \
  -e TU_LOCAL_TARGET_MODE=nsenter \
  -e TU_HOST_USER='<host user>' \
  ghcr.io/jedafe/terminu:latest
```

This is deliberately opt-in and privileged. Prefer host deployment unless
container packaging is a hard requirement.

## Reaching another machine

v1 has no separate SSH-target control plane. Run Terminu on the machine it
manages, or use ordinary `ssh` inside a terminal session. A launch profile
whose argv is `["ssh", "-i", "/path/key", "user@host"]` makes a saved
one-tap remote session. Detection on the far side is generic-tier because
the local foreground process is `ssh`.

## Upgrades, restarts, and backups

Binary and container upgrades are replace-and-restart operations:

1. Verify `/api/system/health` on the new build in a dev/staging instance.
2. Schedule the production restart deliberately.
3. Restart and confirm login plus a new session.

A daemon restart ends every live PTY. Session rows remain and are marked
`ended`; finished-session scrollback remains available, but processes do
not migrate across restarts.

Backup while the service is stopped:

```sh
systemctl stop terminu                  # or: docker stop terminu
cp -a /home/terminu/data backup-dir     # use your real TU_DATA_DIR
systemctl start terminu                 # or: docker start terminu
```

`TU_DATA_DIR` contains `terminu.db` (SQLite WAL), scrollback, fixtures,
and other local state. Do not copy a live database directory as your only
backup mechanism.

## Audit log access

Every privileged lifecycle action — spawn, terminate, bulk clear, profile
launch, discovery probe — appends to `audit_log` with actor, action,
target, redacted argv, result, and timestamp.

The authenticated admin API route is `GET /api/audit`. Each row keeps the
stored raw `argv` string for compatibility. Rows written by the current
broker also carry `argv_structured` (the decoded canonical JSON argv array)
and `argv_format: "json_array"`; rows written before canonical audit argv
keep `argv_format: "legacy_text"` and an explicit null structured value —
the API never space-splits old rows and pretends their argument boundaries
are recoverable. Example using a temporary cookie jar:

```sh
curl -fsS -c terminu-cookies.txt \
  -H 'Content-Type: application/json' \
  -d '{"username":"<admin>","password":"<password>"}' \
  http://127.0.0.1:7700/api/auth/login

curl -fsS -b terminu-cookies.txt http://127.0.0.1:7700/api/audit
rm -f terminu-cookies.txt
```

For local operator inspection, SQLite access is also sufficient when the
`sqlite3` CLI is installed:

```sh
sqlite3 /path/to/data/terminu.db \
  "SELECT id, actor, action, target, argv, result, at
   FROM audit_log ORDER BY id DESC LIMIT 50;"
```

The audit log is append-only. Do not edit or delete rows as part of normal
operations; its integrity is part of the security model.

## Troubleshooting

| Symptom | First checks |
|---|---|
| Health probe fails | service logs, `TU_BIND`/`TU_PORT`, proxy target |
| Login works locally but not through proxy | `TU_PUBLIC_URL`, `TU_ALLOWED_ORIGINS`, proxy websocket headers |
| Every client is rate-limited together | configure `TU_TRUSTED_PROXY` for the proxy address |
| Host-mode spawn fails | `TU_HOST_USER`, sudoers, `sudo -n`, target-home traversal; run `scripts/ci/host-placement-smoke.sh` |
| Container cannot see host files | expected in container mode; use host placement or explicit nsenter |
| Shell is not the one expected | set `TU_DEFAULT_SHELL` explicitly |
