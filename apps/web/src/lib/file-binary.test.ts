import { describe, it, expect } from 'bun:test';
import { detectBinary } from './file-binary';

// Ref: .teos/sections/07-file-manager.md — binary detection regression
// matrix. The corruption shape the review pinned: bytes [65,255,66]
// decode non-fatally to A<U+FFFD>B and saving writes [65,239,191,189,66]
// — the file is rewritten by merely opening the editor. Detection must
// fire BEFORE the textarea ever exists.

describe('detectBinary', () => {
	it('passes plain UTF-8 text', () => {
		const bytes = new TextEncoder().encode('hello world\nunicode: héllo ☃\tindented\r\n');
		expect(detectBinary(bytes).binary).toBe(false);
	});

	it('passes empty files', () => {
		expect(detectBinary(new Uint8Array(0)).binary).toBe(false);
	});

	it('rejects invalid UTF-8 — the review byte shape', () => {
		// [65, 255, 66] — A, naked 0xFF, B. Non-fatal decoding produces
		// U+FFFD and saving rewrites the file. This exact input corrupted
		// user bytes before the guard existed.
		expect(detectBinary(new Uint8Array([65, 255, 66])).binary).toBe(true);
	});

	it('rejects truncated multibyte sequences', () => {
		// First two bytes of a three-byte sequence, then ASCII — invalid.
		expect(detectBinary(new Uint8Array([0xe2, 0x98, 65])).binary).toBe(true);
	});

	it('rejects NUL anywhere in the window', () => {
		const bytes = new TextEncoder().encode('text before');
		const withNul = new Uint8Array(bytes.length + 1);
		withNul.set(bytes);
		withNul[bytes.length] = 0;
		expect(detectBinary(withNul).binary).toBe(true);
	});

	it('rejects C0 control bytes beyond tab/lf/cr', () => {
		// ESC — the ANSI shape. Valid Unicode, would round-trip, but is
		// binary-for-editing per the documented contract.
		expect(detectBinary(new Uint8Array([65, 0x1b, 66])).binary).toBe(true);
		// BEL, BS, VT, FF, and the rest of the C0 range.
		for (const c of [0x07, 0x08, 0x0b, 0x0c, 0x01, 0x1f]) {
			expect(detectBinary(new Uint8Array([65, c, 66])).binary).toBe(true);
		}
	});

	it('accepts the whitespace control characters', () => {
		for (const c of [0x09, 0x0a, 0x0d]) {
			expect(detectBinary(new Uint8Array([65, c, 66])).binary).toBe(false);
		}
	});

	it('passes text using non-ASCII Unicode beyond the C0 range', () => {
		// C1-control-free multibyte content: emoji, CJK, combining marks.
		const bytes = new TextEncoder().encode('emoji 🎉 cjk  combining é');
		expect(detectBinary(bytes).binary).toBe(false);
	});

	it('real binary formats reject on their magic bytes region', () => {
		// PNG magic includes 0x1A and NULs; PDFs are ascii-ish but real
		// pdfs carry binary streams — at minimum the PNG shape pins.
		const png = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
		expect(detectBinary(png).binary).toBe(true);
	});
});
