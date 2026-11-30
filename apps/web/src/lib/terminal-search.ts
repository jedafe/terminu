export type SearchCell = {
	getChars(): string;
	getWidth(): number;
};

export type SearchLine = {
	length: number;
	getCell(x: number): SearchCell | undefined;
};

export type SearchBuffer = {
	length: number;
	getLine(y: number): SearchLine | undefined;
};

export type SearchHit = {
	line: number;
	column: number;
	width: number;
};

// Buffer cells, not UTF-16 positions, drive overlay coordinates. Null cells
// are spaces for matching purposes; zero-width continuation cells contribute
// nothing. The map translates a string match back to terminal columns.
export function lineTextWithMap(line: SearchLine): { text: string; columns: number[] } {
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
	while (text.endsWith(' ')) {
		text = text.slice(0, -1);
		columns.pop();
	}
	return { text, columns };
}

// Circular forward scan over the active buffer. Wrapped logical lines are
// intentionally not joined yet — physical-line search preserves exact cell
// positioning and covers the common shell/output cases without guessed width
// reconstruction across rows.
export function findNextInBuffer(buffer: SearchBuffer, query: string, startLine = 0): SearchHit | null {
	const q = query.toLowerCase();
	if (!q || buffer.length <= 0) return null;
	const start = Math.max(0, Math.min(buffer.length - 1, Math.floor(startLine)));
	for (let off = 0; off < buffer.length; off++) {
		const y = (start + off) % buffer.length;
		const line = buffer.getLine(y);
		if (!line) continue;
		const { text, columns } = lineTextWithMap(line);
		const at = text.toLowerCase().indexOf(q);
		if (at < 0) continue;
		const column = columns[at] ?? at;
		const end = columns[Math.min(columns.length - 1, at + q.length - 1)] ?? column;
		return { line: y, column, width: Math.max(1, end - column + 1) };
	}
	return null;
}
