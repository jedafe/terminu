package nctrl

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProbeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "probe-fixture")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Probe children run under a strict allowlist, not merely with TU_*
// removed: unrelated daemon service secrets must never enter the probe
// process environment.
func TestProbeEnvironmentIsStrictAllowlist(t *testing.T) {
	t.Setenv("TU_PROBE_TEST_SECRET", "tu-secret")
	t.Setenv("PROBE_FOREIGN_SERVICE_SECRET", "foreign-secret")
	script := writeProbeScript(t, `if [ -n "$TU_PROBE_TEST_SECRET" ] || [ -n "$PROBE_FOREIGN_SERVICE_SECRET" ]; then
	echo "environment leaked"
else
	echo "version 1.2.3"
fi
`)
	c := &Control{cfg: probeTestCfg()}
	version, outcome, class := c.executeProbe([]string{script, "ignored"}, "")
	if outcome != "ok" || version != "1.2.3" {
		t.Fatalf("probe = version %q outcome %q class %q — environment leaked or measurement failed", version, outcome, class)
	}
}

// Output past the configured cap is corrupt evidence, not a truncated
// successful measurement — even when the prefix begins with a parseable
// version.
func TestProbeOutputOverflowFailsMeasurement(t *testing.T) {
	script := writeProbeScript(t, `echo "version 1.2.3"
i=0
while [ "$i" -lt 2048 ]; do
	printf x
	i=$((i + 1))
done
`)
	cfg := probeTestCfg()
	cfg.ProbeOutputMaxKB = 1
	c := &Control{cfg: cfg}
	version, outcome, _ := c.executeProbe([]string{script, "ignored"}, "")
	if outcome == "ok" || version != "" {
		t.Fatalf("overflow measured as version %q outcome %q — truncated evidence was trusted", version, outcome)
	}
}
