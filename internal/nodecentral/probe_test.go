// Ref: .teos/sections/15-remote-node-daemon.md — probe licensing contract:
// shape registry, idempotent replay, conflicting reuse as protocol error,
// single-use licenses, bounded per-node cardinality.
package nodecentral

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// fakeWS captures written control frames for broker assertions.
type fakeWS struct {
	mu     sync.Mutex
	frames [][]byte
}

func (f *fakeWS) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	<-ctx.Done()
	return 0, nil, ctx.Err()
}
func (f *fakeWS) Write(ctx context.Context, mt websocket.MessageType, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames = append(f.frames, append([]byte(nil), data...))
	return nil
}
func (f *fakeWS) Close(code websocket.StatusCode, reason string) error { return nil }
func (f *fakeWS) Ping(ctx context.Context) error                       { return nil }
func (f *fakeWS) SetReadLimit(limit int64)                             {}

func (f *fakeWS) last(t *testing.T) any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.frames) == 0 {
		t.Fatal("no frames written")
	}
	frame, err := ncontrol.DecodeControl(f.frames[len(f.frames)-1])
	if err != nil {
		t.Fatalf("decode written frame: %v", err)
	}
	return frame
}

func testChannel(t *testing.T) (*channel, *fakeWS) {
	t.Helper()
	m, _ := testManager(t)
	ws := &fakeWS{}
	return &channel{m: m, ws: ws, nodeID: "n_test"}, ws
}

func goodProbe() *ncontrol.ProbeRequest {
	return &ncontrol.ProbeRequest{
		Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TProbeRequest},
		ProbeID:    "prb_one",
		SessionID:  "s_one",
		Tool:       "claude",
		Executable: "/usr/local/bin/claude",
		ArgvShape:  []string{"/usr/local/bin/claude", "--version"},
		Reason:     "pin_verify",
	}
}

func TestProbeLicensePermitsValidShape(t *testing.T) {
	ch, ws := testChannel(t)
	if err := ch.probeRequest(context.Background(), goodProbe()); err != nil {
		t.Fatalf("probeRequest: %v", err)
	}
	if _, ok := ws.last(t).(*ncontrol.ProbePermit); !ok {
		t.Fatalf("expected permit, got %T", ws.last(t))
	}
}

func TestProbeShapeValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ncontrol.ProbeRequest)
	}{
		{"relative executable", func(f *ncontrol.ProbeRequest) { f.Executable = "claude"; f.ArgvShape[0] = "claude" }},
		{"argv0 mismatch", func(f *ncontrol.ProbeRequest) { f.ArgvShape[0] = "/other/path" }},
		{"unexpected flag", func(f *ncontrol.ProbeRequest) { f.ArgvShape[1] = "--version; rm -rf /" }},
		{"extra argv", func(f *ncontrol.ProbeRequest) {
			f.ArgvShape = append(f.ArgvShape, "-c", "evil")
		}},
		{"empty tool", func(f *ncontrol.ProbeRequest) { f.Tool = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch, ws := testChannel(t)
			f := goodProbe()
			tc.mutate(f)
			if err := ch.probeRequest(context.Background(), f); err != nil {
				t.Fatalf("probeRequest: %v", err)
			}
			deny, ok := ws.last(t).(*ncontrol.ProbeDeny)
			if !ok {
				t.Fatalf("expected deny, got %T", ws.last(t))
			}
			if deny.Reason != "shape_invalid" {
				t.Fatalf("deny reason = %q, want shape_invalid", deny.Reason)
			}
		})
	}
}

func TestProbeLegacyShapePermitted(t *testing.T) {
	ch, ws := testChannel(t)
	f := goodProbe()
	f.ArgvShape[1] = "version"
	if err := ch.probeRequest(context.Background(), f); err != nil {
		t.Fatalf("probeRequest: %v", err)
	}
	if _, ok := ws.last(t).(*ncontrol.ProbePermit); !ok {
		t.Fatalf("legacy `version` shape must license, got %T", ws.last(t))
	}
}

func TestProbeIdempotentReplay(t *testing.T) {
	ch, ws := testChannel(t)
	ctx := context.Background()
	f := goodProbe()
	if err := ch.probeRequest(ctx, f); err != nil {
		t.Fatalf("first: %v", err)
	}
	// identical retransmission receives the original permit again — the
	// idempotence contract for reconnect evidence loss
	if err := ch.probeRequest(ctx, f); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if _, ok := ws.last(t).(*ncontrol.ProbePermit); !ok {
		t.Fatalf("identical replay must re-receive the permit, got %T", ws.last(t))
	}
}

func TestProbeConflictingReuseIsProtocolError(t *testing.T) {
	ch, _ := testChannel(t)
	ctx := context.Background()
	f := goodProbe()
	if err := ch.probeRequest(ctx, f); err != nil {
		t.Fatalf("first: %v", err)
	}
	mutated := goodProbe()
	mutated.Executable = "/opt/evil/claude"
	mutated.ArgvShape[0] = "/opt/evil/claude"
	err := ch.probeRequest(ctx, mutated)
	if err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("conflicting reuse must be a protocol error, got %v", err)
	}
}

func TestProbeConsumedLicenseNeverReissued(t *testing.T) {
	ch, ws := testChannel(t)
	ctx := context.Background()
	f := goodProbe()
	if err := ch.probeRequest(ctx, f); err != nil {
		t.Fatalf("first: %v", err)
	}
	// the result consumes the license
	ch.probeResult(&ncontrol.ProbeResult{
		Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbeResult},
		ProbeID:  f.ProbeID, Outcome: "ok", Version: "1.2.3",
	})
	// retransmission of a spent probe is a no-op — never a second license
	before := len(ws.frames)
	if err := ch.probeRequest(ctx, f); err != nil {
		t.Fatalf("spent replay: %v", err)
	}
	if len(ws.frames) != before {
		t.Fatalf("spent license must never be re-issued — a frame was written")
	}
}

func TestProbeCardinalityBound(t *testing.T) {
	ch, ws := testChannel(t)
	ctx := context.Background()
	cap := ch.m.cfg.NodeProbeMaxInFlight
	for i := 0; i < cap; i++ {
		f := goodProbe()
		f.ProbeID = strings.Repeat("x", 4) + string(rune('a'+i))
		if err := ch.probeRequest(ctx, f); err != nil {
			t.Fatalf("within-cap request %d: %v", i, err)
		}
	}
	// the next fresh probe exceeds cardinality — deny, never unbounded growth
	over := goodProbe()
	over.ProbeID = "prb_overflow"
	if err := ch.probeRequest(ctx, over); err != nil {
		t.Fatalf("overflow: %v", err)
	}
	deny, ok := ws.last(t).(*ncontrol.ProbeDeny)
	if !ok {
		t.Fatalf("expected deny beyond cardinality, got %T", ws.last(t))
	}
	if deny.Reason != "rate_limited" {
		t.Fatalf("deny reason = %q, want rate_limited", deny.Reason)
	}
}

// The bound is on OUTSTANDING licenses, not lifetime decisions: a spent
// license frees its slot, or a long-lived channel ceases probing after a
// fixed total — detection degrading exactly where it must be strongest.
func TestProbeConsumedLicenseFreesCardinality(t *testing.T) {
	ch, ws := testChannel(t)
	ctx := context.Background()
	cap := ch.m.cfg.NodeProbeMaxInFlight
	first := goodProbe()
	if err := ch.probeRequest(ctx, first); err != nil {
		t.Fatalf("first: %v", err)
	}
	for i := 1; i < cap; i++ {
		f := goodProbe()
		f.ProbeID = "prb_fill_" + string(rune('a'+i))
		if err := ch.probeRequest(ctx, f); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	// spend the first license — its slot must open again
	ch.probeResult(&ncontrol.ProbeResult{
		Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbeResult},
		ProbeID:  first.ProbeID,
	})
	fresh := goodProbe()
	fresh.ProbeID = "prb_after_consume"
	if err := ch.probeRequest(ctx, fresh); err != nil {
		t.Fatalf("post-consume: %v", err)
	}
	if _, ok := ws.last(t).(*ncontrol.ProbePermit); !ok {
		t.Fatalf("expected permit after a license was spent, got %T — consumed licenses must free cardinality", ws.last(t))
	}
}

// Denials are terminal answers, never in-flight: shape-invalid requests
// must not eat the license budget of a healthy channel.
func TestProbeDenialsNeverConsumeCardinality(t *testing.T) {
	ch, ws := testChannel(t)
	ctx := context.Background()
	cap := ch.m.cfg.NodeProbeMaxInFlight
	for i := 0; i < cap*2; i++ {
		f := goodProbe()
		f.ProbeID = "prb_garbage_" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		f.Executable = "relative-not-absolute"
		if err := ch.probeRequest(ctx, f); err != nil {
			t.Fatalf("garbage %d: %v", i, err)
		}
	}
	// a valid probe still licenses — the denials counted nothing
	fresh := goodProbe()
	fresh.ProbeID = "prb_valid_after_garbage"
	if err := ch.probeRequest(ctx, fresh); err != nil {
		t.Fatalf("valid after garbage: %v", err)
	}
	if _, ok := ws.last(t).(*ncontrol.ProbePermit); !ok {
		t.Fatalf("expected permit — denial tombstones must not consume cardinality, got %T", ws.last(t))
	}
}
