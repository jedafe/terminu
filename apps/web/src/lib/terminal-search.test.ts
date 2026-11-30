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
});
