# Terminu deployment runbooks

User-facing installation, backup, audit-access, and troubleshooting docs
live in [`../docs/self-hosting.md`](../docs/self-hosting.md). Environment
variables are catalogued for operators in
[`../docs/environment.md`](../docs/environment.md).

This file covers the reference deployment's **dev → prod gate**. Prod
hosts live operator sessions — never restart it directly.

## Reference layout

`shell.japa.to` runs host placement under systemd:

- prod checkout: `/home/japa/terminu/terminu`
- dev checkout: `/home/japa/terminu/repo`
- prod binary: `/home/japa/terminu/bin/terminu-server`
- dev binary: `/home/japa/terminu/bin/terminu-dev`
- prod env/data: `/home/japa/terminu/terminu.env`, `/home/japa/terminu/data`
- dev env/data: `/home/japa/terminu/terminu-dev.env`, `/home/japa/terminu/data-dev`

The checkouts are deliberately distinct so concurrent dev/prod builds can
never collide in `apps/web/build` or `internal/server/web`.

## Standard gate

1. From the dev checkout:

   ```sh
   cd /home/japa/terminu/repo
   bash deploy/shell/update-dev.sh
   ```

   This pulls, builds the SPA, embeds it, builds `bin/terminu-dev`, atomically
   swaps it, and schedules the deferred `terminu-dev` restart.

2. Verify `https://dev.shell.japa.to/`: login, spawn/attach, reconnect,
   prompt cards, palette/context copy, and any feature touched by the diff.

3. Promote the exact tested binary:

   ```sh
   bash deploy/shell/promote.sh
   ```

   Run this from a dev session or an out-of-band shell. The prod restart
   ends every prod PTY, including the caller's if invoked inside prod.
   `promote.sh` refuses that footgun unless `--force` is explicit.

Both deploy scripts accept `--no-restart` for a staged binary swap followed
by an operator-chosen restart.

## Hotfix path

`deploy/shell/update.sh` builds and swaps prod directly. It warns because
it bypasses the dev gate and refuses inside a prod session unless forced.
Use it only when the standard gate is impossible.

## Release artifacts and local verification

The release pipeline scripts are placement-independent. Build artifacts are
stamped with the exact tag, the git describe string, or `dev+<commit>`;
`TERMINU_VERSION` may override that build metadata explicitly. Exporting it
before the smoke gates also makes them assert the health endpoint reports
the same build identity:

```sh
export TERMINU_VERSION="$(scripts/release/build-version.sh)"
scripts/release/build-binary.sh dist/terminu-server
go build -o dist/tu-budget ./cmd/tu-budget
scripts/ci/budget-gates.sh dist/terminu-server dist/tu-budget
docker build --build-arg TERMINU_VERSION="$TERMINU_VERSION" -t terminu:local .
scripts/ci/container-smoke.sh terminu:local dist/tu-budget
```

They assert the §12 hard lines: cold start under 3 s, idle RSS under
150 MB, median input echo under 50 ms with 10 ms simulated one-way
websocket latency, and reconnect resync under 3 s over the real websocket
contract.

The publish steps are executable scripts rather than workflow-only YAML.
Their argument validation and exact command plans can be rehearsed without
touching GitHub or GHCR:

```sh
scripts/release/publish-binary.sh v0.0.0-review dist/terminu-server dist/terminu-server.sha256 --dry-run
scripts/release/publish-container.sh terminu:local jedafe/terminu v0.0.0-review --dry-run
```
