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

// TestSanitizeUnicodePolicyMatrix pins the ADR-015 §3 operator-review
// invariant: the classification is Unicode printability plus the narrow
// rendering-legitimate exception family, never ad-hoc. Every deception
// class that breaks the identity between what the operator reads on the
// line and what the shell executes refuses with payload_nonprintable;
// legitimate international text — including combining marks, emoji
// sequences, script shaping, and ideograph variants — passes. Runes are
// written as explicit escapes because the refused codepoints are invisible
// or visually ambiguous by definition.
func TestSanitizeUnicodePolicyMatrix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    Denial
	}{
		// Refused — bidi/reordering controls (the trojan-source class:
		// displayed order diverges from byte order).
		{"arabic letter mark", "ls \u061c-la", DenyPayloadNonprintable},
		{"ltr embedding", "ls \u202a-la", DenyPayloadNonprintable},
		{"right-to-left override", "ls \u202e-la", DenyPayloadNonprintable},
		{"pop directional formatting", "ls \u202c-la", DenyPayloadNonprintable},
		{"rtl isolate", "ls \u2067-la", DenyPayloadNonprintable},
		{"pop directional isolate", "ls \u2069-la", DenyPayloadNonprintable},
		// Refused — invisible/zero-width formatting.
		{"zero-width space hidden in token", "rm\u200b-rf /tmp/x", DenyPayloadNonprintable},
		{"word joiner", "ls\u2060-la", DenyPayloadNonprintable},
		{"bom/zwnbsp", "\ufeffls", DenyPayloadNonprintable},
		{"soft hyphen", "ls\u00ad-la", DenyPayloadNonprintable},
		{"mongolian vowel separator", "ls\u180e-la", DenyPayloadNonprintable},
		{"tag character", "ls\U000e0001-la", DenyPayloadNonprintable},
		{"tag letter", "ls\U000e0065-la", DenyPayloadNonprintable},
		// Refused — line/paragraph separators (the feature's name is the
		// single-line invariant).
		{"line separator", "ls\u2028-la", DenyPayloadNonprintable},
		{"paragraph separator", "ls\u2029-la", DenyPayloadNonprintable},
		// Refused — non-ASCII spaces: visually a token boundary, byte-wise
		// part of the argument — shell tokenization deception.
		{"non-breaking space token split", "rm\u00a0-rf /tmp/x", DenyPayloadNonprintable},
		{"em space", "ls\u2003-la", DenyPayloadNonprintable},
		{"narrow no-break space", "ls\u202f-la", DenyPayloadNonprintable},
		{"medium mathematical space", "ls\u205f-la", DenyPayloadNonprintable},
		{"ideographic space", "ls\u3000-la", DenyPayloadNonprintable},
		// Refused — no rendering contract at all.
		{"unassigned codepoint", "ls\u0378-la", DenyPayloadNonprintable},
		{"noncharacter", "ls\uffff-la", DenyPayloadNonprintable},
		{"private use", "ls\ue000-la", DenyPayloadNonprintable},
		// Admitted — the printable base truth: letters, marks, numbers,
		// punctuation, symbols, ASCII space.
		{"combining marks", "cafe\u0301-n\u0303", ""},
		{"hangul filler letter", "ls\u115f-la", ""}, // Lo — orthographic role in incomplete jamo syllables, admitted with the letter base truth
		{"cjk text", "ls \u6587\u5b57", ""},
		{"arabic text", "ls \u0627\u0644\u0639\u0631\u0628\u064a\u0629", ""},
		{"devanagari", "ls \u0928\u092e\u0938\u094d\u0924\u0947", ""},
		{"ascii punctuation and symbols", "git log --oneline | head -5 && echo 'ok'", ""},
		// Admitted — the priced exception family in rendering-legitimate
		// context (ADR-015 §3: admission is contextual since the residual-
		// elimination narrowing — a joiner or selector has a rendering
		// role only inside a valid sequence).
		{"zwj emoji sequence", "ls \U0001f468\u200d\U0001f4bb-file", ""},
		{"zwnj persian shaping", "ls \u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", ""},
		{"emoji variation selector", "ls \u2764\ufe0f-file", ""},
		{"cjk supplementary variation selector", "ls \u8fa3\U000e0100-file", ""},
		{"heart-on-fire vs-zwj chain", "ls \u2764\ufe0f\u200d\U0001f525", ""}, // base+VS16+ZWJ+base — the neighbor test looks through the selector
		{"complete keycap sequence", "ls 1\ufe0f\u20e3-file", ""},             // digit+FE0F+U+20E3 renders VISIBLY — no invisibility to abuse
		{"complete keycap hash", "ls #\ufe0f\u20e3", ""},
		{"family emoji multi-zwj chain", "\U0001f468\u200d\U0001f469\u200d\U0001f467\u200d\U0001f466", ""}, // family: man+ZWJ+woman+ZWJ+girl+ZWJ+boy
		{"indic consonant conjunct", "\u0915\u094d\u200d\u0937", ""},                                       // ka+virama+ZWJ+ssa — Devanagari shaping reality
		{"flag regional indicators", "\U0001f1fa\U0001f1f8", ""},
		{"complete keycap star", "ls *\ufe0f\u20e3", ""},
		// Refused — the narrowed deception channel: exception runes with
		// no rendering context are invisible bytes inside reviewable text.
		{"zwj inside ascii token", "ls\u200d-la", DenyPayloadNonprintable},
		{"zwj trailing payload", "ls\u200d", DenyPayloadNonprintable},
		{"zwj leading payload", "\u200dls", DenyPayloadNonprintable},
		{"free-standing zwnj", "ls\u200c", DenyPayloadNonprintable},
		{"zwj one-ascii-neighbor", "\u2764\u200dx", DenyPayloadNonprintable},
		{"zwj zwnj adjacency", "\U0001f468\u200d\u200d\U0001f4bb", DenyPayloadNonprintable},
		{"zwnj inside ascii token", "ls\u200c-la", DenyPayloadNonprintable},
		{"vs after ascii letter", "ls-la\ufe0f", DenyPayloadNonprintable},
		{"vs after ascii digit without keycap", "ls 1\ufe0f-file", DenyPayloadNonprintable},
		{"vs16 at payload end after digit", "cp a 2\ufe0f", DenyPayloadNonprintable},
		{"text selector after ascii", "ls \u0030\ufe0e", DenyPayloadNonprintable},
		{"vs at payload start", "\ufe0fls", DenyPayloadNonprintable},
		{"vs after vs", "\u2764\ufe0f\ufe0f", DenyPayloadNonprintable},
		{"supplementary vs after ascii", "ls a\U000e0100", DenyPayloadNonprintable},
		{"keycap selector after space", "ls \ufe0f\u20e3", DenyPayloadNonprintable},
	} {
		if got := Sanitize(tc.payload); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
