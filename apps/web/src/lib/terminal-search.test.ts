import { describe, expect, test } from 'bun:test';
import { Ghostty } from 'ghostty-web';
import { findNextInBuffer, lineTextWithMap, type SearchBuffer, type SearchLine } from './terminal-search';

function lineOf(s: string, width = 80): SearchLine {
	return {
		length: width,
		getCell(x) {
			const ch = s[x];
			return { getChars: () => ch ?? '', getWidth: () => 1 };
		}
	};
}

function wrappedLineOf(s: string, isWrapped: boolean, width = 80): SearchLine {
	return { ...lineOf(s, width), isWrapped };
}

// A wrapped head row is full by definition — content reaches the last
// column or the row would not have wrapped. Left-pad so fixture content
// ends at the wrap edge instead of sitting in a sea of untrimmed padding.
const fullRow = (s: string, width = 80) => s.padStart(width, ' ');

// isWrapped uses xterm/ghostty CONTINUATION semantics — verified against
// the pinned WASM: the head row of a soft wrap reads false, the
// continuation row reads true. Fixtures must encode that polarity or the
// tests validate nothing about real buffers.
describe('terminal-search', () => {
	test('maps matches back to terminal cells', () => {
		const mapped = lineTextWithMap(lineOf('abc needle'));
		expect(mapped.text).toBe('abc needle');
		expect(mapped.columns.slice(0, 5)).toEqual([0, 1, 2, 3, 4]);
	});

	test('finds case-insensitively and wraps from the start line', () => {
		const lines = ['first target', 'middle', 'second TARGET'];
		const buffer: SearchBuffer = {
			length: lines.length,
			getLine: (y) => lineOf(lines[y])
		};
		expect(findNextInBuffer(buffer, 'target', 1)?.line).toBe(2);
		expect(findNextInBuffer(buffer, 'target', 3 % 3)?.line).toBe(0);
	});

	test('rejects empty queries', () => {
		const buffer: SearchBuffer = { length: 1, getLine: () => lineOf('x') };
		expect(findNextInBuffer(buffer, '')).toBeNull();
	});

	test('joins a soft-wrapped logical line and reports both segments', () => {
		// "needle" split across the wrap: row 0 ends "...nee", row 1 starts
		// "dle...". Row 0 is the head (false), row 1 the continuation (true).
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf(fullRow('prefix nee'), false) : wrappedLineOf('dle suffix', true)
		};
		const hit = findNextInBuffer(buffer, 'needle', 0);
		expect(hit?.line).toBe(0);
		expect(hit?.segments).toEqual([
			{ line: 0, column: 77, width: 3 },
			{ line: 1, column: 0, width: 3 }
		]);
	});

	test('a three-row wrap joins across both boundaries', () => {
		// Logical line "aabbcc target" hard-wrapped at width 4: head row
		// false, both continuation rows true.
		const buffer: SearchBuffer = {
			length: 3,
			getLine: (y) =>
				y === 0
					? wrappedLineOf('aabb', false, 4)
					: y === 1
						? wrappedLineOf('cc t', true, 4)
						: wrappedLineOf('arget', true, 5)
		};
		expect(findNextInBuffer(buffer, 'bbcc', 0)?.segments).toEqual([
			{ line: 0, column: 2, width: 2 },
			{ line: 1, column: 0, width: 2 }
		]);
		expect(findNextInBuffer(buffer, 'target', 0)?.segments).toEqual([
			{ line: 1, column: 3, width: 1 },
			{ line: 2, column: 0, width: 5 }
		]);
	});

	test('continuation rows are not searched as their own logical line', () => {
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf(fullRow('aaa'), false) : wrappedLineOf('bbb target', true)
		};
		// starting the scan on the continuation row must still find the match
		// owned by the logical group beginning at row 0
		expect(findNextInBuffer(buffer, 'target', 1)?.line).toBe(1);
		expect(findNextInBuffer(buffer, 'aaabbb', 0)?.segments.length).toBe(2);
	});

	test('a continuation row is never joined INTO the next hard row', () => {
		// Regression for the inverted-polarity bug: row 0 is a continuation
		// of some scrolled-off head; row 1 is a hard-breaking row. Joining
		// them fabricates cross-line matches that do not exist.
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf('foo', true) : wrappedLineOf('bar', false)
		};
		expect(findNextInBuffer(buffer, 'foobar', 0)).toBeNull();
	});

	test('hard breaks are never joined', () => {
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf('foo', false) : wrappedLineOf('bar', false)
		};
		expect(findNextInBuffer(buffer, 'foobar', 0)).toBeNull();
	});

	test('charAt + skipChars step through repeated matches', () => {
		const lines = ['hit one hit two', 'hit three'];
		const buffer: SearchBuffer = {
			length: lines.length,
			getLine: (y) => lineOf(lines[y])
		};
		const first = findNextInBuffer(buffer, 'hit', 0);
		expect(first?.charAt).toBe(0);
		const second = findNextInBuffer(buffer, 'hit', first!.line, first!.charAt + 1);
		expect(second?.charAt).toBe(8);
		expect(second?.line).toBe(0);
		const third = findNextInBuffer(buffer, 'hit', second!.line, second!.charAt + 1);
		expect(third?.line).toBe(1);
		// Past the last match the circular scan wraps to the first — the
		// caller needs no fallback, one call cycles like xterm's findNext.
		expect(findNextInBuffer(buffer, 'hit', third!.line, third!.charAt + 1)?.charAt).toBe(0);
	});

	test('skipChars stays group-relative when the hit sits on a continuation row', () => {
		// "xneedle" on the continuation row — group head is row 0.
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf(fullRow('pad'), false) : wrappedLineOf('xneedle yneedle', true)
		};
		const hit = findNextInBuffer(buffer, 'needle', 0);
		expect(hit?.line).toBe(1);
		// hit.line is a continuation row — the scan must normalize to the
		// group head before applying skipChars.
		const next = findNextInBuffer(buffer, 'needle', hit!.line, hit!.charAt + 1);
		expect(next?.line).toBe(1);
		expect(next?.column).toBe(9);
	});
});

// Regression harness backed by the real pinned WASM — the fixtures above
// encode what we BELIEVE the polarity is; these prove it end-to-end.
describe('terminal-search against the real ghostty WASM buffer', () => {
	const wasmPath = new URL('../../node_modules/ghostty-web/ghostty-vt.wasm', import.meta.url)
		.pathname;

	function screenBuffer(term: {
		rows: number;
		cols: number;
		getLine(y: number): { codepoint: number; width: number }[] | null;
		isRowWrapped(y: number): boolean;
	}): SearchBuffer {
		return {
			length: term.rows,
			getLine: (y) => {
				const cells = term.getLine(y);
				if (!cells) return undefined;
				return {
					length: term.cols,
					isWrapped: term.isRowWrapped(y),
					getCell: (x) => {
						const c = cells[x];
						return {
							getChars: () => (c?.codepoint ? String.fromCodePoint(c.codepoint) : ''),
							getWidth: () => c?.width ?? 0
						};
					}
				};
			}
		};
	}

	test('polarity probe: head row reads false, continuation row reads true', async () => {
		const ghostty = await Ghostty.load(wasmPath);
		const term = ghostty.createTerminal(10, 4);
		term.write('ABCDEFGHIJKLMNO');
		expect(term.isRowWrapped(0)).toBe(false);
		expect(term.isRowWrapped(1)).toBe(true);
		term.free();
	});

	test('a match spanning the soft wrap is found in a real buffer', async () => {
		const ghostty = await Ghostty.load(wasmPath);
		const term = ghostty.createTerminal(10, 4);
		term.write('ABCDEFGHIJKLMNO');
		const hit = findNextInBuffer(screenBuffer(term), 'FGHIJK', 0);
		expect(hit).not.toBeNull();
		expect(hit?.segments).toEqual([
			{ line: 0, column: 5, width: 5 },
			{ line: 1, column: 0, width: 1 }
		]);
		term.free();
	});

	test('hard-breaking rows are not joined in a real buffer', async () => {
		const ghostty = await Ghostty.load(wasmPath);
		const term = ghostty.createTerminal(10, 4);
		term.write('ABCDE\r\nFGHIJ');
		expect(findNextInBuffer(screenBuffer(term), 'ABCDEF', 0)).toBeNull();
		expect(findNextInBuffer(screenBuffer(term), 'EF', 0)).toBeNull();
		term.free();
	});
});
