package nctrl

import (
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// A draining v1 host owns valid sessions but does not know the additive
// classify frame. Control must answer unsupported without writing it:
// the strict host codec treats unknown frames as connection-fatal.
func TestClassifyRequestDoesNotWriteV2FrameToProtocolV1Host(t *testing.T) {
	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()

	h := &hostConn{
		conn:       hcontrol.NewConn(pipeA, 1<<20),
		generation: "g",
		instance:   "i",
		protocol:   1,
		sessions:   map[string]*hcontrol.InventorySession{"s_old": {}},
		exits:      map[string]*hcontrol.Exit{},
	}
	c := &Control{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		cls:           newClassifyState(),
		hosts:         map[string]*hostConn{"g/i": h},
		pendingSpawns: map[string]*hostConn{},
	}

	done := make(chan struct{})
	go func() {
		c.onClassifyRequest(&ncontrol.ClassifyRequest{
			Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TClassifyRequest},
			OpID:      "cls_old",
			SessionID: "s_old",
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("v1 classification gate blocked — it must answer without host I/O")
	}

	_ = pipeB.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	hc := hcontrol.NewConn(pipeB, 1<<20)
	class, payload, err := hc.ReadFrame()
	if err == nil {
		t.Fatalf("v1 host received frame class=%d payload=%s — protocol break", class, payload)
	}

	c.cls.mu.Lock()
	pending := len(c.cls.pendings)
	c.cls.mu.Unlock()
	if pending != 0 {
		t.Fatalf("unsupported v1 invocation left %d pendings", pending)
	}
}

// Composer escalation causality is exact-gate correlation, not arrival
// order. A scan captured before invocation may be evaluated after the
// invocation arms; it must never settle the operation. Only the host's
// synchronously captured invocation gate resolves it — positively or
// negatively.
func TestClassifyEscalationIgnoresStaleScanAndResolvesExactGate(t *testing.T) {
	c := &Control{cls: newClassifyState()}
	composer := &adapter.StateMatch{
		State:      domain.StateWaitingForInput,
		Kind:       domain.WaitFreetext,
		Confidence: domain.ConfidenceHigh,
		Prompt:     &adapter.Prompt{Kind: domain.WaitFreetext},
		Evidence:   "fixture",
	}

	c.cls.pendings["op_positive"] = &pendingClassify{
		opID: "op_positive", sessionID: "s", escalating: true,
		baseDenial: "foreground_not_shell", scanGateID: "gate_invocation",
	}
	c.resolveClassifyEscalation("s", "gate_pre_invocation", composer)
	c.cls.mu.Lock()
	_, still := c.cls.pendings["op_positive"]
	c.cls.mu.Unlock()
	if !still {
		t.Fatal("stale pre-invocation scan settled the positive escalation")
	}
	c.resolveClassifyEscalation("s", "gate_invocation", composer)
	c.cls.mu.Lock()
	_, still = c.cls.pendings["op_positive"]
	c.cls.mu.Unlock()
	if still {
		t.Fatal("exact invocation-time scan did not settle the positive escalation")
	}

	c.cls.pendings["op_negative"] = &pendingClassify{
		opID: "op_negative", sessionID: "s", escalating: true,
		baseDenial: "foreground_not_shell", scanGateID: "gate_invocation",
	}
	c.resolveClassifyEscalation("s", "gate_unrelated", nil)
	c.cls.mu.Lock()
	_, still = c.cls.pendings["op_negative"]
	c.cls.mu.Unlock()
	if !still {
		t.Fatal("unrelated negative scan settled the escalation")
	}
	c.resolveClassifyEscalation("s", "gate_invocation", nil)
	c.cls.mu.Lock()
	_, still = c.cls.pendings["op_negative"]
	c.cls.mu.Unlock()
	if still {
		t.Fatal("exact invocation-time negative evidence did not settle the escalation")
	}
}
