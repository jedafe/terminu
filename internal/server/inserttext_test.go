package server

import (
	"context"
	"testing"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/inserttext"
)

// ADR-015: the operator opt-in is the first gate and its interpretation
// is exact — exactly "on" enables the feature; every other value,
// including empty and near-misses, is off. The full denial path through
// the ws handler is proven in the e2e insert tests.
func TestInsertTextOptInInterpretation(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"on", true},
		{"off", false},
		{"", false},
		{"yes", false},
		{"ON", false}, // case-sensitive — exactness is the point
		{"1", false},
	} {
		cfg := &config.Config{InsertText: tc.val}
		if got := cfg.InsertTextOn(); got != tc.want {
			t.Errorf("InsertText=%q: got %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestInsertAgentComposerOptInInterpretation(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"on", true},
		{"off", false},
		{"", false},
		{"yes", false},
		{"ON", false},
	} {
		cfg := &config.Config{InsertAgentComposer: tc.val}
		if got := cfg.InsertAgentComposerOn(); got != tc.want {
			t.Errorf("InsertAgentComposer=%q: got %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestComposerClassRequiresSeparateGate(t *testing.T) {
	s := &Server{cfg: &config.Config{InsertAgentComposer: "off"}}
	if s.insertClassPermitted("agent_composer") {
		t.Fatal("composer class permitted while its separate gate is off")
	}
	if !s.insertClassPermitted("canonical_input") || !s.insertClassPermitted("shell_line_editing") {
		t.Fatal("structural input classes must ride the general insert gate alone")
	}
	s.cfg.InsertAgentComposer = "on"
	if !s.insertClassPermitted("agent_composer") {
		t.Fatal("composer class denied while its separate gate is on")
	}
}

func TestComposerGateDeniesBeforeAuditOrGrant(t *testing.T) {
	s := &Server{cfg: &config.Config{InsertAgentComposer: "off"}}
	var reason string
	s.completeInsertText(context.Background(), nil, &auth.Principal{}, "sess", 4, "op", func(r string) {
		reason = r
	}, func() (inserttext.Class, inserttext.Denial) {
		return inserttext.ClassAgentComposer, ""
	})
	if reason != string(inserttext.DenyComposerOptInOff) {
		t.Fatalf("denial = %q, want composer_opt_in_off", reason)
	}
}

func TestCompleteInsertRejectsMalformedClassifierAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		class  inserttext.Class
		denial inserttext.Denial
		want   string
	}{
		{name: "empty class", want: "evidence_unavailable"},
		{name: "invented class", class: "definitely_a_shell", want: "evidence_unavailable"},
		{name: "invented denial", denial: "trust_me", want: "evidence_unavailable"},
		{name: "registered denial", denial: inserttext.DenyForegroundNotShell, want: "foreground_not_shell"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: &config.Config{InsertAgentComposer: "on"}}
			var reason string
			s.completeInsertText(context.Background(), nil, &auth.Principal{}, "sess", 1, "op", func(r string) {
				reason = r
			}, func() (inserttext.Class, inserttext.Denial) {
				return tc.class, tc.denial
			})
			if reason != tc.want {
				t.Fatalf("denial = %q, want %q", reason, tc.want)
			}
		})
	}
}

func TestCompleteInsertDeniesCanonicalPayloadBeyondLineCapacity(t *testing.T) {
	s := &Server{cfg: &config.Config{InsertAgentComposer: "on"}}
	var reason string
	denied := false
	s.completeInsertText(context.Background(), nil, &auth.Principal{}, "sess", inserttext.CanonicalLineCapacityBytes+1, "op", func(r string) {
		reason = r
		denied = true
	}, func() (inserttext.Class, inserttext.Denial) {
		return inserttext.ClassCanonicalInput, ""
	})
	if !denied || reason != string(inserttext.DenyPayloadTooLargeForContext) {
		t.Fatalf("denial = %q (denied=%v), want payload_too_large_for_context", reason, denied)
	}
}
