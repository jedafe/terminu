// Ref: .teos/sections/14-prompt-builder.md — copy delivery is explicit and
// browser-local. This helper never pastes, types, or writes to a terminal.

// copyText uses the async clipboard API when available. The fallback exists
// for older/insecure-context browsers and still runs only inside the explicit
// click handler's user gesture. The optional writer keeps exact-byte behavior
// testable without mocking a browser platform.
export async function copyText(text: string, writer?: (text: string) => Promise<void>): Promise<void> {
	if (writer) return writer(text);
	if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
		return navigator.clipboard.writeText(text);
	}
	if (typeof document === 'undefined') throw new Error('clipboard unavailable');
	const area = document.createElement('textarea');
	area.value = text;
	area.setAttribute('readonly', '');
	area.style.position = 'fixed';
	area.style.left = '-9999px';
	document.body.appendChild(area);
	area.select();
	try {
		if (!document.execCommand('copy')) throw new Error('clipboard copy rejected');
	} finally {
		area.remove();
	}
}
