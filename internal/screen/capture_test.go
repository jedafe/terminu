package screen

import "testing"

func TestCaptureCanonicalColorsAndAttrs(t *testing.T) {
	m := New(80, 24, 0)
	feed(t, m, "\x1b[1;38;2;0;0;5mA\x1b[0m\x1b[7mB\x1b[0mC")
	snap := m.Capture()
	if snap.Cols != 80 || snap.Rows != 24 {
		t.Fatalf("dims = %dx%d", snap.Cols, snap.Rows)
	}
	a := snap.Lines[0].Cells[0]
	if a.Rune != 'A' || a.Width != 1 {
		t.Fatalf("A = %+v", a)
	}
	if a.FG != ColorTrue|0x000005 {
		t.Fatalf("A fg = %#x want truecolor 0x01000005", a.FG)
	}
	if a.Attr&WireBold == 0 {
		t.Fatalf("A missing bold: %+v", a)
	}
	b := snap.Lines[0].Cells[1]
	if b.Attr&WireReverse == 0 {
		t.Fatalf("B missing reverse bit: %+v", b)
	}
	c := snap.Lines[0].Cells[2]
	if c.FG != ColorDefault || c.BG != ColorDefault {
		t.Fatalf("C defaults = %#x/%#x", c.FG, c.BG)
	}
	if c.Attr != 0 {
		t.Fatalf("C attrs = %#x want 0", c.Attr)
	}
}

func TestCaptureWideAndWrap(t *testing.T) {
	m := New(10, 5, 0)
	feed(t, m, "ab\u4e16") // wide glyph at cols 2-3
	snap := m.Capture()
	lead, cont := snap.Lines[0].Cells[2], snap.Lines[0].Cells[3]
	if lead.Width != 2 || lead.Rune != '\u4e16' {
		t.Fatalf("wide lead = %+v", lead)
	}
	if cont.Width != 0 {
		t.Fatalf("continuation = %+v", cont)
	}
	// fill the row exactly: 6 more chars reach the last column — the
	// cursor is wrap-pending but the row is not wrapped yet; the bit is
	// set when the next printable char actually forces the wrap.
	feed(t, m, "cdefgh")
	if m.Capture().Lines[0].Wrapped {
		t.Fatalf("row 0 wrapped before any char actually wrapped")
	}
	feed(t, m, "i")
	snap2 := m.Capture()
	if !snap2.Lines[0].Wrapped {
		t.Fatalf("row 0 not marked wrapped after autowrap")
	}
	if snap2.Lines[1].Cells[0].Rune != 'i' {
		t.Fatalf("wrapped char = %q want i on row 1", snap2.Lines[1].Cells[0].Rune)
	}
	// reverse-video color unswap: fg red + reverse → wire keeps red fg + bit
	// cursor is on row 1 after the wrap — erase/write there.
	feed(t, m, "\x1b[2K\r\x1b[31;7mZ")
	z := m.Capture().Lines[1].Cells[0]
	if z.Attr&WireReverse == 0 || z.FG != 1 {
		t.Fatalf("reverse cell = %+v want fg=1 +reverse", z)
	}
}
