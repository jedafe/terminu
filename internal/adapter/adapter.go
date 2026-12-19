// Ref: .teos/sections/06-screen-interpreter-adapters.md,
// .teos/specs/adapter-design.md §5 — the adapter contract (Rule 7).
//
// Adapters are pure functions over the screen model: no I/O, no PTY
// access — Detect() is callable only through the trigger gate. nil is
// "not confident" — a false negative degrades to the raw pane, a false
// positive shows a wrong prompt card (input requires exact curated bytes: nothing
// here ever reaches the session's input). Every match carries Evidence;
// every adapter declares a version Pin.
package adapter

import (
	"strconv"

	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/proc"
	"github.com/jedafe/terminu/internal/screen"
)

// Curated is the canonical compiled adapter set — central's registry and
// node-control's evaluator share exactly it, so a new adapter ships to
// both targets without drift.
func Curated() []Adapter {
	return []Adapter{Claude(), Codex(), Gemini(), Opencode(), Devin(), Aider()}
}

// Adapter is the per-tool contract. Implementations must be pure.
type Adapter interface {
	// MatchesProcess binds by foreground identity — which CLI owns this
	// session's PTY group (e.g. "devin", "claude").
	MatchesProcess(proc string, argv []string) bool

	// Detect inspects the screen model; nil = "not confident". Gate-only
	// invocation, may be expensive-ish. Never writes to the session.
	Detect(s ScreenView, ctx *SessionCtx) *StateMatch

	// Pin declares the tool-version coverage the patterns were verified
	// against — mismatch runs anyway but badges "unverified".
	Pin() AdapterPin
}

// SessionCtx carries what Detect may know about the session beyond the
// screen — the bound foreground process, the configured scan scope, and
// which gate trigger authorized this scan (generic tiers G3/G4 are
// quiescence-scoped per the spec's trigger table).
// ScreenView is the narrow read-only surface adapters evaluate — never
// the writeable terminal interpreter. The central session screen satisfies
// it directly; node-control's gridv1-reconstructed view satisfies it for
// remote evaluation, which is what lets both targets share one compiled
// adapter set with identical fixture discipline (§15 node-local detection).
type ScreenView interface {
	// RowText returns one live row's text, trailing blanks trimmed.
	RowText(y int) string
	// DefaultScope is the detection scan region: rows up to the cursor
	// plus the bottom band, merged when they overlap.
	DefaultScope(bottomRows int) []screen.ScanRange
	// Cursor reports position and visibility.
	Cursor() (x, y int, visible bool)
	// Size returns the grid dimensions.
	Size() (cols, rows int)
}

type SessionCtx struct {
	SessionID      string
	FG             proc.Info
	ScanBottomRows int    // TU_SCAN_BOTTOM_ROWS — scope for DefaultScope()
	Trigger        string // gate.Reason.String() — "quiescence", "on_demand", ...
}

// AdapterPin is a version fingerprint (UI: "patterns: devin-cli ≥1.x,
// verified <date>"). Constraint is the declared coverage range.
// VerifiedAt covers output/state fixture replay only. InputVerifiedAt is
// deliberately separate: machine prompt bytes may be emitted only when an
// input-event capture or live PTY proof has verified actuation semantics.
type AdapterPin struct {
	Tool            string `json:"tool"`                        // e.g. "devin"
	Constraint      string `json:"constraint"`                  // e.g. ">=1.0 <2.0"
	VerifiedAt      string `json:"verified_at"`                 // ISO date of last output fixture verification
	InputVerifiedAt string `json:"input_verified_at,omitempty"` // ISO date of exact input proof
	Status          string `json:"status"`                      // verified | unverified | unknown (live badge)
	SeenVersion     string `json:"seen_version,omitempty"`      // last probed binary version
	// VersionPattern declares version-token extraction for this tool's
	// --version output — first capture group, or the full match when no
	// group exists. Empty means the tool-agnostic first-token default.
	VersionPattern string `json:"version_pattern,omitempty"`
}

// StateMatch is a Detect() result: classified state + extraction.
type StateMatch struct {
	State      domain.SessionState `json:"state"`          // working | waiting-for-input | done | error
	Kind       domain.WaitKind     `json:"kind,omitempty"` // carried when waiting-for-input
	Confidence domain.Confidence   `json:"confidence"`
	Prompt     *Prompt             `json:"prompt,omitempty"` // extracted question (nil if none)
	Region     Region              `json:"region"`           // where on screen it was found
	Evidence   string              `json:"evidence"`         // what matched — mandatory, never empty
}

// Region is the half-open row range [Y0, Y1) where the match was found.
type Region struct {
	Y0 int `json:"y0"`
	Y1 int `json:"y1"`
}

// Prompt is an extracted question + options.
type Prompt struct {
	Kind    domain.WaitKind `json:"kind"`    // permission | option | confirm | freetext
	Title   string          `json:"title"`   // "Do you want to proceed?"
	Options []PromptOption  `json:"options"` // options/confirm/permission; nil for freetext
}

// PromptOption is one selectable answer. Hint is the human-readable key
// summary ("1", "y", "↓ 2 + Enter"). Input, when present, is the exact
// adapter-curated keystroke sequence for that option; absence means the
// adapter does not know a safe actuation sequence and the option remains
// informational.
type PromptOption struct {
	Label   string `json:"label"`           // "1. Yes"
	Hint    string `json:"hint,omitempty"`  // answering key summary
	Input   string `json:"input,omitempty"` // exact input bytes when known
	Default bool   `json:"default"`         // preselected option
}

// arrowHint renders the arrow-select fallback for option i of a numbered
// TUI menu: ↓×i then Enter (index 0 is already selected → Enter).
func arrowHint(i int) string {
	if i == 0 {
		return "Enter"
	}
	return "↓ " + strconv.Itoa(i) + " + Enter"
}
