// Ref: §15 — the multi-generation drain model. An upgrade must never
// strand live sessions: the old generation adopts as retiring — fully
// managed for existing sessions, never receiving new spawns — drains as
// sessions end naturally, and exits when empty. New spawns land on the
// current generation only, because security exposure is a build property.
// This test is the discriminating proof the architecture exists: before
// the drain model, the old generation orphaned unmanaged and the new
// spawn had no placement policy at all.
package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	oldGen = "g_oldbuild0000001"
	newGen = "g_newbuild0000002"
)

// genDirEvidence locates the generation-instance metadata dir carrying a
// session's spawn acceptance — durable proof of which generation owns it.
func genDirEvidence(t *testing.T, stateDir, generation string) []string {
	t.Helper()
	root := filepath.Join(stateDir, "hosts")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), generation+"-") {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out
}

func spawnEvidenceOwner(t *testing.T, stateDir, sessionID string) string {
	t.Helper()
	root := filepath.Join(stateDir, "hosts")
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, e.Name(), "spawns", sessionID+".json")); err == nil {
			return e.Name()
		}
	}
	return ""
}

func TestUpgradeDrainsOldGeneration(t *testing.T) {
	central := startCentral(t)
	node := startNodeGen(t, central.createEnrollment(), oldGen)

	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// session on the OLD build generation — the pre-upgrade world
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("spawn: status %d — %v", code, out)
	}
	sessID, _ := out["session"].(map[string]any)["id"].(string)
	waitFor(t, "session working", 10*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := out["state"].(string)
		return code == 200 && st == "working"
	})
	if owner := spawnEvidenceOwner(t, node.dir, sessID); !strings.HasPrefix(owner, oldGen+"-") {
		t.Fatalf("pre-upgrade session must be owned by the old generation, got owner %q", owner)
	}
	hostsBefore := len(*node.hosts)
	if hostsBefore != 1 {
		t.Fatalf("expected exactly one host pre-upgrade, got %d", hostsBefore)
	}
	oldHost := (*node.hosts)[0]

	// THE UPGRADE: control dies and the new-build control starts. The
	// host keeps its PTYs — process death is the exact production
	// upgrade semantic (binary replacement plus service restart).
	node.cancel()
	node.ctl.Shutdown()
	select {
	case <-node.done:
	case <-time.After(5 * time.Second):
		t.Fatal("control did not stop")
	}
	waitFor(t, "node offline", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})

	lvl := slog.LevelError
	if os.Getenv("E2E_DEBUG") != "" {
		lvl = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	ctl2, err := newTestControl(node.cfg, node.central, node.keys, log, node.hosts)
	if err != nil {
		t.Fatalf("upgraded control construct: %v", err)
	}
	ctl2.SetGenerationForTest(newGen)
	node.ctl = ctl2
	cctx, ccancel := context.WithCancel(context.Background())
	node.cancel = ccancel
	go func() { node.done <- ctl2.Run(cctx) }()

	waitFor(t, "upgraded node re-onlined", 15*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// DRAIN PROOF 1 — the old generation was adopted, not orphaned:
	// input/output still flows through the surviving pre-upgrade shell.
	// Before the drain model this session was alive but unmanaged —
	// input reached no owner and central reconciled it as lost.
	waitFor(t, "two generation hosts managed", 10*time.Second, func() bool {
		return len(*node.hosts) == 2
	})
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach post-upgrade: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)
	deadline := time.Now().Add(15 * time.Second)
	echoed := false
	for time.Now().Before(deadline) && !echoed {
		writeInput(t, ws, "\x15echo drain-$((30+12))\n")
		inner := time.Now().Add(3 * time.Second)
		for time.Now().Before(inner) && !col.contains("drain-42") {
			time.Sleep(30 * time.Millisecond)
		}
		echoed = col.contains("drain-42")
	}
	if !echoed {
		t.Fatal("pre-upgrade session did not echo through the drain — old generation is unmanaged")
	}

	// DRAIN PROOF 2 — placement policy: a post-upgrade spawn must land
	// on the NEW generation even though the old one is wire-compatible.
	code, out = central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("post-upgrade spawn: status %d — %v", code, out)
	}
	sess2, _ := out["session"].(map[string]any)["id"].(string)
	waitFor(t, "post-upgrade session working", 10*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sess2, "")
		st, _ := out["state"].(string)
		return code == 200 && st == "working"
	})
	waitFor(t, "spawn evidence placed", 5*time.Second, func() bool {
		return spawnEvidenceOwner(t, node.dir, sess2) != ""
	})
	owner2 := spawnEvidenceOwner(t, node.dir, sess2)
	if !strings.HasPrefix(owner2, newGen+"-") {
		t.Fatalf("post-upgrade spawn must land on the current generation, got owner %q", owner2)
	}

	// DRAIN PROOF 3 — retirement: ending the old generation's last
	// session drains it — the old host exits rather than hanging around
	// as unmanaged residue, and the new generation keeps serving.
	writeInput(t, ws, "exit\n")
	waitFor(t, "old generation drained and exited", 15*time.Second, func() bool {
		return oldHost.ExitedForTest()
	})

	// the new generation never interrupted: its session still answers
	ws2, err := central.attachSession(sess2, 0, "")
	if err != nil {
		t.Fatalf("attach new-generation session: %v", err)
	}
	defer ws2.CloseNow()
	col2 := startCollector(ws2)
	deadline = time.Now().Add(10 * time.Second)
	alive := false
	for time.Now().Before(deadline) && !alive {
		writeInput(t, ws2, "\x15echo current-$((19+23))\n")
		inner := time.Now().Add(3 * time.Second)
		for time.Now().Before(inner) && !col2.contains("current-42") {
			time.Sleep(30 * time.Millisecond)
		}
		alive = col2.contains("current-42")
	}
	if !alive {
		t.Fatal("current-generation session must survive the old generation's retirement")
	}
}
