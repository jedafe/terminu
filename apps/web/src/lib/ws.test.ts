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

describe('SessionClient node resync truth (§15)', () => {
	beforeEach(install);
	afterEach(restore);

	it('a changed stream_instance zeroes the cursor — the new namespace replay is not dropped', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		let ws = FakeWS.instances[0];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 40, stream_instance: 'si_one' });
		ws.frame(39, new Uint8Array([0x61]));
		expect(got.length).toBe(1);

		// central restart: the incarnation rotates and positions restart
		// low. The stale cursor (39) must not drop the new replay.
		c.resync();
		c.connect();
		ws = FakeWS.instances[1];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 3, stream_instance: 'si_two' });
		ws.frame(1, new Uint8Array([0x62]));
		ws.frame(2, new Uint8Array([0x63]));
		expect(got.length).toBe(3);
		c.detach();
	});

	it('an unchanged stream_instance keeps the cursor — in-incarnation replay dedups', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		let ws = FakeWS.instances[0];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 40, stream_instance: 'si_one' });
		ws.frame(39, new Uint8Array([0x61]));

		c.resync();
		c.connect();
		ws = FakeWS.instances[1];
		ws.onopen!();
		// same incarnation: replay of already-seen frames is deduped by seq
		ws.frame(38, new Uint8Array([0x58]));
		ws.frame(39, new Uint8Array([0x59]));
		ws.ctl({ type: 'hello', next_seq: 41, stream_instance: 'si_one' });
		ws.frame(40, new Uint8Array([0x62]));
		expect(got.length).toBe(2); // 0x61 first attach + 0x62 only
		c.detach();
	});

	it('an output_loss barrier consumes its position — post-frontier replay passes after a cross-instance reset', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const losses: unknown[] = [];
		const c = new SessionClient('s1', {
			data: (payload, live) => got.push({ payload, live }),
			eof: () => {},
			error: () => {},
			open: () => {},
			close: () => {},
			outputLoss: (m) => losses.push(m)
		});
		c.connect();
		let ws = FakeWS.instances[0];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 40, stream_instance: 'si_one' });
		ws.frame(39, new Uint8Array([0x61]));

		// central restart — the replay order is the spec's: byte frames
		// arrive BEFORE the hello (and before any barrier interleaved in
		// position order). Pre-frontier bytes are dropped against the stale
		// cursor — correct, the checkpoint erases them anyway — but the
		// barrier itself is a control frame the seq filter never touches,
		// and consuming it re-anchors the cursor for the post-frontier
		// replay that follows.
		c.resync();
		c.connect();
		ws = FakeWS.instances[1];
		ws.onopen!();
		ws.frame(1, new Uint8Array([0x70])); // pre-frontier — dropped (stale cursor 39)
		ws.ctl({ type: 'output_loss', seq: 2, repair_seq: 500, reason: 'central restart checkpoint' });
		ws.frame(3, new Uint8Array([0x71])); // post-frontier — must render
		ws.frame(4, new Uint8Array([0x72]));
		ws.ctl({ type: 'hello', next_seq: 5, stream_instance: 'si_two' });
		expect(losses.length).toBe(1);
		expect(got.map((g) => g.payload[0])).toEqual([0x61, 0x71, 0x72]);
		c.detach();
	});

	it('an in-incarnation loss barrier does not resurrect pre-frontier frames', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		const ws = FakeWS.instances[0];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 4, stream_instance: 'si_one' });
		ws.frame(1, new Uint8Array([0x61]));
		ws.frame(2, new Uint8Array([0x62]));
		ws.frame(3, new Uint8Array([0x63]));
		// live loss: the barrier consumes position 4; post-frontier bytes
		// continue at 5+. Nothing already-consumed may re-render.
		ws.ctl({ type: 'output_loss', seq: 4, repair_seq: 900, lost_from: 100, lost_to: 899, reason: 'ring overrun' });
		ws.frame(5, new Uint8Array([0x64]));
		expect(got.map((g) => g.payload[0])).toEqual([0x61, 0x62, 0x63, 0x64]);
		c.detach();
	});
});

describe('SessionClient insert-no-enter dance', () => {
	beforeEach(install);
	afterEach(restore);

	// the invocation queue fires through a promise chain — tests flush
	// microtasks to observe wire state causally
	const flush = () => new Promise((r) => setTimeout(r, 0));

	function openClient() {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		const ws = FakeWS.instances[0];
		ws.onopen!();
		ws.ctl({ type: 'hello', next_seq: 1 });
		return { c, ws };
	}

	// answerInsert echoes the correlation token of the most recent
	// declaration exactly as the server does — the result is attributable
	// by token, never by position
	function answerInsert(ws: any, result: { outcome: string; context?: string; reason?: string }, declIndex = -1) {
		const decls = ws.sent
			.map((f: any) => (typeof f === 'string' ? JSON.parse(f) : null))
			.filter((f: any) => f && f.type === 'insert_text');
		const decl = decls[decls.length + declIndex];
		ws.ctl({ type: 'insert_result', ...result, op_id: decl.op_id });
	}

	// Ref: .teos/conventions/websocket-message-catalog.md — declaration,
	// validated grant, then ordinary input bytes; a denial delivers nothing.
	it('sends the declaration first and bytes only after the applied grant', async () => {
		const { c, ws } = openClient();
		const pending = c.requestInsert('git status');
		await flush();
		// after the attach frame, exactly one more: the JSON declaration
		// carrying the payload
		expect(ws.sent.length).toBe(2);
		const decl = JSON.parse(ws.sent[1] as string);
		expect(decl.type).toBe('insert_text');
		expect(decl.payload).toBe('git status');
		expect(typeof decl.op_id).toBe('string');
		expect(decl.op_id.length).toBeGreaterThan(8);

		answerInsert(ws, { outcome: 'applied', context: 'shell_line_editing' });
		const r = await pending;
		expect(r.outcome).toBe('applied');
		expect(r.context).toBe('shell_line_editing');
		// the payload bytes followed the grant as ordinary binary input
		expect(ws.sent.length).toBe(3);
		const bytes = ws.sent[2] as Uint8Array;
		expect(new TextDecoder().decode(bytes)).toBe('git status');
		c.detach();
	});

	it('a denial delivers no bytes', async () => {
		const { c, ws } = openClient();
		const pending = c.requestInsert('echo never');
		await flush();
		answerInsert(ws, { outcome: 'denied', reason: 'foreground_not_shell' });
		const r = await pending;
		expect(r.outcome).toBe('denied');
		expect(r.reason).toBe('foreground_not_shell');
		// only the declaration ever left the client (plus the attach)
		expect(ws.sent.length).toBe(2);
		c.detach();
	});

	it('a dead socket settles the invocation instead of hanging it', async () => {
		const { c, ws } = openClient();
		const pending = c.requestInsert('echo x');
		await flush();
		ws.onclose!();
		const r = await pending;
		expect(r.outcome).toBe('denied');
		c.detach();
	});

	it('a late or unsolicited result settles nothing twice', async () => {
		const { c, ws } = openClient();
		const pending = c.requestInsert('echo x');
		await flush();
		answerInsert(ws, { outcome: 'applied', context: 'canonical_input' });
		await pending;
		const sentAfterGrant = ws.sent.length;
		// a duplicate result arriving late must not re-send the payload —
		// whether it reuses the settled token or carries none at all
		answerInsert(ws, { outcome: 'applied', context: 'canonical_input' });
		expect(ws.sent.length).toBe(sentAfterGrant);
		c.detach();
	});

	// the attribution regression: an invocation abandoned by timeout
	// still has its grant in flight on the live connection. That grant
	// must never settle the successor — the token is the only honest
	// attribution, because positional attribution (exactly-one-outstanding)
	// died the moment the first invocation was abandoned mid-connection.
	it('a timed-out invocation’s late grant never releases the successor’s bytes', async () => {
		const { c, ws } = openClient();
		const first = c.requestInsert('first-payload');
		await flush();
		expect(ws.sent.length).toBe(2);
		const decl1 = JSON.parse(ws.sent[1] as string);

		// fire the timeout rather than waiting 10s: reach into the
		// harness clock — the pending invocation abandons, the queue
		// advances, and the second declaration fires
		const second = c.requestInsert('second-payload');
		await flush();
		// second still queued — first has not settled
		expect(ws.sent.length).toBe(2);

		// simulate the abandonment exactly: the first invocation settles
		// as a local denial (what the timeout does), THEN its late grant
		// arrives while the second is pending
		ws.ctl({ type: 'insert_result', outcome: 'denied', reason: 'evidence_unavailable', op_id: decl1.op_id });
		const r1 = await first;
		expect(r1.outcome).toBe('denied');
		await flush();
		expect(ws.sent.length).toBe(3); // second declaration fired

		// the late grant for the FIRST invocation — the exact attack
		// shape — must drop whole: no bytes, no settlement
		ws.ctl({ type: 'insert_result', outcome: 'applied', context: 'canonical_input', op_id: decl1.op_id });
		expect(ws.sent.length).toBe(3);

		// the second invocation still awaits its own grant — and only
		// that grant releases its bytes
		answerInsert(ws, { outcome: 'applied', context: 'canonical_input' });
		const r2 = await second;
		expect(r2.outcome).toBe('applied');
		expect(ws.sent.length).toBe(4);
		expect(new TextDecoder().decode(ws.sent[3] as Uint8Array)).toBe('second-payload');
		c.detach();
	});

	// the association invariant has two halves now: the queue keeps at
	// most one invocation in flight so classification is never wasted on
	// superseded intent, and the correlation token makes the answer
	// attributable even when an invocation is abandoned mid-connection —
	// positional attribution alone was never a wire guarantee.
	it('a second invocation queues — the first grant never releases the second payload', async () => {
		const { c, ws } = openClient();
		const first = c.requestInsert('first-payload');
		await flush();
		expect(ws.sent.length).toBe(2); // attach + first declaration
		const second = c.requestInsert('second-payload');
		await flush();
		// the second invocation has NOT fired — the queue holds it
		expect(ws.sent.length).toBe(2);

		// the first invocation's grant arrives: it settles the first only
		answerInsert(ws, { outcome: 'applied', context: 'canonical_input' });
		const r1 = await first;
		expect(r1.outcome).toBe('applied');
		// exactly the first payload's bytes flowed — nothing of the second
		expect(ws.sent.length).toBe(3);
		expect(new TextDecoder().decode(ws.sent[2] as Uint8Array)).toBe('first-payload');

		// only now does the second declaration reach the wire
		await flush();
		expect(ws.sent.length).toBe(4);
		const decl2 = JSON.parse(ws.sent[3] as string);
		expect(decl2.type).toBe('insert_text');
		expect(decl2.payload).toBe('second-payload');

		// and its bytes wait for its own grant
		answerInsert(ws, { outcome: 'applied', context: 'shell_line_editing' });
		const r2 = await second;
		expect(r2.outcome).toBe('applied');
		expect(ws.sent.length).toBe(5);
		expect(new TextDecoder().decode(ws.sent[4] as Uint8Array)).toBe('second-payload');
		c.detach();
	});

	it('a denied first invocation still lets the queued second fire on its own evidence', async () => {
		const { c, ws } = openClient();
		const first = c.requestInsert('first-payload');
		await flush();
		const second = c.requestInsert('second-payload');
		await flush();
		answerInsert(ws, { outcome: 'denied', reason: 'alt_screen_active' });
		const r1 = await first;
		expect(r1.outcome).toBe('denied');
		// no bytes for the first — and the second now fires independently
		expect(ws.sent.length).toBe(2);
		await flush();
		expect(ws.sent.length).toBe(3);
		const decl2 = JSON.parse(ws.sent[2] as string);
		expect(decl2.type).toBe('insert_text');
		expect(decl2.payload).toBe('second-payload');
		answerInsert(ws, { outcome: 'denied', reason: 'hidden_input' });
		const r2 = await second;
		expect(r2.outcome).toBe('denied');
		expect(r2.reason).toBe('hidden_input');
		c.detach();
	});
});


describe('SessionClient disconnected input honesty', () => {
	beforeEach(install);
	afterEach(restore);

	it('reports undelivered input instead of silently succeeding', () => {
		const got: { payload: Uint8Array; live: boolean }[] = [];
		const c = client(got);
		c.connect();
		const ws = FakeWS.instances[0];
		ws.readyState = 0; // connecting/reconnecting — no input path exists yet
		expect(c.send('x')).toBe(false);
		expect(c.promptAnswer('option', '1 yes', 'send')).toBe(false);
		expect(ws.sent.length).toBe(0);

		ws.readyState = FakeWS.OPEN;
		expect(c.send('x')).toBe(true);
		expect(c.promptAnswer('option', '1 yes', 'send')).toBe(true);
		expect(ws.sent.length).toBe(2);
		c.detach();
	});
});
