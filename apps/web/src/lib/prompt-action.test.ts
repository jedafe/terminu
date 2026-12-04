import { describe, expect, test } from 'bun:test';
import { promptOptionBytes, promptOptionDefersCommit } from './prompt-action';

describe('promptOptionBytes', () => {
	test('uses exact adapter input in send mode', () => {
		expect(promptOptionBytes({ label: 'Yes', input: 'y\r' }, 'send')).toBe('y\r');
	});
	test('insert mode strips one trailing carriage return', () => {
		expect(promptOptionBytes({ label: 'Yes', input: 'y\r' }, 'insert')).toBe('y');
	});
	test('insert mode preserves arrow navigation before commit', () => {
		expect(promptOptionBytes({ label: 'No', input: '\x1b[B\r' }, 'insert')).toBe('\x1b[B');
	});
	test('missing adapter input is not actionable', () => {
		expect(promptOptionBytes({ label: 'Yes' }, 'send')).toBe('');
	});
	test('only carriage-return-terminated input can defer commit', () => {
		expect(promptOptionDefersCommit({ label: 'Yes', input: 'y\r' })).toBe(true);
		expect(promptOptionDefersCommit({ label: 'Yes', input: 'y' })).toBe(false);
		expect(promptOptionDefersCommit({ label: 'Yes' })).toBe(false);
	});
});
