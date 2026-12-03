package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Version probes execute third-party binaries from the daemon. They must
// receive the same scrubbed environment as sessions even when the first
// probe form fails and the fallback argv runs.
func TestProbeVersionFallbackDoesNotLeakTUEnv(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "probe-tool")
	script := `#!/bin/sh
if [ -n "$TU_SESSION_SECRET" ]; then
  echo 9.9.9
  exit 0
fi
exit 1
`
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatalf("write probe tool: %v", err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TU_SESSION_SECRET", "secret")
	if got := probeVersion("probe-tool"); got != "" {
		t.Fatalf("probe saw daemon TU_* env and returned version %q", got)
	}
}

// The probe contract covers tools that print versions on stderr — the
// adapter pin must not rot at unknown just because the CLI uses stderr.
func TestProbeVersionReadsStderr(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "stderr-tool")
	script := `#!/bin/sh
echo 1.2.3 >&2
exit 0
`
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatalf("write probe tool: %v", err)
	}
	t.Setenv("PATH", dir)
	if got := probeVersion("stderr-tool"); got != "1.2.3" {
		t.Fatalf("probe version = %q want 1.2.3", got)
	}
}

// Pin probes are daemon-originated executable probes: the exact argv must
// pass through broker.Execute and land in audit_log, not merely execute
// first and bolt an audit row on afterward.
func TestBrokeredPinProbeAuditsExactArgv(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	tool := filepath.Join(dir, "probe-tool")
	script := `#!/bin/sh
[ "$1" = "--version" ] || exit 1
echo 1.2.3
`
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatalf("write probe tool: %v", err)
	}
	t.Setenv("PATH", dir)

	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	m := NewManager(&config.Config{DataDir: dir, LocalTargetMode: "container"}, q, NewEventBus())
	m.SetBroker(broker.New(q))

	done := make(chan string, 1)
	m.pins.Probe("probe-tool", func(st string) { done <- st })
	select {
	case st := <-done:
		if st != "verified" {
			t.Fatalf("pin status = %q, want verified", st)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pin probe did not finish")
	}
	var action, argv, result, actor string
	err = d.QueryRowContext(ctx,
		`SELECT action, argv, result, actor FROM audit_log WHERE action = 'adapter.pin_probe'`).
		Scan(&action, &argv, &result, &actor)
	if err != nil {
		t.Fatalf("pin probe audit row: %v", err)
	}
	if argv != "probe-tool --version" || result != "ok" || actor != "system" {
		t.Fatalf("audit row action=%q argv=%q result=%q actor=%q", action, argv, result, actor)
	}
}
