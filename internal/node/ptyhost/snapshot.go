// Ref: .teos/sections/15-remote-node-daemon.md (Screen snapshot encoding)
// Conversion from the canonical screen-model capture to the wire grid,
// plus capture-time size enforcement: if a screen cannot fit the caps,
// the node reports snapshot unavailability honestly rather than
// allocating unbounded memory.
package ptyhost

import (
	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/screen"
)

// gridFromCapture maps one canonical screen capture into the wire grid.
func gridFromCapture(snap screen.Snapshot) *gridv1.Grid {
	g := &gridv1.Grid{
		Cols:          snap.Cols,
		Rows:          snap.Rows,
		CursorX:       snap.CursorX,
		CursorY:       snap.CursorY,
		CursorVisible: snap.CursorVisible,
		Cells:         make([][]gridv1.Cell, snap.Rows),
		Wrapped:       make([]bool, snap.Rows),
	}
	for y := 0; y < snap.Rows; y++ {
		row := make([]gridv1.Cell, snap.Cols)
		for x := 0; x < snap.Cols; x++ {
			sc := snap.Lines[y].Cells[x]
			row[x] = gridv1.Cell{
				Rune:  sc.Rune,
				Width: sc.Width,
				FG:    sc.FG,
				BG:    sc.BG,
				Attr:  sc.Attr,
			}
		}
		g.Cells[y] = row
		g.Wrapped[y] = snap.Lines[y].Wrapped
	}
	return g
}

// Snapshot error reasons — the registered stable negative classes.
const (
	SnapErrOversize      = "oversize"
	SnapErrCaptureFailed = "capture_failed"
)

// encodeCapture encodes one capture enforcing the decompressed cap as a
// pre-check — the grid size is dimension-derived, so oversize is known
// before allocating the payload.
func encodeCapture(snap screen.Snapshot, maxBytes int) ([]byte, string) {
	if gridv1.EncodedLen(snap.Cols, snap.Rows) > maxBytes {
		return nil, SnapErrOversize
	}
	return gridv1.Encode(gridFromCapture(snap)), ""
}
