// Ref: .teos/specs/adapter-design.md — VersionPattern extraction
// discipline. Pins the noise-rejection property the declaration exists
// for, and documents the default shape's known noise sensitivity.
package adapter

import "testing"

func TestExtractVersionShapes(t *testing.T) {
	cases := []struct{ out, pat, want string }{
		{"devin 3000.17.20 (5f23852263c1)", `devin\s+v?(\d+\.\d+\.\d+)`, "3000.17.20"},
		{"built with go1.24.2 — devin 3000.16.0", `devin\s+v?(\d+\.\d+\.\d+)`, "3000.16.0"}, // noise skipped
		{"built with go1.24.2 — devin 3000.16.0", "", "1.24.2"},                             // default noise defect documented
		{"devin 3000.16.0", "", "3000.16.0"},
		{"1.0.5 (Claude Code)", "", "1.0.5"},
		{"no version here", `devin\s+v?(\d+\.\d+\.\d+)`, ""},
		{"garbage", "", ""},
	}
	for _, c := range cases {
		if got := ExtractVersion(c.out, c.pat); got != c.want {
			t.Errorf("ExtractVersion(%q, %q) = %q, want %q", c.out, c.pat, got, c.want)
		}
	}
}
