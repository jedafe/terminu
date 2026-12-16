// Deep-machine integration tests: transport finalization, ring-overflow
// loss repair, reconnect adoption, and retirement drain.
package ptyhost

import (
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// TestReconnectAdoption: control death is a transport boundary, never
// session death — the PTY keeps producing, reconnection re-adopts the same
// generation, and the inventory carries exact truth.
func TestReconnectAdoption(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_survive", []string{"/bin/sh"})
	h.sendInput("s_survive", 1, 1, []byte("echo before\n"))
	time.Sleep(200 * time.Millisecond)

	// control dies — host must keep the PTY alive and finalize the epoch
	h.closeConn()
	time.Sleep(300 * time.Millisecond)

	// the session must still exist in the host — proof of survival
	h.host.mu.Lock()
	_, alive := h.host.sessions["s_survive"]
	h.host.mu.Unlock()
	if !alive {
		t.Fatalf("session died with control — transport boundary violated")
	}

	// re-adopt: the inventory carries the session with finalized input
	h.readopt()
	inv := h.inventory
	var sess *hcontrol.InventorySession
	for i := range inv.Sessions {
		if inv.Sessions[i].SessionID == "s_survive" {
			sess = &inv.Sessions[i]
		}
	}
	if sess == nil {
		t.Fatalf("session missing from re-adoption inventory: %+v", inv.Sessions)
	}
	// after local finalization the epoch is explicitly null
	if sess.InputEpoch != nil {
		t.Fatalf("epoch still open after finalization: %+v", sess.InputEpoch)
	}
	if len(sess.InputFinal) == 0 {
		t.Fatalf("no finalized epoch evidence")
	}
	if sess.InputFinal[0].Epoch != 1 || sess.InputFinal[0].Seen != 1 || sess.InputFinal[0].Applied != 1 {
		t.Fatalf("final positions = %+v want epoch 1 seen 1 applied 1", sess.InputFinal[0])
	}

	// resume with a fresh epoch; bytes typed while disconnected must drain
	base := sess.BaseSeq
	next := sess.NextSeq
	resume := &hcontrol.StreamResume{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TStreamResume},
		SessionID: "s_survive",
		Cursor:    base,
		GrantUpto: next + 1<<20,
		Snapshot:  false,
	}
	h.send(resume)
	h.send(&hcontrol.InputReset{
		Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TInputReset},
		SessionID:  "s_survive",
		InputEpoch: 2,
		ConnID:     "conn_test2",
	})
	// input epoch 2 accepts input; stale epoch 1 input must be discarded
	h.sendInput("s_survive", 1, 2, []byte("STALE"))
	h.sendInput("s_survive", 2, 1, []byte("echo after\n"))
	ack := h.waitControl(func(f any) bool {
		a, ok := f.(*hcontrol.InputAck)
		return ok && a.SessionID == "s_survive" && a.Epoch == 2
	}, "epoch-2 ack", 5*time.Second).(*hcontrol.InputAck)
	if ack.Applied != 1 {
		t.Fatalf("epoch-2 ack = %+v", ack)
	}
	// input_final_ack drops the evidence durably
	h.send(&hcontrol.InputFinalAck{
		Envelope:     hcontrol.Envelope{V: 1, Type: hcontrol.TInputFinalAck},
		SessionID:    "s_survive",
		ThroughEpoch: 1,
	})
	time.Sleep(150 * time.Millisecond)
	ev, err := h.host.meta.readInputFinal()
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	if len(ev.Sessions["s_survive"]) != 0 {
		t.Fatalf("evidence not dropped: %+v", ev.Sessions)
	}
}

// TestLossRepairRingOverflow: a cursor behind base_seq yields explicit
// stream_loss with the correct interval, then the snapshot at its exact
// frontier, then post-frontier bytes — never continuous fabrication.
func TestLossRepairRingOverflow(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	// tiny ring so output overflows it: 4 KiB minimum
	sp := spawnFrame("s_loss", "op_loss", 80, 24, []string{"/bin/sh", "-c", "yes ABCDEFGH | head -c 20000; sleep 5"})
	sp.Output.BufferKB = 4
	h.send(sp)
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_loss"
	}, "spawned", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Spawned {
		t.Fatalf("not spawned")
	}
	// let output flood and overflow the ring without consuming it all.
	// Production is bounded (head -c 20000), so the burst — and with it
	// any proactive overrun loss the live relay emits, the explicit-loss
	// contract doing exactly its job — settles inside this window.
	time.Sleep(400 * time.Millisecond)
	h.mu2.Lock()
	h.binary = nil  // drop mirrored bytes — the test cares about the repair
	h.control = nil // drop proactive overrun losses — the resume's own loss is what this test asserts
	h.mu2.Unlock()

	h.host.mu.Lock()
	s := h.host.sessions["s_loss"]
	h.host.mu.Unlock()
	base, next := s.ring.positions()
	if base == 0 {
		t.Fatalf("ring never overflowed — base still 0, next %d", next)
	}
	t.Logf("ring positions base=%d next=%d", base, next)

	// resume from cursor 0 — long evicted: expect loss + snapshot + frontier
	resume := &hcontrol.StreamResume{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TStreamResume},
		SessionID: "s_loss",
		Cursor:    0,
		GrantUpto: next + 1<<20,
		Snapshot:  true,
	}
	h.send(resume)
	loss := h.waitControl(func(f any) bool {
		l, ok := f.(*hcontrol.StreamLoss)
		return ok && l.SessionID == "s_loss"
	}, "stream_loss", 5*time.Second).(*hcontrol.StreamLoss)
	if loss.LostFrom != 0 {
		t.Fatalf("lost_from = %d want 0", loss.LostFrom)
	}
	if loss.LostTo != base-1 {
		t.Fatalf("lost_to = %d want %d (base-1)", loss.LostTo, base-1)
	}
	if loss.RepairSeq < next {
		t.Fatalf("repair frontier %d behind stream end %d", loss.RepairSeq, next)
	}
	if loss.SnapshotID == "" {
		t.Fatalf("no snapshot identity on a snapshotted loss")
	}
	// the exact snapshot follows before any post-frontier output
	snapcap := h.waitBinary(func(b *binCapture) bool {
		return b.hdr.Type == hcontrol.BSnapshot && b.hdr.SessionID == "s_loss"
	}, "loss snapshot", 5*time.Second)
	if snapcap.hdr.Seq != loss.RepairSeq {
		t.Fatalf("snapshot seq %d != repair frontier %d", snapcap.hdr.Seq, loss.RepairSeq)
	}
	if snapcap.hdr.SnapshotID != loss.SnapshotID {
		t.Fatalf("snapshot id mismatch: frame %q vs loss %q", snapcap.hdr.SnapshotID, loss.SnapshotID)
	}
	raw, err := gridv1.Decompress(snapcap.payload, h.cfg.SnapshotMaxBytes())
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if _, err := gridv1.Decode(raw, h.cfg.SnapshotMaxBytes()); err != nil {
		t.Fatalf("loss snapshot grid invalid: %v", err)
	}
}

// TestRetireWhenEmpty: no new spawns, drain without forced kills, process
// exits after the last exit truth is on the wire.
func TestRetireWhenEmpty(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	spawnOK(t, h, "s_ret", []string{"/bin/sh", "-c", "sleep 30"})
	h.send(&hcontrol.RetireWhenEmpty{Envelope: hcontrol.Envelope{V: 1, Type: hcontrol.TRetireWhenEmpty}})

	// new spawn refused with generation_unavailable
	h.send(spawnFrame("s_new", "op_new", 80, 24, []string{"/bin/sh"}))
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_new"
	}, "refused spawn", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Failed || res.ErrorClass != "generation_unavailable" {
		t.Fatalf("retiring spawn = %s/%s", res.Outcome, res.ErrorClass)
	}

	// terminate the session — exit truth flows, then the host drains
	h.send(&hcontrol.Terminate{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TTerminate},
		OpID:      "op_t",
		SessionID: "s_ret",
	})
	ex := h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Exit)
		return ok && e.SessionID == "s_ret"
	}, "final exit", 8*time.Second).(*hcontrol.Exit)
	if ex.Outcome != hcontrol.OutcomeTerminated {
		t.Fatalf("final outcome = %s", ex.Outcome)
	}
	// the host process logic exits — exitNow closes
	select {
	case <-h.host.exitNow:
	case <-time.After(3 * time.Second):
		t.Fatalf("retiring host never drained")
	}
	// tombstone evidence survives the host on disk
	tombs, _, err := h.host.meta.readTombstones()
	if err != nil || len(tombs) != 1 || tombs[0].SessionID != "s_ret" {
		t.Fatalf("tombstone evidence = %+v, %v", tombs, err)
	}
}

// TestSpawnShellValidation: the shell/argv agreement rule is a wire
// contract — a frame naming a shell different from argv[0] is malformed at
// the codec boundary, surfaced as a protocol_error rather than silently
// interpreted or inventing an unregistered failure class.
func TestSpawnShellValidation(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	sp := spawnFrame("s_mm", "op_mm", 80, 24, []string{"/bin/sh", "-c", "true"})
	sp.Shell = "/bin/bash" // disagrees with argv[0]
	h.send(sp)
	errf := h.waitControl(func(f any) bool {
		e, ok := f.(*hcontrol.Error)
		return ok && e.Code == "protocol_error"
	}, "protocol error", 5*time.Second).(*hcontrol.Error)
	if !strings.Contains(errf.Message, "disagrees") {
		t.Fatalf("protocol error message = %q", errf.Message)
	}
	// malformed input is fatal to the incarnation — never silently ignored
	h.waitClosed(5 * time.Second)
}

// TestInteractiveLoginShell: empty argv execs the shell as [shell, -l].
func TestInteractiveLoginShell(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)
	sp := spawnFrame("s_login", "op_login", 80, 24, nil)
	sp.Shell = "/bin/sh"
	h.send(sp)
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_login"
	}, "login spawn", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Spawned {
		t.Fatalf("interactive spawn failed: %s", res.ErrorClass)
	}
	// the shell is alive and answers input
	h.sendInput("s_login", 1, 1, []byte("echo marker$((6*7))\n"))
	deadline := time.Now().Add(5 * time.Second)
	found := false
	var collected []byte
	for time.Now().Before(deadline) && !found {
		h.mu2.Lock()
		for _, b := range h.binary {
			if b.hdr.Type == hcontrol.BOutput && b.hdr.SessionID == "s_login" {
				collected = append(collected, b.payload...)
			}
		}
		h.binary = nil
		h.mu2.Unlock()
		if strings.Contains(string(collected), "marker42") {
			found = true
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !found {
		t.Fatalf("interactive shell never answered: %q", collected)
	}
}
