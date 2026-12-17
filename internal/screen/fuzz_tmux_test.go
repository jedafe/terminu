//go:build linux

package screen

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// Structured fuzz against the tmux oracle: random operation sequences
// from a weighted alphabet of the mechanics real CLIs use — text,
// newlines, cursor motion, erases, insert/delete, scroll regions.
// Deterministic seeds: a failure reproduces exactly, and the seed list
// can grow into a regression corpus. Divergence triage is the point —
// each mismatch is either a model bug or a documented semantic gap.
func fuzzPayload(seed int64, ops int) []byte {
	r := rand.New(rand.NewSource(seed))
	var b strings.Builder
	words := []string{"ls", "total", "drwx", "prompt?", "select", "1.", "2)", "yes", "abcdefgh", "  indented", "中文x"}
	for i := 0; i < ops; i++ {
		switch r.Intn(28) {
		case 0, 1, 2, 3, 4: // text runs dominate — real output is mostly text
			b.WriteString(words[r.Intn(len(words))])
			b.WriteString(" ")
		case 5, 6, 7:
			b.WriteString("\r\n")
		case 8:
			fmt.Fprintf(&b, "\x1b[%d;%dH", 1+r.Intn(24), 1+r.Intn(80))
		case 9:
			fmt.Fprintf(&b, "\x1b[%dA", 1+r.Intn(4))
		case 10:
			fmt.Fprintf(&b, "\x1b[%dB", 1+r.Intn(4))
		case 11:
			fmt.Fprintf(&b, "\x1b[%dC", 1+r.Intn(8))
		case 12:
			fmt.Fprintf(&b, "\x1b[%dD", 1+r.Intn(8))
		case 13:
			b.WriteString("\x1b[K")
		case 14:
			b.WriteString("\x1b[J")
		case 15:
			fmt.Fprintf(&b, "\x1b[%dL", 1+r.Intn(3))
		case 16:
			fmt.Fprintf(&b, "\x1b[%dM", 1+r.Intn(3))
		case 17:
			fmt.Fprintf(&b, "\x1b[%d;%dr", 1+r.Intn(6), 8+r.Intn(16))
		case 18:
			b.WriteString("\x1b[r")
		case 19:
			fmt.Fprintf(&b, "\x1b[%dm", r.Intn(40)) // sgr — text content invariant
		case 20:
			fmt.Fprintf(&b, "\x1b[%d@", 1+r.Intn(3)) // ICH
		case 21:
			fmt.Fprintf(&b, "\x1b[%dP", 1+r.Intn(3)) // DCH
		case 22:
			fmt.Fprintf(&b, "\x1b[%dS", 1+r.Intn(2)) // SU — explicit scroll up
		case 23:
			fmt.Fprintf(&b, "\x1b[%dT", 1+r.Intn(2)) // SD — explicit scroll down
		case 24:
			b.WriteString("\x1b[?1049h") // enter alt screen
		case 25:
			b.WriteString("\x1b[?1049l") // exit alt screen
		case 26:
			b.WriteString("\x1b7") // DECSC — save cursor
		case 27:
			b.WriteString("\x1b8") // DECRC — restore cursor
		}
	}
	return []byte(b.String())
}

func TestTmuxFuzzDifferential(t *testing.T) {
	if testing.Short() {
		t.Skip("fuzz oracle is slow")
	}
	for seed := int64(1); seed <= 24; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			payload := fuzzPayload(seed, 60)
			want, wx, wy := tmuxRenderCursor(t, payload, 80, 24)
			got, gx, gy := goRenderCursor(payload, 80, 24)
			var mismatches []string
			for y := 0; y < 24; y++ {
				w, g := strings.TrimRight(want[y], " "), strings.TrimRight(got[y], " ")
				if w != g {
					mismatches = append(mismatches, fmt.Sprintf("row %d: tmux %q vs go %q", y, w, g))
				}
			}
			// Cursor position is detection truth: scan geometry and
			// proximity windows key off it. Text parity with a divergent
			// cursor is a silent detection break.
			if wx != gx || wy != gy {
				mismatches = append(mismatches, fmt.Sprintf("cursor: tmux %d,%d vs go %d,%d", wx, wy, gx, gy))
			}
			if len(mismatches) != 0 {
				t.Errorf("seed %d: %d divergent facts\n%s\npayload: %q", seed, len(mismatches), strings.Join(mismatches, "\n"), payload)
			}
		})
	}
}

// Regression reproducers minimized by delta-debugging fuzz divergences.
func TestTmuxFuzzReproducers(t *testing.T) {
	if testing.Short() {
		t.Skip("fuzz oracle is slow")
	}
	cases := map[string]string{
		"seed14-cursor-outside-region": "\x1b[2;22r\x1b[3B\x1b[4Ayes ",
		"seed18-dl-outside-region":     "\x1b[3;20r\r\n  indented \r\n\x1b[4A\x1b[2M",
	}
	for name, payloadStr := range cases {
		t.Run(name, func(t *testing.T) {
			payload := []byte(payloadStr)
			want := tmuxRender(t, payload, 80, 24)
			got := goRender(payload, 80, 24)
			for y := 0; y < 24; y++ {
				w, g := strings.TrimRight(want[y], " "), strings.TrimRight(got[y], " ")
				if w != g {
					t.Errorf("row %d: tmux %q vs go %q", y, w, g)
				}
			}
		})
	}
}
