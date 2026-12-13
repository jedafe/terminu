import { describe, expect, it, beforeEach, afterEach } from 'bun:test';
import { SessionClient } from './ws';

// Fake WebSocket — captures outbound sends and lets the test inject
// inbound frames/controls through the handlers SessionClient installs.
class FakeWS {
	static instances: FakeWS[] = [];
	static OPEN = 1;
	readyState = FakeWS.OPEN;
	binaryType = '';
	sent: unknown[] = [];
	onopen: (() => void) | null = null;
	onmessage: ((e: { data: unknown }) => void) | null = null;
	onclose: (() => void) | null = null;

	constructor(public url: string) {
		FakeWS.instances.push(this);
	}
	send(data: unknown) {
		this.sent.push(data);
	}
	close() {
		this.onclose?.();
	}
	frame(seq: number, payload: Uint8Array) {
		const buf = new Uint8Array(8 + payload.length);
		const dv = new DataView(buf.buffer);
		dv.setUint32(0, 0);
		dv.setUint32(4, seq);
		buf.set(payload, 8);
		this.onmessage?.({ data: buf.buffer });
	}
	ctl(obj: object) {
		this.onmessage?.({ data: JSON.stringify(obj) });
	}
}

const origWS = globalThis.WebSocket;
const origLoc = (globalThis as Record<string, unknown>).location;

function install() {
	FakeWS.instances = [];
	(globalThis as Record<string, unknown>).WebSocket = FakeWS;
	(globalThis as Record<string, unknown>).location = { protocol: 'http:', host: 't' };
}

function restore() {
	(globalThis as Record<string, unknown>).WebSocket = origWS;
	if (origLoc === undefined) delete (globalThis as Record<string, unknown>).location;
	else (globalThis as Record<string, unknown>).location = origLoc;
}

function client(got: { payload: Uint8Array; live: boolean }[]) {
	return new SessionClient('s1', {
		data: (payload, live) => got.push({ payload, live }),
		eof: () => {},
		error: () => {},
		open: () => {},
		close: () => {}
	});
}

describe('SessionClient live flag', () => {
	beforeEach(install);
	afterEach(restore);

	it('marks frames before hello as replay, after as live', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		const ws = FakeWS.instances[0];
		ws.onopen!();
		// replay frames first (protocol: replay precedes hello)
		ws.frame(1, new Uint8Array([0x61]));
		ws.frame(2, new Uint8Array([0x62]));
		ws.ctl({ type: 'hello', next_seq: 3 });
		ws.frame(3, new Uint8Array([0x63]));
		expect(got.map((g) => g.live)).toEqual([false, false, true]);
		c.detach();
	});

	it('resets to replay on reconnect', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		let ws = FakeWS.instances[0];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 2 });
		ws.frame(2, new Uint8Array([0x63]));

		// resync → reconnect (driven directly — the backoff timer can't
		// interleave with this synchronous test): replay precedes hello
		c.resync();
		c.connect();
		ws = FakeWS.instances[1];
		ws.onopen!();
		ws.frame(3, new Uint8Array([0x64])); // replayed — seq > lastSeq(2)
		ws.ctl({ type: 'hello', next_seq: 4 });
		ws.frame(4, new Uint8Array([0x65]));

		expect(got.map((g) => g.live)).toEqual([true, false, true]);
		c.detach();
	});
});

describe('SessionClient reconnect backoff', () => {
	beforeEach(install);
	afterEach(restore);

	// Time control: the stability-window logic reads Date.now — the test
	// drives it directly. Backoff timers are captured, never run.
	function withTime<T>(fn: (advance: (ms: number) => void, delays: number[]) => T): T {
		const realNow = Date.now;
		const realTimeout = globalThis.setTimeout;
		let now = realNow();
		const delays: number[] = [];
		Date.now = () => now;
		(globalThis as Record<string, unknown>).setTimeout = (cb: () => void, ms: number) => {
			delays.push(ms);
			return 0 as unknown as ReturnType<typeof setTimeout>;
		};
		try {
			return fn((ms) => { now += ms; }, delays);
		} finally {
			Date.now = realNow;
			globalThis.setTimeout = realTimeout;
		}
	}

	function attachAndHello(ws: FakeWS) {
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 1 });
	}

	it('a dropped-before-stable connection keeps backoff escalating — the flood-loop contract', () => {
		withTime((advance, delays) => {
			const c = client([]);
			c.connect();
			// Each reattach: connect fast, dropped fast — the flood shape.
			for (let i = 0; i < 5; i++) {
				const ws = FakeWS.instances[i];
				attachAndHello(ws);
				advance(800); // well inside the 5s stability window
				ws.onclose!();
				c.connect(); // what the backoff timer will do when it fires
			}
			// Never a reset: the delays must strictly follow BACKOFF.
			expect(delays).toEqual([500, 1000, 2000, 4000, 8000]);
			c.detach();
		});
	});

	it('a connection surviving the stability window resets the backoff', () => {
		withTime((advance, delays) => {
			const c = client([]);
			c.connect();
			// First: two fast drops — backoff escalates.
			for (let i = 0; i < 2; i++) {
				const ws = FakeWS.instances[i];
				attachAndHello(ws);
				advance(500);
				ws.onclose!();
				c.connect();
			}
			expect(delays).toEqual([500, 1000]);
			// Now a connection that survives past the window, then drops.
			const ws = FakeWS.instances[2];
			attachAndHello(ws);
			advance(6000);
			ws.onclose!();
			// Reset earned: back to the start of the ladder.
			expect(delays[2]).toBe(500);
			c.detach();
		});
	});

	it('a close before hello never resets — the attach never even established', () => {
		withTime((advance, delays) => {
			const c = client([]);
			c.connect();
			for (let i = 0; i < 3; i++) {
				const ws = FakeWS.instances[i];
				ws.onopen!();
				// No hello — dropped mid-handshake.
				advance(200);
				ws.onclose!();
				c.connect();
			}
			expect(delays).toEqual([500, 1000, 2000]);
			c.detach();
		});
	});
});
