package screen

import (
	"fmt"
	"strings"
	"testing"
)

// Scrollback records genuine screen-top departures only — full-screen
// scrolls with no scroll region in play. Compaction (deleteLines) and
// intra-region scrolling never produce history rows: the lines they move
// stay inside the display or are destroyed, and fabricating history for
// them poisons resync replay with phantom content.
func TestDeleteLinesNeverWritesScrollback(t *testing.T) {
	scr := New(80, 24, 100)
	var b strings.Builder
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&b, "line%02d\r\n", i)
	}
	scr.Write([]byte(b.String()))
	before := scr.ScrollbackLen()
	scr.Write([]byte("\x1b[1;1H\x1b[1M")) // DL at row 0 — compaction
	if got := scr.ScrollbackLen(); got != before {
		t.Errorf("DL fabricated %d scrollback rows (before %d after %d)", got-before, before, got)
	}
}

func TestRegionScrollNeverWritesScrollback(t *testing.T) {
	scr := New(80, 24, 100)
	// fill screen, then restrict the region even at the screen's top edge
	var b strings.Builder
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&b, "line%02d\r\n", i)
	}
	scr.Write([]byte(b.String()))
	before := scr.ScrollbackLen()
	// region rows 1-5 (covers screen row 0): intra-region scrolls must not
	// record history even though orig == 0 coincides with the screen edge.
	scr.Write([]byte("\x1b[1;5r\x1b[5;1H\r\n\r\n\r\n"))
	if got := scr.ScrollbackLen(); got != before {
		t.Errorf("intra-region scroll fabricated %d scrollback rows", got-before)
	}
}

func TestFullScreenScrollWritesScrollback(t *testing.T) {
	scr := New(80, 24, 100)
	var b strings.Builder
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&b, "line%02d\r\n", i)
	}
	scr.Write([]byte(b.String()))
	before := scr.ScrollbackLen()
	scr.Write([]byte("\r\n")) // full-screen scroll — another row departs the top
	if got := scr.ScrollbackLen(); got != before+1 {
		t.Errorf("full-screen scroll: expected %d rows, got %d", before+1, got)
	}
	// the fill itself scrolled once, so line01 is the newest departure
	if !strings.HasPrefix(scr.ScrollbackRowText(scr.ScrollbackLen()-1), "line01") {
		t.Errorf("scrollback tail = %q, want line01…", scr.ScrollbackRowText(scr.ScrollbackLen()-1))
	}
}

// Newline below a restricted scroll region never scrolls — the cursor
// clamps at the screen edge instead. Oracle-decisive: content at row 0
// survives the newline, which a full-screen scroll would destroy.
func TestNewlineBelowRegionNeverScrolls(t *testing.T) {
	scr := New(80, 24, 100)
	var b strings.Builder
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&b, "line%02d\r\n", i)
	}
	scr.Write([]byte(b.String()))
	before := scr.ScrollbackLen()
	scr.Write([]byte("\x1b[2;5r\x1b[24;1H\r\n\r\n"))
	if got := scr.ScrollbackLen(); got != before {
		t.Errorf("newline below region must not scroll: scrollback %d → %d", before, got)
	}
}
