# Writing a Terminu screen adapter

Adapters teach Terminu what an agent CLI is asking. They are read-only
recognizers over a headless terminal screen: an adapter can display a
better prompt card, but it can never write to the PTY.

This guide mirrors the enforced contract in `internal/adapter` and the
engineering corpus section `.teos/sections/06-screen-interpreter-adapters.md`.

## The contract

```go
type Adapter interface {
	MatchesProcess(proc string, argv []string) bool
	Detect(screen *screen.Screen, ctx *SessionCtx) *StateMatch
	Pin() AdapterPin
}
```

- `MatchesProcess` binds by foreground process identity, not by guessing
  from screen text.
- `Detect` inspects the already-parsed screen model and returns a match,
  or `nil` when uncertain.
- `Pin` declares the tool versions the patterns were verified against.

Mandatory rules:

1. **Pure functions only.** No I/O, network, process inspection, or PTY
   access inside `Detect`.
2. **Prefer a false negative.** A missed prompt degrades to the ordinary
   terminal; a false positive displays a wrong card over a live session.
3. **Evidence is required.** Every match records the literal rows or
   tokens that caused it.
4. **No unverified actuation.** `PromptOption.Hint` is advisory display
   text. `PromptOption.Input` may contain exact actuation bytes only after
   the PTY input-proof harness passes for the pinned binary; unproven bytes
   are not enabled at runtime.
5. **No adapter merges without fixtures.** Positive and negative replay
   coverage is part of the implementation, not a follow-up.

## Capture first, code second

Record real terminal transcripts with the capture helper:

```sh
go run ./cmd/tu-capture fixtures/<tool>/<version>/<scenario>.cast -- <tool-command>
```

Drive the real CLI into the state you want to detect, then end the
session. Capture separate fixtures for:

- permission prompts
- option or numbered-list prompts
- yes/no confirmations
- free-text questions
- ordinary busy/output screens that must not match
- markdown/todo/progress enumerations that look like menus but are not interactive

Name negative-fixture version directories with a `neg` suffix (for example
`g2neg`) so boot-time smoke replay knows they pass only when detection
returns `nil`. Positive fixtures use ordinary version names.

## Proving exact input bytes

Output fixtures prove recognition; they do not prove key semantics. Before
setting `AdapterPin.InputVerifiedAt`, run the PTY proof harness against the
real pinned binary:

```sh
go run ./cmd/tu-input-proof \
  -scenario devin-login-token-option \
  -binary "$HOME/.local/share/devin/cli/_versions/3000.16.16/bin/devin" \
  -out /tmp/devin-login-input-proof.json \
  -cast /tmp/devin-login-proof.cast
```

The harness spawns the binary behind a real PTY with isolated HOME/XDG
directories, answers basic terminal queries, parses output through the same
screen model production uses, waits for the curated adapter's own match,
writes exactly that adapter's `PromptOption.Input` bytes, and requires the
scenario postcondition (screen transition, prompt disappearance, or clean
exit). It also probes the binary version and refuses versions outside the
adapter pin constraint.

A passing artifact records the binary path and SHA-256, probed version,
selected option, exact input bytes as JSON text and hex, and bounded
before/after visible-screen excerpts. `-cast` additionally records the
asciinema-v2 proof transcript, including input events, which can be split
and sanitized into output fixtures. Treat proof artifacts as sensitive:
use credential-free startup/trust/login scenarios, and do not commit output
that contains account data or secrets. If a new binary release is outside
the current pin constraint, first verify and widen output coverage; then
run input proof and only then update `InputVerifiedAt`.

Custom scenarios can be supplied as JSON with `-file`. The schema is the
exported `inputproof.Scenario` struct: setup waits/send bytes, target prompt
selector, zero-based option index plus label cross-check, and postcondition.

The `.cast` file is asciinema-v2 output. The replay harness feeds it
through the same vendored VT model used in production, so your test is
validating the adapter against the real rendering pipeline rather than a
hand-written string approximation.

## Implementing `Detect`

Use the screen API rather than raw bytes:

- `DefaultScope(ctx.ScanBottomRows)` for the normal above-cursor plus
  bottom-band scan scope
- `RowText(y)`, `Text(y0, y1)`, or `ScopeText(ranges)` for text
- `Cursor()` when input-position evidence matters
- `Cell(x, y)` only when attributes/highlighting are necessary

A typical implementation shape is:

```go
func (myAdapter) Detect(s *screen.Screen, ctx *SessionCtx) *StateMatch {
	for _, r := range s.DefaultScope(ctx.ScanBottomRows) {
		for y := r.Y0; y < r.Y1; y++ {
			line := s.RowText(y)
			if !matchesPromptLine(line) {
				continue
			}
			return &StateMatch{
				State:      domain.StateWaitingForInput,
				Kind:       domain.WaitConfirm,
				Confidence: domain.ConfidenceHigh,
				Prompt: &Prompt{
					Kind:  domain.WaitConfirm,
					Title: extractQuestion(line),
					Options: []PromptOption{
						{Label: "yes", Hint: "y", Default: true},
						{Label: "no", Hint: "n"},
					},
				},
				Region:   Region{Y0: y, Y1: y + 1},
				Evidence: "paren-confirm on row " + strconv.Itoa(y) + ": '" + line + "'",
			}
		}
	}
	return nil
}
```

Keep these semantics straight:

- `permission`: the tool asks to allow an action
- `option`: a numbered/lettered/menu selection
- `confirm`: yes/no or equivalent binary confirmation
- `freetext`: an open question expecting typed text
- `unknown`: heuristic-only low-confidence wait; no fabricated card

Confidence is meaningful:

- `high`: pinned adapter-specific pattern matched
- `medium`: structured generic pattern matched
- `low`: weak heuristic only; the UI demotes it and must not present it as
  a reliable needs-you prompt

## Hints are display text

Extract the key the human would type, not a command for Terminu to send:

| UI shape | Good hint |
|---|---|
| `(y/n)` | `y` or `n` |
| numbered menu | `1`, `2`, ... |
| arrow-selected menu | `Enter`, `↓ 1 + Enter`, ... |
| cancel/escape | `Esc` |
| free text | usually no option rows; the card displays the question |

Hints should be short enough to render inside `<kbd>` caps in the card. Exact `Input` bytes are a separate machine contract and are never inferred from the display hint.

## Version pins

Every adapter declares coverage:

```go
func (myAdapter) Pin() AdapterPin {
	return AdapterPin{
		Tool:       "mytool",
		Constraint: ">=1.0 <2.0",
		VerifiedAt: "2026-11-30",
	}
}
```

Do not invent either verification date. `VerifiedAt` covers output fixture
replay; `InputVerifiedAt` covers exact input proof and must stay empty until
the harness passes against the real binary. If the fixture set is
hypothesis-grade rather than captured from the real release, leave
`VerifiedAt` empty and let the deployment badge the adapter honestly as
unverified. A version
outside the constraint still runs, but the UI marks it `unverified`.

## Tests

The replay tests live in `internal/adapter/*fixture_test.go` and use:

```go
s := replay(t, "fixtures/mytool/1.0/permission.cast")
m := MyTool().Detect(s, ctx())
```

Assert at least:

- match/non-match
- wait kind and confidence
- prompt title and option labels/hints where applicable
- non-empty evidence
- negative fixtures return `nil` (or a non-waiting result)

Run:

```sh
go test ./internal/adapter/...
```

Golden helpers support `-update` for intentionally updated extraction
output, but never update goldens to hide an unexplained detection change.

## Registration and review checklist

Before an adapter is considered complete:

- [ ] process binding is specific and does not overmatch wrappers with the
      same prefix
- [ ] all patterns came from captured transcripts or are honestly unpinned
- [ ] positive fixtures cover every prompt kind the adapter claims
- [ ] negative fixtures cover busy output and menu-shaped non-prompts
- [ ] `Evidence` quotes the meaningful line/token
- [ ] hints are advisory, adapters contain no I/O or actuation, and exact
      input bytes are backed by a passing PTY input proof
- [ ] `Pin()` declares a conservative constraint
- [ ] `go test ./internal/adapter/...` passes
- [ ] boot-time `adapter.SmokeAll()` recognizes the new fixture layout as
      `fixtures/<tool>/<version>/<scenario>.cast`

When in doubt, return `nil`. Terminu's correctness standard is not
"detect everything"; it is "never confidently display the wrong thing."
