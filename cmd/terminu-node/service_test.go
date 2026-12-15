package main

import (
	"strings"
	"testing"
)

// The unit text is spec-fixed verbatim — KillMode=process is
// load-bearing because control restart must not sweep PTY hosts.
func TestUnitTextSpecShape(t *testing.T) {
	unit, err := unitText("/home/u/.local/share/terminu-node", "/home/u/.local/share/terminu-node")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ExecStart=%h/.local/bin/terminu-node run",
		"KillMode=process",
		"Restart=always",
		"WantedBy=default.target",
		"Type=simple",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "Environment=") {
		t.Fatal("default state dir must not propagate — the unit inherits the catalogued default naturally")
	}
}

func TestUnitTextStateDirPropagation(t *testing.T) {
	unit, err := unitText("/opt/custom state", "/home/u/.local/share/terminu-node")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unit, `Environment=TU_NODE_STATE_DIR="/opt/custom state"`) {
		t.Fatalf("state dir propagation malformed:\n%s", unit)
	}
}

func TestSystemdEnvEscape(t *testing.T) {
	esc, err := systemdEnvEscape(`/path/with "quotes" and \backslash`)
	if err != nil {
		t.Fatal(err)
	}
	if esc != `"/path/with \"quotes\" and \\backslash"` {
		t.Fatalf("escape = %s", esc)
	}
	if _, err := systemdEnvEscape("/path/with\nnewline"); err == nil {
		t.Fatal("newline must refuse — silent mangling is worse than refusal")
	}
}
