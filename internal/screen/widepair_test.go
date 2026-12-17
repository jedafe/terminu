package screen

import (
	"testing"
)

// Pair destruction is grid-level truth: overwriting either half of a
// wide-glyph pair must destroy the pair. The extraction layer is the
// witness: a destroyed continuation becomes a proper blank cell (a
// space), while a surviving stray continuation is absorbed silently —
// so the space in the extracted text is the destruction proof.
func TestWidePairDestructionOnLeadOverwrite(t *testing.T) {
	scr := New(80, 24, 0)
	scr.Write([]byte("中文"))
	scr.Write([]byte("\x1b[1;1HZ")) // overwrite the lead of the first pair
	// With destruction: col 1 becomes a real blank — "Z 文" (space visible).
	// Without it: the stray continuation is absorbed — "Z文" (no space).
	if got := scr.RowText(0); got != "Z 文" {
		t.Errorf("after lead overwrite: row = %q, want %q — pair not destroyed", got, "Z 文")
	}
}

func TestWidePairDestructionInterior(t *testing.T) {
	scr := New(80, 24, 0)
	scr.Write([]byte("中文中文"))       // pairs at cols 0-1, 2-3, 4-5, 6-7
	scr.Write([]byte("\x1b[1;3HX")) // overwrite the lead of the second pair
	// Destruction blanks col 3: "中X 中文". Without it the stray
	// continuation is absorbed: "中X中文".
	if got := scr.RowText(0); got != "中X 中文" {
		t.Errorf("row = %q, want %q", got, "中X 中文")
	}
}
