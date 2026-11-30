import { describe, expect, test } from 'bun:test';
import { Ghostty } from 'ghostty-web';
import { GHOSTTY_DISPOSE_CLEANUP } from './ghostty-cleanup';

const wasmPath = new URL('../../node_modules/ghostty-web/ghostty-vt.wasm', import.meta.url).pathname;

// Regression coverage for coder/ghostty-web#141 as it applies to pane
// churn: writing grapheme/wide cells and then freeing the terminal must not
// poison the shared WASM allocator for the next pane.
describe('ghostty disposal cleanup', () => {
	test.each([
		['wide grapheme', 'hello 👋🏽\r\n'],
		['flag grapheme', 'flag 🇺🇸\r\n'],
		['zwj grapheme', 'family 👨‍👩‍👧\r\n'],
		['scrollback grapheme', `${'x\r\n'.repeat(40)}👋🏽\r\n`],
		['alternate-screen grapheme', '\x1b[?1049h👋🏽\x1b[?1049l']
	])('%s survives free after cleanup', async (_name, payload) => {
		const ghostty = await Ghostty.load(wasmPath);
		const first = ghostty.createTerminal(80, 24);
		first.write(payload);
		first.write(GHOSTTY_DISPOSE_CLEANUP);
		first.free();

		const second = ghostty.createTerminal(80, 24);
		expect(() => second.write('clean followup\r\n')).not.toThrow();
		second.free();
	});
});
