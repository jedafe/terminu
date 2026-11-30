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
