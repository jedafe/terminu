package gridv1

import (
	"math/rand"
	"testing"
)

// Randomized roundtrip against the strict decoder: arbitrary coherent
// grids must survive encode/decode byte-exactly, and bit-flipped wires
// must never panic — rejection is the only correct outcome for almost
// all corruptions (a flip inside genuine rune data can legally decode
// to different content; panics and silent dimension corruption cannot).
func TestRoundTripRandomized(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for trial := 0; trial < 200; trial++ {
		cols, rows := 1+r.Intn(200), 1+r.Intn(60)
		g := &Grid{
			Cols: cols, Rows: rows,
			CursorX: r.Intn(cols), CursorY: r.Intn(rows),
			CursorVisible: r.Intn(2) == 0,
			Cells:         make([][]Cell, rows),
			Wrapped:       make([]bool, rows),
		}
		for y := 0; y < rows; y++ {
			g.Wrapped[y] = r.Intn(2) == 0
			g.Cells[y] = make([]Cell, cols)
			for x := 0; x < cols; x++ {
				c := Cell{Width: 1}
				switch r.Intn(6) {
				case 0: // blank
				case 1:
					c.Rune = rune(0x20 + r.Intn(0x5f)) // ascii printable
				case 2:
					c.Rune = rune(0x4e00 + r.Intn(0x500)) // CJK
					if x+1 < cols {
						c.Width = 2
					}
				case 3:
					c.Rune = rune(0x1f600 + r.Intn(0x50)) // emoji plane
				default:
					c.Rune = rune(1 + r.Intn(0x10ffff-1))
					if c.Rune >= 0xd800 && c.Rune <= 0xdfff {
						c.Rune = '?' // surrogates rejected at decode — never emit
					}
				}
				if x > 0 && g.Cells[y][x-1].Width == 2 {
					c.Width = 0
					c.Rune = 0
				}
				switch r.Intn(3) {
				case 0:
					c.FG = ColorDefault
				case 1:
					c.FG = uint32(r.Intn(256))
				case 2:
					c.FG = ColorTrueTag | uint32(r.Intn(0x1000000))
				}
				switch r.Intn(3) {
				case 0:
					c.BG = ColorDefault
				case 1:
					c.BG = uint32(r.Intn(256))
				case 2:
					c.BG = ColorTrueTag | uint32(r.Intn(0x1000000))
				}
				c.Attr = uint16(r.Intn(32)) & attrMask
				g.Cells[y][x] = c
			}
		}
		buf := Encode(g)
		d, err := Decode(buf, 0)
		if err != nil {
			t.Fatalf("trial %d: coherent grid rejected: %v", trial, err)
		}
		if d.Cols != cols || d.Rows != rows || d.CursorX != g.CursorX || d.CursorY != g.CursorY {
			t.Fatalf("trial %d: header drift", trial)
		}
		for y := 0; y < rows; y++ {
			if d.Wrapped[y] != g.Wrapped[y] {
				t.Fatalf("trial %d: wrap row %d drift", trial, y)
			}
			for x := 0; x < cols; x++ {
				if d.Cells[y][x] != g.Cells[y][x] {
					t.Fatalf("trial %d: cell %d,%d = %+v want %+v", trial, x, y, d.Cells[y][x], g.Cells[y][x])
				}
			}
		}
	}
}

func TestBitFlipNeverPanics(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	base := Encode(sampleGrid())
	for trial := 0; trial < 400; trial++ {
		buf := append([]byte(nil), base...)
		pos := r.Intn(len(buf))
		buf[pos] ^= byte(1 << r.Intn(8))
		func() {
			defer func() {
				if rv := recover(); rv != nil {
					t.Fatalf("trial %d: panic on corrupted wire at byte %d: %v", trial, pos, rv)
				}
			}()
			_, _ = Decode(buf, 0)
		}()
	}
}
