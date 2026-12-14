package gridv1

import (
	"strings"
	"testing"
)

func sampleGrid() *Grid {
	g := &Grid{
		Cols: 4, Rows: 2,
		CursorX: 1, CursorY: 1, CursorVisible: true,
		Wrapped: []bool{true, false},
		Cells: [][]Cell{
			{
				{Rune: 'A', Width: 1, FG: 5, BG: ColorDefault, Attr: AttrBold},
				{Rune: '\u4e16', Width: 2, FG: ColorTrueTag | 0x000005, BG: ColorDefault, Attr: 0},
				{Rune: 0, Width: 0, FG: ColorTrueTag | 0x000005, BG: ColorDefault, Attr: 0},
				{Rune: 'Z', Width: 1, FG: ColorDefault, BG: 200, Attr: AttrReverse | AttrUnderline},
			},
			{
				{Rune: 0, Width: 1, FG: ColorDefault, BG: ColorDefault},
				{Rune: 'x', Width: 1, FG: 0xff, BG: 0x00, Attr: AttrItalic | AttrBlink},
				{Rune: 0, Width: 1, FG: ColorDefault, BG: ColorDefault},
				{Rune: 0, Width: 1, FG: ColorDefault, BG: ColorDefault},
			},
		},
	}
	return g
}

func TestRoundTrip(t *testing.T) {
	g := sampleGrid()
	buf := Encode(g)
	if len(buf) != EncodedLen(g.Cols, g.Rows) {
		t.Fatalf("encoded %d bytes, EncodedLen %d", len(buf), EncodedLen(g.Cols, g.Rows))
	}
	d, err := Decode(buf, 0)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d.Cols != 4 || d.Rows != 2 || d.CursorX != 1 || d.CursorY != 1 || !d.CursorVisible {
		t.Fatalf("header = %+v", d)
	}
	if !d.Wrapped[0] || d.Wrapped[1] {
		t.Fatalf("wrap = %v", d.Wrapped)
	}
	for y := range g.Cells {
		for x := range g.Cells[y] {
			if d.Cells[y][x] != g.Cells[y][x] {
				t.Fatalf("cell %d,%d = %+v want %+v", x, y, d.Cells[y][x], g.Cells[y][x])
			}
		}
	}
}

func TestDecodeCap(t *testing.T) {
	buf := Encode(sampleGrid())
	if _, err := Decode(buf, len(buf)-1); err == nil {
		t.Fatalf("cap bypass: oversize payload decoded")
	}
	if _, err := Decode(buf, len(buf)); err != nil {
		t.Fatalf("exact-fit rejected: %v", err)
	}
}

func TestStrictRejections(t *testing.T) {
	good := Encode(sampleGrid())
	cases := map[string]func() []byte{
		"bad magic": func() []byte {
			b := append([]byte(nil), good...)
			b[0] = 'X'
			return b
		},
		"zero cols": func() []byte {
			b := append([]byte(nil), good...)
			b[4], b[5] = 0, 0
			return b
		},
		"zero rows": func() []byte {
			b := append([]byte(nil), good...)
			b[6], b[7] = 0, 0
			return b
		},
		"cursor outside": func() []byte {
			b := append([]byte(nil), good...)
			b[8], b[9] = 0, 9 // cursor_x 9 in a 4-col grid
			return b
		},
		"reserved header flag": func() []byte {
			b := append([]byte(nil), good...)
			b[12] |= 0x40
			return b
		},
		"reserved byte": func() []byte {
			b := append([]byte(nil), good...)
			b[13] = 1
			return b
		},
		"reserved row flag": func() []byte {
			b := append([]byte(nil), good...)
			b[14] |= 0x80
			return b
		},
		"truncated": func() []byte {
			return good[:len(good)-2]
		},
		"trailing": func() []byte {
			return append(append([]byte(nil), good...), 0)
		},
		"surrogate codepoint": func() []byte {
			b := append([]byte(nil), good...)
			// first cell codepoint at offset 15..19
			b[15], b[16], b[17], b[18] = 0, 0, 0xd8, 0x00
			return b
		},
		"out-of-range codepoint": func() []byte {
			b := append([]byte(nil), good...)
			b[15], b[16], b[17], b[18] = 0xff, 0xff, 0xff, 0xff
			return b
		},
		"undefined color": func() []byte {
			b := append([]byte(nil), good...)
			// first cell fg at offset 20..24 — 0x00000100 is neither
			// palette, truecolor, nor default.
			b[20], b[21], b[22], b[23] = 0, 0, 1, 0
			return b
		},
		"reserved attr bits": func() []byte {
			b := append([]byte(nil), good...)
			// first cell attrs at offset 27..29
			b[28], b[29] = 0xff, 0xff
			return b
		},
		"width too large": func() []byte {
			b := append([]byte(nil), good...)
			b[19] = 3
			return b
		},
		"orphan continuation": func() []byte {
			b := append([]byte(nil), good...)
			b[19] = 0 // make first cell a continuation at x=0
			return b
		},
		"wide lead without continuation": func() []byte {
			b := append([]byte(nil), good...)
			// cell (1,0) is the wide lead at offset 15+13=28..; make its
			// right neighbor width 1.
			contWidth := 15 + 15*2 + 4
			b[contWidth] = 1
			return b
		},
		"blank wide lead": func() []byte {
			b := append([]byte(nil), good...)
			lead := 15 + 15
			b[lead], b[lead+1], b[lead+2], b[lead+3] = 0, 0, 0, 0
			return b
		},
		"continuation with codepoint": func() []byte {
			b := append([]byte(nil), good...)
			cont := 15 + 15*2
			b[cont+3] = 'x'
			return b
		},
	}
	for name, mutate := range cases {
		if _, err := Decode(mutate(), 0); err == nil {
			t.Fatalf("%s: accepted malformed grid", name)
		} else if !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("%s: error %v lacks malformed class", name, err)
		}
	}
}
