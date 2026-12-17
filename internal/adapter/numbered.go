// Shared extraction for TUI-style numbered option prompts — claude and
// gemini both render `N. label` rows under a title line; codex/devin
// variants ride the same helpers. Per spec §7 every pattern here is a
// hypothesis until a real transcript verifies it (fixture pins stay
// unverified).
package adapter

import (
	"regexp"
	"strings"
)

// numberedOpt matches a TUI option row: "1. Yes", "2) No" — digits
// only (letters belong to generic G2's wider grammar). One optional
// leading box-drawing char tolerates bordered prompts (gemini's ║│
// frames wrap the options, not just the title).
var numberedOpt = regexp.MustCompile(`^\s*[│║┃|]?\s*(\d+)[.)]\s+(\S.*)$`)

// letterOpt matches a letter-keyed option row — codex's family:
// "› Yes, proceed (y)", "No (n)", "[a] always". The trailing or
// leading bracket holds the answer key.
var letterOpt = regexp.MustCompile(`^\s*[›>●*·-]?\s*(.+?)\s*[\(\[]([a-zA-Z])[\)\]]\s*$`)

// collectNumbered scans rows [y0, y1) for a contiguous run of
// numberedOpt rows starting anywhere — the run is the option block.
// ≥2 required: a lone "1." is a paragraph, not a menu.
func collectNumbered(s ScreenView, y0, y1 int) []int {
	var run []int
	for y := y0; y < y1; y++ {
		if numberedOpt.MatchString(s.RowText(y)) {
			run = append(run, y)
			continue
		}
		if len(run) > 0 {
			break // first gap after the run ends the block
		}
	}
	if len(run) < 2 {
		return nil
	}
	return run
}

// numberedOptions renders the option rows into PromptOptions — the
// number key as hint ("1" selects row 1); arrow-select is the fallback
// when a tool has no number binding.
func numberedOptions(s ScreenView, rows []int, keyHint bool) []PromptOption {
	opts := make([]PromptOption, len(rows))
	for i, y := range rows {
		m := numberedOpt.FindStringSubmatch(s.RowText(y))
		// Arrow-only menus do not get synthetic input bytes here: the exact
		// sequence depends on the currently selected row, which this row-text
		// extraction does not know. ADR-009 prefers a disabled informational
		// option over a guessed arrow count.
		o := PromptOption{Label: strings.TrimSpace(m[0]), Hint: arrowHint(i)}
		if keyHint {
			// Full digits — "10" must show 10, not 1 (pressing 1 picks
			// row 1, a different answer). Curated numbered TUIs bind the
			// digit as a direct shortcut.
			o.Hint = m[1]
			o.Input = m[1]
		}
		opts[i] = o
	}
	return opts
}

// statusGlyphRe leads todo/status rows: "[x]", "[ ]", "•", "✓", "→",
// braille spinners — a numbered task list is a status display, not an
// interactive menu. Checked against the text after the N./N) marker.
var statusGlyphRe = regexp.MustCompile(`^[\[\(✓✔☐□■▪◐●○◌→▶*•·~⠀-⣿-]`)

// statusRow reports whether a numberedOpt-matching line is really a
// todo/status entry — "1. [x] write tests", "2. → running build".
func statusRow(line string) bool {
	m := numberedOpt.FindStringSubmatch(line)
	return m != nil && statusGlyphRe.MatchString(m[2])
}

// promptTitleRe marks operator-directed ask language — the single
// shared interactivity-evidence regex for every adapter family. The
// informational-list incident was narrative text masquerading as ask
// language ("what changed in this release:" is a report, not a
// question), so the regex admits only operator-directed forms:
//
//   - interrogative punctuation: the title itself ends in `?` — the
//     permission family entirely ("Do you want to proceed?", "Approve
//     plan?", "Allow execution of: 'cmd'?")
//   - imperative selection verb in clause-initial position — at the
//     line start or immediately after a dash/bullet separator ("Select
//     a deployment target:", "devin CLI — select organization"). The
//     colon is deliberately absent from the separator class: genuine
//     imperatives lead their line ("Choose an option:"), while
//     colon-then-verb mid-line is procedural narrative ("step 2:
//     select the target", "notes: enter your thoughts") — exactly the
//     informational shape this regex exists to refuse. The
//     imperative is what verb-initial position *means* in English;
//     narrative verbs hide behind modals and pronouns ("the user can
//     select", "you may choose") and never sit clause-initial.
//
// Bare `what`/`which`/`proceed`/`allow` are deliberately absent:
// narrative uses them constantly, and every genuine interrogative
// carries its punctuation. A trailing colon alone is prose punctuation.
// A "Todos"/"Plan"-style heading fails it, which is the honest outcome
// for a non-interactive list (Rule 7: nil when uncertain).
var promptTitleRe = regexp.MustCompile(`(?i)(\?\s*:?\s*$|(?:^|[-—·|>•]\s*)(?:please\s+)?\b(select|choose|pick|enter)\b)`)

func promptishTitle(title string) bool { return promptTitleRe.MatchString(title) }

// findTitle scans upward from y for the first non-empty line — the
// question a numbered/lettered block answers. bounded hops keeps a
// sparse box-drawing row from swallowing the real title.
func findTitle(s ScreenView, y int, hops int) (int, string) {
	for i := 0; i < hops && y >= 0; i, y = i+1, y-1 {
		if t := strings.TrimSpace(s.RowText(y)); t != "" {
			return y, t
		}
	}
	return -1, ""
}
