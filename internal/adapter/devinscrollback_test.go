package adapter

import (
	"testing"

	"github.com/jedafe/terminu/internal/screen"
)

// Scrollback robustness: numbered rows ABOVE a live menu — the remains
// of an earlier rendering, or the operator's own echoed command text —
// must neither poison the live menu nor win detection themselves. The
// pre-segmentation collector validated the whole scope as one sequence,
// so a single stray numbered row anywhere above killed detection of a
// perfectly valid menu (a false negative: actuation silently dead in
// the exact scrolled-terminal geometry real sessions live in).
func TestDevinMenuSurvivesScrollbackEcho(t *testing.T) {
	scr := screen.New(80, 24, 0)
	rows := []string{
		// echo of the command that drew the menu — wraps carry numbered
		// text that matches the bare-row grammar mid-line
		"printf 'menu\\n ❭ 1 Log in with browser\\n   2 Paste a",
		"token manually\\n   3 Enterprise login\\n'; read x",
		"   2 Paste a token manually\\n more wrap",
		"",
		"How would you like to log in?",
		"",
		" ❭ 1 Log in with browser",
		"   2 Paste a token manually",
		"   3 Enterprise login",
		"",
		" ↑↓ select · ↵ confirm · esc cancel",
	}
	for _, r := range rows {
		scr.Write([]byte(r + "\r\n"))
	}
	m := Devin().Detect(scr, &SessionCtx{ScanBottomRows: 12})
	if m == nil {
		t.Fatal("live menu poisoned by scrollback echo rows")
	}
	if len(m.Prompt.Options) != 3 {
		t.Fatalf("options = %d, want the live menu's 3", len(m.Prompt.Options))
	}
	if m.Prompt.Options[0].Label != "1 Log in with browser" {
		t.Fatalf("option 0 = %q — echo rows won over the live menu", m.Prompt.Options[0].Label)
	}
}

// The inverse direction: when scrollback holds a COMPLETE earlier menu
// above the live one, the bottom-most (live) rendering must win —
// terminals append at the bottom, so the lowest intact menu is current.
func TestDevinMenuBottomMostWins(t *testing.T) {
	scr := screen.New(80, 24, 0)
	rows := []string{
		"How would you like to log in?",
		" ❭ 1 stale option one",
		"   2 stale option two",
		"",
		"↑↓ select · ↵ confirm · esc cancel",
		"",
		"Pick a deployment target?",
		" ❭ 1 staging",
		"   2 production",
		"",
		" ↑↓ select · ↵ confirm · esc cancel",
	}
	for _, r := range rows {
		scr.Write([]byte(r + "\r\n"))
	}
	m := Devin().Detect(scr, &SessionCtx{ScanBottomRows: 12})
	if m == nil {
		t.Fatal("no menu detected")
	}
	if m.Prompt.Title != "Pick a deployment target?" {
		t.Fatalf("title = %q — stale scrollback menu won over the live one", m.Prompt.Title)
	}
	if len(m.Prompt.Options) != 2 {
		t.Fatalf("options = %d, want the live menu's 2", len(m.Prompt.Options))
	}
}
