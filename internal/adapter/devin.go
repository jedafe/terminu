// Ref: .teos/specs/adapter-design.md §7.2 — devin (Devin CLI).
// Interactive numbered option lists (org selection, project prompts)
// plus free-text setup questions. v3000.15.14 fixtures verify the
// bare-number menu grammar (`❭ 1 …`) and auth token input chrome;
// v3000.16.16 transcripts verify the same grammar on the current release.
package adapter

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/screen"
)

type devinAdapter struct{}

// Devin returns the Devin CLI adapter.
func Devin() Adapter { return devinAdapter{} }

func (devinAdapter) MatchesProcess(proc string, argv []string) bool {
	return proc == "devin"
}

func (devinAdapter) Pin() AdapterPin {
	// the extraction pattern is pinned against the real output shape
	// "devin 3000.17.20 (5f23852263c1)" — the token after the tool name
	// is the version, never the commit hash's digit runs
	return AdapterPin{Tool: "devin", Constraint: ">=3000.15 <3000.18", VerifiedAt: "2026-12-19", InputVerifiedAt: "2026-12-19",
		VersionPattern: `devin\s+v?(\d+\.\d+\.\d+)`}
}

// devinBareOpt matches the current Devin menu row: `❭ 1 Label` on the
// selected row and `2 Label` on the rest. Description lines between rows
// carry no number and are extraction noise, not options.
var devinBareOpt = regexp.MustCompile(`^\s*(❭\s*)?(\d+)\s+(\S.*)$`)

// devinLegacyOpt is the pre-v3000 hypothesis menu row: `1) Label`.
// Dotted `1. Label` rows are prose/markdown/todo output in the real CLI;
// current v3000 menus use the bare-number grammar above with explicit
// selection chrome, so dotted rows must never feed this legacy fallback.
var devinLegacyOpt = regexp.MustCompile(`^\s*[│║┃|]?\s*\d+\)\s+\S`)

type devinOptRow struct {
	y        int
	n        int
	label    string
	selected bool
}

func (devinAdapter) Detect(s ScreenView, ctx *SessionCtx) *StateMatch {
	for _, r := range s.DefaultScope(ctx.ScanBottomRows) {
		if m := detectDevinTokenInput(s, r); m != nil {
			return m
		}
		if m := detectDevinBareMenu(s, r); m != nil {
			return m
		}
		for y := r.Y1 - 1; y >= r.Y0; y-- {
			line := s.RowText(y)
			// Bare `>` prompt: an input marker as the last non-empty
			// line with the cursor parked on it → freetext.
			if strings.TrimSpace(line) == ">" {
				_, cy, vis := s.Cursor()
				if vis && cy == y {
					_, title := findTitle(s, y-1, 3)
					return &StateMatch{
						State: domain.StateWaitingForInput,
						Kind:  domain.WaitFreetext, Confidence: domain.ConfidenceMedium,
						Prompt:   &Prompt{Kind: domain.WaitFreetext, Title: title},
						Region:   Region{Y0: y, Y1: y + 1},
						Evidence: "devin bare '>' input row with cursor",
					}
				}
				continue
			}
			if !devinLegacyOpt.MatchString(line) {
				continue
			}
			if statusRow(line) {
				continue // "1) [x] …" — todo/status row, not a menu option
			}
			head := y
			for head-1 >= r.Y0 && devinLegacyOpt.MatchString(s.RowText(head-1)) {
				head--
			}
			rows := collectNumbered(s, head, r.Y1)
			if rows == nil || rows[0] != head {
				continue
			}
			// collectNumbered accepts dotted rows for other tools; the
			// legacy devin fallback only survives when every row carries
			// the parenthesized menu marker. Dotted rows are output lists.
			legacy := true
			for _, ry := range rows {
				if !devinLegacyOpt.MatchString(s.RowText(ry)) {
					legacy = false
					break
				}
			}
			if !legacy {
				continue
			}
			// Any status row inside the run makes the whole block a
			// status list — devin's internal todo renders numbered and
			// must never become a prompt (Rule 7: nil when uncertain).
			status := false
			for _, ry := range rows {
				if statusRow(s.RowText(ry)) {
					status = true
					break
				}
			}
			ty, title := findTitle(s, head-1, 3)
			if status || title == "" || !promptishTitle(title) {
				continue
			}
			return &StateMatch{
				State: domain.StateWaitingForInput,
				Kind:  domain.WaitOption, Confidence: domain.ConfidenceMedium,
				Prompt: &Prompt{Kind: domain.WaitOption, Title: title,
					Options: numberedOptions(s, rows, true)},
				Region:   Region{Y0: tyOr(head, ty), Y1: rows[len(rows)-1] + 1},
				Evidence: "devin numbered options under '" + title + "'",
			}
		}
	}
	return nil
}

func detectDevinBareMenu(s ScreenView, r screen.ScanRange) *StateMatch {
	var rows []devinOptRow
	for y := r.Y0; y < r.Y1; y++ {
		m := devinBareOpt.FindStringSubmatch(s.RowText(y))
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		rows = append(rows, devinOptRow{y: y, n: n, label: m[3], selected: m[1] != ""})
	}
	// The scope can hold more than the live menu: scrollback keeps prior
	// renderings, and the operator's own typed echoes carry numbered text.
	// Demanding one clean sequence across the whole scope lets any stray
	// row poison detection entirely, so rows segment into ascending runs
	// instead — a reset starts a new candidate — and the bottom-most
	// complete run (1..k, ≥2 rows) is the menu. Terminals append at the
	// bottom: the lowest intact menu is the live one.
	rows = bottomMenuRun(rows)
	if len(rows) < 2 {
		return nil
	}
	chrome := false
	for _, row := range rows {
		if row.selected {
			chrome = true
		}
	}
	if !chrome {
		chrome = devinSelectFooter(s, r)
	}
	if !chrome {
		return nil
	}
	ty, title := findDevinPromptTitle(s, rows[0].y-1, 8)
	if title == "" {
		return nil
	}
	opts := make([]PromptOption, len(rows))
	for i, row := range rows {
		opts[i] = PromptOption{
			Label:   strconv.Itoa(row.n) + " " + row.label,
			Hint:    strconv.Itoa(row.n),
			Input:   strconv.Itoa(row.n) + "\r",
			Default: row.selected,
		}
	}
	return &StateMatch{
		State: domain.StateWaitingForInput,
		Kind:  domain.WaitOption, Confidence: domain.ConfidenceHigh,
		Prompt:   &Prompt{Kind: domain.WaitOption, Title: title, Options: opts},
		Region:   Region{Y0: tyOr(rows[0].y, ty), Y1: rows[len(rows)-1].y + 1},
		Evidence: "devin bare-number select menu under '" + title + "'",
	}
}

// bottomMenuRun segments numbered rows into ascending-sequence runs and
// returns the bottom-most run that forms a complete menu (starts at 1,
// strictly ascending by 1, at least two rows). A sequence reset — a
// repeated, skipped, or out-of-order number — closes the current run:
// real menus reprint whole, so a reset marks the boundary between a
// scrollback remnant and the next rendering.
func bottomMenuRun(rows []devinOptRow) []devinOptRow {
	var best, cur []devinOptRow
	close := func() {
		if len(cur) >= 2 && cur[0].n == 1 {
			best = append([]devinOptRow(nil), cur...)
		}
		cur = nil
	}
	for _, row := range rows {
		if len(cur) > 0 && row.n != cur[len(cur)-1].n+1 {
			close()
		}
		cur = append(cur, row)
	}
	close()
	return best
}

func devinSelectFooter(s ScreenView, r screen.ScanRange) bool {
	for y := r.Y0; y < r.Y1; y++ {
		line := s.RowText(y)
		if strings.Contains(line, "↑↓") && strings.Contains(line, "select") &&
			strings.Contains(line, "↵") && strings.Contains(line, "confirm") {
			return true
		}
	}
	return false
}

func findDevinPromptTitle(s ScreenView, start, rows int) (int, string) {
	for y := start; y >= 0 && start-y < rows; y-- {
		title := strings.TrimSpace(s.RowText(y))
		if title == "" || !promptishTitle(title) {
			continue
		}
		title = strings.TrimSpace(strings.TrimPrefix(title, "✱ "))
		return y, title
	}
	return -1, ""
}

func detectDevinTokenInput(s ScreenView, r screen.ScanRange) *StateMatch {
	_, cy, vis := s.Cursor()
	if !vis || cy < r.Y0 || cy >= r.Y1 {
		return nil
	}
	if !strings.Contains(s.RowText(cy), "❭ Paste the code from the sign-in page") {
		return nil
	}
	label := false
	for y := cy - 1; y >= r.Y0 && cy-y <= 6; y-- {
		if strings.Contains(s.RowText(y), "Code:") {
			label = true
			break
		}
	}
	if !label {
		return nil
	}
	return &StateMatch{
		State: domain.StateWaitingForInput,
		Kind:  domain.WaitFreetext, Confidence: domain.ConfidenceHigh,
		Prompt:   &Prompt{Kind: domain.WaitFreetext, Title: "Code:"},
		Region:   Region{Y0: cy, Y1: cy + 1},
		Evidence: "devin auth token input row with cursor",
	}
}
