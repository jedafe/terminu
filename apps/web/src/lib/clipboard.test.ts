import { expect, test } from 'bun:test';
import { copyText } from './clipboard';

test('copyText passes exact multiline bytes to the clipboard writer', async () => {
	const text = 'first line\nsecond {{literal}} line\n';
	let got = '';
	await copyText(text, async (v) => {
		got = v;
	});
	expect(got).toBe(text);
});

test('copyText surfaces clipboard writer failure', async () => {
	await expect(
		copyText('x', async () => {
			throw new Error('denied');
		})
	).rejects.toThrow('denied');
});
