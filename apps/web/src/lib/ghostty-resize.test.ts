import { describe, expect, test } from 'bun:test';
import { Ghostty } from 'ghostty-web';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

const wasmPath = new URL('../../static/ghostty-vt.wasm', import.meta.url).pathname;
const replay = new TextEncoder().encode(
	'\x1b[?2004h\x1b[36m(japa@mail)-[~]\x1b[0m\r\r\n$ \r\x1b[K\r$ \r\x1b[K\r$ \r\x1b[K\r$ '
);

describe('ghostty resize memory hygiene', () => {
	test('vendored wasm is the reviewed zero-page build', () => {
		const hash = createHash('sha256').update(readFileSync(wasmPath)).digest('hex');
		expect(hash).toBe('0789394612a79e22abc37ecf952e360aecfa7ec737d416ef3d664d1b9277fdbd');
	});

	test('row-only resize after ASCII output never manufactures non-ASCII cells', async () => {
		const ghostty = await Ghostty.load(wasmPath);
		for (let i = 0; i < 25; i++) {
			const term = ghostty.createTerminal(80, 24);
			term.resize(41, 41);
			term.write(replay);
			term.resize(41, 40);
			term.update();
			for (let y = 0; y < 40; y++) {
				const line = term.getLine(y) ?? [];
				for (const cell of line) {
					expect(cell.codepoint).toBeLessThanOrEqual(127);
				}
			}
			term.free();
		}
	});

	test('rows exposed by growing terminal height start as blank cells', async () => {
		const ghostty = await Ghostty.load(wasmPath);
		for (let i = 0; i < 10; i++) {
			const term = ghostty.createTerminal(80, 24);
			term.write(`chunk${i}\r\n`.repeat(20));
			term.free();

			const next = ghostty.createTerminal(80, 24);
			next.resize(41, 41);
			next.update();
			for (let y = 24; y < 41; y++) {
				for (const cell of next.getLine(y) ?? []) expect(cell.codepoint).toBe(0);
			}
			next.free();
		}
	});
});
