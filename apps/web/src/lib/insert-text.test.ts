// Ref: .teos/adr/ADR-015-insert-no-enter.md — the denial vocabulary is a
// registered closed set; every wire value must have operator-legible
// text, and the mapping must never drift from the server's taxonomy.
import { describe, test, expect } from 'bun:test';
import { insertDenialText } from './insert-text';

// the registered denial vocabulary — mirrored from the server's
// inserttext taxonomy; a new server reason without UI text is a drift bug
const WIRE_REASONS = [
	'opt_in_off',
	'unsupported_target',
	'alt_screen_active',
	'hidden_input',
	'foreground_not_shell',
	'immediate_key_context',
	'evidence_unavailable',
	'classification_busy',
	'composer_opt_in_off',
	'payload_empty',
	'payload_too_large',
	'payload_control_bytes',
	'payload_invalid_utf8',
	'payload_nonprintable',
	'payload_too_large_for_context',
	'unknown_session'
];

describe('insertDenialText', () => {
	test('every registered wire reason has distinct operator-legible text', () => {
		const seen = new Set<string>();
		for (const r of WIRE_REASONS) {
			const text = insertDenialText(r);
			expect(text).not.toBe('insertion denied'); // the fallback is never a registered reason's text
			expect(text.length).toBeGreaterThan(10);
			expect(seen.has(text)).toBe(false);
			seen.add(text);
		}
	});
	test('unknown reasons fall back honestly', () => {
		expect(insertDenialText('some_future_reason')).toBe('insertion denied');
		expect(insertDenialText('')).toBe('insertion denied');
	});
	test('unsupported_target no longer claims local-only — the matrix completed', () => {
		expect(insertDenialText('unsupported_target')).not.toContain('local');
	});
});
