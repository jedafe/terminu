import { describe, expect, test } from 'bun:test';
import { OscOutputProcessor } from './osc-output';

const enc = new TextEncoder();
const bytes = (s: string) => enc.encode(s);
const text = (u: Uint8Array) => new TextDecoder().decode(u);
const b64 = (s: string) => btoa(String.fromCharCode(...enc.encode(s)));

describe('OscOutputProcessor', () => {
	test('passes ordinary output through byte-for-byte', () => {
		const p = new OscOutputProcessor();
		const input = bytes('plain\x1b[31m red \x1b[0m\n');
		const out = p.process(input);
		expect(text(out.data)).toBe('plain\x1b[31m red \x1b[0m\n');
		expect(out.copies).toEqual([]);
	});

	test('extracts OSC52 copy payloads across chunk boundaries', () => {
		const p = new OscOutputProcessor();
		const payload = `before\x1b]52;c;${b64('hello ✓')}\x07after`;
		const mid = 17;
		const first = p.process(bytes(payload.slice(0, mid)));
		const second = p.process(bytes(payload.slice(mid)));
		expect(text(first.data) + text(second.data)).toBe('beforeafter');
		expect([...first.copies, ...second.copies]).toEqual(['hello ✓']);
	});

	test('suppresses split color-report queries but not setter OSCs', () => {
		const p = new OscOutputProcessor();
		const query = '\x1b]10;?\x07';
		const setter = '\x1b]10;#ffffff\x07';
		const chunks = [`a${query.slice(0, 5)}`, `${query.slice(5)}${setter}z`];
		const first = p.process(bytes(chunks[0]));
		const second = p.process(bytes(chunks[1]));
		expect(text(first.data) + text(second.data)).toBe(`a${setter}z`);
		expect(first.copies).toEqual([]);
		expect(second.copies).toEqual([]);
	});

	test('recognizes ST-terminated OSC sequences', () => {
		const p = new OscOutputProcessor();
		const out = p.process(bytes(`x\x1b]52;;${b64('copy')}\x1b\\y`));
		expect(text(out.data)).toBe('xy');
		expect(out.copies).toEqual(['copy']);
	});

	test('oversized unterminated OSC is swallowed, not rendered', () => {
		const p = new OscOutputProcessor();
		// >1MiB OSC with no terminator — previously pushed to the grid.
		const huge = bytes(`pre\x1b]8;;http://x/${'a'.repeat(1024 * 1024 + 7)}`);
		const out = p.process(huge);
		expect(text(out.data)).toBe('pre');
		// Continuation chunks keep discarding until a terminator.
		const mid = p.process(bytes(`${'b'.repeat(64)}still-garbage`));
		expect(text(mid.data)).toBe('');
		// BEL ends the discard; following bytes flow normally.
		const done = p.process(bytes(`junk\x07post`));
		expect(text(done.data)).toBe('post');
	});

	test('discard mode honors ST and resumes inside a chunk', () => {
		const p = new OscOutputProcessor();
		p.process(bytes(`\x1b]52;c;${'x'.repeat(1024 * 1024 + 9)}`));
		// Remaining payload + ST + normal text arrive together.
		const out = p.process(bytes(`tail\x1b\\resumed`));
		expect(text(out.data)).toBe('resumed');
	});

	test('consumes screen ESC k title strings, payload never paints', () => {
		const p = new OscOutputProcessor();
		const out = p.process(bytes('a\x1bkmy-window-title\x1b\\b'));
		expect(text(out.data)).toBe('ab');
	});

	test('ESC k split across chunks is still consumed', () => {
		const p = new OscOutputProcessor();
		const a = p.process(bytes('x\x1bkpar'));
		const b = p.process(bytes('tial-title\x1b\\y'));
		expect(text(a.data)).toBe('x');
		expect(text(b.data)).toBe('y');
	});
});

describe('OscOutputProcessor reset', () => {
	test('reset drops a partial sequence carried across a stream reposition', () => {
		const p = new OscOutputProcessor();
		// half an OSC52 write — held as pending
		p.process(enc.encode('\x1b]52;c;AAAA'));
		p.reset();
		// after reset the next frame must not glue the stale half onto new bytes
		const out = p.process(enc.encode('plain text'));
		expect(new TextDecoder().decode(out.data)).toBe('plain text');
		expect(out.copies).toEqual([]);
	});
});
