export type SearchCell = {
	getChars(): string;
	getWidth(): number;
};

export type SearchLine = {
	length: number;
	// xterm/ghostty continuation semantics: this row is a soft-wrap
	// CONTINUATION OF THE PREVIOUS row — the pair is one logical line.
	// Absent/false reads as a hard break (or the head of a logical line).
	// ghostty-web only reports the flag for active-screen rows — scrollback
	// rows always read false, so wraps wholly inside scrollback cannot join
	// (upstream gap; never join those speculatively — false joins corrupt
	// hard-breaking rows).
	isWrapped?: boolean;
	getCell(x: number): SearchCell | undefined;
};

export type SearchBuffer = {
	length: number;
	getLine(y: number): SearchLine | undefined;
};

export type SearchSegment = {
	line: number;
	column: number;
	width: number;
};

export type SearchHit = {
	line: number;
	column: number;
	width: number;
	// Char offset into the logical line's joined text where the match
	// began — passed back as skipChars(+1) to find the NEXT occurrence.
	charAt: number;
	// One entry per physical row the match touches — the overlay draws a
	// box per segment so a wrap-spanning hit highlights both rows.
	segments: SearchSegment[];
};

// Buffer cells, not UTF-16 positions, drive overlay coordinates. Null cells
// are spaces for matching purposes; zero-width continuation cells contribute
// nothing. The map translates a string match back to terminal columns.
// trim drops trailing padding on a line that ends the logical row; wrapped
// mid-line rows keep theirs — those spaces are real matchable content.
export function lineTextWithMap(
	line: SearchLine,
	trim = true
): { text: string; columns: number[] } {
	let text = '';
	const columns: number[] = [];
	for (let x = 0; x < line.length; x++) {
		const cell = line.getCell(x);
		const chars = cell?.getChars() ?? '';
		if (!chars && cell?.getWidth() === 0) continue;
		const value = chars || ' ';
		for (let i = 0; i < value.length; i++) columns.push(x);
		text += value;
	}
	while (trim && text.endsWith(' ')) {
		text = text.slice(0, -1);
		columns.pop();
	}
	return { text, columns };
}

type CellRef = { line: number; col: number };

// A logical line starts at startY and runs while FOLLOWING rows are wrap
// continuations of it (isWrapped marks the continuation row, not the head).
// Joined text is concatenated verbatim — a wrap inserts no separator — and
// cells[] maps every joined char back to its buffer cell. Trailing padding
// trims only on the row that ends the logical line; mid-wrap rows keep
// theirs — those spaces are real matchable content.
function groupCells(buffer: SearchBuffer, startY: number): { text: string; cells: CellRef[] } {
	const cells: CellRef[] = [];
	let text = '';
	for (let row = startY; row < buffer.length; row++) {
		const line = buffer.getLine(row);
		if (!line) break;
		const next = row + 1 < buffer.length ? buffer.getLine(row + 1) : undefined;
		const continues = !!next?.isWrapped;
		const mapped = lineTextWithMap(line, !continues);
		for (let i = 0; i < mapped.text.length; i++) {
			cells.push({ line: row, col: mapped.columns[i] });
			text += mapped.text[i];
		}
		if (!continues) break;
	}
	return { text, cells };
}

// Circular forward scan over the active buffer. Physical rows are grouped
// into soft-wrapped logical lines so matches spanning a wrap boundary are
// found and reported as one hit per affected row. skipChars applies to the
// first scanned group only — pass hit.charAt + 1 to step past a match.
export function findNextInBuffer(
	buffer: SearchBuffer,
	query: string,
	startLine = 0,
	skipChars = 0
): SearchHit | null {
	const q = query.toLowerCase();
	if (!q || buffer.length <= 0) return null;
	let start = Math.max(0, Math.min(buffer.length - 1, Math.floor(startLine)));
	// A startLine mid-wrap is itself a continuation row — anchor at the
	// group head so skipChars stays in joined-text coordinates.
	while (start > 0 && buffer.getLine(start)?.isWrapped) start--;
	for (let off = 0; off < buffer.length; off++) {
		const y = (start + off) % buffer.length;
		// Continuation rows belong to the group starting above them.
		if (buffer.getLine(y)?.isWrapped) continue;
		const { text, cells } = groupCells(buffer, y);
		const at = text.toLowerCase().indexOf(q, y === start ? skipChars : 0);
		if (at < 0) continue;
		const segments: SearchSegment[] = [];
		for (let i = at; i < at + q.length; i++) {
			const c = cells[i];
			if (!c) break;
			const last = segments[segments.length - 1];
			if (last && last.line === c.line) {
				last.width = c.col - last.column + 1;
			} else {
				segments.push({ line: c.line, column: c.col, width: 1 });
			}
		}
		const first = segments[0];
		if (!first) continue;
		return { line: first.line, column: first.column, width: first.width, charAt: at, segments };
	}
	return null;
}
