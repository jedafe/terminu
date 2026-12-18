// Ref: .teos/sections/06-screen-interpreter-adapters.md (Screen model)
// One headless VT model per session: cell grid + attrs + cursor + bounded
// scrollback + dirty tracking. The emulator is the vendored vt package
// (internal/screen/vt — forked from hinshun/vt10x, wcwidth + scrollback
// added) so the contract survives any future engine swap.
//
// Concurrency: vt's View methods are caller-locks (they don't lock
// internally); s.mu serializes everything, so we never take the lib's
// public Lock/Unlock — Unlock() resets its change flags, which would make
// pure reads consume the dirty signal. We track dirt ourselves instead.
//
// Color encoding: the fork tags truecolor with an internal high bit, so
// RGB(0,0,N) never collapses into palette index N — repair snapshots
// (screen-grid.v1) require the unambiguous tagged color space; detection
// itself keys on text + attr bits, not hue.
package screen

import (
	"strings"
	"sync"

	"github.com/jedafe/terminu/internal/screen/vt"
)

// Cell is one grid position: rune + palette/RGB color + SGR attr bits.
type Cell struct {
	Rune   rune
	FG, BG uint32
	Attr   int16
}

// ScanRange is a half-open row range [Y0, Y1) an adapter may inspect.
type ScanRange struct {
	Y0, Y1 int
}

// Screen is a per-session headless terminal — the `*Screen` of the
// adapter contract. Write is fed from the PTY fan-out (read-only
// observer — it never writes back to the session).
type Screen struct {
	t       vt.Terminal
	mu      sync.Mutex
	cols    int
	rows    int
	dirty   bool
	lastSeq uint64 // last PTY seq the model consumed — resync bookkeeping
}

// New builds a Screen of cols×rows retaining up to scrollback lines that
// scroll off the top of the main screen (0 disables scrollback).
func New(cols, rows, scrollback int) *Screen {
	return &Screen{
		t:    vt.New(vt.WithSize(cols, rows), vt.WithScrollback(scrollback)),
		cols: cols,
		rows: rows,
	}
}

// Write parses PTY output into the grid. Mirrors io.Writer so the session
// read loop can tee straight in.
func (s *Screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.t.Write(p)
	if n > 0 {
		s.dirty = true
	}
	return n, err
}

// Resize propagates SIGWINCH-equivalent to the model.
func (s *Screen) Resize(cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.t.Resize(cols, rows)
	s.cols, s.rows = cols, rows
	s.dirty = true
}

// Cell returns the glyph at (x, y) — 0-indexed, top-left origin.
// Caller must not mutate; Cell is a value copy.
func (s *Screen) Cell(x, y int) Cell {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.t.Cell(x, y)
	return Cell{Rune: g.Char, FG: uint32(g.FG), BG: uint32(g.BG), Attr: g.Mode}
}

// AltScreen reports whether the model is in the alternate screen — the
// positive evidence boundary for insert-no-enter classification
// (ADR-015): an active alternate screen means a full-screen TUI owns the
// display, whatever the line discipline claims.
func (s *Screen) AltScreen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.t.Mode()&vt.ModeAltScreen != 0
}

// Cursor reports the cursor position and visibility.
func (s *Screen) Cursor() (x, y int, visible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.t.Cursor()
	return c.X, c.Y, s.t.CursorVisible()
}

// Size returns the grid dimensions.
func (s *Screen) Size() (cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cols, s.rows
}

// Text returns the rune content of live rows [y0, y1) — the region
// adapters scan. Out-of-range bounds clamp into the grid.
func (s *Screen) Text(y0, y1 int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if y0 < 0 {
		y0 = 0
	}
	var b strings.Builder
	for y := y0; y < y1 && y < s.rows; y++ {
		b.WriteString(s.rowTextLocked(y))
		b.WriteByte('\n')
	}
	return b.String()
}

// RowText returns one row's text, trailing blanks trimmed.
func (s *Screen) RowText(y int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if y < 0 || y >= s.rows {
		return ""
	}
	return s.rowTextLocked(y)
}

func (s *Screen) rowTextLocked(y int) string {
	var line strings.Builder
	// Wide glyphs occupy two cells with the trailing half marked
	// wideCont — that half carries no text of its own, and rendering it
	// as a blank splices phantom spaces into every CJK line ("中 文"
	// for "中文"), breaking exact-text detection on wide-glyph content.
	// tmux extraction is the contract: continuation cells contribute
	// nothing. An orphan continuation (leading half overwritten after
	// the pair was written) has no glyph either — it renders blank,
	// mirroring the Capture encoding.
	prevWideStart := false
	for x := 0; x < s.cols; x++ {
		c := s.t.Cell(x, y)
		if c.Mode&vtWideCont != 0 {
			if prevWideStart {
				prevWideStart = false
				continue
			}
			line.WriteByte(' ')
			prevWideStart = false
			continue
		}
		if c.Char == 0 {
			line.WriteByte(' ')
		} else {
			line.WriteRune(c.Char)
		}
		prevWideStart = c.Char != 0 && x+1 < s.cols && s.t.Cell(x+1, y).Mode&vtWideCont != 0
	}
	return strings.TrimRight(line.String(), " ")
}

// ScrollbackLen reports retained scrollback lines (0 = oldest ... len-1
// = most recently scrolled off).
func (s *Screen) ScrollbackLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.t.ScrollbackLen()
}

// ScrollbackRowText returns scrollback line i (0 = oldest). Lines stored
// before a resize keep their original width and are padded/clipped here.
func (s *Screen) ScrollbackRowText(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scrollbackRowTextLocked(i)
}

func (s *Screen) scrollbackRowTextLocked(i int) string {
	var line strings.Builder
	// Same wide-glyph continuation contract as rowTextLocked — scrollback
	// rows feed detection of scrolled content through the same regexes.
	sb := s.t.ScrollbackRow(i)
	prevWideStart := false
	for x, g := range sb {
		if g.Mode&vtWideCont != 0 {
			if prevWideStart {
				prevWideStart = false
				continue
			}
			line.WriteByte(' ')
			prevWideStart = false
			continue
		}
		if g.Char == 0 {
			line.WriteByte(' ')
		} else {
			line.WriteRune(g.Char)
		}
		prevWideStart = g.Char != 0 && x+1 < len(sb) && sb[x+1].Mode&vtWideCont != 0
	}
	return strings.TrimRight(line.String(), " ")
}

// DefaultScope returns §06's default scan scope: the above-cursor region
// including the cursor's own line (rows 0..cursorY — line-mode prompts
// sit on the input row) plus the bottom bottomRows rows, merged when
// the cursor sits inside the bottom band.
func (s *Screen) DefaultScope(bottomRows int) []ScanRange {
	s.mu.Lock()
	defer s.mu.Unlock()
	y := s.t.Cursor().Y + 1 // include the cursor row
	top := s.rows - bottomRows
	if top < 0 {
		top = 0
	}
	if y >= top {
		return []ScanRange{{0, s.rows}}
	}
	return []ScanRange{{0, y}, {top, s.rows}}
}

// ScopeText concatenates Text() over the given ranges in order.
func (s *Screen) ScopeText(ranges []ScanRange) string {
	var b strings.Builder
	for _, r := range ranges {
		b.WriteString(s.Text(r.Y0, r.Y1))
	}
	return b.String()
}

// TakeDirty reports-and-resets the dirty flag — the trigger gate's
// coarse "something changed" signal; region-level dirt is derived by
// diffing Text() snapshots between gate ticks.
func (s *Screen) TakeDirty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.dirty
	s.dirty = false
	return d
}

// Canonical color encoding for repair snapshots — the tagged color space
// §15's screen-grid.v1 requires, independent of the internal vt bitset:
// ColorDefault is default, [0,255] is a palette index, and
// ColorTrue|0xRRGGBB is true color. The vt fork stores truecolor with its
// own tag bit so RGB(0,0,N) never collapses into palette N.
type Color = uint32

const (
	ColorDefault Color = 0xffffffff
	ColorTrue    Color = 0x01000000 // canonical truecolor tag: ColorTrue|0xRRGGBB
)

// vt-internal color facts needed for the conversion — duplicated here as
// values rather than imports of unexported constants (the fork does not
// export them). vtTrue is the fork's internal truecolor tag bit.
const (
	vtTrue        = 1 << 25
	vtDefaultBase = 1 << 24 // vt DefaultFG/BG/Cursor family starts here
)

// canonicalColor maps one internal vt color to the canonical encoding.
// Reverse-video swaps are already baked into stored cell colors by the
// emulator; this is only a representation conversion.
func canonicalColor(c uint32) Color {
	switch {
	case c&vtTrue != 0:
		return ColorTrue | (c & 0x00ffffff)
	case c >= vtDefaultBase && c < vtTrue:
		return ColorDefault
	case c < 256:
		return c
	default:
		// Untagged values outside the palette cannot arise from the
		// tagged write paths; if one ever does, default is the honest
		// fallback — never invent a hue.
		return ColorDefault
	}
}

// Wire attribute bits — the screen-grid.v1 subset (§15).
const (
	WireBold      uint16 = 1 << 0
	WireItalic    uint16 = 1 << 1
	WireUnderline uint16 = 1 << 2
	WireBlink     uint16 = 1 << 3
	WireReverse   uint16 = 1 << 4
)

// vt attr bit positions (unexported in the fork; duplicated as values).
const (
	vtReverse   = 1 << 0
	vtUnderline = 1 << 1
	vtBold      = 1 << 2
	vtItalic    = 1 << 4
	vtBlink     = 1 << 5
	vtWrap      = 1 << 6
	vtWideCont  = 1 << 7
)

// SnapCell is one grid position in canonical form — the read-only repair
// snapshot currency. Width is 0 for a wide-glyph continuation cell, 1 for
// a normal or blank cell, 2 for a wide-glyph leading cell; Rune 0 is blank.
type SnapCell struct {
	Rune   rune
	Width  uint8
	FG, BG Color
	Attr   uint16
}

// SnapRow is one row of the visible grid; Wrapped means the row logically
// continues into the next (terminal autowrap, not a hard newline).
type SnapRow struct {
	Cells   []SnapCell
	Wrapped bool
}

// Snapshot is a consistent read-only view of the visible grid at one
// instant — captured under one lock so cells, cursor, and dimensions
// never disagree. It is repair/evaluation data, not emulator state.
type Snapshot struct {
	Cols, Rows       int
	CursorX, CursorY int
	CursorVisible    bool
	Lines            []SnapRow
}

// Capture copies the visible grid into canonical form. Reverse-video
// cells are unswapped back to their semantic colors with the reverse
// attr bit preserved: the emulator applies the swap at write time, and
// re-emitting swapped colors with the bit would double-apply it.
func (s *Screen) Capture() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := Snapshot{
		Cols:  s.cols,
		Rows:  s.rows,
		Lines: make([]SnapRow, s.rows),
	}
	c := s.t.Cursor()
	snap.CursorX, snap.CursorY = c.X, c.Y
	snap.CursorVisible = s.t.CursorVisible()
	for y := 0; y < s.rows; y++ {
		row := SnapRow{Cells: make([]SnapCell, s.cols)}
		for x := 0; x < s.cols; x++ {
			g := s.t.Cell(x, y)
			sc := SnapCell{Width: 1}
			// Blank encoding: both 0 (never written) and ' ' (erased)
			// are visually blank; the wire form uses 0.
			if g.Char != 0 && g.Char != ' ' {
				sc.Rune = g.Char
			}
			mode := int(g.Mode)
			if mode&vtWideCont != 0 {
				sc.Width = 0
			} else if x+1 < s.cols {
				if nx := int(s.t.Cell(x+1, y).Mode); nx&vtWideCont != 0 && sc.Rune != 0 {
					sc.Width = 2
				}
			}
			if sc.Width == 0 && (x == 0 || row.Cells[x-1].Width != 2) {
				// Orphan continuation (the leading half was overwritten
				// after the pair was written) — encode as plain blank
				// rather than emitting an inconsistent pair.
				sc.Width = 1
				sc.Rune = 0
			}
			fg, bg := canonicalColor(uint32(g.FG)), canonicalColor(uint32(g.BG))
			if mode&vtReverse != 0 {
				// Write-time swap inverted — see Capture contract.
				fg, bg = bg, fg
				sc.Attr |= WireReverse
			}
			if mode&vtBold != 0 {
				sc.Attr |= WireBold
			}
			if mode&vtItalic != 0 {
				sc.Attr |= WireItalic
			}
			if mode&vtUnderline != 0 {
				sc.Attr |= WireUnderline
			}
			if mode&vtBlink != 0 {
				sc.Attr |= WireBlink
			}
			sc.FG, sc.BG = fg, bg
			row.Cells[x] = sc
		}
		if s.cols > 0 && int(s.t.Cell(s.cols-1, y).Mode)&vtWrap != 0 {
			row.Wrapped = true
		}
		snap.Lines[y] = row
	}
	return snap
}

// Frozen is a point-in-time consistent copy of the visible screen — the
// detection read surface. Live per-row reads tear when output arrives
// mid-scan: each RowText locks individually, so row 5 can come from an
// earlier frame than row 12, and a torn pair can fabricate or destroy a
// prompt boundary that never existed in any real frame. Adapters evaluate
// geometry across rows (option sequences, proximity windows), so the scan
// must see exactly one frame. Frozen copies row text + cursor + dimensions
// under one lock hold; reads afterwards are lock-free value lookups.
type Frozen struct {
	lines      []string
	cols, rows int
	curX, curY int
	curVis     bool
}

// Freeze snapshots the visible screen atomically — one lock hold, one
// frame. Cost is rows×cols of text extraction per scan, which the gate's
// quiescence cadence already bounds.
func (s *Screen) Freeze() *Frozen {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &Frozen{
		lines: make([]string, s.rows),
		cols:  s.cols,
		rows:  s.rows,
	}
	cur := s.t.Cursor()
	f.curX, f.curY, f.curVis = cur.X, cur.Y, s.t.CursorVisible()
	for y := 0; y < s.rows; y++ {
		f.lines[y] = s.rowTextLocked(y)
	}
	return f
}

// RowText returns the frozen row's text — out-of-range rows read as
// blank, mirroring the live contract.
func (f *Frozen) RowText(y int) string {
	if y < 0 || y >= f.rows {
		return ""
	}
	return f.lines[y]
}

// DefaultScope applies the same scan-region rule as the live screen —
// rows up to the cursor plus the bottom band, merged when overlapping —
// over the frozen cursor position.
func (f *Frozen) DefaultScope(bottomRows int) []ScanRange {
	y := f.curY + 1 // include the cursor row
	top := f.rows - bottomRows
	if top < 0 {
		top = 0
	}
	if y >= top {
		return []ScanRange{{0, f.rows}}
	}
	return []ScanRange{{0, y}, {top, f.rows}}
}

// Cursor reports the frozen cursor position and visibility.
func (f *Frozen) Cursor() (x, y int, visible bool) {
	return f.curX, f.curY, f.curVis
}

// Size returns the frozen grid dimensions.
func (f *Frozen) Size() (cols, rows int) {
	return f.cols, f.rows
}

// LinesTail flattens scrollback tail (capped at tailRows) plus visible
// rows into one consistent frame — the atomic read for ScreenText and
// gate-time slash detection, replacing the per-row locked loop that
// could tear when a scroll landed mid-iteration.
func (s *Screen) LinesTail(tailRows int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sbLen := s.t.ScrollbackLen()
	n := sbLen
	if n > tailRows {
		n = tailRows
	}
	lines := make([]string, 0, n+s.rows)
	for i := sbLen - n; i < sbLen; i++ {
		lines = append(lines, s.scrollbackRowTextLocked(i))
	}
	for y := 0; y < s.rows; y++ {
		lines = append(lines, s.rowTextLocked(y))
	}
	return lines
}
