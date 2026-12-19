//go:build linux

// Ref: .teos/adr/ADR-014-prompt-action-opt-in.md — the batched pin-identity
// scrape. These tests pin the parse contract the single-round-trip batch
// depends on: output lines self-attribute by operand path, per-operand
// failure is absence rather than corruption, and foreign debris never
// validates as an anchor.
package session

import (
	"strings"
	"testing"
)

func TestParseBatchedStatIdents(t *testing.T) {
	valid := "2049:1777:1446024:2024-03-31 08:41:03.000000000 +0000"
	out := "/proc/101/exe " + valid + "\n" +
		"/proc/202/exe 2049:999:100:2024-06-01 10:00:00.000000000 +0000\n"
	idents := parseBatchedStatIdents(out)
	if len(idents) != 2 {
		t.Fatalf("parsed %d idents, want 2: %v", len(idents), idents)
	}
	if idents[101] != valid {
		t.Fatalf("pid 101 identity = %q, want %q", idents[101], valid)
	}
	if idents[202] != "2049:999:100:2024-06-01 10:00:00.000000000 +0000" {
		t.Fatalf("pid 202 identity wrong: %q", idents[202])
	}
}

func TestParseBatchedStatIdentsSkipsDebrisAndTruncation(t *testing.T) {
	valid := "2049:1777:1446024:2024-03-31 08:41:03.000000000 +0000"
	for _, tc := range []struct {
		name string
		line string
	}{
		{"stat stderr line", "stat: cannot statx '/proc/303/exe': No such file or directory"},
		{"truncated identity", "/proc/303/exe 2049:177"},
		{"non-numeric device", "/proc/303/exe ab:1777:144:2024-01-01 00:00:00.000000000 +0000"},
		{"missing mtime", "/proc/303/exe 2049:1777:1446024:"},
		{"missing identity", "/proc/303/exe "},
		{"no exe suffix", "/proc/303 2049:1777:144:2024-01-01 00:00:00.000000000 +0000"},
		{"not a proc path", "/evil/303/exe " + valid},
		{"non-numeric pid", "/proc/abc/exe " + valid},
		{"empty line", ""},
		{"shell noise", "bash: warning: something"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// the debris line followed by one valid line: the valid one
			// must parse, the debris must not fabricate an entry
			out := tc.line + "\n/proc/404/exe " + valid + "\n"
			idents := parseBatchedStatIdents(out)
			if len(idents) != 1 || idents[404] != valid {
				t.Fatalf("idents = %v, want exactly the valid pid 404 entry", idents)
			}
		})
	}
}

func TestParseBatchedStatIdentsHandlesCRLF(t *testing.T) {
	valid := "2049:1777:1446024:2024-03-31 08:41:03.000000000 +0000"
	// a CRLF endpoint shape must parse — the identity comparison is
	// byte-exact against the invocation measurement, so a trailing \r
	// left in the anchor would silently invalidate every SSH pin
	out := "/proc/101/exe " + valid + "\r\n"
	idents := parseBatchedStatIdents(out)
	if idents[101] != valid {
		t.Fatalf("CRLF identity = %q, want %q — carriage return leaked into the anchor", idents[101], valid)
	}
}

func TestValidStatIdentityShape(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"2049:1777:1446024:2024-03-31 08:41:03.000000000 +0000", true},
		{"0:0:0:x", true}, // the mtime content itself is opaque — only its presence is structural
		{"2049:1777:1446024:", false},
		{"2049:1777:1446024", false},
		{":1777:144:x", false},
		{"2049::144:x", false},
		{"2049:1777::x", false},
		{"a:1:2:x", false},
		{"1:2:3", false},
		{"", false},
	} {
		if got := validStatIdentityShape(tc.in); got != tc.want {
			t.Errorf("%q: got %v, want %v", tc.in, got, tc.want)
		}
	}
	// the measured real-endpoint shape round-trips
	real := "2049:1777:1446024:2024-03-31 08:41:03.000000000 +0000"
	if !strings.Contains(real, " ") || !validStatIdentityShape(real) {
		t.Fatal("the human mtime carries spaces — the shape check must not reject real anchors")
	}
}
