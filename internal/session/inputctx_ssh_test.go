// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — the remote
// line-discipline parse, pinned against the empirically verified stty
// -g field ordering (iflag:oflag:cflag:lflag:cc… — verified numerically
// against tcgetattr on a live PTY).
package session

import (
	"testing"

	"github.com/jedafe/terminu/internal/proc"
)

func TestParseSttyG(t *testing.T) {
	for _, tc := range []struct {
		name         string
		out          string
		icanon, echo bool
		wantErr      bool
	}{
		// captured live: canonical cat — lflag 8a3b has ICANON+ECHO set
		{"canonical captured", "500:5:bf:8a3b:3:1c:7f:15:4:0:1:0:11:13:1a:0:12:f:17:16:0:0:0:0:0:0:0:0:0:0:0:0:0:0:0:0", true, true, false},
		// captured live: raw mode — lflag a00 has neither
		{"raw captured", "0:4:bf:a00:3:1c:7f:15:4:0:1:0:11:13:1a:0:12:f:17:16:0:0:0:0:0:0:0:0:0:0:0:0:0:0:0:0", false, false, false},
		// canonical echo-suppressed (sudo shape): 8a33 clears the 0x8 bit
		{"hidden canonical", "500:5:bf:8a33:3:1c:7f:15:4:0:1:0:11:13:1a:0:12:f:17:16:0:0:0:0:0:0:0:0:0:0:0:0:0:0:0:0", true, false, false},
		{"too few fields", "500:5:bf", false, false, true},
		{"non-hex lflag", "500:5:bf:zz:3", false, false, true},
		{"empty", "", false, false, true},
	} {
		ic, ec, err := parseSttyG(tc.out)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: want error, got icanon=%v echo=%v", tc.name, ic, ec)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
			continue
		}
		if ic != tc.icanon || ec != tc.echo {
			t.Errorf("%s: got icanon=%v echo=%v, want %v/%v", tc.name, ic, ec, tc.icanon, tc.echo)
		}
	}
}

func TestScrapeBindingEdges(t *testing.T) {
	shell := procInfoForEdgeTest(10, "sh", "/bin/sh")
	devin := procInfoForEdgeTest(11, "devin", "/opt/devin")
	edges := scrapeBindingEdges(
		map[string]proc.Info{"same": shell, "move": shell, "gone": shell},
		map[string]proc.Info{"same": shell, "move": devin, "new": devin},
	)
	got := map[string]bool{}
	for _, id := range edges {
		got[id] = true
	}
	for _, want := range []string{"move", "gone", "new"} {
		if !got[want] {
			t.Fatalf("missing edge %s in %v", want, edges)
		}
	}
	if got["same"] {
		t.Fatalf("unchanged binding emitted as edge: %v", edges)
	}
}

func procInfoForEdgeTest(pid int, comm, argv0 string) proc.Info {
	return proc.Info{PID: pid, PGID: pid, Comm: comm, Argv: []string{argv0}}
}

func TestScrapePinIdentityEdges(t *testing.T) {
	oldIDs := map[string]string{"k1": "inode1", "k2": "inode2"}
	nextIDs := map[string]string{"k1": "inode1", "k2": "inode2b", "k3": "inode3"}
	oldOwners := map[string]string{"k1": "s1", "k2": "s2"}
	nextOwners := map[string]string{"k1": "s1", "k2": "s2", "k3": "s3"}
	edges := scrapePinIdentityEdges(oldIDs, nextIDs, oldOwners, nextOwners)
	got := map[string]bool{}
	for _, id := range edges {
		got[id] = true
	}
	if got["s1"] || !got["s2"] || !got["s3"] {
		t.Fatalf("identity edges = %v, want s2/s3 only", edges)
	}
}
