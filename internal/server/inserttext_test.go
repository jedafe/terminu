package server

import (
	"testing"

	"github.com/jedafe/terminu/internal/config"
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
