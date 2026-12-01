// ghostty-web's Terminal.write() calls scrollToBottom() unconditionally —
// unlike xterm, which leaves a scrollback-reading viewport anchored while
// output streams. Snapshot before write and restore after, adjusted for
// the lines that entered scrollback during the write.
//
// Growth is exact below the scrollback cap. At cap the length stays flat —
// each new line evicts the oldest — so LF bytes in the written chunk stand
// in for evictions: in continuous scrolling output the cursor sits on the
// last row and every LF pushes exactly one line into scrollback.
export function restoredViewportY(
	vyBefore: number,
	sbBefore: number,
	sbAfter: number,
	lfCount: number,
	atCap: boolean
): number {
	const growth = sbAfter - sbBefore;
	const added = growth > 0 ? growth : atCap ? lfCount : 0;
	return Math.max(0, vyBefore + added);
}

export function countLf(data: Uint8Array): number {
	let n = 0;
	for (const b of data) if (b === 0x0a) n++;
	return n;
}

// Estimate ROWS pushed into scrollback by a streaming chunk — the quantity
// the at-cap correction actually needs. A bare LF count undercounts because
// a logical line longer than cols wraps into multiple rows; on narrow
// terminals most lines wrap, so the error is a factor, not a rounding.
// CSI/escape sequences are skipped crudely (OSC is already stripped
// upstream of this), remaining bytes count one column each — wide
// codepoints read narrow, a bounded over/under-count either way. The
// estimate is only consumed at cap in the streaming case; cursor-addressed
// output is the documented approximation boundary either way.
export function estimateRowsAdded(data: Uint8Array, cols: number): number {
	const w = Math.max(1, cols);
	let rows = 0;
	let width = 0;
	for (let i = 0; i < data.length; i++) {
		const b = data[i];
		if (b === 0x1b) {
			// Skip the escape sequence crudely. CSI (ESC [) runs parameter/
			// intermediate bytes up to one final byte 0x40-0x7E — exact for
			// the SGR that dominates real output. Other escapes skip their
			// final byte plus at most one intermediate.
			i++;
			if (i < data.length && data[i] === 0x5b) {
				i++;
				while (i < data.length && data[i] < 0x40) i++;
			} else if (i < data.length && data[i] >= 0x20 && data[i] <= 0x2f) {
				i++;
			}
			continue;
		}
		if (b === 0x0a) {
			rows += Math.max(1, Math.ceil(width / w));
			width = 0;
			continue;
		}
		if (b >= 0x20 && b !== 0x7f) width++;
	}
	return rows;
}
