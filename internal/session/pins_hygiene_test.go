package session

import (
	"os"
	"path/filepath"
	"testing"
)

func writePinProbeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pin-probe-fixture")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCentralProbeEnvironmentIsStrictAllowlist(t *testing.T) {
	t.Setenv("TU_PIN_TEST_SECRET", "tu-secret")
	t.Setenv("PIN_FOREIGN_SERVICE_SECRET", "foreign-secret")
	script := writePinProbeScript(t, `if [ -n "$TU_PIN_TEST_SECRET" ] || [ -n "$PIN_FOREIGN_SERVICE_SECRET" ]; then
	echo "environment leaked"
else
	echo "version 1.2.3"
fi
`)
	if got := probeVersionArgvPattern([]string{script, "ignored"}, "", 4096); got != "1.2.3" {
		t.Fatalf("central probe version = %q — environment leaked or measurement failed", got)
	}
}

func TestCentralProbeOutputOverflowFailsMeasurement(t *testing.T) {
	script := writePinProbeScript(t, `echo "version 1.2.3"
i=0
while [ "$i" -lt 2048 ]; do
	printf x
	i=$((i + 1))
done
`)
	if got := probeVersionArgvPattern([]string{script, "ignored"}, "", 1024); got != "" {
		t.Fatalf("overflow measured as version %q — truncated evidence was trusted", got)
	}
}
