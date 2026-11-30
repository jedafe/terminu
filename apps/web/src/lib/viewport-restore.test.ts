import { describe, expect, test } from 'bun:test';
import { countLf, restoredViewportY } from './viewport-restore';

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
});
