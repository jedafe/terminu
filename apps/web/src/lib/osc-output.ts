const ESC = 0x1b;
const BEL = 0x07;
const OSC = 0x5d; // ]
const ST = 0x5c; // reverse solidus
const K = 0x6b; // ESC k <title> ESC \ — GNU screen window-title string
const MAX_OSC_BUFFER = 1024 * 1024;

export type OscOutput = {
	data: Uint8Array;
	copies: string[];
};

function concat(parts: Uint8Array[]): Uint8Array {
	if (parts.length === 0) return new Uint8Array(0);
	if (parts.length === 1) return parts[0];
	const len = parts.reduce((n, p) => n + p.length, 0);
	const out = new Uint8Array(len);
	let at = 0;
	for (const p of parts) {
		out.set(p, at);
		at += p.length;
	}
	return out;
}

function decodeBase64Utf8(payload: string): string | null {
	try {
		const clean = payload.replace(/\s+/g, '');
		if (!clean) return null;
		const bin = atob(clean);
		const bytes = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
		return new TextDecoder().decode(bytes);
	} catch {
		return null;
	}
}

// Incremental OSC filter/bridge for the session byte stream. xterm let us
// register parser callbacks; ghostty-web does not expose them. OSCs are
// therefore collected until their terminator (they are not meaningful when
// partial anyway), OSC 52 is surfaced as clipboard text, and color-report
// queries are dropped before the core can warn about their unsupported
// allocator-dependent handling. All other bytes pass through unchanged.
export class OscOutputProcessor {
	private pending: Uint8Array | null = null;

	// The byte stream position is not continuous across a resync-overflow
	// snapshot — drop any partial sequence carried over from the old
	// position rather than gluing it onto unrelated bytes.
	reset() {
		this.pending = null;
		this.discarding = false;
	}
	// An unterminated OSC past MAX_OSC_BUFFER is discarded rather than
	// buffered (memory DoS) or rendered (garbage on the grid). Discarding
	// ends at the next terminator — per spec a bare ESC also aborts an OSC,
	// so the bytes after it are processed normally.
	private discarding = false;

	process(input: Uint8Array): OscOutput {
		let data = input;
		if (this.pending) {
			data = concat([this.pending, input]);
			this.pending = null;
		}

		const parts: Uint8Array[] = [];
		const copies: string[] = [];
		let cursor = 0;
		let i = 0;
		// A trailing ESC may be the start of a split OSC. Hold only that byte;
		// the next write either completes the sequence or flushes it through.
		const scanLimit = data.length > 0 && data[data.length - 1] === ESC ? data.length - 1 : data.length;

		while (i < scanLimit - 1) {
			if (this.discarding) {
				let j = i;
				for (; j < scanLimit; j++) {
					if (data[j] === BEL) {
						j++;
						break;
					}
					if (data[j] === ESC) {
						// ESC\ ends the discard; any other ESC aborts the OSC
						// and begins a new sequence — resume at the ESC.
						if (j + 1 < scanLimit && data[j + 1] === ST) j += 2;
						break;
					}
				}
				if (j >= scanLimit) {
					cursor = scanLimit;
					i = scanLimit;
					break;
				}
				this.discarding = false;
				i = j;
				cursor = j;
				continue;
			}

			// Upstream #153: ESC k is an unassigned ESC final — the parser
			// ignores it, so a screen window-title string leaks its payload
			// as visible text. Consume it like an OSC; same ST/BEL frame.
			if (data[i] !== ESC || (data[i + 1] !== OSC && data[i + 1] !== K)) {
				i++;
				continue;
			}

			let end = -1;
			for (let j = i + 2; j < scanLimit; j++) {
				if (data[j] === BEL) {
					end = j + 1;
					break;
				}
				if (data[j] === ESC) {
					if (j + 1 >= scanLimit) break;
					if (data[j + 1] === ST) {
						end = j + 2;
						break;
					}
					j++; // malformed embedded escape — keep looking for the real terminator
				}
			}

			if (end < 0) {
				if (i > cursor) parts.push(data.subarray(cursor, i));
				const tail = data.slice(i);
				if (tail.length <= MAX_OSC_BUFFER) {
					this.pending = tail;
				} else {
					// A hostile/buggy unterminated OSC must not grow memory
					// forever — swallow it instead of painting it.
					this.discarding = true;
				}
				cursor = data.length;
				break;
			}

			if (i > cursor) parts.push(data.subarray(cursor, i));
			const seq = data.subarray(i, end);
			if (!this.handleOsc(seq, copies)) parts.push(seq);
			i = end;
			cursor = end;
		}

		if (cursor < scanLimit) parts.push(data.subarray(cursor, scanLimit));
		if (!this.pending && scanLimit < data.length) this.pending = data.slice(scanLimit);

		return { data: concat(parts), copies };
	}

	// Returns true when the sequence is consumed rather than forwarded.
	private handleOsc(seq: Uint8Array, copies: string[]): boolean {
		// ESC k <title> ESC \ — screen's window-title string. Consumed, not
		// parsed (the title could feed tab labels later; for now drop it).
		if (seq[1] === K) return true;
		const stTerminated = seq.length >= 2 && seq[seq.length - 2] === ESC && seq[seq.length - 1] === ST;
		const bodyBytes = seq.subarray(2, seq.length - (stTerminated ? 2 : 1));
		const body = new TextDecoder().decode(bodyBytes);
		const semi = body.indexOf(';');
		if (semi < 0) return false;
		const id = Number.parseInt(body.slice(0, semi), 10);
		const rest = body.slice(semi + 1);

		if ((id === 4 || id === 5 || id === 10 || id === 11 || id === 12) && rest.includes('?')) {
			return true;
		}

		if (id === 52) {
			const second = rest.indexOf(';');
			if (second < 0) return false;
			const payload = rest.slice(second + 1);
			// Clipboard-read queries still belong to the renderer core, which
			// owns the terminal response path. Clipboard writes are consumed
			// here: painting base64 into the grid would be a regression, and
			// §02 defines OSC52 as host clipboard mediation.
			if (payload === '?') return false;
			if (payload) {
				const text = decodeBase64Utf8(payload);
				if (text !== null) copies.push(text);
			}
			return true;
		}
		return false;
	}
}
