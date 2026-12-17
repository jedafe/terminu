//go:build linux

package screen

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Differential oracle: tmux is a mature reference implementation of the
// same vt semantics the screen model depends on for every detection and
// replay decision. Identical byte streams must produce identical visible
// grids — divergence means one of them is wrong, and on these mechanics
// (scroll regions, insert/delete, erase variants, wrap edges) it is
// rarely tmux. Trailing-whitespace-trimmed row text is compared: the
// grid is fixed-width in both implementations, so trim differences are
// cosmetic, while every content difference is semantic.
func tmuxRender(t *testing.T, payload []byte, cols, rows int) []string {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not available")
	}
	name := fmt.Sprintf("vtdiff-%d", time.Now().UnixNano())
	f, err := os.CreateTemp("", "vtdiff-payload-*")
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	_ = f.Close()
	_ = exec.Command("tmux", "kill-session", "-t", name).Run()
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", name,
		"-x", fmt.Sprint(cols), "-y", fmt.Sprint(rows),
		fmt.Sprintf("cat %s; sleep 8", f.Name())).CombinedOutput(); err != nil {
		t.Fatalf("tmux new: %v — %s", err, out)
	}
	defer func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() }()
	time.Sleep(500 * time.Millisecond)
	out, err := exec.Command("tmux", "capture-pane", "-p", "-t", name).Output()
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	for len(lines) < rows {
		lines = append(lines, "")
	}
	return lines[:rows]
}

// tmuxRenderCursor additionally captures the reference cursor position.
// tmux reports a wrap-pending cursor as cols (one past the last cell);
// terminu keeps it physically on the last cell with the pending flag —
// the same logical state, so the comparison normalizes cols → cols-1.
func tmuxRenderCursor(t *testing.T, payload []byte, cols, rows int) ([]string, int, int) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not available")
	}
	name := fmt.Sprintf("vtdiff-%d", time.Now().UnixNano())
	f, err := os.CreateTemp("", "vtdiff-payload-*")
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	_ = f.Close()
	_ = exec.Command("tmux", "kill-session", "-t", name).Run()
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", name,
		"-x", fmt.Sprint(cols), "-y", fmt.Sprint(rows),
		fmt.Sprintf("cat %s; sleep 8", f.Name())).CombinedOutput(); err != nil {
		t.Fatalf("tmux new: %v — %s", err, out)
	}
	defer func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() }()
	time.Sleep(500 * time.Millisecond)
	out, err := exec.Command("tmux", "capture-pane", "-p", "-t", name).Output()
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	posOut, err := exec.Command("tmux", "display-message", "-t", name, "-p", "#{cursor_x},#{cursor_y}").Output()
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	var cx, cy int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(posOut)), "%d,%d", &cx, &cy); err != nil {
		t.Fatalf("cursor parse: %v", err)
	}
	if cx == cols {
		cx = cols - 1 // wrap-pending virtual position — same logical state
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	for len(lines) < rows {
		lines = append(lines, "")
	}
	return lines[:rows], cx, cy
}

func goRenderCursor(payload []byte, cols, rows int) ([]string, int, int) {
	scr := New(cols, rows, 0)
	scr.Write(payload)
	out := make([]string, rows)
	for y := 0; y < rows; y++ {
		out[y] = scr.RowText(y)
	}
	cx, cy, _ := scr.Cursor()
	return out, cx, cy
}

func goRender(payload []byte, cols, rows int) []string {
	scr := New(cols, rows, 0)
	scr.Write(payload)
	out := make([]string, rows)
	for y := 0; y < rows; y++ {
		out[y] = scr.RowText(y)
	}
	return out
}

func diffTmux(t *testing.T, name string, payload []byte) {
	t.Helper()
	// Text and cursor both compare — detection geometry keys off cursor
	// position, so text parity with a divergent cursor is a silent
	// detection break.
	want, wx, wy := tmuxRenderCursor(t, payload, 80, 24)
	got, gx, gy := goRenderCursor(payload, 80, 24)
	var mismatches []string
	for y := 0; y < 24; y++ {
		w, g := strings.TrimRight(want[y], " "), strings.TrimRight(got[y], " ")
		if w != g {
			mismatches = append(mismatches, fmt.Sprintf("row %d: tmux %q vs go %q", y, w, g))
		}
	}
	if wx != gx || wy != gy {
		mismatches = append(mismatches, fmt.Sprintf("cursor: tmux %d,%d vs go %d,%d", wx, wy, gx, gy))
	}
	if len(mismatches) != 0 {
		t.Errorf("%s: %d divergent facts\n%s", name, len(mismatches), strings.Join(mismatches, "\n"))
	}
}

func repeatRows(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "row%02d\r\n", i)
	}
	return b.String()
}

func TestTmuxDifferential(t *testing.T) {
	// Byte-exact corpus: newlines are explicit \r\n in every case. The
	// tmux pane's PTY applies ONLCR output processing to bare \n while the
	// Go harness feeds the emulator directly — production bytes arrive
	// already post-processed by the kernel, so the honest comparison
	// avoids the translation entirely.
	nl := "\r\n"
	cases := map[string]string{
		"plain-wrapping": "alpha beta gamma" + nl + strings.Repeat("x", 79) + "END" + nl,
		"wrap-exact-80":  strings.Repeat("y", 80) + "Z" + nl,
		"cursor-motion":  "aaaaaaaaaaaaaaaa" + nl + "\x1b[1;3HXX\x1b[B\x1b[2A\x1b[10CB",
		"cup-overwrite":  "line one" + nl + "line two" + nl + "\x1b[2;5HCENT",
		"erase-line":     "garbage text here" + nl + "\x1b[2Kclean" + nl,
		"erase-display":  "one" + nl + "two" + nl + "three" + nl + "\x1b[2;1H\x1b[J",
		"insert-lines":   "aaa" + nl + "bbb" + nl + "ccc" + nl + "\x1b[2;1H\x1b[2L",
		"delete-lines":   "aaa" + nl + "bbb" + nl + "ccc" + nl + "ddd" + nl + "\x1b[2;1H\x1b[2M",
		"scroll-region":  strings.Repeat("row"+nl, 10) + "\x1b[3;6r\x1b[6;1H" + nl + nl + nl + "\x1b[r",
		"insert-chars":   "abcdefgh" + nl + "\x1b[1;3H\x1b[3@X",
		"delete-chars":   "abcdefgh" + nl + "\x1b[1;3H\x1b[2P",
		"tabs":           "a\tb\tc" + nl,
		"backspace":      "abc\b\bXY" + nl,
		"cr-overwrite":   "original\rNEW" + nl,
		"scroll-full":    strings.Repeat("scrolling-line"+nl, 30) + "tail" + nl,
		"sgr-noop-text":  "\x1b[1;31;4mstyled but same text\x1b[0m" + nl,
		// higher-divergence mechanics — wide glyphs, wrap-edge corner
		// cases, region-relative scrolling with the cursor outside
		"wide-cjk":    "ab\u4e2d\u6587cd" + nl + "\u4e16\u754cx",
		"wide-at-eol": strings.Repeat("a", 78) + "\u4e2d" + nl,
		// one column short of the edge — the wide glyph cannot fit and
		// must wrap whole rather than split across rows
		"wide-wrap-edge": strings.Repeat("a", 79) + "\u4e2dx" + nl,
		// erase operations cutting through wide-glyph pairs — tmux
		// keeps a surviving lead rendering; the half-pair must never
		// leak phantom glyphs into extraction
		"el-through-pair":  "中文中文" + "\x1b[1;2H\x1b[K",
		"el0-through-pair": "中文中文" + "\x1b[1;2H\x1b[1K",
		"ech-through-pair": "中文中文" + "\x1b[1;2H\x1b[2X",
		"dch-across-pair":  "中文中文" + "\x1b[1;1H\x1b[1P",
		// Pair destruction at a glyph boundary is defined semantics and
		// asserted here. Overwriting INSIDE a continuation cell (col 2 of
		// a pair) is implementation-defined even among reference emulators
		// — tmux and xterm visibly differ — so the oracle does not assert
		// parity there; terminu's pair-destruction keeps the grid coherent
		// either way.
		"wide-overwrite":    "\u4e2d\u6587\u4e2d\u6587" + nl + "\x1b[1;3HZZ",
		"wrap-pending":      strings.Repeat("a", 80) + "\x1b[2;1HB",
		"scroll-cursor-out": strings.Repeat("r"+nl, 8) + "\x1b[2;5r\x1b[1;1H" + nl + nl,
		"region-reset":      strings.Repeat("x"+nl, 6) + "\x1b[2;4r\x1b[r\x1b[24;1Hend",
		"el-middle":         "abcdefgh\x1b[1;5H\x1b[K" + nl,
		"multiline-sgr":     "\x1b[31mred\x1b[0m plain \x1b[1mbold\x1b[0m" + nl,
		"nel-index":         "first\x1bEsecond" + nl,
		"reverse-index":     "\x1b[1;1H\x1bM\x1bMbottom-stays?",
		// margin-clamped vertical motion: inside the region the cursor
		// stops at the margins; crossing paths clamp at the far margin;
		// paths confined outside the region are unaffected
		"cuu-clamps-at-margin":   "\x1b[3;6r\x1b[4;1H\x1b[10AX",
		"cud-clamps-at-margin":   "\x1b[3;6r\x1b[4;1H\x1b[10BX",
		"cud-crossing-clamps":    "\x1b[3;6r\x1b[1;1H\x1b[10BX",
		"cuu-below-crossing":     "\x1b[3;6r\x1b[9;1H\x1b[10AX",
		"cuu-above-unclamped":    "\x1b[3;6r\x1b[2;1H\x1b[5AX",
		"cup-absolute-unclamped": "\x1b[3;6r\x1b[15;1HX",
		// IL/DL apply even with the cursor outside the region, bounded
		// by the full screen rather than ignored
		"il-above-region": "l1" + nl + "l2" + nl + "l3" + nl + "l4" + nl + "l5" + nl + "l6" + nl + "\x1b[3;4r\x1b[1;1H\x1b[1L",
		// DECOM origin mode: absolute positioning becomes region-relative
		// and the cursor is confined to the scroll region. Setting or
		// clearing the mode homes the cursor.
		"origin-cup-relative":   "\x1b[5;15r\x1b[?6h\x1b[1;1HX",
		"origin-cup-offset":     "\x1b[5;15r\x1b[?6h\x1b[3;1HX",
		"origin-cup-clamps":     "\x1b[5;15r\x1b[?6h\x1b[24;1HX",
		"origin-off-absolute":   "\x1b[5;15r\x1b[?6h\x1b[?6l\x1b[1;1HX",
		"origin-set-homes":      "\x1b[20;10H\x1b[5;15r\x1b[?6hX",
		"origin-cud-confined":   "\x1b[5;15r\x1b[?6h\x1b[1;1H\x1b[20BX",
		"origin-relative-write": "\x1b[5;15r\x1b[?6h\x1b[2;3Hab\r\ncd\x1b[?6l\x1b[1;1HZ",
		"dl-above-region":       "l1" + nl + "l2" + nl + "l3" + nl + "l4" + nl + "l5" + nl + "l6" + nl + "\x1b[3;4r\x1b[1;1H\x1b[1M",
		// wrap-pending interaction matrix: backward motion from the
		// deferred wrap lands ON the last column; tab past the edge is a
		// no-op preserving the pending wrap; CR collapses it
		"wrap-bs-overwrite":  strings.Repeat("a", 80) + "\bX",
		"wrap-cub-overwrite": strings.Repeat("a", 80) + "\x1b[1DX",
		"wrap-tab-wraps":     strings.Repeat("a", 80) + "\tX",
		"wrap-cr-col0":       strings.Repeat("a", 80) + "\rX",
		"tab-clamps-at-edge": "\x1b[1;76H\tX",
		// alt-screen transition semantics — tmux-oracled: strict state
		// transitions, never a toggle. A redundant exit in main is not
		// an inversion into alt; a redundant enter neither wipes nor
		// re-saves; every exit restores the enter-position cursor once
		// the slot is valid, even a redundant one in main.
		"alt-exit-in-main":     "maintext\x1b[?1049lAFTER",
		"alt-double-enter":     "\x1b[?1049hFIRST\x1b[?1049hSECOND",
		"alt-roundtrip-intact": "aaaaaaaa" + nl + "bbbbbbbb" + nl + "\x1b[?1049hXXXXX\x1b[2;1HYYYYY\x1b[?1049l",
		"alt-cursor-restored":  "\x1b[7;15H\x1b[?1049h\x1b[2;2H\x1b[?1049l",
		"alt-redundant-exit":   "yes \x1b[?1049h\x1b[?1049lTYPING\x1b[?1049l",
		"decrc-slot-indep":     "\x1b[3;4H\x1b7\x1b[5;10H\x1b[?1049h\x1b[6;20H\x1b8X",
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) { diffTmux(t, name, []byte(payload)) })
	}
}
