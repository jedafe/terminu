package registry

import (
	"github.com/jedafe/terminu/internal/hostctx"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureAppsPopulatesInitialInventoryOnDemand(t *testing.T) {
	bin := t.TempDir()
	exe := filepath.Join(bin, "reviewtool")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write exe: %v", err)
	}
	t.Setenv("PATH", bin)

	r := New(nil, t.TempDir(), hostctx.Placement{})
	if _, at := r.Apps(); !at.IsZero() {
		t.Fatalf("inventory unexpectedly pre-scanned at %s", at)
	}
	r.EnsureApps()
	entries, at := r.Apps()
	if at.IsZero() {
		t.Fatal("EnsureApps did not stamp scan time")
	}
	for _, e := range entries {
		if e.Name == "reviewtool" && e.Installed && e.Path == bin {
			return
		}
	}
	t.Fatalf("reviewtool missing from inventory: %#v", entries)
}
