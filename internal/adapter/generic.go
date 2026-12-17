// Ref: .teos/specs/adapter-design.md §7.7 — generic fallback tiers.
// Runs for unadapted processes. G1–G3 → medium confidence; G4 → low
// ("may be waiting", never buttons — AGENTS.md: never promote a
// low-confidence wait).
package adapter

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jedafe/terminu/internal/domain"
)

// g1Re matches a trailing y/n token: "(y/n)", "[y/N]", "(yes/no)",
// "(Y)es/(N)o" — the last thing on the line (trailing space tolerated).
var g1Re = regexp.MustCompile(`(?:\(([yY])\)(?:es)?/\(([nN])\)(?:o)?|[\(\[]([yY])(?:es)?/([nN])(?:o)?[\)\]])\s*$`)

// g2Re matches a list item: "1. label", "2) label", "a. label", "B) label".
var g2Re = regexp.MustCompile(`^\s*([0-9]+|[a-zA-Z])[.)]\s+\S`)

// g2SelRe is selection chrome on a menu row — the cursor/highlight
// glyphs TUI menus render on the active option.
var g2SelRe = regexp.MustCompile(`^\s*[❯▶●◉*>]`)

// g2AskRe is the shared operator-directed ask-language contract
// (numbered.go) applied to the line above the list.
var g2AskRe = promptTitleRe

// g2ChromeRe is tool input chrome — keybinding furniture real menus
// advertise and output never prints: arrow-select hints, key-press
// instructions. The strongest single corroboration because nothing in
// a report or todo list needs to tell the operator which keys answer it.
var g2ChromeRe = regexp.MustCompile(`(?i)(↑↓|↵|\barrow keys?\b|\benter to (confirm|select)\b|\bpress \S+ to\b)`)

// DetectGeneric runs the tiers in spec order, first match wins; nil when
// nothing matches — the caller decides the working/unknown fallback.
func DetectGeneric(s ScreenView, ctx *SessionCtx) *StateMatch {
	if m := detectG1(s, ctx); m != nil {
		return m
	}
	if m := detectG2(s, ctx); m != nil {
		return m
	}
	if m := detectG3(s, ctx); m != nil {
		return m
	}
	return detectG4(s, ctx)
}

// quiesced reports whether the scan was authorized by silence or a human
// looking — G3/G4 are quiescence-scoped per the trigger table, so a
// mid-burst cursor can never masquerade as an idle prompt.
func quiesced(ctx *SessionCtx) bool {
	return ctx.Trigger == "quiescence" || ctx.Trigger == "on_demand" || ctx.Trigger == ""
}

// G1: trailing y/n token on the last non-empty line of the screen →
// confirm. "Bottom line" in the spec means the bottom-most content —
// on a short screen that's a top row, not a row inside the band.
func detectG1(s ScreenView, ctx *SessionCtx) *StateMatch {
	_, rows := s.Size()
	for y := rows - 1; y >= 0; y-- {
		line := s.RowText(y)
		if line == "" {
			continue
		}
		m := g1Re.FindStringSubmatch(line)
		if m == nil {
			return nil // last non-empty line has no token — done
		}
		yes, no := m[1]+m[3], m[2]+m[4]
		yesDef := yes == "Y"
		noDef := no == "N"
		return &StateMatch{
			State:      domain.StateWaitingForInput,
			Kind:       domain.WaitConfirm,
			Confidence: domain.ConfidenceMedium,
			Prompt: &Prompt{
				Kind:  domain.WaitConfirm,
				Title: strings.TrimSpace(g1Re.ReplaceAllString(line, "")),
				Options: []PromptOption{
					{Label: "Yes", Hint: "y", Default: yesDef},
					{Label: "No", Hint: "n", Default: noDef},
				},
			},
			Region:   Region{Y0: y, Y1: y + 1},
			Evidence: "G1 y/n token on row " + strconv.Itoa(y) + ": '" + m[0] + "'",
		}
	}
	return nil
}

// G2: numbered/lettered list in the bottom region with the cursor at or
// below it → option (arrow-select hint). The list is the last
// contiguous run of ≥2 item lines in the band; the option above the
// block supplies the title when one exists.
func detectG2(s ScreenView, ctx *SessionCtx) *StateMatch {
	_, rows := s.Size()
	band := ctx.ScanBottomRows
	if band <= 0 || band > rows {
		band = rows
	}
	_, cy, vis := s.Cursor()
	if !vis {
		return nil
	}
	// Collect item rows in the bottom band, then take the last
	// contiguous run — a lone "1." line is a numbered paragraph, not a menu.
	var items []int
	for y := rows - band; y < rows; y++ {
		if g2Re.MatchString(s.RowText(y)) {
			items = append(items, y)
		}
	}
	if len(items) < 2 {
		return nil
	}
	runStart := len(items) - 1
	for runStart > 0 && items[runStart-1] == items[runStart]-1 {
		runStart--
	}
	items = items[runStart:]
	if len(items) < 2 {
		return nil
	}
	// "Cursor at end": sits inside the list or just below it (≤2 rows
	// past the last item — a prompt echo or an empty separator row).
	last := items[len(items)-1]
	if cy < items[0] || cy > last+2 {
		return nil
	}
	title := ""
	if last > 0 {
		for y := items[0] - 1; y >= 0 && y >= items[0]-2; y-- {
			if t := strings.TrimSpace(s.RowText(y)); t != "" {
				title = t
				break
			}
		}
	}
	// §06 interaction-evidence contract: a bare list shape is output, not
	// a menu — agents print numbered plans/todos constantly. Corroboration
	// must come from the defined evidence classes, and the match records
	// exactly which classes fired so precision audits can attribute every
	// false positive to the corroboration that lied. Absent all classes,
	// nil is the graceful answer (Rule 7).
	var classes []string
	for _, y := range items {
		if g2SelRe.MatchString(s.RowText(y)) {
			classes = append(classes, "selection-state")
			break
		}
	}
	if g2AskRe.MatchString(title) {
		classes = append(classes, "ask-language")
	}
	// input chrome: the rows around the list — the hint line typically
	// sits just below the items or above the title
	for y := items[0] - 2; y <= last+2 && y < rows; y++ {
		if y < 0 {
			continue
		}
		if g2ChromeRe.MatchString(s.RowText(y)) {
			classes = append(classes, "input-chrome")
			break
		}
	}
	if len(classes) == 0 {
		return nil
	}
	opts := make([]PromptOption, len(items))
	for i, y := range items {
		opts[i] = PromptOption{
			Label: strings.TrimSpace(s.RowText(y)),
			Hint:  arrowHint(i),
		}
	}
	return &StateMatch{
		State:      domain.StateWaitingForInput,
		Kind:       domain.WaitOption,
		Confidence: domain.ConfidenceMedium,
		Prompt:     &Prompt{Kind: domain.WaitOption, Title: title, Options: opts},
		Region:     Region{Y0: items[0], Y1: last + 1},
		Evidence:   fmt.Sprintf("G2 %d-option list rows %d–%d, cursor row %d, evidence: %s", len(items), items[0], last, cy, strings.Join(classes, "+")),
	}
}

// G3: `?` on the bottom line + quiescence + cursor present → freetext.
// Same "bottom-most content" reading as G1.
func detectG3(s ScreenView, ctx *SessionCtx) *StateMatch {
	if !quiesced(ctx) {
		return nil
	}
	_, rows := s.Size()
	_, _, vis := s.Cursor()
	if !vis {
		return nil
	}
	for y := rows - 1; y >= 0; y-- {
		line := s.RowText(y)
		if line == "" {
			continue
		}
		if !strings.HasSuffix(strings.TrimRight(line, " "), "?") {
			return nil
		}
		return &StateMatch{
			State:      domain.StateWaitingForInput,
			Kind:       domain.WaitFreetext,
			Confidence: domain.ConfidenceMedium,
			Prompt:     &Prompt{Kind: domain.WaitFreetext, Title: strings.TrimSpace(line)},
			Region:     Region{Y0: y, Y1: y + 1},
			Evidence:   "G3 '?' on bottom line row " + strconv.Itoa(y) + " (quiesced)",
		}
	}
	return nil
}

// G4: quiescence + cursor at the bottom input line only → the honest
// minimum: waiting{unknown}, low confidence, no prompt — the UI shows
// "may be waiting" and no card.
func detectG4(s ScreenView, ctx *SessionCtx) *StateMatch {
	if !quiesced(ctx) {
		return nil
	}
	_, rows := s.Size()
	_, cy, vis := s.Cursor()
	if !vis || cy < rows-1 {
		return nil
	}
	return &StateMatch{
		State:      domain.StateWaitingForInput,
		Kind:       domain.WaitUnknown,
		Confidence: domain.ConfidenceLow,
		Region:     Region{Y0: cy, Y1: cy + 1},
		Evidence:   "G4 quiesced with cursor at input line (row " + strconv.Itoa(cy) + ")",
	}
}
