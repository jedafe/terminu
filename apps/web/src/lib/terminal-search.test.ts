import { describe, expect, test } from 'bun:test';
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

// A wrapped row is full by definition — content reaches the last column or
// the row would not have wrapped. Left-pad so fixture content ends at the
// wrap edge instead of sitting in a sea of untrimmed padding.
const fullRow = (s: string, width = 80) => s.padStart(width, ' ');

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
		// "needle" split across the wrap: row 0 ends "...nee", row 1 starts "dle..."
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf(fullRow('prefix nee'), true) : wrappedLineOf('dle suffix', false)
		};
		const hit = findNextInBuffer(buffer, 'needle', 0);
		expect(hit?.line).toBe(0);
		expect(hit?.segments).toEqual([
			{ line: 0, column: 77, width: 3 },
			{ line: 1, column: 0, width: 3 }
		]);
	});

	test('continuation rows are not searched as their own logical line', () => {
		const buffer: SearchBuffer = {
			length: 2,
			getLine: (y) =>
				y === 0 ? wrappedLineOf(fullRow('aaa'), true) : wrappedLineOf('bbb target', false)
		};
		// starting the scan on the continuation row must still find the match
		// owned by the logical group beginning at row 0
		expect(findNextInBuffer(buffer, 'target', 1)?.line).toBe(1);
		expect(findNextInBuffer(buffer, 'aaabbb', 0)?.segments.length).toBe(2);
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
				y === 0 ? wrappedLineOf(fullRow('pad'), true) : wrappedLineOf('xneedle yneedle', false)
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
