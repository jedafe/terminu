package inserttext

import "testing"

func TestClassifyCanonicalInputNeedsNoForeground(t *testing.T) {
	// cat, python input(), shell read builtins — ICANON+ECHO is the
	// whole safety argument; foreground evidence is irrelevant
	for _, ev := range []Evidence{
		{ICANON: true, ECHO: true},
		{ICANON: true, ECHO: true, FgErr: true},
		{ICANON: true, ECHO: true, FgName: "cat", FgArgv: []string{"cat"}},
	} {
		if cls, deny := Classify(ev); cls != ClassCanonicalInput || deny != "" {
			t.Fatalf("ev=%+v: got (%q,%q), want canonical_input", ev, cls, deny)
		}
	}
}

func TestClassifyHiddenPromptDenies(t *testing.T) {
	// sudo/passwd/read -s: canonical but echo-suppressed — invisible
	// input is never reviewable
	if cls, deny := Classify(Evidence{ICANON: true, ECHO: false}); deny != DenyHiddenInput {
		t.Fatalf("got (%q,%q), want hidden_input denial", cls, deny)
	}
}

func TestClassifyShellLineEditing(t *testing.T) {
	// measured zsh ZLE / bash readline: ICANON off, ECHO off, shell fg
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"zsh", []string{"/bin/zsh", "-l"}},
		{"zsh", []string{"zsh"}}, // nested bare shell
		{"bash", []string{"bash", "--rcfile", "/x"}},
		{"bash", []string{"bash", "-O", "nullglob"}}, // -O consumes its shopt name
		{"bash", []string{"bash", "--init-file", "/x"}},
		{"zsh", []string{"zsh", "-o", "nobanghist"}}, // -o consumes its option name
		{"-bash", []string{"-bash"}},                 // login-dash argv0
		{"fish", []string{"fish", "-l", "-C", "source /x"}},
		{"fish", []string{"fish", "--init-command", "source /x"}},
	} {
		ev := Evidence{ICANON: false, ECHO: false, FgName: tc.name, FgArgv: tc.argv}
		if cls, deny := Classify(ev); cls != ClassShellLineEditing || deny != "" {
			t.Errorf("%v: got (%q,%q), want shell_line_editing", tc.argv, cls, deny)
		}
	}
}

func TestClassifyImmediateKeyBuiltinsDeny(t *testing.T) {
	// measured read -k / read -n1: raw WITH echo — bytes would be
	// consumed key-by-key; denied by name even though foreground is a shell
	ev := Evidence{ICANON: false, ECHO: true, FgName: "zsh", FgArgv: []string{"zsh", "-l"}}
	if cls, deny := Classify(ev); deny != DenyImmediateKey {
		t.Fatalf("got (%q,%q), want immediate_key_context denial", cls, deny)
	}
}

func TestClassifyScriptShellsAreNotLineEditing(t *testing.T) {
	// bash script.sh / bash -c: the shell is a program runner; raw-mode
	// states inside it are builtin reads, never line editing. Clustered
	// short flags carrying c are command mode exactly as bare -c is —
	// zsh/bash cluster letters and c consumes the next argv element
	// whatever its position in the cluster.
	for _, argv := range [][]string{
		{"bash", "script.sh"},
		{"bash", "-c", "x"},
		{"zsh", "./deploy"},
		{"zsh", "-fc", "-x"},
		{"bash", "-lc", "echo hi"},
		{"zsh", "-ic", "cmd"},
		// bash/zsh -C are BARE flags (noclobber / --no-checkjobs —
		// verified against the installed shells), never value-consuming:
		// the next element is the script the shell runs, and only fish's
		// -C is --init-command. Treating bash/zsh -C as consuming was the
		// exact hole that let program runners pass as line-editing shells
		{"bash", "-C", "script.sh"},
		{"zsh", "-C", "script.sh"},
	} {
		ev := Evidence{ICANON: false, ECHO: false, FgName: argv[0], FgArgv: argv}
		if cls, deny := Classify(ev); deny != DenyForegroundNotShell {
			t.Errorf("%v: got (%q,%q), want foreground_not_shell", argv, cls, deny)
		}
	}
}

func TestClassifyTUIsAndUnknownsDeny(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   Evidence
		want Denial
	}{
		{"alt-screen shell", Evidence{ICANON: false, ECHO: false, AltScreen: true, FgName: "zsh", FgArgv: []string{"zsh"}}, DenyAltScreen},
		{"alt-screen canonical", Evidence{ICANON: true, ECHO: true, AltScreen: true}, DenyAltScreen},
		{"vim raw", Evidence{ICANON: false, ECHO: false, FgName: "vim", FgArgv: []string{"vim"}}, DenyForegroundNotShell},
		{"claude composer", Evidence{ICANON: false, ECHO: false, FgName: "claude", FgArgv: []string{"claude"}}, DenyForegroundNotShell},
		{"fg resolution failed", Evidence{ICANON: false, ECHO: false, FgErr: true}, DenyEvidenceUnavailable},
		{"termios unreadable", Evidence{TermiosErr: true}, DenyEvidenceUnavailable},
	} {
		if cls, deny := Classify(tc.ev); deny != tc.want || cls != "" {
			t.Errorf("%s: got (%q,%q), want denial %q", tc.name, cls, deny, tc.want)
		}
	}
}

func TestClassifyComposerEvidencePreempts(t *testing.T) {
	// ADR-015 amendment A2: positive composer evidence is the strongest
	// specific knowledge in the system — it preempts every generic
	// proxy rule, including alt-screen, immediate-key, and
	// foreground-not-shell denials. A bare composer-shaped termios
	// WITHOUT the detection evidence still denies (the raw-mode
	// non-shell shape alone proves nothing).
	for _, tc := range []struct {
		name string
		ev   Evidence
	}{
		{"composer in raw mode", Evidence{Composer: true, ICANON: false, ECHO: false, FgName: "devin", FgArgv: []string{"devin"}}},
		{"composer beats alt-screen", Evidence{Composer: true, AltScreen: true, ICANON: false, ECHO: false}},
		{"composer beats immediate-key shape", Evidence{Composer: true, ICANON: false, ECHO: true}},
		{"composer beats hidden-input shape", Evidence{Composer: true, ICANON: true, ECHO: false}},
		{"composer beats fg resolution failure", Evidence{Composer: true, ICANON: false, ECHO: false, FgErr: true}},
	} {
		if cls, deny := Classify(tc.ev); cls != ClassAgentComposer || deny != "" {
			t.Errorf("%s: got (%q,%q), want agent_composer", tc.name, cls, deny)
		}
	}
	// and the negative: same shapes without composer evidence deny exactly
	// as the unamended taxonomy always did
	for _, tc := range []struct {
		ev   Evidence
		want Denial
	}{
		{Evidence{ICANON: false, ECHO: false, FgName: "devin", FgArgv: []string{"devin"}}, DenyForegroundNotShell},
		{Evidence{AltScreen: true, ICANON: false, ECHO: false}, DenyAltScreen},
	} {
		if cls, deny := Classify(tc.ev); deny != tc.want || cls != "" {
			t.Errorf("got (%q,%q), want denial %q without composer evidence", cls, deny, tc.want)
		}
	}
}

func TestSanitizePolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    Denial
	}{
		{"plain command", "git status", ""},
		{"unicode text", "héllo wörld ✓", ""},
		{"empty", "", DenyPayloadEmpty},
		{"newline", "ls\n", DenyPayloadControlBytes},
		{"carriage return", "ls\r", DenyPayloadControlBytes},
		{"tab completion", "ls\t", DenyPayloadControlBytes},
		{"escape sequence", "\x1b[A", DenyPayloadControlBytes},
		{"mid control", "a\x00b", DenyPayloadControlBytes},
		{"delete byte", "a\x7f", DenyPayloadControlBytes},
		{"c1 control", "a\xc2\x85b", DenyPayloadControlBytes}, // U+0085 NEL
		{"invalid utf8", "\xff\xfe", DenyPayloadInvalidUTF8},
	} {
		if got := Sanitize(tc.payload); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// cap boundary
	big := make([]byte, MaxPayloadBytes)
	for i := range big {
		big[i] = 'a'
	}
	if got := Sanitize(string(big)); got != "" {
		t.Errorf("at-cap payload: got %q, want pass", got)
	}
	if got := Sanitize(string(big) + "a"); got != DenyPayloadTooLarge {
		t.Errorf("over-cap payload: got %q, want payload_too_large", got)
	}
}

func TestPayloadContextDenial(t *testing.T) {
	at := CanonicalLineCapacityBytes
	for _, tc := range []struct {
		name  string
		class Class
		bytes int
		want  Denial
	}{
		{"canonical at capacity", ClassCanonicalInput, at, ""},
		{"canonical one over capacity", ClassCanonicalInput, at + 1, DenyPayloadTooLargeForContext},
		{"canonical small", ClassCanonicalInput, 100, ""},
		{"shell line editing over canonical capacity", ClassShellLineEditing, at + 1, ""},
		{"composer over canonical capacity", ClassAgentComposer, at + 1, ""},
		{"shell line editing at general cap", ClassShellLineEditing, MaxPayloadBytes, ""},
	} {
		if got := PayloadContextDenial(tc.class, tc.bytes); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCanonicalLineCapacityIsBelowTheGeneralCap(t *testing.T) {
	// The general byte cap admits payloads the canonical line discipline
	// cannot carry even in the best case — the context denial is the only
	// thing standing between such a payload and silently-lossy delivery,
	// so the capacity must sit strictly inside the general cap's reach.
	if CanonicalLineCapacityBytes >= MaxPayloadBytes {
		t.Fatal("canonical capacity outside the general cap — the context denial would be dead code")
	}
	if CanonicalLineCapacityBytes != 4095 {
		// The kernel fact this constant encodes is measured, not chosen:
		// 4095 payload bytes accepted whole, the 4096th discarded. If the
		// constant drifts from the measurement the denial boundary lies.
		t.Fatal("canonical capacity drifted from the measured kernel line-discipline value")
	}
}

func TestTooLargeForContextIsRegisteredDenial(t *testing.T) {
	if !ValidDenial(DenyPayloadTooLargeForContext) {
		t.Fatal("payload_too_large_for_context must be in the closed wire vocabulary")
	}
}
