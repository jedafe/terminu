// Ref: .teos/adr/ADR-015-insert-no-enter.md — the insert-no-enter taxonomy
// and payload policy. This package is the pure, evidence-in/decision-out
// core: no I/O, no PTY state, no session internals — the session package
// gathers live evidence and the server enforces the outcome, but every
// classification and sanitation rule lives here where tests can pin it.
package inserttext

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxPayloadBytes bounds one invocation's payload — catalogued in the
// websocket frame registry (insert_text, ADR-015). Single-line commands
// and short composer text are the feature; the cap keeps the declaration
// frame far inside every transport limit and makes payload size a
// deliberate policy fact rather than an accident of framing.
const MaxPayloadBytes = 4096

// CanonicalLineCapacityBytes is the Linux kernel line discipline's
// guaranteed per-line input capacity — 4095 payload bytes, verified
// numerically against live canonical PTYs: a 4095-byte line is accepted
// whole on an empty buffer, a 4096th byte is silently discarded. The cap
// applies to the whole line including anything the operator already
// typed, so payloads within it can still truncate on a partially-filled
// line — that residual is exact parity-with-typing, and the class's
// structural ECHO means the screen shows honestly what landed. What the
// feature must never do is invoke an operation whose best case is
// corruption: a payload beyond the guaranteed capacity truncates even on
// an empty line, so it denies instead of delivering silently-lossy input.
const CanonicalLineCapacityBytes = 4095

// Class is the positive evidence class of an input context — the audit
// row's evidence vocabulary (§09 session.insert_text).
type Class string

const (
	// ClassCanonicalInput: the line discipline is ICANON+ECHO — bytes
	// accumulate in the kernel line buffer, visible and editable, and
	// structurally cannot reach any application before Enter. Safe
	// regardless of which program will read the line.
	ClassCanonicalInput Class = "canonical_input"
	// ClassShellLineEditing: character mode with echo suppressed and the
	// foreground process an interactive shell — zsh ZLE / bash readline
	// buffer input into the editable line without committing it. Fish
	// presents the canonical class instead at the moments measured.
	ClassShellLineEditing Class = "shell_line_editing"
	// ClassAgentComposer: a pinned, verified, foreground-bound adapter
	// re-detected a freetext composer at invocation time — printable
	// bytes land in the composer's editable buffer. Evidentiary rather
	// than structural (ADR-015 amendment A2): the strongest positive
	// evidence in the system, preempting every generic proxy rule.
	ClassAgentComposer Class = "agent_composer"
)

// Denial is the machine-readable refusal vocabulary — the catalogued
// insert_result reason codes. Every uncertainty resolves toward denial:
// the classifier returns a positive class only on positive evidence.
type Denial string

const (
	DenyOptInOff            Denial = "opt_in_off"
	DenyUnsupportedTarget   Denial = "unsupported_target"
	DenyAltScreen           Denial = "alt_screen_active"
	DenyHiddenInput         Denial = "hidden_input"
	DenyForegroundNotShell  Denial = "foreground_not_shell"
	DenyImmediateKey        Denial = "immediate_key_context"
	DenyEvidenceUnavailable Denial = "evidence_unavailable"
	DenyClassificationBusy  Denial = "classification_busy"
	DenyComposerOptInOff    Denial = "composer_opt_in_off"
	DenyPayloadEmpty        Denial = "payload_empty"
	DenyPayloadTooLarge     Denial = "payload_too_large"
	DenyPayloadControlBytes Denial = "payload_control_bytes"
	DenyPayloadInvalidUTF8  Denial = "payload_invalid_utf8"
	// DenyPayloadNonprintable is the Unicode-policy denial: the payload is
	// valid control-free UTF-8 but carries codepoints outside the printable
	// contract — bidi/reordering controls, zero-width or invisible
	// formatting, line/paragraph separators, non-ASCII spaces, tag
	// characters, unassigned/noncharacter codepoints. The ADR-015 §3
	// operator-review invariant: what the operator reads on the line must
	// be byte-identical in effect to what the shell executes, and these
	// classes exist precisely to break that identity. The rendering-
	// legitimate exception runes — ZWJ/ZWNJ and the variation selectors —
	// are admitted ONLY inside their rendering-legitimate sequences;
	// context-free uses are invisible bytes and deny through this same
	// vocabulary, because the operator-facing fact is identical either
	// way: the payload carries characters the review cannot see.
	DenyPayloadNonprintable Denial = "payload_nonprintable"
	// DenyPayloadTooLargeForContext is the canonical-input kernel line
	// capacity denial: the payload passed the general byte policy but
	// cannot fit the line discipline's guaranteed per-line capacity even
	// on an empty line — delivering it would be silently-lossy input,
	// the exact dishonesty the feature exists to avoid.
	DenyPayloadTooLargeForContext Denial = "payload_too_large_for_context"
	// DenyUnknownSession is a routing fact, not a context verdict: the
	// node answering a classify round trip owns no such session — the
	// client's mirror and the node's ownership have diverged (transient
	// reconciliation or adoption in flight).
	DenyUnknownSession Denial = "unknown_session"
)

// ValidClass reports whether class is in the closed positive-evidence
// vocabulary. Wire answers and internal classification results both pass
// this check before audit/grant: an unknown positive is evidence failure,
// never something an audit row can truthfully carry.
func ValidClass(class Class) bool {
	switch class {
	case ClassCanonicalInput, ClassShellLineEditing, ClassAgentComposer:
		return true
	default:
		return false
	}
}

// ValidDenial reports whether denial is in the catalogued closed refusal
// vocabulary. The set deliberately includes server-side and client-facing
// payload/admission reasons even though a node classifier never originates
// them: machine-wire validation accepts the shared registered vocabulary
// and rejects everything outside it as evidence_unavailable.
func ValidDenial(denial Denial) bool {
	switch denial {
	case DenyOptInOff, DenyUnsupportedTarget, DenyAltScreen, DenyHiddenInput,
		DenyForegroundNotShell, DenyImmediateKey, DenyEvidenceUnavailable,
		DenyClassificationBusy, DenyComposerOptInOff, DenyPayloadEmpty,
		DenyPayloadTooLarge, DenyPayloadControlBytes, DenyPayloadInvalidUTF8,
		DenyPayloadNonprintable, DenyPayloadTooLargeForContext, DenyUnknownSession:
		return true
	default:
		return false
	}
}

// PayloadContextDenial applies the per-class capacity policy after
// classification: classes whose bytes pass through the kernel canonical
// line buffer deny payloads beyond the guaranteed line capacity, because
// delivery would truncate even in the best case. Raw-mode classes —
// readline/ZLE line editing and agent composers — carry no kernel line
// buffer at all, so only the general byte policy bounds them. Returns ""
// when the payload fits its context.
func PayloadContextDenial(class Class, payloadBytes int) Denial {
	if class == ClassCanonicalInput && payloadBytes > CanonicalLineCapacityBytes {
		return DenyPayloadTooLargeForContext
	}
	return ""
}

// Evidence is the gathered live state of one session's input context.
// The session package fills it from the PTY master, the foreground
// binder, and the screen model; classification itself is pure.
type Evidence struct {
	// Line-discipline state read from the PTY master — on Linux the
	// master's termios reflects the slave's settings exactly (verified
	// against live zsh/bash/fish/cat/python readers).
	ICANON bool
	ECHO   bool
	// TermiosErr records that the line discipline could not be read —
	// raw-mode classification then has no positive evidence at all.
	TermiosErr bool

	// AltScreen is the headless screen model's alternate-screen state —
	// active means a full-screen TUI owns the display and every input
	// context denies regardless of other evidence.
	AltScreen bool

	// Foreground resolution — FgErr means the binder could not answer.
	FgErr  bool
	FgName string   // basename of foreground argv[0], comm fallback
	FgArgv []string // foreground argv for the interactivity heuristic

	// Composer is the detection-positive evidence of the ADR-015
	// amendment: the session package sets it only when an invocation-time
	// re-detection (never cached pipeline state) with the session's
	// bound, verified-pin, foreground-matching curated adapter yields a
	// freetext prompt at medium or high confidence. Where it is set it
	// preempts every generic rule below — it is specific measured
	// knowledge of exactly what consumes the bytes, while the termios
	// and screen rules are proxies for that knowledge.
	Composer bool
}

// shellValueFlags are the per-shell invocation options that consume the
// next argv element as their value — the shell stays interactive across
// them, but the value must not be misread as a script path. The tables
// are per-shell because the same letter means different things across
// them, verified against the installed shells: fish's -C is
// --init-command (consumes, interactive afterwards) while bash's -C is
// noclobber and zsh's is --no-checkjobs — bare flags that consume
// NOTHING, so `bash -C script.sh` runs the script as a program runner
// and must never classify as line editing.
var shellValueFlags = map[string]map[string]bool{
	"zsh":  {"-o": true},
	"bash": {"--rcfile": true, "--init-file": true, "-O": true},
	"fish": {"-C": true, "--init-command": true},
}

// interactiveShell reports whether the foreground process is one of the
// managed line-editing shells invoked as an interactive shell — bare or
// login/flag forms only. A script argument or -c makes the shell a
// program runner whose raw-mode states are builtin reads, never line
// editing, so they exclude the shell-editing class entirely.
func interactiveShell(name string, argv []string) bool {
	base := name
	if len(base) > 0 && base[0] == '-' {
		base = base[1:] // login shells carry a leading dash in argv[0]
	}
	switch base {
	case "zsh", "bash", "fish":
	default:
		return false
	}
	// argv inspection: reject -c and any non-option argument, except
	// values consumed by the shell's own value-taking invocation options
	// (the per-shell tables above). Anything outside bare/flag forms is
	// a script invocation.
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "-c":
			return false
		case len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a[1:], 'c'):
			// a single-dash cluster carrying c IS command mode: zsh/bash
			// cluster short options, and c in the cluster consumes the
			// next argv element as the command string exactly as bare
			// -c does — `-fc`-style invocations are program runners,
			// never line-editing shells
			return false
		case shellValueFlags[base][a]:
			i++ // the option's value is not a script argument
		case len(a) > 0 && a[0] == '-':
			// a bare flag — interactive invocation shapes only
		default:
			return false // a bare word is a script path
		}
	}
	return true
}

// Classify decides the input context from gathered evidence. Positive
// classes require positive evidence; every gap, error, and ambiguity
// denies. The taxonomy and its measured basis:
//
//   - alt-screen active: a full-screen TUI owns the display — deny
//     before any other reading, whatever the line discipline says.
//   - ICANON+ECHO: canonical line input — the kernel line buffer is the
//     safety mechanism, so no foreground evidence is needed at all.
//   - ICANON without ECHO: a hidden prompt (sudo/passwd/read -s) — input
//     is invisible and unreviewable; never useful, always denied.
//   - raw mode: only an interactive shell suppressing echo is positive —
//     zsh ZLE and bash readline are exactly ICANON-off/ECHO-off (measured).
//     Raw WITH echo is the immediate-key builtin shape (read -k/-n1,
//     measured) — it denies by name because the bytes would be consumed
//     key-by-key the moment they arrive.
//
// Known residual collision, documented honestly: an interactive shell
// running a HIDDEN single-key read (zsh read -sk, bash read -sn1)
// presents byte-identical termios to line editing (measured: ICANON=0
// ECHO=0 both) — no master-side evidence separates them. The collision
// is narrow (hidden one-key reads inside interactive shells), bounded
// by parity-with-typing — the worst case is what fast typing would do —
// and priced into ADR-015's honest-framing clause.
func Classify(ev Evidence) (Class, Denial) {
	// Detection-positive composer evidence preempts the entire generic
	// taxonomy, including the alt-screen denial: a pinned, verified,
	// foreground-bound adapter freshly re-detecting a freetext composer
	// knows exactly what consumes the bytes — every rule below is a
	// generic proxy for exactly that knowledge (ADR-015 amendment A2).
	if ev.Composer {
		return ClassAgentComposer, ""
	}
	if ev.AltScreen {
		return "", DenyAltScreen
	}
	if ev.TermiosErr {
		return "", DenyEvidenceUnavailable
	}
	if ev.ICANON {
		if ev.ECHO {
			return ClassCanonicalInput, ""
		}
		return "", DenyHiddenInput
	}
	// Character mode — the foreground must carry positive evidence.
	if ev.FgErr {
		return "", DenyEvidenceUnavailable
	}
	if !interactiveShell(ev.FgName, ev.FgArgv) {
		return "", DenyForegroundNotShell
	}
	if !ev.ECHO {
		return ClassShellLineEditing, ""
	}
	return "", DenyImmediateKey
}

// Sanitize validates one invocation payload against the ADR-015 byte
// policy: single-line printable UTF-8, never a control byte — no newline,
// carriage return, tab, escape sequence introducer, or any other byte
// that could act as a commit or control key in any input context. The
// feature's name is the invariant: nothing in a valid payload can
// execute anything, even mistargeted. Rejects — never transforms —
// because silently altering operator-authored text would make the audit
// and the screen tell different stories.
func Sanitize(payload string) Denial {
	if payload == "" {
		return DenyPayloadEmpty
	}
	if len(payload) > MaxPayloadBytes {
		return DenyPayloadTooLarge
	}
	if !utf8.ValidString(payload) {
		return DenyPayloadInvalidUTF8
	}
	runes := []rune(payload)
	for i, r := range runes {
		if unicode.IsControl(r) {
			return DenyPayloadControlBytes
		}
		if isExceptionFamilyRune(r) {
			// Exception-family runes are context-gated BEFORE base truth:
			// variation selectors are category-Mn marks, which IsPrint
			// admits outright — routing them through base truth would
			// leave the invisibility channel the narrowing exists to
			// close wide open (and did, silently, in the blanket
			// design's dead exception branch).
			if !exceptionAdmittedInContext(runes, i) {
				return DenyPayloadNonprintable
			}
			continue
		}
		if !printablePayloadRune(r) {
			return DenyPayloadNonprintable
		}
	}
	return ""
}

// isExceptionFamilyRune names the rendering-legitimate exception family
// whose admission is contextual rather than classification-based.
func isExceptionFamilyRune(r rune) bool {
	switch {
	case r == '\u200c' || r == '\u200d':
		return true
	case r >= '\ufe00' && r <= '\ufe0f':
		return true
	case r >= '\U000e0100' && r <= '\U000e01ef':
		return true
	}
	return false
}

// exceptionAdmittedInContext is the ADR-015 §3 narrowing: the rendering-
// legitimate exception runes are admitted only inside the sequences that
// give them a rendering role. A joiner or selector floating inside
// otherwise-ASCII shell syntax is invisible bytes the operator cannot
// review — the exact deception channel the Unicode policy exists to
// close — so context-free uses refuse exactly as any other nonprintable
// does. The rune at index i is already known non-printable by the
// caller; this answers only whether it is one of the exception family
// AND sits in its rendering-legitimate context.
func exceptionAdmittedInContext(runes []rune, i int) bool {
	r := runes[i]
	switch {
	case r == '\u200c' || r == '\u200d':
		// Joiners join: both neighbors must be printable non-ASCII,
		// looking through intervening variation selectors to the base —
		// base+VS16+ZWJ+base is ordinary emoji reality (❤️‍🔥). ASCII
		// adjacency, payload boundaries, and joiner-adjacent-joiner
		// shapes have no rendering role in any script.
		return neighborBaseIsPrintableNonASCII(runes, i, -1) && neighborBaseIsPrintableNonASCII(runes, i, +1)
	case r >= '\ufe00' && r <= '\ufe0f', r >= '\U000e0100' && r <= '\U000e01ef':
		// Selectors select: the immediately preceding rune must be a
		// printable non-ASCII base. The one ASCII exception is the
		// complete keycap sequence — digit/#/* + FE0F + U+20E3 — which
		// renders VISIBLY as a keycap emoji and so carries no
		// invisibility of its own.
		if i == 0 {
			return false
		}
		prev := runes[i-1]
		// A selector is never a base: IsPrint admits selectors themselves
		// (category Mn), so the family must be excluded explicitly or
		// selector chains would self-legitimize.
		if unicode.IsPrint(prev) && prev > 0x7f && !isExceptionFamilyRune(prev) {
			return true
		}
		if r == '\ufe0f' && (prev >= '0' && prev <= '9' || prev == '#' || prev == '*') {
			return i+1 < len(runes) && runes[i+1] == '\u20e3'
		}
		return false
	}
	return false
}

// neighborBaseIsPrintableNonASCII walks from index i in direction step
// past any variation selectors to the nearest base rune and answers
// whether that base exists, is printable, and is non-ASCII. Selectors
// are transparent because they attach to the base, not to the joiner —
// their own admission is validated separately at their own index.
func neighborBaseIsPrintableNonASCII(runes []rune, i, step int) bool {
	for j := i + step; j >= 0 && j < len(runes); j += step {
		r := runes[j]
		if r >= '\ufe00' && r <= '\ufe0f' || r >= '\U000e0100' && r <= '\U000e01ef' {
			continue
		}
		return unicode.IsPrint(r) && r > 0x7f
	}
	return false
}

// printablePayloadRune is the ADR-015 §3 Unicode policy's base truth on
// one rune: Unicode's own printability classification — letters, marks,
// numbers, punctuation, symbols, and ASCII space (the only permitted
// space, which closes the tokenization-deception class of non-breaking
// and Unicode spaces by construction). The rendering-legitimate exception
// family — ZWJ/ZWNJ and the variation selectors — is NOT admitted here:
// since the residual-elimination narrowing their admission is contextual
// (exceptionAdmittedInContext), because a joiner or selector only has a
// rendering role inside a valid sequence and is invisible bytes
// everywhere else. Everything else non-printable — bidi/reordering
// controls, zero-width formatting, line/paragraph separators, tag
// characters, unassigned and noncharacter codepoints — refuses, because
// the feature's safety ends with the operator reading the inserted line
// and these classes exist to make what is read differ from what executes.
func printablePayloadRune(r rune) bool {
	return unicode.IsPrint(r)
}
