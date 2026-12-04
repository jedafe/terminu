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
if [ "$1" = "--version" ]; then
  exit 1
fi
if [ "$1" = "version" ]; then
  echo 1.2.3
  exit 0
fi
exit 1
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
	rows, err := d.QueryContext(ctx,
		`SELECT argv, result, actor FROM audit_log WHERE action = 'adapter.pin_probe' ORDER BY id`)
	if err != nil {
		t.Fatalf("pin probe audit rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var got [][3]string
	for rows.Next() {
		var argv, result, actor string
		if err := rows.Scan(&argv, &result, &actor); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		got = append(got, [3]string{argv, result, actor})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit rows: %v", err)
	}
	want := [][3]string{
		{tool + " --version", "error", "system"},
		{tool + " version", "ok", "system"},
	}
	if len(got) != len(want) {
		t.Fatalf("audit rows = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("audit row %d = %#v, want %#v", i, got[i], want[i])
		}
	}
}
