package nctrl

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"github.com/jedafe/terminu/internal/proc"
)

// Pin-probe completion must fan scan requests out to EVERY session bound
// to the probed tool — the probe is per-tool while sessions are
// per-binding, and an idle sibling produces no output to re-trigger
// itself. This exercises the real framed host transport (net.Pipe), not
// a mock: the scan request either arrives decodable on the wire or the
// fanout is broken.

type fakeAdapter struct{ tool string }

func (f fakeAdapter) MatchesProcess(string, []string) bool { return true }
func (f fakeAdapter) Detect(adapter.ScreenView, *adapter.SessionCtx) *adapter.StateMatch {
	return nil
}
func (f fakeAdapter) Pin() adapter.AdapterPin {
	return adapter.AdapterPin{Tool: f.tool, Constraint: ">=1.0"}
}

func writeFakeTool(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("probe execution harness is linux-shaped")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "faketool")
	// prints a parseable X.Y.Z version token, as real CLIs do
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho faketool 1.2.3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

// readOneScanRequest reads framed traffic off the host-end pipe until a
// scan_request arrives or the deadline passes, returning its session id.
func readOneScanRequest(t *testing.T, c net.Conn, within time.Duration) (string, bool) {
	t.Helper()
	hc := hcontrol.NewConn(c, 1<<20)
	_ = c.SetReadDeadline(time.Now().Add(within))
	for {
		class, payload, err := hc.ReadFrame()
		if err != nil {
			return "", false
		}
		if class != hcontrol.ClassControl {
			continue
		}
		frame, err := hcontrol.DecodeControl(payload)
		if err != nil {
			continue
		}
		if sr, ok := frame.(*hcontrol.ScanRequest); ok {
			return sr.SessionID, true
		}
	}
}

func TestProbeCompletionFansOutToSiblingSessions(t *testing.T) {
	exe := writeFakeTool(t)
	c := &Control{
		cfg:           probeTestCfg(),
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		det:           newDetectState(),
		probes:        newProbeState(),
		cls:           newClassifyState(),
		hosts:         map[string]*hostConn{},
		pendingSpawns: map[string]*hostConn{},
	}

	// one host owning two sessions, both bound to the same tool
	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()
	h := &hostConn{
		conn:       hcontrol.NewConn(pipeA, 1<<20),
		generation: "g",
		instance:   "i",
		sessions:   map[string]*hcontrol.InventorySession{},
		exits:      map[string]*hcontrol.Exit{},
	}
	h.sessions["sess-initiator"] = &hcontrol.InventorySession{}
	h.sessions["sess-sibling"] = &hcontrol.InventorySession{}
	c.hosts["g/i"] = h

	ad := fakeAdapter{tool: "faketool"}
	for _, sid := range []string{"sess-initiator", "sess-sibling"} {
		sd := c.det.session(sid)
		sd.bound = ad
		sd.lastFG = proc.Info{}
	}

	// in-flight probe state — as ensureProbe would have registered
	key := probeKey("faketool", exe)
	c.probes.pins[key] = &probePin{
		tool:       "faketool",
		executable: exe,
		argvShape:  []string{exe, "--version"},
		constraint: ">=1.0",
		sessionID:  "sess-initiator",
		status:     "unknown",
		probeID:    "prb_test",
	}
	c.probes.inFlight = 1

	got := map[string]bool{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			sid, ok := readOneScanRequest(t, pipeB, 5*time.Second)
			if ok {
				got[sid] = true
			}
		}
	}()

	c.onProbePermit(&ncontrol.ProbePermit{
		Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbePermit},
		ProbeID:  "prb_test",
	})

	<-done
	if !got["sess-initiator"] {
		t.Fatal("scan request never reached the initiating session")
	}
	if !got["sess-sibling"] {
		t.Fatal("scan request never reached the idle sibling — fanout broken")
	}

	// pin must have upgraded through the real execution path
	c.probes.mu.Lock()
	p := c.probes.pins[key]
	st := p.status
	c.probes.mu.Unlock()
	if st != "verified" {
		t.Fatalf("pin status = %q, want verified", st)
	}
}

func probeTestCfg() nodecfg.Config {
	return nodecfg.Config{ProbeTimeoutS: 5, ProbeOutputMaxKB: 64}
}
