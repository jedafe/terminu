// Metadata corruption behavior: corrupt durable evidence is truth-loss
// surfaced honestly — it blocks resurrection of the affected session and
// degrades reported health, never silently vanishing into a duplicate
// process or a clean bill of health.
package ptyhost

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// TestCorruptAcceptanceBlocksSpawn: corrupt acceptance evidence cannot
// prove non-acceptance — the affected spawn is metadata_failure rather
// than a hidden second process, and the damage surfaces as degraded
// health in the next inventory.
func TestCorruptAcceptanceBlocksSpawn(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)

	// plant corrupt evidence for a session this host never saw — the
	// evidence file existing at all means acceptance is undecidable
	dir := filepath.Join(h.stateDir, "hosts", "g_testgeneration-hi_testinstance01", "spawns")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s_never.json"), []byte("{not json!!"), 0600); err != nil {
		t.Fatalf("corrupt write: %v", err)
	}

	h.send(spawnFrame("s_never", "op_nv", 80, 24, []string{"/bin/sh", "-c", "true"}))
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_never"
	}, "corruption-blocked result", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Failed || res.ErrorClass != "metadata_failure" {
		t.Fatalf("corrupt evidence spawn = %s/%s want failed/metadata_failure", res.Outcome, res.ErrorClass)
	}
	// no process exists — corruption never silently spawns
	h.host.mu.Lock()
	_, exists := h.host.sessions["s_never"]
	h.host.mu.Unlock()
	if exists {
		t.Fatalf("session exists despite corrupt evidence")
	}

	// the damage degrades inventory health honestly on re-adoption
	h.closeConn()
	h.readopt()
	if !h.inventory.MetadataLoss {
		t.Fatalf("corrupt evidence not surfaced as metadata loss")
	}
}

// TestCorruptTombstoneDegradesHealth: tombstone evidence corruption is
// truth-loss surfaced in inventory, never a clean bill of health.
func TestCorruptTombstoneDegradesHealth(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_tomb", []string{"/bin/sh", "-c", "true"})
	h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Exit)
		return ok && e.SessionID == "s_tomb"
	}, "exit", 5*time.Second)
	time.Sleep(100 * time.Millisecond)

	p := filepath.Join(h.stateDir, "hosts", "g_testgeneration-hi_testinstance01", "tombstones", "s_tomb.json")
	if err := os.WriteFile(p, []byte("garbage{"), 0600); err != nil {
		t.Fatalf("corrupt write: %v", err)
	}
	h.closeConn()
	h.readopt()
	if !h.inventory.MetadataLoss {
		t.Fatalf("corrupt tombstone not surfaced as metadata loss")
	}
	// the corrupt tombstone's truth is absent rather than invented
	for _, tb := range h.inventory.Tombstones {
		if tb.SessionID == "s_tomb" {
			t.Fatalf("corrupt tombstone truth survived as valid: %+v", tb)
		}
	}
}

// TestMetadataWriteFailureBlocksSpawn: when acceptance persistence itself
// fails, spawn fails before any mutation — the host never becomes an
// untracked session owner.
func TestMetadataWriteFailureBlocksSpawn(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	// make the spawns directory unwritable: replace it with a file so
	// atomicWrite's MkdirAll/rename fails
	dir := filepath.Join(h.stateDir, "hosts", "g_testgeneration-hi_testinstance01", "spawns")
	os.RemoveAll(dir)
	if err := os.WriteFile(dir, []byte("block"), 0600); err != nil {
		t.Fatalf("block write: %v", err)
	}
	h.send(spawnFrame("s_blocked", "op_bl", 80, 24, []string{"/bin/sh", "-c", "true"}))
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_blocked"
	}, "persistence-failed result", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Failed || res.ErrorClass != "metadata_failure" {
		t.Fatalf("unpersistable spawn = %s/%s want failed/metadata_failure", res.Outcome, res.ErrorClass)
	}
	// no process exists: the session never appears in inventory
	time.Sleep(150 * time.Millisecond)
	h.host.mu.Lock()
	_, exists := h.host.sessions["s_blocked"]
	h.host.mu.Unlock()
	if exists {
		t.Fatalf("session exists despite persistence failure — untracked owner")
	}
}
