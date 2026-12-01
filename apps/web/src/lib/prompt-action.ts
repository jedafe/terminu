import type { PromptOption } from './ws';

// Exact adapter-curated bytes for a prompt option. Insert mode withholds
// one trailing carriage return, leaving text/navigation in the target's
// line editor while the operator keeps the final commit.
export function promptOptionBytes(o: PromptOption, mode: 'send' | 'insert'): string {
	let input = o.input ?? '';
	if (!input) return '';
	if (mode === 'insert') input = input.replace(/\r$/, '');
	return input;
}
