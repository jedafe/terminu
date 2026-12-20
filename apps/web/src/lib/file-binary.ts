// Ref: .teos/sections/07-file-manager.md — binary files are
// download/upload-only; the UI never renders mojibake into an editor.
//
// The detection contract, documented honestly:
//   1. Invalid UTF-8 is binary — fatally-decoded text cannot round-trip:
//      U+FFFD replacement characters RE-ENCODE to different bytes, so
//      opening and saving would silently rewrite the file. This is the
//      corruption direction and admits no heuristic at all.
//   2. A NUL byte is binary — the classic git-shape heuristic; NUL never
//      appears in meaningful plain text and cannot be edited in a textarea.
//   3. C0 control characters other than tab/lf/cr are binary-for-editing:
//      they are valid Unicode and would round-trip, but a textarea full
//      of control glyphs IS the mojibake shape the spec forbids, and
//      ANSI-escape-bearing content edited as plain text corrupts the
//      escape structure anyway. Latn text never carries them.
//
// Detection runs over the preview bytes actually fetched — bounded by
// TU_FILE_PREVIEW_MAX_KB — never a re-read. A file whose first preview
// window is clean text but which turns binary later is not a corruption
// risk: rule 1 is whole-file exact whenever the file is wholly within the
// cap, and truncated previews never save at all.

export interface BinaryVerdict {
	binary: boolean;
	reason: string;
}

const TEXT_WHITESPACE = new Set([0x09, 0x0a, 0x0d]); // tab, lf, cr

export function detectBinary(bytes: Uint8Array): BinaryVerdict {
	for (let i = 0; i < bytes.length; i++) {
		const b = bytes[i];
		if (b === 0x00) {
			return { binary: true, reason: 'binary file (NUL byte) — download/upload only' };
		}
		if (b < 0x20 && !TEXT_WHITESPACE.has(b)) {
			return { binary: true, reason: 'binary file (control bytes) — download/upload only' };
		}
	}
	try {
		new TextDecoder('utf-8', { fatal: true }).decode(bytes);
	} catch {
		return { binary: true, reason: 'not UTF-8 text — download/upload only' };
	}
	return { binary: false, reason: '' };
}
