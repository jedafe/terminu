package nodecentral

import (
	"context"
	"testing"

	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// Protocol v1 is a complete pre-classify machine protocol: central must
// degrade the insert feature without writing the additive v2 frame into
// a mixed-generation node whose strict codec would treat it as fatal.
func TestClassifySessionInputDoesNotWriteV2FrameOnProtocolV1(t *testing.T) {
	ch, ws := testChannel(t)
	ch.phase = "reconciled"
	ch.selectedProtocol = 1
	ch.m.channels[ch.nodeID] = ch
	ch.m.mirrors["s_cls"] = newMirror("s_cls", ch.nodeID, 64*1024)

	class, denial := ch.m.ClassifySessionInput(context.Background(), "s_cls")
	if class != "" || denial != "unsupported_target" {
		t.Fatalf("class/denial = %q/%q, want empty/unsupported_target", class, denial)
	}
	ws.mu.Lock()
	frames := len(ws.frames)
	ws.mu.Unlock()
	if frames != 0 {
		t.Fatalf("v1 channel received %d classify frames — mixed-generation protocol break", frames)
	}
}

// The inverse control: a v2 channel does emit the registered round trip.
// The timeout outcome is irrelevant here — the wire shape is the proof.
func TestClassifySessionInputWritesOnProtocolV2(t *testing.T) {
	ch, ws := testChannel(t)
	ch.phase = "reconciled"
	ch.selectedProtocol = 2
	ch.m.cfg.NodeClassifyTimeoutMS = 20
	ch.m.channels[ch.nodeID] = ch
	ch.m.mirrors["s_cls"] = newMirror("s_cls", ch.nodeID, 64*1024)

	_, _ = ch.m.ClassifySessionInput(context.Background(), "s_cls")
	frame, ok := ws.last(t).(*ncontrol.ClassifyRequest)
	if !ok {
		t.Fatalf("frame = %T, want classify_request", ws.last(t))
	}
	if frame.SessionID != "s_cls" || frame.OpID == "" {
		t.Fatalf("malformed classify request: %+v", frame)
	}
}

// Wire answers are validated as a closed exactly-one vocabulary. A node
// cannot invent denial strings, combine a class with a denial, or omit
// both: malformed answers degrade to evidence_unavailable rather than
// shaping client/audit truth.
func TestClassifyResultValidatesExactlyOneClosedVocabularyAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		class      string
		denial     string
		wantClass  string
		wantDenial string
	}{
		{name: "valid class", class: "canonical_input", wantClass: "canonical_input"},
		{name: "valid denial", denial: "foreground_not_shell", wantDenial: "foreground_not_shell"},
		{name: "invented denial", denial: "totally_safe_trust_me", wantDenial: "evidence_unavailable"},
		{name: "class and denial", class: "canonical_input", denial: "foreground_not_shell", wantDenial: "evidence_unavailable"},
		{name: "neither", wantDenial: "evidence_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch, _ := testChannel(t)
			answer := &classifyAnswer{ch: make(chan classifyOutcome, 1)}
			ch.m.clsMu.Lock()
			if ch.m.clsPendings == nil {
				ch.m.clsPendings = map[string]*classifyAnswer{}
			}
			ch.m.clsPendings["op_test"] = answer
			ch.m.clsMu.Unlock()
			ch.classifyResult(&ncontrol.ClassifyResult{
				Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TClassifyResult},
				OpID:     "op_test", SessionID: "s_cls", Class: tc.class, Denial: tc.denial,
			})
			out := <-answer.ch
			if out.class != tc.wantClass || out.denial != tc.wantDenial {
				t.Fatalf("outcome = %q/%q, want %q/%q", out.class, out.denial, tc.wantClass, tc.wantDenial)
			}
		})
	}
}
