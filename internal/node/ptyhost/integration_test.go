// End-to-end 7.04 truth tests: spawn/lifecycle/exit, input epochs, output
// credit, loss/snapshot repair, reconnect adoption, retirement — driven
// through the control-side harness exactly as the wire contract specifies.
package ptyhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/hcontrol"
)

func waitAdopted(t *testing.T, h *harness) {
	t.Helper()
	h.waitForAdopt(5 * time.Second)
	if h.hello == nil {
		t.Fatalf("no host_hello captured")
	}
	if h.inventory == nil {
		t.Fatalf("no inventory captured")
	}
}

func spawnOK(t *testing.T, h *harness, sessionID string, argv []string) {
	t.Helper()
	h.send(spawnFrame(sessionID, "op_"+sessionID, 80, 24, argv))
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == sessionID
	}, "spawn_result "+sessionID, 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Spawned {
		t.Fatalf("spawn %s outcome = %s class %s", sessionID, res.Outcome, res.ErrorClass)
	}
}

func TestLifecycleExitTruth(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)

	spawnOK(t, h, "s_echo", []string{"/bin/sh", "-c", "printf hello; exit 0"})
	// output must flow as ordered contiguous bytes
	out, _ := h.drainOutput("s_echo", 0, 5, 5*time.Second)
	if string(out) != "hello" {
		t.Fatalf("output = %q want hello", out)
	}
	// exit truth: outcome exit, code 0 present — never an invention
	ex := h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Exit)
		return ok && e.SessionID == "s_echo"
	}, "exit s_echo", 5*time.Second).(*hcontrol.Exit)
	if ex.Outcome != hcontrol.OutcomeExit || !ex.CodePresent || ex.Code == nil || *ex.Code != 0 {
		t.Fatalf("exit = %+v", ex)
	}
	// tombstone persisted before/around emission
	tombs, _, err := h.host.meta.readTombstones()
	if err != nil || len(tombs) != 1 {
		t.Fatalf("tombstones = %v, %v", tombs, err)
	}
	if tombs[0].SessionID != "s_echo" || !tombs[0].CodePresent || *tombs[0].Code != 0 {
		t.Fatalf("tombstone = %+v", tombs[0])
	}
}

func TestNonzeroExitCode(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_fail", []string{"/bin/sh", "-c", "exit 42"})
	ex := h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Exit)
		return ok && e.SessionID == "s_fail"
	}, "exit", 5*time.Second).(*hcontrol.Exit)
	if ex.Code == nil || *ex.Code != 42 {
		t.Fatalf("exit code = %+v", ex)
	}
}

func TestSpawnIdempotenceAndConflict(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	argv := []string{"/bin/sh", "-c", "sleep 30"}
	spawnOK(t, h, "s_idem", argv)
	// identical retry: spawned again — the original truth, no second PTY
	h.send(spawnFrame("s_idem", "op_retry", 80, 24, argv))
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.OpID == "op_retry"
	}, "retry result", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Spawned {
		t.Fatalf("idempotent retry = %s", res.Outcome)
	}
	// different parameters: conflict, never a second process
	diff := spawnFrame("s_idem", "op_conflict", 80, 24, []string{"/bin/sh", "-c", "sleep 31"})
	h.send(diff)
	res = h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.OpID == "op_conflict"
	}, "conflict result", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Failed || res.ErrorClass != "conflict" {
		t.Fatalf("conflict = %s/%s", res.Outcome, res.ErrorClass)
	}
}

func TestSpawnExecFailure(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK := spawnFrame("s_bad", "op_bad", 80, 24, []string{"/nonexistent-binary-xyz"})
	spawnOK.Shell = "/nonexistent-binary-xyz"
	h.send(spawnOK)
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_bad"
	}, "spawn failure", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Failed || res.ErrorClass != "exec_failed" {
		t.Fatalf("failure = %s/%s", res.Outcome, res.ErrorClass)
	}
	// failed evidence is durable
	accepts, _, _ := h.host.meta.readSpawnAcceptances()
	if accepts["s_bad"] == nil || accepts["s_bad"].State != "failed" {
		t.Fatalf("no failed acceptance evidence: %+v", accepts)
	}
}

func TestTerminateOutcome(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_term", []string{"/bin/sh", "-c", "sleep 60"})
	h.send(&hcontrol.Terminate{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TTerminate},
		OpID:      "op_term",
		SessionID: "s_term",
	})
	ex := h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Exit)
		return ok && e.SessionID == "s_term"
	}, "terminate exit", 8*time.Second).(*hcontrol.Exit)
	if ex.Outcome != hcontrol.OutcomeTerminated {
		t.Fatalf("outcome = %s want terminated", ex.Outcome)
	}
	// a TERM'd sleep dies by signal — the shell-visible status is 128+15
	if ex.CodePresent && ex.Code != nil && *ex.Code != 143 && *ex.Code != 0 {
		t.Fatalf("signal-derived code = %d", *ex.Code)
	}
}

func TestInputEchoAndAck(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_in", []string{"/bin/sh"})
	// type `echo hi` + newline — ack positions must track exactly
	input := "echo hi\n"
	h.sendInput("s_in", 1, 1, []byte(input))
	ack := h.waitControl(func(f any) bool {
		a, ok := f.(*hcontrol.InputAck)
		return ok && a.SessionID == "s_in"
	}, "input_ack", 5*time.Second).(*hcontrol.InputAck)
	if ack.Epoch != 1 || ack.Applied != 1 {
		t.Fatalf("ack = %+v", ack)
	}
	out, _ := h.drainOutput("s_in", 0, 2, 5*time.Second)
	if !strings.Contains(string(out), "hi") && len(out) == 0 {
		t.Fatalf("no echo output")
	}
}

func TestInputOutOfOrderIsProtocolError(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_ord", []string{"/bin/sh"})
	// skip seq 1 — a hole inside the epoch is corruption
	h.sendInput("s_ord", 1, 2, []byte("x"))
	h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Error)
		return ok && e.Code == "protocol_error"
	}, "protocol error", 5*time.Second)
}

func TestCreditBackpressure(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	// spawn with tight initial credit
	sp := spawnFrame("s_credit", "op_credit", 80, 24, []string{"/bin/sh", "-c", "yes abcdefgh | head -c 100000; exit 0"})
	sp.Output.GrantUpto = 100
	h.send(sp)
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_credit"
	}, "spawned", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Spawned {
		t.Fatalf("not spawned")
	}
	// drain exactly the credited bytes — then output must stop
	got, cursor := h.drainOutput("s_credit", 0, 100, 5*time.Second)
	if len(got) != 100 {
		t.Fatalf("got %d bytes want exactly the 100 credited", len(got))
	}
	// no more output should arrive without credit renewal
	time.Sleep(300 * time.Millisecond)
	h.mu2.Lock()
	extra := 0
	for _, b := range h.binary {
		if b.hdr.Type == hcontrol.BOutput && b.hdr.SessionID == "s_credit" {
			extra++
		}
	}
	h.mu2.Unlock()
	if extra != 0 {
		t.Fatalf("output flowed beyond the credit frontier — %d extra frames", extra)
	}
	// renew credit — flow resumes
	h.send(&hcontrol.OutputGrant{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TOutputGrant},
		SessionID: "s_credit",
		GrantUpto: 200,
	})
	_, cursor = h.drainOutput("s_credit", cursor, 100, 5*time.Second)
	if cursor != 200 {
		t.Fatalf("cursor = %d want 200", cursor)
	}
}

func TestResizeApplied(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_resize", []string{"/bin/sh", "-c", "sleep 20"})
	h.send(&hcontrol.Resize{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TResize},
		SessionID: "s_resize",
		Cols:      132, Rows: 43,
	})
	st := h.waitControl(func(f any) bool {
		s, ok := f.(*hcontrol.StreamState)
		return ok && s.SessionID == "s_resize"
	}, "stream_state resize", 5*time.Second).(*hcontrol.StreamState)
	if st.Cols != 132 || st.Rows != 43 {
		t.Fatalf("applied dims = %dx%d", st.Cols, st.Rows)
	}
	// protocol ceiling clamps honestly
	h.send(&hcontrol.Resize{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TResize},
		SessionID: "s_resize",
		Cols:      9999, Rows: 9999,
	})
	st = h.waitControl(func(f any) bool {
		s, ok := f.(*hcontrol.StreamState)
		return ok && s.SessionID == "s_resize" && s.Cols != 132
	}, "stream_state clamped", 5*time.Second).(*hcontrol.StreamState)
	if st.Cols != 512 || st.Rows != 256 {
		t.Fatalf("clamped dims = %dx%d want 512x256", st.Cols, st.Rows)
	}
}

func TestSnapshotRequestOrdered(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_snap", []string{"/bin/sh", "-c", "printf hello-world; sleep 20"})
	h.drainOutput("s_snap", 0, 11, 5*time.Second)
	h.send(&hcontrol.SnapshotRequest{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TSnapshotRequest},
		SessionID: "s_snap",
		Purpose:   hcontrol.PurposeRepair,
	})
	cap := h.waitBinary(func(b *binCapture) bool {
		return b.hdr.Type == hcontrol.BSnapshot && b.hdr.SessionID == "s_snap"
	}, "snapshot frame", 5*time.Second)
	if cap.hdr.SnapshotID == "" || !strings.HasPrefix(cap.hdr.SnapshotID, "snap_") {
		t.Fatalf("snapshot id = %q", cap.hdr.SnapshotID)
	}
	if cap.hdr.Encoding != hcontrol.EncodingGridGzip {
		t.Fatalf("encoding = %q", cap.hdr.Encoding)
	}
	raw, err := gridv1.Decompress(cap.payload, 4*1024*1024)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	g, err := gridv1.Decode(raw, 4*1024*1024)
	if err != nil {
		t.Fatalf("grid decode: %v", err)
	}
	if g.Cols != 80 || g.Rows != 24 {
		t.Fatalf("grid dims = %dx%d", g.Cols, g.Rows)
	}
	// the captured screen must contain what the shell printed
	row := ""
	for x := 0; x < 11 && x < g.Cols; x++ {
		if g.Cells[0][x].Rune != 0 {
			row += string(g.Cells[0][x].Rune)
		}
	}
	if !strings.Contains(row, "hello") {
		t.Fatalf("grid row0 = %q want hello visible", row)
	}
}

func TestMetadataWritten(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_meta", []string{"/bin/sh", "-c", "sleep 20"})
	// runtime identity written before host_hello
	if _, err := os.Stat(filepath.Join(h.stateDir, "hosts", "g_testgeneration-hi_testinstance01", "runtime.json")); err != nil {
		t.Fatalf("runtime.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.stateDir, "hosts", "g_testgeneration-hi_testinstance01", "spawns", "s_meta.json")); err != nil {
		t.Fatalf("spawn acceptance missing: %v", err)
	}
}
