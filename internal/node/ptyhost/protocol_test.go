package ptyhost

import (
	"testing"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

func TestHostReadyProtocolMixedGenerationOverlap(t *testing.T) {
	// A v2 host adopted by a v1 control selects protocol 1. That is the
	// maximum overlap, not a downgrade — additive v2 frames simply stay
	// unused on this incarnation.
	ready := &hcontrol.HostReady{Protocol: 1, ControlProtoMin: 1, ControlProtoMax: 1}
	if err := validateHostReadyProtocol(ready); err != nil {
		t.Fatalf("v1 overlap rejected by v2 host: %v", err)
	}

	// Same-generation peers select v2.
	ready = &hcontrol.HostReady{Protocol: 2, ControlProtoMin: 1, ControlProtoMax: 2}
	if err := validateHostReadyProtocol(ready); err != nil {
		t.Fatalf("v2 overlap rejected: %v", err)
	}

	// A v2-capable pair selecting v1 is a true downgrade/drift shape.
	ready = &hcontrol.HostReady{Protocol: 1, ControlProtoMin: 1, ControlProtoMax: 2}
	if err := validateHostReadyProtocol(ready); err == nil {
		t.Fatal("below-overlap protocol selection accepted")
	}
}
