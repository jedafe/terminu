// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — the remote
// line-discipline parse, pinned against the empirically verified stty
// -g field ordering (iflag:oflag:cflag:lflag:cc… — verified numerically
// against tcgetattr on a live PTY).
package session

import "testing"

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
