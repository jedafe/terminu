import { describe, expect, test } from 'bun:test';
import { countLf, estimateRowsAdded, restoredViewportY } from './viewport-restore';

describe('viewport-restore', () => {
	test('below cap, restore adds the scrollback delta', () => {
		expect(restoredViewportY(10, 100, 105, 5, false)).toBe(15);
	});

	test('no growth, no movement', () => {
		expect(restoredViewportY(10, 100, 100, 4, false)).toBe(10);
	});

	test('at cap, line feeds approximate evictions', () => {
		expect(restoredViewportY(10, 8000, 8000, 3, true)).toBe(13);
	});

	test('shrinking scrollback does not rewind the viewport', () => {
		expect(restoredViewportY(10, 100, 0, 0, false)).toBe(10);
	});

	test('countLf counts only LF bytes', () => {
		expect(countLf(new Uint8Array([0x41, 0x0a, 0x0d, 0x0a]))).toBe(2);
	});

	const enc = (s: string) => new TextEncoder().encode(s);

	test('estimateRowsAdded counts short lines as one row each', () => {
		expect(estimateRowsAdded(enc('abc\r\n'.repeat(10)), 80)).toBe(10);
	});

	test('estimateRowsAdded counts wrapped lines as multiple rows', () => {
		// 200 chars at 80 cols occupies ceil(200/80) = 3 rows
		expect(estimateRowsAdded(enc('x'.repeat(200) + '\r\n'), 80)).toBe(3);
		// narrow mobile widths are where the LF-only count hurt most
		expect(estimateRowsAdded(enc('y'.repeat(100) + '\n'), 40)).toBe(3);
	});

	test('estimateRowsAdded ignores SGR bytes in the width count', () => {
		expect(estimateRowsAdded(enc('\x1b[31mabc\x1b[0m\r\n'), 80)).toBe(1);
		// a colored long line still measures by its printable width
		expect(estimateRowsAdded(enc('\x1b[31m' + 'x'.repeat(90) + '\x1b[0m\r\n'), 80)).toBe(2);
	});

	test('estimateRowsAdded treats an exactly-full line as one row', () => {
		expect(estimateRowsAdded(enc('z'.repeat(80) + '\r\n'), 80)).toBe(1);
	});
});
