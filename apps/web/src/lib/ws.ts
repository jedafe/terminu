// Ref: .teos/conventions/websocket-message-catalog.md
// attach{last_seq} → hello{next_seq} → binary seq-frames / ctl frames.
// Reconnects with the last seen seq — the resync contract.
export type SessionEvents = {
	// live=false marks frames replayed from the ring (everything before
	// hello): they are history, not queries the shell is still waiting on —
	// a terminal-generated answer to them would hit the PTY as unsolicited
	// input and echo as garbage at the prompt.
	data: (payload: Uint8Array, live: boolean) => void;
	eof: (exitCode: number | null) => void;
	error: (code: string, message: string) => void;
	open: (nextSeq: number) => void;
	close: () => void;
	state?: (m: StateFrame) => void;
	prompt?: (p: PromptFrame) => void;
	promptClear?: () => void;
	// node-target advisory plane (§15): loss/checkpoint barriers and
	// bounded input uncertainty — display-only notices, never keystroke
	// replay and never silent continuity
	outputLoss?: (m: OutputLossFrame) => void;
	inputGap?: (m: InputGapFrame) => void;
	inputBackpressured?: (m: InputBackpressuredFrame) => void;
};

// Ref: .teos/conventions/websocket-message-catalog.md — node advisory frames.
export interface OutputLossFrame {
	// seq is the barrier's own position in the client-facing ordered
	// sequence — consuming it is what lets post-frontier bytes pass the
	// dedup filter after a namespace reset
	seq: number;
	lost_from?: number | null;
	lost_to?: number | null;
	snapshot_id?: string | null;
	snapshot_error?: string | null;
	repair_seq?: number | null;
	format?: string;
	reason: string;
}
// wire shapes are the catalog exactly — never renamed or invented
// fields: a mismatch here renders "undefined" into the honesty notice
// at precisely the moment input truth is uncertain.
export interface InputGapFrame {
	epoch?: number | null;
	seen?: number | null;
	applied?: number | null;
	high_water?: number | null;
	max_uncertain: number;
	reason_class: 'transport_finalization' | 'central_state_loss' | 'host_evidence_loss';
}
export interface InputBackpressuredFrame {
	reason_class: 'window_full' | 'node_offline';
}

// Ref: .teos/conventions/websocket-message-catalog.md — detection frames.
export interface StateFrame {
	state: string;
	kind?: string;
	confidence?: string;
	evidence?: string;
}
// Ref: .teos/conventions/websocket-message-catalog.md — prompt frames
// are {kind, title, options:[{label, hint, input?}]}; input is present
// only when the pinned adapter knows the exact keystroke sequence.
export interface PromptOption {
	label: string;
	hint?: string;
	input?: string;
	default?: boolean;
}
export interface PromptFrame {
	kind: string;
	title: string;
	// freetext prompts carry no options — the server emits null.
	options?: PromptOption[] | null;
}

// Ref: .teos/conventions/websocket-message-catalog.md — insert-no-enter.
export interface InsertResult {
	outcome: 'applied' | 'denied';
	context?: string;
	reason?: string;
}

const BACKOFF = [500, 1000, 2000, 4000, 8000, 15000];

// insertOpID mints the invocation correlation token — uniqueness per
// connection is what attribution needs, randomness is how it is earned
// without coordination.
function insertOpID(): string {
	const b = new Uint8Array(8);
	crypto.getRandomValues(b);
	return 'ins_' + Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
}

// A connection surviving this long earned its backoff reset. Shorter
// lives keep the backoff escalating — under a continuous output flood
// every reattach is dropped again within seconds, and resetting on
// hello would pin the reconnect loop at its fastest interval forever,
// each attempt paying full-snapshot cost. 5s is comfortably past any
// drop-loop lifetime and comfortably inside any real session's use.
const STABLE_MS = 5000;

export class SessionClient {
	private ws: WebSocket | null = null;
	private lastSeq = 0;
	// the output-mirror incarnation central last confirmed — node sessions
	// only. Reattach carries it so central can distinguish a satisfiable
	// in-incarnation resume from a full checkpoint resync; absent on
	// targets whose central mirror never survives restart anyway.
	private streamInstance = '';
	private tries = 0;
	private closed = false;
	private live = false;
	private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
	private helloAt = 0;
	// at most one insert invocation is EVER in flight. The wire protocol
	// carries no invocation correlation — a result is attributable only
	// because exactly one invocation is outstanding — so invocations
	// serialize through insertTail: a second request queues behind the
	// first's settlement rather than replacing it, because a replaced
	// invocation's grant would otherwise arrive and release the wrong
	// payload's bytes (the association defect this queue exists to
	// close). The ordering contract lives entirely inside the one
	// in-flight invocation: bytes flow only after that invocation's own
	// applied grant, on this same connection, never before.
	private pendingInsert: {
		payload: string;
		opID: string;
		resolve: (r: InsertResult) => void;
		timer: ReturnType<typeof setTimeout>;
	} | null = null;
	private insertTail: Promise<unknown> = Promise.resolve();

	constructor(
		private sessionId: string,
		private ev: SessionEvents
	) {}

	connect() {
		if (this.closed) return;
		const proto = location.protocol === 'https:' ? 'wss' : 'ws';
		const ws = new WebSocket(`${proto}://${location.host}/ws/session/${this.sessionId}`);
		ws.binaryType = 'arraybuffer';
		this.ws = ws;

		ws.onopen = () => {
			this.live = false; // replay precedes hello on every (re)attach
			const attach: Record<string, unknown> = { type: 'attach', last_seq: this.lastSeq };
			if (this.streamInstance) attach.stream_instance = this.streamInstance;
			ws.send(JSON.stringify(attach));
		};
		ws.onmessage = (e) => {
			if (e.data instanceof ArrayBuffer) {
				const buf = new Uint8Array(e.data);
				if (buf.length < 8) return;
				const seq = Number(
					buf.slice(0, 8).reduce((v, b) => v * 256n + BigInt(b), 0n)
				);
				if (seq > this.lastSeq) {
					this.lastSeq = seq;
					this.ev.data(buf.subarray(8), this.live);
				}
				// seq <= lastSeq: boundary duplicate from snapshot+subscribe — drop.
				return;
			}
			const msg = JSON.parse(e.data as string);
			switch (msg.type) {
				case 'hello':
					// The backoff does not reset here — a hello proves the
					// attach handshake completed, not that the connection is
					// stable. Resetting on hello is what makes flood-drop
					// loops pin at maximum reconnect rate.
					this.helloAt = Date.now();
					this.live = true;
					// incarnation truth: a changed/absent instance means the
					// client-facing sequence namespace reset — the byte cursor
					// alone is never proof of continuity across it. A changed
					// instance invalidates the cursor itself: positions from
					// the old incarnation would silently drop the new one's
					// replay, which restarts low by construction.
					const nextInstance = typeof msg.stream_instance === 'string' ? msg.stream_instance : '';
					if (this.streamInstance && nextInstance && this.streamInstance !== nextInstance) {
						this.lastSeq = 0;
					}
					this.streamInstance = nextInstance;
					this.ev.open(msg.next_seq);
					break;
				case 'eof':
					this.closed = true;
					this.ev.eof(msg.exit_code);
					break;
				case 'error':
					if (msg.code === 'resync_overflow') {
						this.lastSeq = 0; // snapshot follows
					}
					this.ev.error(msg.code, msg.message);
					break;
				case 'state':
					this.ev.state?.(msg);
					break;
				case 'prompt':
					this.ev.prompt?.(msg);
					break;
				case 'prompt_clear':
					this.ev.promptClear?.();
					break;
				case 'output_loss':
					// The barrier consumes exactly one position, and the
					// screen reset it triggers makes all prior positions
					// irrelevant — the consumed cursor is therefore exactly
					// the barrier's own seq. This is what carries a client
					// across a full checkpoint resync: replayed barriers are
					// control frames (never seq-filtered), so even when the
					// byte replay was dropped against a stale cross-instance
					// cursor, the barrier re-anchors the cursor low enough
					// for the post-frontier replay that follows it.
					if (typeof msg.seq === 'number') {
						this.lastSeq = msg.seq;
					}
					this.ev.outputLoss?.(msg);
					break;
				case 'input_gap':
					this.ev.inputGap?.(msg);
					break;
				case 'input_backpressured':
					this.ev.inputBackpressured?.(msg);
					break;
				case 'insert_result':
					this.settleInsert(msg);
					break;
			}
		};
		ws.onclose = () => {
			// a dead socket can never deliver the grant — settle the
			// invocation as undelivered rather than hanging the UI
			if (this.pendingInsert) {
				clearTimeout(this.pendingInsert.timer);
				this.pendingInsert.resolve({ outcome: 'denied', reason: 'evidence_unavailable' });
				this.pendingInsert = null;
			}
			this.ev.close();
			if (this.closed) return;
			// The stability window decides the reset: a connection that
			// lived long enough to be useful starts the backoff over; one
			// dropped inside the window — or before hello even arrived —
			// keeps escalating, which is exactly the flood-loop behavior.
			if (this.helloAt && Date.now() - this.helloAt >= STABLE_MS) {
				this.tries = 0;
			}
			this.helloAt = 0;
			const delay = BACKOFF[Math.min(this.tries++, BACKOFF.length - 1)];
			this.reconnectTimer = setTimeout(() => this.connect(), delay);
		};
	}

	send(bytes: Uint8Array | string) {
		if (this.ws?.readyState === WebSocket.OPEN) {
			this.ws.send(typeof bytes === 'string' ? new TextEncoder().encode(bytes) : bytes);
		}
	}

	resize(cols: number, rows: number) {
		if (this.ws?.readyState === WebSocket.OPEN) {
			this.ws.send(JSON.stringify({ type: 'resize', cols, rows }));
		}
	}

	// promptAnswer declares the invocation BEFORE the input bytes flow —
	// the catalog ordering contract: the server writes the brokered audit
	// evidence, and ordering is guaranteed because declaration and bytes
	// share this one connection. The audit is evidence, never a gate.
	promptAnswer(kind: string, label: string, mode: 'send' | 'insert') {
		if (this.ws?.readyState === WebSocket.OPEN) {
			this.ws.send(JSON.stringify({ type: 'prompt_answer', kind, label, mode }));
		}
	}

	// requestInsert carries one insert-no-enter invocation through the
	// catalogued dance (ADR-015): declare the exact payload, wait for the
	// server's validated grant, and only then let the bytes flow as
	// ordinary input on this same connection. A denial delivers nothing.
	// The ordering guarantee is structural — declaration, grant, and bytes
	// share this one ordered connection.
	requestInsert(payload: string): Promise<InsertResult> {
		// serialize behind every prior invocation — operator-paced, so
		// the queue is never more than a click or two deep, and each
		// invocation's own timeout starts only when it actually fires
		const run = this.insertTail.then(() => this.invokeInsert(payload));
		this.insertTail = run.catch(() => {});
		return run;
	}

	private invokeInsert(payload: string): Promise<InsertResult> {
		if (this.ws?.readyState !== WebSocket.OPEN) {
			return Promise.resolve({ outcome: 'denied', reason: 'evidence_unavailable' });
		}
		return new Promise<InsertResult>((resolve) => {
			// the correlation token makes the answer attributable even when
			// this invocation is abandoned while the connection lives — a
			// timeout, a queued successor firing — because the wire ordering
			// contract alone cannot distinguish a late grant from a prompt
			// one once the original invocation is no longer pending
			const opID = insertOpID();
			const timer = setTimeout(() => {
				// identity-checked abandonment: the callback belongs to
				// exactly one invocation, and a timer whose invocation
				// already settled must not touch the successor's pending —
				// a clearTimeout that loses the event-loop race would
				// otherwise wipe the successor and deadlock the queue
				if (this.pendingInsert?.opID === opID) {
					this.pendingInsert = null;
					resolve({ outcome: 'denied', reason: 'evidence_unavailable' });
				}
			}, 10000);
			this.pendingInsert = { payload, opID, resolve, timer };
			this.ws!.send(JSON.stringify({ type: 'insert_text', payload, op_id: opID }));
		});
	}

	private settleInsert(msg: { outcome?: string; context?: string; reason?: string; op_id?: string }) {
		const pending = this.pendingInsert;
		if (!pending) return; // unsolicited or late result — nothing waiting
		// attribution is exact, never positional: a result whose token is
		// not the pending invocation's own belongs to an abandoned
		// invocation and is dropped whole — releasing bytes on it would
		// type into a context nobody classified for this payload
		if (msg.op_id !== pending.opID) return;
		clearTimeout(pending.timer);
		this.pendingInsert = null;
		if (msg.outcome === 'applied') {
			// the grant is for exactly the declared payload — the bytes
			// flow now as ordinary input frames, indistinguishable
			// downstream from typing (ADR-009/ADR-015)
			this.send(pending.payload);
			pending.resolve({ outcome: 'applied', context: msg.context });
		} else {
			pending.resolve({ outcome: 'denied', reason: msg.reason });
		}
	}

	detach() {
		this.closed = true;
		if (this.reconnectTimer) clearTimeout(this.reconnectTimer);
		try {
			// send() on a CLOSING socket throws — and Chrome logs it to
			// console even when the exception is caught. Gate on OPEN.
			if (this.ws?.readyState === WebSocket.OPEN) {
				this.ws.send(JSON.stringify({ type: 'detach' }));
			}
			this.ws?.close();
		} catch {
			/* already gone */
		}
	}

	// Force a resync: drop the socket — the close handler reconnects
	// with last_seq and the server replays anything missed.
	resync() {
		if (this.closed) return;
		try {
			this.ws?.close();
		} catch {
			/* already gone */
		}
	}
}

// Events socket — session lifecycle broadcast. onOpen fires on every
// (re)open: the socket has no replay channel, so subscribers must
// refetch to catch up on transitions missed while disconnected.
export function subscribeEvents(
	onEvent: (e: { type: string; session_id?: string }) => void,
	onOpen?: () => void
) {
	const proto = location.protocol === 'https:' ? 'wss' : 'ws';
	let ws: WebSocket | null = null;
	let closed = false;
	let tries = 0;
	const open = () => {
		if (closed) return;
		ws = new WebSocket(`${proto}://${location.host}/ws/events`);
		// The bus drops frames for lagging subscribers with no replay —
		// seq is the only loss signal. A gap means unknown state was
		// missed: treat it like a reconnect and refetch everything.
		let lastSeq = 0;
		ws.onmessage = (e) => {
			try {
				const msg = JSON.parse(e.data);
				if (typeof msg.seq === 'number' && msg.seq > 0) {
					if (lastSeq > 0 && msg.seq > lastSeq + 1) {
						lastSeq = msg.seq;
						onOpen?.(); // gap — full catch-up, then apply the frame
					} else {
						lastSeq = msg.seq;
					}
				}
				onEvent(msg);
			} catch {
				/* bad frame */
			}
		};
		ws.onopen = () => {
			tries = 0;
			lastSeq = 0; // fresh socket — refetch below is the catch-up
			onOpen?.();
		};
		ws.onclose = () => setTimeout(open, BACKOFF[Math.min(tries++, BACKOFF.length - 1)]);
	};
	open();
	return {
		close() {
			closed = true;
			ws?.close();
		}
	};
}
