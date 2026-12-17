// Ref: .teos/sections/08-infrastructure-view.md — argv honesty (Rule 4).
// The fixture test pins shapes; this test pins TRUTH: QuoteArgv output
// fed through a real POSIX shell must reconstruct the exact argv —
// byte-for-byte, boundary-for-boundary. SSH exec carries one command
// string, so any drift here is either injection (metacharacters escaping
// the quote) or silent corruption (bytes the shell re-parses
// differently). Adversarial corpus plus randomized fuzz — the cost of a
// miss is command execution the operator never asked for.
package conn

import (
	"math/rand"
	"os/exec"
	"strings"
	"testing"
)

func TestQuoteRoundtripRealShell(t *testing.T) {
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	corpus := [][]string{
		{""}, {"a"}, {"with space"}, {"it's"}, {"'"}, {"''"}, {"a'b'c"},
		{"$(rm -rf /tmp/x)"}, {"`id`"}, {"; touch /tmp/x"}, {"| cat"},
		{"& echo pwned"}, {"\n"}, {"line1\nline2"}, {"\t"}, {"\\"},
		{"\\\\"}, {"a b\tc\nd"}, {"$HOME"}, {"${HOME}"}, {"*.txt"},
		{"~"}, {"!bang"}, {"emoji🔥"}, {strings.Repeat("x", 4096)},
		{`'\"'\"'`}, {"end'"}, {"'start"}, {"%s%d"}, {"--"}, {"-rf"},
		{"*"}, {">/tmp/x"}, {"a", "b c", "d'e", "$(f)", ""},
	}
	// deterministic fuzz over hostile alphabet
	rng := rand.New(rand.NewSource(7))
	alphabet := []rune("'\"\\$`;&|<>*?[]{}() \t\n\r~#!ab0")
	for i := 0; i < 60; i++ {
		n := 1 + rng.Intn(3)
		argv := make([]string, 0, n)
		for j := 0; j < n; j++ {
			l := rng.Intn(24)
			var sb strings.Builder
			for k := 0; k < l; k++ {
				sb.WriteRune(alphabet[rng.Intn(len(alphabet))])
			}
			argv = append(argv, sb.String())
		}
		corpus = append(corpus, argv)
	}

	for idx, argv := range corpus {
		// reconstruct each argument positionally: print each as hex via
		// the shell's own positional parameters — no outer quoting of
		// the values anywhere in the harness itself
		inner := `i=0; for a in "$@"; do i=$((i+1)); printf '%s' "$a" | od -An -v -tx1 | tr -d ' \n'; printf 'X'; done`
		wrapped := append([]string{"/bin/sh", "-c", inner, "sh"}, argv...)
		cmdstr := QuoteArgv(wrapped)
		out, err := exec.Command("/bin/sh", "-c", cmdstr).Output()
		if err != nil {
			t.Fatalf("case %d argv=%q: shell exec failed: %v", idx, argv, err)
		}
		got := strings.Split(strings.TrimSuffix(string(out), "X"), "X")
		if len(got) != len(argv) {
			t.Fatalf("case %d argv=%q: reconstructed %d args want %d — boundary drift", idx, argv, len(got), len(argv))
		}
		for j, want := range argv {
			var hb strings.Builder
			for _, b := range []byte(want) {
				const digits = "0123456789abcdef"
				hb.WriteByte(digits[b>>4])
				hb.WriteByte(digits[b&0xf])
			}
			if got[j] != hb.String() {
				t.Fatalf("case %d arg %d: in=%q reconstructed-hex=%s want-hex=%s", idx, j, want, got[j], hb.String())
			}
		}
	}
}
