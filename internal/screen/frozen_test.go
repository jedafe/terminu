package screen

import (
	"strings"
	"testing"
)

// Frozen views are the detection read contract: one consistent frame.
// The defects this pins: (1) mutation after capture must never leak into
// the frozen copy — adapters hold matches against it while scans proceed;
// (2) scope geometry must agree with the live computation so an adapter
// scanning a frozen view sees the same rows it would have seen live.
func TestFrozenSnapshotIsolation(t *testing.T) {
	s := New(10, 5, 0)
	if _, err := s.Write([]byte("abcde")); err != nil {
		t.Fatal(err)
	}
	f := s.Freeze()
	if got := f.RowText(0); got != "abcde" {
		t.Fatalf("frozen row0 = %q", got)
	}
	// Overwrite the row post-freeze — the frozen copy must not move.
	if _, err := s.Write([]byte("\rXYZ")); err != nil {
		t.Fatal(err)
	}
	if got := f.RowText(0); got != "abcde" {
		t.Fatalf("frozen row drifted after write: %q", got)
	}
	if got := s.RowText(0); got != "XYZde" {
		t.Fatalf("live row = %q — write itself broken?", got)
	}
}

func TestFrozenScopeParity(t *testing.T) {
	s := New(80, 24, 0)
	// Cursor at row 10: scope is rows 0..11 plus the bottom band.
	if _, err := s.Write([]byte(strings.Repeat("x\r\n", 10))); err != nil {
		t.Fatal(err)
	}
	live := s.DefaultScope(6)
	frozen := s.Freeze().DefaultScope(6)
	if len(live) != len(frozen) {
		t.Fatalf("scope len live %v frozen %v", live, frozen)
	}
	for i := range live {
		if live[i] != frozen[i] {
			t.Fatalf("scope[%d] live %v frozen %v", i, live[i], frozen[i])
		}
	}
	lx, ly, _ := s.Cursor()
	fx, fy, fv := s.Freeze().Cursor()
	if lx != fx || ly != fy {
		t.Fatalf("cursor live %d,%d frozen %d,%d vis %v", lx, ly, fx, fy, fv)
	}
}

func TestFrozenConcurrentConsistency(t *testing.T) {
	// Hammer: writer mutates rows continuously while freezers snapshot.
	// Every frozen frame must be internally coherent — no panics, no
	// out-of-range rows, dimensions stable. The atomicity itself is
	// structural (one lock hold); this guards against regressions that
	// reintroduce per-row locking inside Freeze.
	s := New(40, 10, 20)
	done := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			_, _ = s.Write([]byte(strings.Repeat("abcdefgh\r\n", 3)))
			if i > 4000 {
				return
			}
		}
	}()
	for i := 0; i < 2000; i++ {
		f := s.Freeze()
		cols, rows := f.Size()
		if cols != 40 || rows != 10 {
			t.Fatalf("frozen dims %dx%d", cols, rows)
		}
		for y := 0; y < rows; y++ {
			r := f.RowText(y)
			if len(r) > 40 {
				t.Fatalf("row %d overwide: %q", y, r)
			}
		}
	}
	close(done)
}

func TestLinesTailConsistent(t *testing.T) {
	s := New(20, 5, 10)
	// Overflow the screen so scrollback accumulates.
	var b strings.Builder
	for i := 0; i < 15; i++ {
		b.WriteString("line" + strings.Repeat("x", 1) + "\r\n")
	}
	if _, err := s.Write([]byte(b.String())); err != nil {
		t.Fatal(err)
	}
	lines := s.LinesTail(160)
	_, rows := s.Size()
	sb := s.ScrollbackLen()
	if len(lines) != sb+rows {
		t.Fatalf("flattened %d lines, want scrollback %d + rows %d", len(lines), sb, rows)
	}
	// Visible tail must match per-row reads on a quiescent screen.
	for y := 0; y < rows; y++ {
		if lines[sb+y] != s.RowText(y) {
			t.Fatalf("row %d flatten %q live %q", y, lines[sb+y], s.RowText(y))
		}
	}
	// Cap honored.
	if capped := s.LinesTail(2); len(capped) != 2+rows {
		t.Fatalf("capped flatten %d lines, want 2+%d", len(capped), rows)
	}
}
