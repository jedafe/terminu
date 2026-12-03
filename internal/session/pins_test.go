package session

import (
	"os"
	"path/filepath"
	"testing"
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
