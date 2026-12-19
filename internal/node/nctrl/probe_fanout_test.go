package nctrl

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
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

// writeFakeTool materializes a real compiled binary as the fake tool —
// a copy of the system sleep, whose --version prints a parseable X.Y
// token satisfying the test constraint. A shell script can no longer
// stand in: the probe executes /proc/<pid>/exe, which for a script is
// the interpreter — exactly the production semantic — so the fixture
// itself must be a compiled executable, exactly like the tools the
// machinery exists to measure.
func writeFakeTool(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("probe execution harness is linux-shaped")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "faketool")
	data, err := os.ReadFile("/usr/bin/sleep")
	if err != nil {
		t.Skip("system sleep unavailable for the probe harness")
	}
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

// writeBlockingVersionTool compiles a fixture whose --version mode
// announces that it started, blocks on a test-controlled release file,
// and then prints a satisfying version. That controlled window lets the
// pid-reuse regression kill the measured target while the version probe
// is genuinely in flight rather than merely before licensing.
func writeBlockingVersionTool(t *testing.T, startedPath, releasePath string) string {
	t.Helper()
	dir := t.TempDir()
	src := fmt.Sprintf(`package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		_ = os.WriteFile(%q, []byte("started"), 0600)
		for {
			if _, err := os.Stat(%q); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Println("faketool 1.2.3")
		return
	}
	for {
		time.Sleep(time.Hour)
	}
}
`, startedPath, releasePath)
	srcPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "faketool-block")
	cmd := exec.Command("go", "build", "-o", exe, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile blocking fake tool: %v — %s", err, out)
	}
	return exe
}

// spawnFakeTool launches the fake tool as a live process — the probe
// machinery measures a running process through its proc-exe, so the
// harness must provide one.
func spawnFakeTool(t *testing.T, exe string) int {
	t.Helper()
	cmd := exec.Command(exe, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait() // reap — a zombie would keep procfs truth alive for the wrong reason
	})
	pid := cmd.Process.Pid
	// Start returns after fork, not after exec. The production probe
	// intentionally measures /proc/<pid>/exe, so resolving it here before
	// the child has execed would sometimes measure the test binary and
	// correctly fail target_changed. Wait for the kernel's executable
	// identity to become the fixture before handing the pid to the probe.
	deadline := time.Now().Add(2 * time.Second)
	for {
		link, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
		if err == nil && link == exe {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake tool never execed fixture: proc-exe = %q err %v", link, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return pid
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

	// in-flight probe state — as ensureProbe would have registered: the
	// executable is the running process's proc-exe, keyed by inode identity
	pid := spawnFakeTool(t, exe)
	procExe, ident, ok := resolveTargetExeIdentity(pid)
	if !ok {
		t.Fatal("proc-exe identity unresolvable for the live fake tool")
	}
	key := probeKey("faketool", ident)
	c.probes.pins[key] = &probePin{
		tool:       "faketool",
		executable: procExe,
		ident:      ident,
		pid:        pid,
		argvShape:  []string{procExe, "--version"},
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

// TestProbeSurvivesInPlaceUpgradeDeletion is the availability regression:
// the running composer's binary deleted underneath it (the ordinary
// in-place upgrade shape) must probe correctly through the kernel inode
// — before the proc-exe form, readlink saw the " (deleted)" suffix and
// the pin degraded to permanent unknown for exactly the long-running
// sessions where insertion matters most.
func TestProbeSurvivesInPlaceUpgradeDeletion(t *testing.T) {
	exe := writeFakeTool(t)
	pid := spawnFakeTool(t, exe)
	procExe, ident, ok := resolveTargetExeIdentity(pid)
	if !ok {
		t.Fatal("proc-exe identity unresolvable before deletion")
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	// readlink now carries the deleted suffix — the old machinery's
	// refusal point — but the kernel inode identity must be unchanged
	link, _ := os.Readlink(procExe)
	if !strings.HasSuffix(link, " (deleted)") {
		t.Fatalf("expected deleted-suffix readlink, got %q", link)
	}
	_, identAfter, ok := resolveTargetExeIdentity(pid)
	if !ok || identAfter != ident {
		t.Fatal("inode identity did not survive deletion — the kernel mechanism the design relies on is absent")
	}

	c := &Control{
		cfg:           probeTestCfg(),
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		det:           newDetectState(),
		probes:        newProbeState(),
		cls:           newClassifyState(),
		hosts:         map[string]*hostConn{},
		pendingSpawns: map[string]*hostConn{},
	}
	key := probeKey("faketool", ident)
	c.probes.pins[key] = &probePin{
		tool:       "faketool",
		executable: procExe,
		ident:      ident,
		pid:        pid,
		argvShape:  []string{procExe, "--version"},
		constraint: ">=1.0",
		sessionID:  "sess-initiator",
		status:     "unknown",
		probeID:    "prb_deleted",
	}
	c.probes.inFlight = 1

	c.onProbePermit(&ncontrol.ProbePermit{
		Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbePermit},
		ProbeID:  "prb_deleted",
	})

	c.probes.mu.Lock()
	st := c.probes.pins[key].status
	c.probes.mu.Unlock()
	if st != "verified" {
		t.Fatalf("deleted-inode pin status = %q, want verified — the upgrade death is back", st)
	}
}

// TestProbeRefusesMeasurementAfterPidReuse is the execution-time race
// regression: a process death plus pid reuse inside the licensing window
// must fail the probe, never measure whatever binary now occupies the pid.
func TestProbeRefusesMeasurementAfterPidReuse(t *testing.T) {
	exe := writeFakeTool(t)
	pid := spawnFakeTool(t, exe)
	procExe, ident, ok := resolveTargetExeIdentity(pid)
	if !ok {
		t.Fatal("proc-exe identity unresolvable")
	}
	c := &Control{
		cfg:           probeTestCfg(),
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		det:           newDetectState(),
		probes:        newProbeState(),
		cls:           newClassifyState(),
		hosts:         map[string]*hostConn{},
		pendingSpawns: map[string]*hostConn{},
	}
	key := probeKey("faketool", ident)
	c.probes.pins[key] = &probePin{
		tool:       "faketool",
		executable: procExe,
		ident:      ident,
		pid:        pid,
		argvShape:  []string{procExe, "--version"},
		constraint: ">=1.0",
		sessionID:  "sess-initiator",
		status:     "unknown",
		probeID:    "prb_reuse",
	}
	c.probes.inFlight = 1

	// kill the process — the pid's proc-exe now resolves nothing (or, in
	// the worst case, a recycled occupant) — either way the measurement
	// must not happen
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// wait for procfs to drop the entry
	for i := 0; i < 100; i++ {
		if _, _, ok := resolveTargetExeIdentity(pid); !ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	c.onProbePermit(&ncontrol.ProbePermit{
		Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbePermit},
		ProbeID:  "prb_reuse",
	})

	c.probes.mu.Lock()
	st := c.probes.pins[key].status
	c.probes.mu.Unlock()
	if st != "unverified" {
		t.Fatalf("dead target's probe status = %q, want unverified — either a wrong measurement happened or the failure was not honest", st)
	}
}

// The licensing pre-check is not sufficient by itself: /proc/<pid>/exe
// is re-resolved when the version child executes, and the target can die
// inside the measurement window. This regression kills it exactly there;
// the post-execution identity revalidation must discard the otherwise
// successful version output rather than keying another process's measurement
// to the dead target's identity.
func TestProbeRevalidatesTargetIdentityAfterExecution(t *testing.T) {
	started := filepath.Join(t.TempDir(), "probe-started")
	release := filepath.Join(t.TempDir(), "probe-release")
	exe := writeBlockingVersionTool(t, started, release)
	pid := spawnFakeTool(t, exe)
	procExe, ident, ok := resolveTargetExeIdentity(pid)
	if !ok {
		t.Fatal("proc-exe identity unresolvable")
	}
	c := &Control{
		cfg:           probeTestCfg(),
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		det:           newDetectState(),
		probes:        newProbeState(),
		cls:           newClassifyState(),
		hosts:         map[string]*hostConn{},
		pendingSpawns: map[string]*hostConn{},
	}
	key := probeKey("faketool", ident)
	c.probes.pins[key] = &probePin{
		tool: "faketool", executable: procExe, ident: ident, pid: pid,
		argvShape: []string{procExe, "--version"}, constraint: ">=1.0",
		sessionID: "sess-initiator", status: "unknown", probeID: "prb_window",
	}
	c.probes.inFlight = 1

	done := make(chan struct{})
	go func() {
		c.onProbePermit(&ncontrol.ProbePermit{
			Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbePermit},
			ProbeID:  "prb_window",
		})
		close(done)
	}()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("version probe never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill measured target: %v", err)
	}
	if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("probe did not finish after release")
	}

	c.probes.mu.Lock()
	st := c.probes.pins[key].status
	failed := c.probes.pins[key].failedTransient
	c.probes.mu.Unlock()
	if st == "verified" {
		t.Fatal("target death inside the measurement window still produced verified pin evidence")
	}
	if !failed {
		t.Fatalf("discarded measurement was not recorded as transient failure: status=%q", st)
	}
}
