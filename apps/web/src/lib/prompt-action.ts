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

// promptOptionDefersCommit reports whether insert mode can actually withhold
// a final commit. Immediate shortcut keys have no trailing carriage return;
// they remain committal in both modes and the UI must not pretend otherwise.
export function promptOptionDefersCommit(o: PromptOption): boolean {
	return (o.input ?? '').endsWith('\r');
}
