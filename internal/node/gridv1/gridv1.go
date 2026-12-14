// Ref: .teos/sections/15-remote-node-daemon.md (Screen snapshot encoding)
// screen-grid.v1 — the canonical packed snapshot payload. Big-endian
// fixed-layout grid with strict decoding: zero dimensions, out-of-grid
// cursors, surrogate/out-of-range codepoints, undefined color encodings,
// nonzero reserved bits, inconsistent wide-cell pairs, truncation, and
// trailing bytes are all rejected — snapshot parsing is never permissive.
package gridv1

import (
	"encoding/binary"
	"fmt"
)

// Canonical color encodings (§15) — independent of any emulator bitset.
const (
	ColorDefault uint32 = 0xffffffff // default fg/bg
	ColorTrueTag uint32 = 0x01000000 // truecolor = ColorTrueTag|0xRRGGBB
	// palette indexes are 0x00000000–0x000000ff
)

// Wire attribute bits — the v1 subset; all other bits are reserved zero.
const (
	AttrBold      uint16 = 1 << 0
	AttrItalic    uint16 = 1 << 1
	AttrUnderline uint16 = 1 << 2
	AttrBlink     uint16 = 1 << 3
	AttrReverse   uint16 = 1 << 4
	attrMask      uint16 = 0x001f
)

const (
	flagCursorVisible = 1 << 0
	rowWrapped        = 1 << 0
)

var magic = [4]byte{'T', 'N', 'S', '1'}

// Cell is one decoded grid position.
type Cell struct {
	Rune   rune   // 0 = blank
	Width  uint8  // 0 continuation, 1 normal/blank, 2 wide leading
	FG, BG uint32 // canonical color encoding
	Attr   uint16 // Attr* bits only
}

// Grid is one decoded snapshot.
type Grid struct {
	Cols, Rows    int
	CursorX       int
	CursorY       int
	CursorVisible bool
	// Cells[row][col]; Wrapped[row] reports autowrap continuation.
	Cells   [][]Cell
	Wrapped []bool
}

// cellBytes is the per-cell wire size: u32 rune + u8 width + u32 fg +
// u32 bg + u16 attrs. headerBytes is the fixed preamble: 4 magic +
// 4x u16 dimensions/cursor + u8 flags + u8 reserved.
const (
	cellBytes   = 15
	headerBytes = 14
)

func validColor(c uint32) bool {
	switch {
	case c == ColorDefault:
		return true
	case c <= 0xff:
		return true
	case c >= ColorTrueTag && c <= 0x01ffffff:
		return true
	}
	return false
}

func validRune(r uint32) bool {
	if r == 0 {
		return true
	}
	if r > 0x10ffff {
		return false
	}
	if r >= 0xd800 && r <= 0xdfff {
		return false // surrogates never appear in UTF-8 terminal output
	}
	return true
}

// EncodedLen returns the exact wire size for a grid of the dimensions.
func EncodedLen(cols, rows int) int {
	return headerBytes + rows*(1+cols*cellBytes)
}

// Encode writes one snapshot in screen-grid.v1 form. Cells must match the
// declared dimensions exactly; encoding never invents or drops cells.
func Encode(g *Grid) []byte {
	out := make([]byte, 0, EncodedLen(g.Cols, g.Rows))
	out = append(out, magic[:]...)
	out = binary.BigEndian.AppendUint16(out, uint16(g.Cols))
	out = binary.BigEndian.AppendUint16(out, uint16(g.Rows))
	out = binary.BigEndian.AppendUint16(out, uint16(g.CursorX))
	out = binary.BigEndian.AppendUint16(out, uint16(g.CursorY))
	var flags byte
	if g.CursorVisible {
		flags |= flagCursorVisible
	}
	out = append(out, flags, 0)
	for y := 0; y < g.Rows; y++ {
		var rf byte
		if y < len(g.Wrapped) && g.Wrapped[y] {
			rf |= rowWrapped
		}
		out = append(out, rf)
		for x := 0; x < g.Cols; x++ {
			c := g.Cells[y][x]
			cp := uint32(0)
			if c.Rune > 0 {
				cp = uint32(c.Rune)
			}
			out = binary.BigEndian.AppendUint32(out, cp)
			out = append(out, c.Width)
			out = binary.BigEndian.AppendUint32(out, c.FG)
			out = binary.BigEndian.AppendUint32(out, c.BG)
			out = binary.BigEndian.AppendUint16(out, c.Attr&attrMask)
		}
	}
	return out
}

// errMalformed is the single decode-failure truth: the byte position is
// diagnostic, never semantic — callers treat any decode error as one
// corrupt-snapshot fact.
func errMalformed(format string, args ...any) error {
	return fmt.Errorf("screen-grid.v1 malformed: "+format, args...)
}

// Decode parses one exact screen-grid.v1 payload with strict rejection.
// maxBytes is the streaming size cap — inputs larger than the cap are
// rejected before decoding rather than allocated-then-measured.
func Decode(buf []byte, maxBytes int) (*Grid, error) {
	if maxBytes > 0 && len(buf) > maxBytes {
		return nil, errMalformed("payload %d bytes exceeds cap %d", len(buf), maxBytes)
	}
	if len(buf) < headerBytes {
		return nil, errMalformed("truncated header: %d bytes", len(buf))
	}
	if string(buf[:4]) != string(magic[:]) {
		return nil, errMalformed("bad magic %q", buf[:4])
	}
	cols := int(binary.BigEndian.Uint16(buf[4:6]))
	rows := int(binary.BigEndian.Uint16(buf[6:8]))
	if cols == 0 || rows == 0 {
		return nil, errMalformed("zero dimensions %dx%d", cols, rows)
	}
	cx := int(binary.BigEndian.Uint16(buf[8:10]))
	cy := int(binary.BigEndian.Uint16(buf[10:12]))
	if cx >= cols || cy >= rows {
		return nil, errMalformed("cursor %d,%d outside %dx%d grid", cx, cy, cols, rows)
	}
	pos := 12
	fl := buf[pos]
	if fl&^byte(flagCursorVisible) != 0 {
		return nil, errMalformed("nonzero reserved header flag bits %#x", fl)
	}
	vis := fl&flagCursorVisible != 0
	pos++
	if buf[pos] != 0 {
		return nil, errMalformed("nonzero reserved byte %#x", buf[pos])
	}
	pos++
	want := EncodedLen(cols, rows)
	if len(buf) < want {
		return nil, errMalformed("truncated: %d bytes, grid needs %d", len(buf), want)
	}
	if len(buf) > want {
		return nil, errMalformed("trailing payload: %d bytes, grid needs %d", len(buf), want)
	}
	g := &Grid{
		Cols: cols, Rows: rows,
		CursorX: cx, CursorY: cy, CursorVisible: vis,
		Cells:   make([][]Cell, rows),
		Wrapped: make([]bool, rows),
	}
	for y := 0; y < rows; y++ {
		rf := buf[pos]
		if rf&^byte(rowWrapped) != 0 {
			return nil, errMalformed("row %d nonzero reserved row flag bits %#x", y, rf)
		}
		g.Wrapped[y] = rf&rowWrapped != 0
		pos++
		row := make([]Cell, cols)
		for x := 0; x < cols; x++ {
			cp := binary.BigEndian.Uint32(buf[pos:])
			if !validRune(cp) {
				return nil, errMalformed("cell %d,%d invalid codepoint %#x", x, y, cp)
			}
			w := buf[pos+4]
			if w > 2 {
				return nil, errMalformed("cell %d,%d invalid width %d", x, y, w)
			}
			fg := binary.BigEndian.Uint32(buf[pos+5:])
			bg := binary.BigEndian.Uint32(buf[pos+9:])
			if !validColor(fg) || !validColor(bg) {
				return nil, errMalformed("cell %d,%d undefined color encoding %#x/%#x", x, y, fg, bg)
			}
			attr := binary.BigEndian.Uint16(buf[pos+13:])
			if attr&^attrMask != 0 {
				return nil, errMalformed("cell %d,%d nonzero reserved attr bits %#x", x, y, attr)
			}
			row[x] = Cell{Rune: rune(cp), Width: w, FG: fg, BG: bg, Attr: attr}
			pos += cellBytes
		}
		g.Cells[y] = row
	}
	// Wide-cell pair consistency, per row: a leading width-2 cell must be
	// followed by its width-0 continuation, and a continuation must follow
	// its leading cell. Anything else is a corrupt reconstruction.
	for y := 0; y < rows; y++ {
		row := g.Cells[y]
		for x := 0; x < cols; x++ {
			switch row[x].Width {
			case 2:
				if row[x].Rune == 0 {
					return nil, errMalformed("cell %d,%d wide leading cell is blank", x, y)
				}
				if x+1 >= cols || row[x+1].Width != 0 {
					return nil, errMalformed("cell %d,%d wide lead without continuation", x, y)
				}
			case 0:
				if x == 0 || row[x-1].Width != 2 {
					return nil, errMalformed("cell %d,%d orphan continuation", x, y)
				}
				if row[x].Rune != 0 {
					return nil, errMalformed("cell %d,%d continuation carries codepoint %#x", x, y, row[x].Rune)
				}
			}
		}
	}
	return g, nil
}
