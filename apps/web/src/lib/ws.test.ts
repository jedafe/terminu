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
