<!-- Ref: .teos/sections/11-frontend-shell.md — TerminalSurface: ghostty-web surface,
     one per pane; touch layer resolves TUI-mouse vs browser-selection. -->
<script lang="ts">
	import { onMount, onDestroy } from 'svelte';
	import { get } from 'svelte/store';
	import type { Terminal, FitAddon } from 'ghostty-web';
	import { SessionClient, type PromptFrame, type PromptOption } from '$lib/ws';
	import { touchMode, kbdMods, promptTapMode, prompts, me, agentStates } from '$lib/stores';
	import { loadGhostty } from '$lib/ghostty';
	import { GHOSTTY_DISPOSE_CLEANUP } from '$lib/ghostty-cleanup';
	import { OscOutputProcessor } from '$lib/osc-output';
	import { findNextInBuffer, type SearchHit } from '$lib/terminal-search';
	import { estimateRowsAdded, restoredViewportY } from '$lib/viewport-restore';
	import { OwnedCanvasRenderer } from '$lib/terminal/owned-canvas-renderer';
	import { promptOptionBytes, promptOptionDefersCommit } from '$lib/prompt-action';
	import PromptCompose from './PromptCompose.svelte';
	import { decodeGrid, synthesizeGrid } from '$lib/gridv1';

	let {
		sessionId,
		active = false,
		onrequestinput,
		onpull,
		onpullrelease,
		onprompt,
		onpromptclear
	}: {
		sessionId: string;
		active?: boolean;
		onrequestinput?: () => void;
		onpull?: (dy: number) => void;
		onpullrelease?: (dy: number) => void;
		onprompt?: (p: PromptFrame) => void;
		onpromptclear?: () => void;
	} = $props();

	let el: HTMLDivElement;
	let term: Terminal;
	let fit: FitAddon;
	let client: SessionClient;
	// Replayed ring data must not push terminal-generated answers (DSR/CPR/
	// DA replies) back onto the PTY — the shell stopped waiting long ago,
	// so they echo as garbage. Scoped to the synchronous write() call.
	let suppressResponses = false;
	let dead = $state(false);
	let status = $state<'connecting' | 'live' | 'reconnecting' | 'dead'>('connecting');
	let searchOpen = $state(false);
	let searchQ = $state('');
	let prompt = $state<PromptFrame | null>(null);
	const output = new OscOutputProcessor();
	let nativeMouseTracking: (() => boolean) | null = null;
	let forceSelectGesture = false;
	let domMirrorStop: (() => void) | null = null;
	let searchHit: SearchHit | null = null;
	let hitBoxes: { left: number; top: number; width: number; height: number }[] = $state([]);

	// Custom scroll thumb — ghostty's built-in canvas scrollbar is suppressed
	// because this overlay already owns the touch-friendly terminal chrome.
	let vshow = $state(false);
	let vtop = $state(0);
	let vheight = $state(0);
	// Scrollback line cap handed to the Terminal — the viewport restore
	// needs it to know when buffer length stops reflecting new output.
	let scrollbackCap = 2000;
	// At-cap detection for the viewport restore is self-calibrating: the
	// WASM page pool evicts a page of rows at a time once the byte budget
	// is exhausted, so the retained length sawtooths within one page of the
	// true cap rather than sitting at it. The static line estimate can't
	// detect this — eviction starts well below it (the byte cost of a row
	// scales with cols), so a static comparison never fires. Track the
	// observed maximum length and the largest single-write drop (one
	// eviction burst); the buffer is at cap when the length sits within
	// one drop of the maximum. False positives while the buffer is still
	// filling are harmless: positive growth always takes precedence over
	// the LF estimate in restoredViewportY.
	let maxSbSeen = 0;
	let maxSbDrop = 0;
	// Checkpoint repair (§15): an output_loss barrier means the screen is
	// replaced at the frontier — reset erases pre-frontier state
	// synchronously, and bytes arriving while the snapshot fetch is in
	// flight must queue rather than paint under the incoming grid. The
	// generation counter discards stale fetch completions when a second
	// barrier supersedes the first.
	let repairQueue: [Uint8Array, boolean][] | null = null;
	let repairGen = 0;

	function sbAtCap(sbBefore: number) {
		return sbBefore > 0 && sbBefore >= maxSbSeen - maxSbDrop - 2;
	}

	function scrollbackLength() {
		if (!term) return 0;
		return Math.max(0, term.buffer.active.length - term.rows);
	}

	// ghostty's viewportY is distance scrolled back from the bottom, not
	// xterm's absolute top row. Convert once here; the thumb and search both
	// think in absolute buffer rows.
	function topLine() {
		return Math.max(0, scrollbackLength() - Math.floor(term?.getViewportY() ?? 0));
	}

	function scrollToTopLine(line: number) {
		const sb = scrollbackLength();
		const top = Math.max(0, Math.min(sb, Math.floor(line)));
		term?.scrollToLine(Math.max(0, sb - top));
	}

	function updateThumb() {
		if (!term || !el) return;
		const total = term.buffer.active.length;
		const vis = term.rows;
		if (total <= vis) {
			vshow = false;
			return;
		}
		const track = el.clientHeight;
		if (!track) return;
		const h = Math.max(24, (track * vis) / total);
		const frac = topLine() / Math.max(1, total - vis);
		vheight = h;
		vtop = Math.min(track - h, Math.max(0, frac * (track - h)));
		vshow = true;
		positionSearchHit();
	}

	function vPointerDown(e: PointerEvent) {
		const track = e.currentTarget as HTMLElement;
		e.preventDefault();
		e.stopPropagation();
		try {
			track.setPointerCapture(e.pointerId);
		} catch {
			// synthetic/stale pointer — capture is a nicety, not a requirement
		}
		const jump = (ev: PointerEvent) => {
			const r = track.getBoundingClientRect();
			if (!term) return;
			const total = term.buffer.active.length;
			const frac = Math.min(1, Math.max(0, (ev.clientY - r.top - vheight / 2) / Math.max(1, r.height - vheight)));
			scrollToTopLine(frac * Math.max(0, total - term.rows));
			updateThumb();
		};
		jump(e);
		const move = (ev: PointerEvent) => jump(ev);
		const end = () => {
			track.removeEventListener('pointermove', move);
			track.removeEventListener('pointerup', end);
			track.removeEventListener('pointercancel', end);
		};
		track.addEventListener('pointermove', move);
		track.addEventListener('pointerup', end);
		track.addEventListener('pointercancel', end);
	}

	onMount(() => {
		let cancelled = false;
		let ro: ResizeObserver | null = null;

		// unicode-range fonts are lazy, and canvas fillText does not
		// trigger their load — the fallback webfont would never download
		// and braille/box glyphs would paint as tofu forever. Worse, the
		// first paint races the fetch: replayed scrollback renders before
		// the font arrives and canvas never repaints on font load, which
		// is why tofu appeared on first open but not after reload (warm
		// cache won the race). Await the load before opening the terminal;
		// it runs parallel with the ghostty chunk fetch, so it costs no
		// added latency, and the timeout keeps a missing font from ever
		// blocking the terminal.
		const fallbackFont = document.fonts
			? Promise.race([
					document.fonts.load('16px "Terminu Fallback Mono"', '\u280b\u2800\u250c\u2500\u2588'),
					new Promise((r) => setTimeout(r, 2000))
				]).catch(() => {})
			: Promise.resolve();

		void (async () => {
			// §02: the renderer cap derives from TU_SESSION_BUFFER_KB — the
			// same knob the server ring enforces. Upstream #140: ghostty's
			// scrollback option is documented as lines but the WASM page
			// pool interprets it as BYTES — pages are 64KB holding ~80 rows
			// at 120 cols (~0.8KB/line), so the line estimate converts at
			// ~1KB/line into a page budget. scrollbackCap stays the line
			// estimate for the at-cap viewport-restore heuristic below.
			const version = fetch('/api/system/version', { credentials: 'same-origin' })
				.then((r) => (r.ok ? r.json() : null))
				.then((b) => (typeof b?.data?.session_buffer_kb === 'number' ? b.data.session_buffer_kb : 0))
				.catch(() => 0);
			const [ghosttyWeb, kb] = await Promise.all([loadGhostty(), version, fallbackFont]);
			if (cancelled) return;
			const { ghostty, Terminal, FitAddon } = ghosttyWeb;

			scrollbackCap = kb > 0 ? Math.max(500, Math.ceil((kb * 1024) / 64)) : 2000;
			term = new Terminal({
				ghostty,
				fontFamily: 'ui-monospace, "JetBrains Mono", Menlo, monospace, "Terminu Fallback Mono"',
				fontSize: 14,
				cursorBlink: true,
				scrollback:
					kb > 0 ? Math.min(16 * 1024 * 1024, Math.max(2 * 1024 * 1024, scrollbackCap * 1024)) : 8 * 1024 * 1024,
				// the prior renderer scrolled discontinuously; instant positioning also keeps
				// the custom thumb and selection math exact on touch drags.
				smoothScrollDuration: 0,
				theme: {
					background: '#0a0e14',
					foreground: '#e6e6e6',
					cursor: '#4cc9f0',
					selectionBackground: '#264f78'
				}
			});
			fit = new FitAddon();
			term.loadAddon(fit);
			// Disable the canvas scrollbar's invisible hit strip before open
			// captures the method reference. Rendering is suppressed separately
			// below; Terminu's wider touch overlay owns this edge.
			(term as unknown as { handleMouseDown?: (e: MouseEvent) => void }).handleMouseDown = () => {};
			// ghostty makes the container contenteditable for browser IME.
			// Terminu deliberately routes touch typing through InputLine instead;
			// on hoverless devices that attribute would steal/open the OS keyboard
			// on every terminal tap. Desktop IME keeps the native path.
			const touchPrimary = matchMedia('(hover: none)').matches;
			if (touchPrimary) el.focus = () => {};
			// ghostty's keyboard path drops the ESC prefix for Alt+<printable>
			// (upstream #203) and never copies on Ctrl+Shift+C (#204). Reclaim
			// both here — registered before open() so it precedes ghostty's own
			// keydown listener on this element even when el is the event target.
			// ASCII printables under Alt are Meta — readline, emacs and tmux
			// bindings depend on the prefix. Non-ASCII keys pass through so
			// macOS Option glyphs (π, å…) and AltGr output still type; ctrl is
			// excluded so AltGr never reads as Meta.
			el.addEventListener(
				'keydown',
				(e) => {
					if (
						e.altKey &&
						!e.ctrlKey &&
						!e.metaKey &&
						!e.isComposing &&
						e.key.length === 1 &&
						e.key.charCodeAt(0) < 128
					) {
						e.preventDefault();
						e.stopImmediatePropagation();
						client?.send('\x1b' + e.key);
						return;
					}
					if (e.ctrlKey && e.shiftKey && e.key === 'C' && term?.hasSelection()) {
						e.preventDefault();
						e.stopImmediatePropagation();
						const t = term.getSelection();
						if (t) {
							void navigator.clipboard
								?.writeText(t)
								.then(() => toast('copied to clipboard'))
								.catch(() => {});
						}
					}
				},
				true
			);
			const useOwnedRenderer = new URLSearchParams(location.search).get('renderer') === 'owned';
			if (useOwnedRenderer) {
				(term as unknown as { startRenderLoop?: () => void }).startRenderLoop = () => {};
			}
			term.open(el);
			if (touchPrimary) {
				el.setAttribute('contenteditable', 'false');
				// ghostty's hidden helper textarea is focused unconditionally
				// by its canvas touchend/mousedown listeners — preventDefault
				// on touchstart does not stop real touchend listeners. On
				// touch devices InputLine owns the OS keyboard, so the helper
				// must never take focus: neutralize it and tag it so
				// InputLine's deliberate-focus detection ignores it too.
				for (const ta of el.querySelectorAll('textarea')) {
					ta.classList.add('ghostty-helper-textarea');
					ta.focus = () => {};
				}
			}

			// Terminu's select gesture is the mode-aware escape hatch. ghostty's
			// input handler otherwise reports mouse input even during the
			// synthetic force-select stream, so make mouse-tracking visibility
			// conditional on no selection episode being armed/active.
			if (term.wasmTerm) {
				const wasm = term.wasmTerm as unknown as { hasMouseTracking: () => boolean };
				const native = wasm.hasMouseTracking.bind(term.wasmTerm);
				nativeMouseTracking = native;
				wasm.hasMouseTracking = () => native() && !forceSelectActive();
			}

			// The canvas renderer's own scrollbar is chrome we replace below.
			// showScrollbar is private upstream API, but contained here at the
			// documented TerminalSurface swap boundary.
			const chrome = term as unknown as { showScrollbar?: () => void; scrollbarOpacity?: number };
			chrome.showScrollbar = () => {};
			chrome.scrollbarOpacity = 0;

			// Experimental owned renderer: keep ghostty's terminal/input/metrics
			// machinery temporarily, but paint through Terminu's canvas renderer.
			// Query-gated until the input/selection boundary is also owned.
			if (useOwnedRenderer) {
				const canvas = el.querySelector('canvas') as HTMLCanvasElement | null;
				if (canvas && term.renderer) {
					term.renderer.render = () => {};
					const owned = new OwnedCanvasRenderer(canvas, {
						fontSize: 14,
						fontFamily: 'ui-monospace, "JetBrains Mono", Menlo, monospace, "Terminu Fallback Mono"',
						background: '#0a0e14',
						foreground: '#e6e6e6',
						cursor: '#4cc9f0',
						cursorBlink: true,
						selectionBackground: '#264f78',
						selectionForeground: '#1e1e1e'
					});
					owned.resize(term.cols, term.rows);
					const wt = term.wasmTerm!;
					const model = {
						get cols() { return term.cols; },
						get rows() { return term.rows; },
						getCursor: () => wt.getCursor(),
						getDimensions: () => wt.getDimensions(),
						getLine: (row: number) => wt.getLine(row),
						getScrollbackLine: (offset: number) => term.getScrollbackLine(offset),
						getScrollbackLength: () => wt.getScrollbackLength(),
						getViewportY: () => term.getViewportY(),
						getGraphemeString: (row: number, col: number) => wt.getGraphemeString(row, col),
						getScrollbackGraphemeString: (offset: number, col: number) => wt.getScrollbackGraphemeString(offset, col),
						getSelection: () =>
							(
								term as unknown as {
									selectionManager?: {
										getSelectionCoords?: () => {
											startCol: number;
											startRow: number;
											endCol: number;
											endRow: number;
										} | null;
									};
								}
							).selectionManager?.getSelectionCoords?.() ?? null,
						needsFullRedraw: () => wt.needsFullRedraw(),
						isRowDirty: (row: number) => wt.isRowDirty(row),
						clearDirty: () => wt.clearDirty()
					};
					let frame = 0;
					const loop = () => {
						owned.render(model, false);
						frame = requestAnimationFrame(loop);
					};
					loop();
					domMirrorStop = () => cancelAnimationFrame(frame);
				}
			}

			// ghostty's capture-phase wheel handler stops propagation before its
			// mouse-tracking input handler can report wheel events. Restore the
			// terminal contract here: a TUI owning the mouse gets SGR/X10 wheel
			// reports; otherwise ghostty's normal scrollback behavior continues.
			term.attachCustomWheelEventHandler((e) => {
				if (!tuiMouse()) return false;
				const cell = mouseCell(e);
				if (!cell) return false;
				client?.send(encodeMouseData(e.deltaY < 0 ? 64 : 65, cell.col, cell.row, false, e));
				return true;
			});

			// Physical keys and key-bar bytes share one input path. Key-bar and
			// InputLine injection intentionally bypass this emitter entirely.
			// The gate drops terminal-generated answers during ring replay —
			// see suppressResponses in the data handler below.
			term.onData((d) => {
				if (!suppressResponses) send(d);
			});
			term.onScroll(() => updateThumb());

			// writeOutput is the one byte-write path — direct data events and
			// the post-repair flush share it so viewport/OSC discipline is
			// identical regardless of when the bytes arrived.
			const writeOutput = (p: Uint8Array, live: boolean) => {
					const processed = output.process(p);
					// OSC52 clipboard writes are external side effects, exactly
					// like the terminal-query responses suppressed below: replay
					// reconstructs the grid but must not re-fire them — a resync
					// would otherwise overwrite the user's current clipboard
					// with a stale copy from deep in the ring. Trade-off: a copy
					// emitted while no client was attached is never delivered.
					if (live) {
						for (const text of processed.copies) {
							void navigator.clipboard
								?.writeText(text)
								.then(() => {
									window.dispatchEvent(new CustomEvent('clipboard.copy', { detail: { source: 'osc52' } }));
									toast('copied to clipboard');
								})
								.catch(() => {});
						}
					}
					if (processed.data.length) {
						// ghostty snaps the viewport to bottom on every write;
						// xterm keeps a scrollback-reading viewport anchored.
						// Snapshot, write, restore — the in-write snap never
						// reaches a render frame.
						const vy = term.getViewportY();
						const sb = scrollbackLength();
						// A replayed query (DSR/DA/CPR from the ring) regenerates
						// an answer the shell stopped waiting for long ago —
						// forwarding it writes unsolicited bytes onto the PTY
						// which echo as garbage at the prompt. Live queries are
						// the only ones still expecting a reply.
						suppressResponses = !live;
						try {
							term.write(processed.data);
						} finally {
							suppressResponses = false;
						}
						const sbAfter = scrollbackLength();
						// Feed the at-cap calibration: peaks raise the observed
						// maximum, eviction bursts (a page of rows dropped in
						// one write) widen the band. Drops larger than any
						// plausible page are deliberate scrollback clears
						// (ED3) — recalibrate rather than let them stretch
						// the band permanently.
						if (sbAfter > maxSbSeen) maxSbSeen = sbAfter;
						const drop = sb - sbAfter;
						if (drop > maxSbDrop) {
							if (drop > 2048) {
								maxSbSeen = sbAfter;
								maxSbDrop = 0;
							} else {
								maxSbDrop = drop;
							}
						}
						if (vy > 0) {
							const target = restoredViewportY(
								vy,
								sb,
								sbAfter,
								estimateRowsAdded(processed.data, term.cols),
								sbAtCap(sb)
							);
							if (target !== term.getViewportY()) term.scrollToLine(target);
						}
					}
					updateThumb();
			};

			// repairScreen performs the asynchronous half of checkpoint
			// repair: the reset already happened synchronously at the
			// barrier; this fetches+renders the snapshot grid or paints the
			// explicit unknown screen, then flushes the queued post-frontier
			// bytes in order. A superseding barrier (generation change)
			// discards the completion — its content is pre-frontier history
			// for the newer frontier.
			const repairScreen = async (gen: number, snapshotID: string | null, sessionID: string) => {
				const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
				let gridBytes: Uint8Array | null = null;
				if (snapshotID) {
					// bounded retry: on the loss path the snapshot binary can
					// still be in flight behind rehydrated bytes when the
					// barrier arrives — a 404 there means "not yet", not
					// "never". The route's honest negatives stay negative.
					for (let attempt = 0; attempt < 6 && !gridBytes; attempt++) {
						try {
							const r = await fetch(`/api/sessions/${sessionID}/snapshots/${snapshotID}`, {
								credentials: 'same-origin'
							});
							if (r.ok) {
								gridBytes = synthesizeGrid(decodeGrid(await r.arrayBuffer()));
								break;
							}
						} catch {
							/* decode/transport failure — one negative fact, retried below */
						}
						await sleep(200 * (attempt + 1));
					}
				}
				if (gen !== repairGen || cancelled) return;
				if (gridBytes) {
					term.write(gridBytes);
				} else {
					term.write(
						'\x1b[2m[screen state unknown across this discontinuity — no snapshot survives; post-frontier output continues below]\x1b[0m\r\n'
					);
				}
				const q = repairQueue ?? [];
				repairQueue = null;
				for (const [qp, qlive] of q) writeOutput(qp, qlive);
			};

			client = new SessionClient(sessionId, {
				data: (p, live) => {
					// during repair the snapshot grid is still incoming —
					// post-frontier bytes queue rather than paint underneath it
					if (repairQueue !== null) {
						repairQueue.push([p, live]);
						return;
					}
					writeOutput(p, live);
				},
				open: () => {
					status = 'live';
					sendResize();
				},
				eof: (code) => {
					status = 'dead';
					dead = true;
					prompt = null; // no card over an exited session
					onpromptclear?.();
					term.write(
						code === null
							? '\r\n\x1b[2m[process ended — close or restart from the session list]\x1b[0m\r\n'
							: `\r\n\x1b[2m[process exited ${code}] — close or restart from the session list\x1b[0m\r\n`
					);
				},
				error: (code, msg) => {
					if (code === 'resync_overflow') {
						// Bytes the client never saw were evicted from the ring —
						// the screen state they produced is unrecoverable, and
						// appending the snapshot to it renders a garbled hybrid
						// (duplicated shell text, cursor-addressed TUIs painting
						// onto the wrong grid). Reconstruct consistently instead:
						// clear to a clean state and let the snapshot rebuild
						// from there. The marker sits at the discontinuity so the
						// gap in the output is visible rather than silent.
						// Trade-off: pre-gap client scrollback is dropped — it
						// was already disconnected from the present by the lost
						// window, and keeping it would pretend continuity that
						// does not exist.
						output.reset();
						maxSbSeen = 0;
						maxSbDrop = 0;
						term.write(
							'\x1b[3J\x1b[2J\x1b[H\x1b[2m[output window exceeded — history above the lost window dropped, resynced]\x1b[0m\r\n'
						);
					} else {
						toast(`${code}: ${msg}`);
					}
				},
				close: () => {
					if (status !== 'dead') status = 'reconnecting';
				},
				// Ref: .teos/sections/05-agent-session-management.md — prompt
				// card (read-only per ADR-007; answers happen in the terminal).
				// Low-confidence waits get no visual at all.
				prompt: (p) => {
					prompt = p;
					onprompt?.(p);
				},
				promptClear: () => {
					prompt = null;
					onpromptclear?.();
				},
				// Ref: .teos/conventions/websocket-message-catalog.md — the
				// node advisory plane. These are display-only notices: loss
				// markers make the discontinuity visible rather than silent,
				// input advisories tell the operator to retype — the client
				// never replays keystrokes automatically (§15).
				outputLoss: (m) => {
					// Ref: .teos/conventions/websocket-message-catalog.md — at a
					// loss/checkpoint barrier the client renders the snapshot
					// grid as a current-screen replacement, or an explicit
					// unknown/reset screen when no snapshot exists — never a
					// guessed continuous byte history. The reset is synchronous
					// (pre-frontier content is invalid the moment the barrier
					// arrives); the grid render is the async repair above.
					const span =
						m.lost_from != null && m.lost_to != null
							? `${m.lost_to - m.lost_from} bytes`
							: 'an unknown amount';
					output.reset();
					maxSbSeen = 0;
					maxSbDrop = 0;
					// queued bytes from a superseded repair are pre-frontier
					// history for the new frontier — discard, never flush
					repairQueue = [];
					repairGen++;
					const gen = repairGen;
					term.write('\x1b[3J\x1b[2J\x1b[H');
					toast(
						m.snapshot_id
							? `output discontinuity — ${span} lost across a node transport boundary; screen repaired from snapshot`
							: `output discontinuity — ${span} lost across a node transport boundary${m.snapshot_error ? ` (${m.snapshot_error})` : ''}`
					);
					void repairScreen(gen, m.snapshot_id ?? null, sessionId);
				},
				inputGap: (m) => {
					// max_uncertain counts input FRAMES, not keystrokes — one
					// frame can carry a whole paste. The honest unit is the
					// catalog's; the paste hint keeps the count legible.
					toast(
						`input uncertain: up to ${m.max_uncertain} input frame${m.max_uncertain === 1 ? '' : 's'} may not have reached the shell after reconnect (one frame can carry a whole paste) — check the line and retype`
					);
				},
				inputBackpressured: (m) => {
					// the frame carries no count — only the class. Neither
					// class means the bytes applied; the honest text is the
					// class-specific truth, never an invented number.
					toast(
						m.reason_class === 'window_full'
							? 'input not accepted: too much unacknowledged input in flight — check the line and retype anything missing'
							: 'input not accepted: the node is unreachable and keystrokes are never queued — check the line and retype'
					);
				}
			});
			// Fit BEFORE connecting: the replay stream must arrive at the
			// final geometry. Connecting first writes scrollback at the
			// default size and reflows it mid-stream when the fit lands —
			// the resize-with-content path corrupts painted rows upstream
			// (overlapping glyphs, garbage cells) on exactly the mobile
			// first-open sequence. client.resize dedups to a no-op when the
			// post-connect fit confirms the same geometry.
			sendResize();
			client.connect();

			armTouchLayer();
			sendResize();
			// The active effect commonly runs before the asynchronous WASM
			// initialization completes, and removing the spawn menu can also
			// move focus back to body. Reassert focus after first layout.
			if (active) requestAnimationFrame(() => focus());

			ro = new ResizeObserver(() => sendResize());
			ro.observe(el);
		})().catch(() => {
			if (!cancelled) {
				status = 'dead';
				dead = true;
				toast('terminal engine failed to load');
			}
		});

		return () => {
			cancelled = true;
			ro?.disconnect();
		};
	});

	onDestroy(() => {
		domMirrorStop?.();
		cancelLp();
		client?.detach();
		if (term) {
			try {
				term.write(GHOSTTY_DISPOSE_CLEANUP);
			} catch {
				/* disposal must never fail because cleanup could not be written */
			}
			term.dispose();
		}
		// An armed select episode is scoped to this pane's lifetime —
		// never let it leak into whatever mounts next.
		if (get(touchMode) === 'select') touchMode.set('mouse');
	});

	// --- touch layer (§02/§11): the pointer contract on mobile ---
	// default + TUI holding the mouse: taps/long-press/contextmenu
	//   re-dispatch real button reports the TUI understands.
	// select armed (ctx-menu "select" or a sticky-Shift keybar tap):
	//   the pointer stream drives a synthetic mousedown/mousemove/mouseup
	//   sequence — compat mouse events can't be trusted on touch because
	//   the scroll claim suppresses them mid-drag. Inside a TUI the fake
	//   events carry shiftKey → ghostty's selection path; in a plain
	//   shell they don't (the plain-click path anchors the highlight).
	//   Synthesis only starts once the finger moves past the tap
	//   threshold — a tap or long-press stays a no-op so an existing
	//   highlight survives to the copy step. Shift-arm is per-gesture;
	//   menu-armed 'select' holds until a menu action or "cancel
	//   select" ends the episode.
	const LP_MS = 450;
	const LP_MOVE = 12;
	let lpTimer: ReturnType<typeof setTimeout> | undefined;
	let lpPt: { x: number; y: number } | null = null;
	let lpAt = 0;
	let lastGesture = 0;
	// touchSel: this gesture is an armed select — drive the synthetic
	// sequence on moves. selDown keeps the press point for the anchor;
	// selLive flips when synthesis actually began (past LP_MOVE).
	let touchSel = false;
	let selDown: { x: number; y: number } | null = null;
	let selLive = false;
	let lastAutoCopy = '';
	// The armed-select path exists for touch — a mouse already has
	// Shift+drag. Gate the menu item on a real touch capability.
	const canTouch =
		navigator.maxTouchPoints > 0 || matchMedia('(pointer: coarse)').matches;

	function fireSelMouse(type: 'mousedown' | 'mousemove' | 'mouseup', x: number, y: number) {
		const scr = el.querySelector('canvas') ?? el;
		// Edge dead-zone: xterm auto-scrolls whenever the pointer sits
		// outside the canvas — even 1px — and snaps the selection to
		// full line width. On touch that's where precise edge-row
		// selection dies. Report the finger as pinned to the edge for
		// one row-height outside the bounds; past that, the real offset
		// carries through and edge-scroll engages normally.
		if (type !== 'mouseup' && term) {
			const r = scr.getBoundingClientRect();
			const dead = r.height / Math.max(1, term.rows);
			if (y > r.bottom && y <= r.bottom + dead) y = r.bottom;
			else if (y < r.top && y >= r.top - dead) y = r.top;
		}
		const ev = new MouseEvent(type, {
			bubbles: true,
			cancelable: true,
			// shift = xterm's force-select escape — only needed (and only
			// correct) while a TUI owns the mouse; in a plain shell the
			// unmodified press anchors natively.
			shiftKey: tuiMouse(),
			button: 0,
			buttons: type === 'mouseup' ? 0 : 1,
			// the selection service only anchors on detail === 1
			detail: type === 'mousedown' ? 1 : 0,
			clientX: x,
			clientY: y
		});
		(ev as unknown as { __tsynth: boolean }).__tsynth = true;
		scr.dispatchEvent(ev);
	}

	const tuiMouse = () => nativeMouseTracking?.() ?? false;

	function forceSelectActive() {
		return (
			get(touchMode) === 'select' ||
			get(kbdMods).shift ||
			forceSelectGesture ||
			touchSel ||
			selLive
		);
	}

	// InputHandler reports mouse positions in 1-based terminal cells using
	// the canvas origin and current font metrics.
	function mouseCell(e: MouseEvent) {
		const canvas = el.querySelector('canvas');
		const metrics = term?.renderer?.getMetrics();
		if (!canvas || !metrics) return null;
		const r = canvas.getBoundingClientRect();
		return {
			col: Math.max(1, Math.floor((e.clientX - r.left) / metrics.width) + 1),
			row: Math.max(1, Math.floor((e.clientY - r.top) / metrics.height) + 1)
		};
	}

	function encodeMouseData(button: number, col: number, row: number, release: boolean, e: MouseEvent | WheelEvent) {
		let mods = 0;
		if (e.shiftKey) mods |= 4;
		if (e.altKey || e.metaKey) mods |= 8;
		if (e.ctrlKey) mods |= 16;
		if (term?.getMode(1006, false) ?? true) {
			return `\x1b[<${button + mods};${col};${row}${release ? 'm' : 'M'}`;
		}
		const b = Math.min(255, button + mods + 32);
		return `\x1b[M${String.fromCharCode(b)}${String.fromCharCode(Math.min(col + 32, 255))}${String.fromCharCode(Math.min(row + 32, 255))}`;
	}

	// ghostty's SelectionManager does not implement xterm's mouse-reporting
	// ownership rule: without intervention every TUI drag also highlights.
	// In mouse-reporting mode, stop the real event before the canvas sees it
	// and redispatch a marked copy at the container, where ghostty's input
	// handler still receives it but the canvas selection path does not.
	function retargetMouseEvent(e: MouseEvent) {
		if (!tuiMouse() || forceSelectActive()) return false;
		if ((e as unknown as { __tuimouse?: boolean }).__tuimouse) return false;
		e.preventDefault();
		e.stopPropagation();
		if (e.type === 'mousedown') term?.focus();
		const ev = new MouseEvent(e.type, {
			bubbles: true,
			cancelable: true,
			button: e.button,
			buttons: e.buttons,
			detail: e.detail,
			clientX: e.clientX,
			clientY: e.clientY,
			screenX: e.screenX,
			screenY: e.screenY,
			ctrlKey: e.ctrlKey,
			shiftKey: e.shiftKey,
			altKey: e.altKey,
			metaKey: e.metaKey
		});
		(ev as unknown as { __tuimouse: boolean }).__tuimouse = true;
		el.dispatchEvent(ev);
		return true;
	}

	function cancelLp() {
		if (lpTimer) clearTimeout(lpTimer);
		lpTimer = undefined;
		lpPt = null;
	}

	function rightClickAt(x: number, y: number) {
		const t = (document.elementFromPoint(x, y) ?? el) as Element;
		for (const type of ['mousedown', 'mouseup']) {
			const ev = new MouseEvent(type, {
				bubbles: true,
				cancelable: true,
				button: 2,
				clientX: x,
				clientY: y
			});
			(ev as unknown as { __tsynth: boolean }).__tsynth = true;
			t.dispatchEvent(ev);
		}
		lastGesture = Date.now();
	}

	// Map a viewport Y to a VIEWPORT row for selectLines — ghostty's API is
	// viewport-relative (it converts internally); its buffer.viewportY is an
	// xterm-compat stub returning 0, so don't add it back here.
	function rowAt(y: number) {
		const scr = el.querySelector('canvas') ?? el;
		const r = scr.getBoundingClientRect();
		const cell = r.height / Math.max(1, term.rows);
		return Math.min(term.rows - 1, Math.max(0, Math.floor((y - r.top) / cell)));
	}

	function lpFire() {
		const p = lpPt;
		cancelLp();
		if (!p) return;
		lastGesture = Date.now(); // dedupes Android's contextmenu echo
		openCtx(p.x, p.y);
	}

	// Context menu — the system-menu analogue for a canvas terminal.
	// Always the gesture target; "Send right-click" is an item when a
	// TUI holds the mouse, so the app path stays reachable.
	let ctx: { x: number; y: number; row: number; sel: string; tui: boolean } | null =
		$state(null);

	function openCtx(x: number, y: number) {
		ctx = {
			x: Math.min(x, innerWidth - 196),
			y: Math.min(y, innerHeight - 240),
			row: rowAt(y),
			sel: term.hasSelection() ? term.getSelection() : '',
			tui: get(touchMode) === 'mouse' && tuiMouse()
		};
	}

	// Any ctx action completes the interaction — an armed 'select'
	// episode ends with it. ctxSelect is the one item that manages the
	// arming itself (toggle), so it skips this.
	function endCtx() {
		ctx = null;
		touchMode.set('mouse');
	}

	function ctxCopy() {
		if (ctx?.sel) void navigator.clipboard?.writeText(ctx.sel).catch(() => {});
		endCtx();
	}
	function ctxCopyLine() {
		if (!ctx) return;
		term.selectLines(ctx.row, ctx.row);
		const text = term.getSelection();
		if (text) void navigator.clipboard?.writeText(text).then(() => toast('line copied')).catch(() => {});
		endCtx();
	}
	async function ctxPaste() {
		endCtx();
		try {
			const t = await navigator.clipboard.readText();
			if (t) pasteText(t);
		} catch {
			/* clipboard perm denied */
		}
	}
	function ctxSelectAll() {
		endCtx();
		// ghostty's document click handler clears the selection on any
		// click outside the canvas — this very click counts. Defer past
		// the dispatch so the selection survives.
		setTimeout(() => term?.selectAll(), 0);
	}
	function ctxRightClick() {
		if (ctx) rightClickAt(ctx.x, ctx.y);
		endCtx();
	}
	// Armed select: the next drag force-highlights (synthesized mouse
	// stream) even while a TUI owns the mouse. The arm has to survive
	// to the copy step — a plain press would clobber the highlight —
	// so it holds until a menu action or this same item cancels it.
	function ctxSelect() {
		const armed = get(touchMode) === 'select';
		ctx = null;
		if (armed) {
			touchMode.set('mouse');
		} else {
			touchMode.set('select');
			toast('select armed — drag to highlight; long-press to cancel');
		}
	}

	// Short tap: a TUI holding the mouse owns the click (xterm's native
	// touch path already reported it). A selection gesture — armed
	// select or armed Shift — is never an input request either: taps
	// stay no-ops so they can't clobber a highlight, only drags
	// synthesize. Otherwise the tap asks for the input line — the
	// surface is the on-ramp to typing.
	function tap() {
		if (gestureSel || tuiMouse()) return;
		onrequestinput?.();
	}

	// Pull-to-refresh inside the terminal: armed only when the viewport
	// already sits at the oldest scrollback line AND no TUI holds the
	// mouse — otherwise the drag keeps its normal job (scroll/TUI
	// wheel). A selection gesture is never a pull.
	let pullStart = -1;
	let pullX = -1;
	let gestureSel = false;
	// ghostty-web has no touch scroller — xterm scrolled its DOM
	// viewport natively, ghostty only listens for wheel/mouse — so the
	// touch layer owns drag-scroll: the gesture offsets the pointerdown
	// viewportY by whole cell rows (drag down = further into scrollback).
	let scrollDrag: { y: number; vy: number } | null = null;
	function cellH() {
		return (
			term?.renderer?.getMetrics()?.height ||
			el.clientHeight / Math.max(1, term?.rows ?? 24)
		);
	}
	function armPull(e: PointerEvent) {
		pullStart = -1;
		if (!onpull && !onpullrelease) return;
		if (e.pointerType !== 'touch') return;
		if (gestureSel) return;
		if (tuiMouse()) return;
		// xterm's viewportY===0 (oldest scrollback line on top) is
		// ghostty's viewportY===scrollbackLength — distance-back hits the
		// cap when the viewport can't scroll further up.
		if (Math.floor(term?.getViewportY() ?? 0) < scrollbackLength()) return;
		pullStart = e.clientY;
		pullX = e.clientX;
	}

	function armTouchLayer() {
		el.addEventListener('pointerdown', (e) => {
			if (e.pointerType !== 'touch') return;
			// Decided here because compat mouse events arrive late —
			// pointerdown precedes the mousedown that consumes an armed
			// Shift, so tap()/armPull can't rely on the store.
			gestureSel = get(touchMode) === 'select' || get(kbdMods).shift;
			if (gestureSel) {
				touchSel = true;
				selDown = { x: e.clientX, y: e.clientY };
				selLive = false;
				// Consume only shift — ctrl/alt keep waiting for a keystroke.
				if (get(kbdMods).shift) kbdMods.update((m) => ({ ...m, shift: false }));
			}
			lpPt = { x: e.clientX, y: e.clientY };
			lpAt = Date.now();
			lpTimer = setTimeout(lpFire, LP_MS);
			armPull(e);
			scrollDrag =
				!gestureSel && !tuiMouse() && pullStart < 0
					? { y: e.clientY, vy: term?.getViewportY() ?? 0 }
					: null;
		});
		// While a select/pull/scroll gesture owns the drag, own it fully:
		// suppressing at touchstart kills the browser's compat-mouse
		// synthesis for the whole sequence — otherwise ghostty's canvas
		// sees a mousedown and anchors a selection that fights the
		// scroll (or micro-selects on a pull, which auto-copies on up).
		// Unarmed taps stay untouched so TUI click reports still flow.
		el.addEventListener(
			'touchstart',
			(e) => {
				if ((touchSel || scrollDrag || pullStart >= 0) && e.cancelable)
					e.preventDefault();
			},
			{ passive: false }
		);
		// Same scroll-claim guard as the shell: while a pull is armed
		// (or a scroll/select drag is running), cancel the browser's
		// claim or the drag dies as pointercancel.
		el.addEventListener(
			'touchmove',
			(e) => {
				if ((pullStart >= 0 || touchSel || scrollDrag) && e.cancelable)
					e.preventDefault();
			},
			{ passive: false }
		);
		el.addEventListener('pointermove', (e) => {
			if (lpPt && Math.hypot(e.clientX - lpPt.x, e.clientY - lpPt.y) > LP_MOVE) cancelLp();
			if (pullStart >= 0) {
				const dy = e.clientY - pullStart;
				const dx = Math.abs(e.clientX - pullX);
				// reversed or horizontal-dominant → select/scroll gesture
				if (dy < -6 || (dx > 12 && dx > Math.abs(dy))) {
					pullStart = -1;
					// The drag didn't become a pull — hand it back to
					// scrolling so the gesture isn't dead until pointerup.
					scrollDrag = { y: e.clientY, vy: term?.getViewportY() ?? 0 };
				} else onpull?.(dy > 0 ? dy : 0);
			}
			if (scrollDrag && pullStart < 0 && e.pointerType === 'touch') {
				const vy = scrollDrag.vy + (e.clientY - scrollDrag.y) / cellH();
				term?.scrollToLine(Math.max(0, Math.min(scrollbackLength(), vy)));
			}
			if (touchSel && selDown && e.pointerType === 'touch') {
				if (!selLive) {
					if (Math.hypot(e.clientX - selDown.x, e.clientY - selDown.y) <= LP_MOVE)
						return;
					// Past the tap threshold — anchor at the press point,
					// then this move becomes the first extension.
					fireSelMouse('mousedown', selDown.x, selDown.y);
					selLive = true;
				}
				fireSelMouse('mousemove', e.clientX, e.clientY);
			}
		});
		// lpPt surviving to pointerup = press shorter than LP_MS with no
		// move (long-press and scroll both clear it first).
		el.addEventListener('pointerup', (e) => {
			// Select-to-copy (§02): a completed highlight copies itself.
			// Guarded on TUI mouse ownership — while an app holds the
			// mouse, drags are input, not selection. Copy only fresh
			// selections so clicking with an existing highlight doesn't
			// spam the clipboard.
			if (!tuiMouse() && term?.hasSelection()) {
				const sel = term.getSelection();
				if (sel && sel !== lastAutoCopy) {
					lastAutoCopy = sel;
					void navigator.clipboard
						?.writeText(sel)
						.then(() => {
							window.dispatchEvent(new CustomEvent('clipboard.copy', { detail: { source: 'select' } }));
						})
						.catch(() => {});
				}
			}
			if (e.pointerType === 'touch' && lpPt && Date.now() - lpAt < LP_MS) tap();
			if (pullStart >= 0) {
				onpullrelease?.(e.clientY - pullStart);
				pullStart = -1;
			}
			if (touchSel) {
				// Only a drag ever synthesized — ghostty still needs the
				// mouseup to drop its document-level drag listeners.
				if (selLive) fireSelMouse('mouseup', e.clientX, e.clientY);
				touchSel = false;
				selLive = false;
				selDown = null;
			}
			scrollDrag = null;
			gestureSel = false;
			forceSelectGesture = false;
			cancelLp();
		});
		el.addEventListener('pointercancel', (e) => {
			if (pullStart >= 0) {
				onpullrelease?.(0);
				pullStart = -1;
			}
			if (touchSel) {
				if (selLive) fireSelMouse('mouseup', e.clientX, e.clientY);
				touchSel = false;
				selLive = false;
				selDown = null;
			}
			scrollDrag = null;
			gestureSel = false;
			forceSelectGesture = false;
			cancelLp();
		});

		el.addEventListener(
			'contextmenu',
			(e) => {
				e.preventDefault();
				e.stopPropagation();
				// Android fires contextmenu for the same long-press lpFire already
				// handled — the window dedupes; desktop right-clicks pass through.
				if (Date.now() - lastGesture < 600) return;
				openCtx(e.clientX, e.clientY);
			},
			true
		);

		// Capture runs before ghostty's canvas listeners. An armed select
		// episode must reach selection without also becoming a mouse report;
		// an unarmed press inside a mouse-tracking TUI is retargeted so only
		// the input handler sees it.
		el.addEventListener(
			'mousedown',
			(e) => {
				if ((e as unknown as { __tuimouse?: boolean }).__tuimouse) return;
				if ((e as unknown as { __tsynth?: boolean }).__tsynth) return;
				// Compat-mouse straggler: a browser that ran touchstart
				// before pointerdown (or suppresses synthesis late) still
				// emits this mousedown mid-gesture. Owned gestures never
				// produce a real click — drop it so the canvas selection
				// path can't anchor.
				if (scrollDrag || pullStart >= 0 || touchSel) {
					e.preventDefault();
					e.stopPropagation();
					return;
				}
				if (e.button !== 0) return;
				const shiftArmed = get(kbdMods).shift;
				// Physical Shift is the desktop escape hatch; keybar Shift and
				// menu-armed select are the touch ones. Only the sticky keybar
				// modifier is consumed here.
				const selectArmed = get(touchMode) === 'select' || shiftArmed || e.shiftKey;
				if (selectArmed) {
					if (shiftArmed) kbdMods.update((m) => ({ ...m, shift: false }));
					forceSelectGesture = true;
					return;
				}
				retargetMouseEvent(e);
			},
			true
		);
		for (const type of ['mousemove', 'mouseup']) {
			el.addEventListener(
				type,
				(e) => {
					if ((e as unknown as { __tuimouse?: boolean }).__tuimouse) return;
					if ((e as unknown as { __tsynth?: boolean }).__tsynth) return;
					if (scrollDrag || pullStart >= 0 || touchSel) {
						e.preventDefault();
						e.stopPropagation();
						return;
					}
					retargetMouseEvent(e as MouseEvent);
				},
				true
			);
		}
	}

	let lastCols = 0;
	function sendResize() {
		try {
			fit?.fit();
			if (canWrite && term?.cols && term?.rows) client?.resize(term.cols, term.rows);
			// Width changes rewrap the buffer and rescale the byte cost of a
			// row — the eviction threshold moves, so the at-cap calibration
			// starts over rather than firing against a stale maximum.
			if (term?.cols && lastCols && term.cols !== lastCols) {
				maxSbSeen = scrollbackLength();
				maxSbDrop = 0;
			}
			if (term?.cols) lastCols = term.cols;
			updateThumb();
		} catch {
			/* hidden pane — fit on next show */
		}
	}

	// Raw input path — no focus steal (the InputLine owns the keyboard).
	export function send(seq: string): boolean {
		if (!canWrite) return false;
		return client?.send(seq) ?? false;
	}

	// The right panel answers through the pane's connection — the
	// declaration and the bytes must travel in order on one wire.
	export function promptAnswer(kind: string, label: string, mode: 'send' | 'insert'): boolean {
		if (!canWrite) return false;
		return client?.promptAnswer(kind, label, mode) ?? false;
	}

	// insertText carries one insert-no-enter invocation through the
	// validate-grant-bytes dance on this pane's own connection (ADR-015).
	export function insertText(payload: string): Promise<import('$lib/ws').InsertResult> {
		if (!canWrite) return Promise.resolve({ outcome: 'denied', reason: 'action_restricted' });
		if (!client) return Promise.resolve({ outcome: 'denied', reason: 'evidence_unavailable' });
		return client.requestInsert(payload);
	}

	// Called by KeyBar — same path as physical input. On touch devices the
	// InputLine owns the OS keyboard: focusing xterm's hidden textarea
	// would blur it and drop the keyboard after every keybar press.
	export function inject(seq: string) {
		client?.send(seq);
		if (!matchMedia('(hover: none)').matches) term?.focus();
	}

	export function pasteText(t: string) {
		// Bracketed paste so CLIs don't execute on newlines — but only when
		// the application actually enabled mode 2004. Sending the markers
		// unconditionally writes them into programs that never opted in
		// (cat, read, REPLs) as literal escape bytes — ghostty's own paste
		// path makes the same mode check.
		const bp =
			(term?.wasmTerm as unknown as { hasBracketedPaste?: () => boolean } | undefined)?.hasBracketedPaste?.() ??
			false;
		client?.send(bp ? `\x1b[200~${t}\x1b[201~` : t);
	}

	export function focus() {
		// On touch the InputLine owns the OS keyboard; focusing ghostty's
		// contenteditable surface would steal it. Desktop panes still take
		// physical keyboard focus when activated.
		if (!matchMedia('(hover: none)').matches) term?.focus();
		sendResize();
	}

	// Drop-and-reattach the session socket — server replays missed
	// frames; also the visible "refresh did something" signal.
	export function resync() {
		client?.resync();
	}

	$effect(() => {
		if (active) focus();
	});

	function positionSearchHit() {
		if (!term || !searchHit || !el) {
			hitBoxes = [];
			return;
		}
		const canvas = el.querySelector('canvas');
		const metrics = term.renderer?.getMetrics();
		if (!canvas || !metrics) {
			hitBoxes = [];
			return;
		}
		const top = topLine();
		const cr = canvas.getBoundingClientRect();
		const hr = el.getBoundingClientRect();
		const boxes = [];
		for (const seg of searchHit.segments) {
			const row = seg.line - top;
			if (row < 0 || row >= term.rows) continue;
			boxes.push({
				left: cr.left - hr.left + seg.column * metrics.width,
				top: cr.top - hr.top + row * metrics.height,
				width: Math.max(metrics.width, seg.width * metrics.width),
				height: metrics.height
			});
		}
		hitBoxes = boxes;
	}

	function clearSearch() {
		searchHit = null;
		hitBoxes = [];
	}

	function doSearch() {
		clearSearch();
		if (!term || !searchQ) return;
		// Incremental behavior preserved by scanning from the currently
		// visible top line every time the query edits, wrapping once around.
		const hit = findNextInBuffer(term.buffer.active, searchQ, topLine());
		if (!hit) return;
		searchHit = hit;
		scrollToTopLine(hit.line - 2);
		updateThumb();
		positionSearchHit();
	}

	// Enter in the search box steps to the next match — the circular scan
	// wraps past the end, so one call cycles like xterm's findNext.
	function searchNext() {
		if (!term || !searchQ) return;
		const hit = searchHit
			? findNextInBuffer(term.buffer.active, searchQ, searchHit.line, searchHit.charAt + 1)
			: findNextInBuffer(term.buffer.active, searchQ, topLine());
		if (!hit) {
			clearSearch();
			return;
		}
		searchHit = hit;
		scrollToTopLine(hit.line - 2);
		updateThumb();
		positionSearchHit();
	}

	let toastMsg = $state('');
	let toastTimer: ReturnType<typeof setTimeout> | null = null;
	// Prompt options act through the same WS input path as the keyboard.
	// The adapter must supply exact bytes; without them there is no safe
	// answer to send. Insert mode strips one trailing carriage return,
	// leaving navigation/text keystrokes in the target line editor while
	// the operator retains the final commit.
	// The card dismisses once the operator acts on it — a tap answers the
	// prompt, so the overlay's job is done. If the answer never lands the
	// terminal itself still shows the prompt; a genuinely new detection
	// re-raises the card through the normal frame path. The store is the
	// shared clear channel so the right panel's card clears in step.
	function dismissPrompt() {
		if (prompt === null) return;
		prompt = null;
		onpromptclear?.();
	}

	// Permission answers are the destructive class — a wrong tap authorizes
	// a tool action, so the first tap only arms the exact option and the
	// second tap inside the window commits (ADR-014 deliberate friction).
	// Anything else — a different option, the expiry — disarms honestly.
	// The arm is scoped to the prompt instance, not just the label:
	// permission options repeat labels across different questions
	// ("Allow" everywhere), and an arm must never survive into a prompt
	// the operator hadn't seen yet when they first tapped.
	let armedKey = $state('');
	let armedPrompt: PromptFrame | null = null;
	let armedTimer: ReturnType<typeof setTimeout> | null = null;
	function arm(o: PromptOption): boolean {
		if (armedPrompt === prompt && armedKey === o.label) {
			armedKey = '';
			armedPrompt = null;
			if (armedTimer) clearTimeout(armedTimer);
			return true; // second tap — commit
		}
		armedKey = o.label;
		armedPrompt = prompt;
		if (armedTimer) clearTimeout(armedTimer);
		armedTimer = setTimeout(() => {
			armedKey = '';
			armedPrompt = null;
		}, 3000);
		toast('tap again to confirm');
		return false;
	}

	function isArmed(o: PromptOption): boolean {
		return armedPrompt === prompt && armedKey === o.label;
	}

	function answerPrompt(o: PromptOption) {
		const mode = get(promptTapMode);
		const bytes = promptOptionBytes(o, mode);
		if (!bytes) {
			toast(o.input && mode === 'insert' ? 'press Enter to confirm' : actuationOff ? 'prompt actions are off (operator setting)' : 'no verified input sequence for this prompt');
			return;
		}
		if (prompt?.kind === 'permission' && !arm(o)) return;
		// Declare before bytes — the catalog ordering contract; both share
		// this connection, so the audit evidence lands first by construction.
		// A closed/reconnecting socket is not a degraded send: the answer
		// went nowhere, the card stays up, and the wording says so.
		if (!client || !client.promptAnswer(prompt?.kind ?? '', o.label, mode) || !send(bytes)) {
			toast('answer not delivered — terminal connection is down');
			return;
		}
		dismissPrompt();
		if (mode === 'insert' && !promptOptionDefersCommit(o)) {
			toast('immediate answer sent');
		} else {
			toast(mode === 'send' ? 'answer sent' : 'answer inserted — press Enter to confirm');
		}
	}

	// A clear that originates outside this pane — the right panel's card
	// answering the same prompt — arrives through the shared store. Only
	// external clears propagate this way; undefined means no prompt was
	// ever published for the session, null means dismissed/cleared.
	$effect(() => {
		if (($prompts[sessionId] ?? undefined) === null && prompt !== null) prompt = null;
	});

	function setPromptTapMode(mode: 'send' | 'insert') {
		promptTapMode.set(mode);
	}

	// Why a card can't act is honest and specific: the operator never
	// opted in (server strips every byte at emission) is a different
	// truth from this adapter simply not knowing a safe sequence.
	let actuationOff = $derived($me !== null && $me.prompt_actions === false);
	// Viewer attach is read-only by §09. The server is the enforcement
	// boundary; this gate keeps honest clients from emitting bytes that would
	// correctly cost the attach, and makes the mode visible instead of
	// discovered by experiment.
	let canWrite = $derived($me !== null && ($me.role === 'admin' || $me.role === 'operator'));

	function toast(m: string) {
		toastMsg = m;
		if (toastTimer) clearTimeout(toastTimer);
		toastTimer = setTimeout(() => (toastMsg = ''), 1800);
	}
</script>

<div
	class="tsurface"
	class:inactive={!active}
	class:select-mode={$touchMode === 'select'}
	class:shiftarmed={$kbdMods.shift}
>
	<div bind:this={el} class="term"></div>

	{#if vshow}
		<!-- svelte-ignore a11y_no_static_element_interactions — scrollbar chrome -->
		<div
			class="vscroll"
			onpointerdown={vPointerDown}
			oncontextmenu={(e) => {
				e.preventDefault();
				e.stopPropagation();
			}}
		>
			<div class="vthumb" style:top="{vtop}px" style:height="{vheight}px"></div>
		</div>
	{/if}

	{#each hitBoxes as box}
		<div
			class="searchhit"
			style:left="{box.left}px"
			style:top="{box.top}px"
			style:width="{box.width}px"
			style:height="{box.height}px"
		></div>
	{/each}

	{#if !canWrite}
		<div class="banner">read-only viewer attach</div>
	{/if}
	{#if status === 'reconnecting'}
		<div class="banner">reconnecting…</div>
	{/if}
	{#if dead}
		<div class="banner dead">exited</div>
	{/if}
	{#if toastMsg}
		<div class="toast">{toastMsg}</div>
	{/if}

	{#if prompt}
		<!-- prompt card — options act through the terminal input path when
		     the adapter supplies exact bytes; tap behavior is operator-set. -->
		<div class="poverlay">
			<div class="ptitle">
				{prompt.title}
				<button class="px" aria-label="dismiss" onclick={dismissPrompt}>✕</button>
			</div>
			<!-- detection honesty, always visible: confidence and pin truth
			     are the operator's evidence for how much to trust the card -->
			{#if $agentStates[sessionId]?.confidence}
				<div class="pmeta">
					{$agentStates[sessionId].confidence} confidence{$agentStates[sessionId].pin_status === 'unverified'
						? ' · unverified pin'
						: ''}
				</div>
			{/if}
			{#if (prompt.options?.length ?? 0) > 0}
				<div class="prow">
					{#each prompt.options as o}
						<button
							class="popt"
							class:def={o.default}
							class:armed={isArmed(o)}
							disabled={!canWrite || !o.input}
							title={!canWrite
								? 'read-only viewer attach'
								: o.input
								? o.hint
									? `input: ${o.hint}`
									: 'answer'
								: actuationOff
									? 'prompt actions are off (operator setting)'
									: 'no verified input sequence for this prompt'}
							onclick={() => answerPrompt(o)}
						>
							{o.label}{#if o.hint}<kbd class="phint">{o.hint}</kbd>{/if}{#if isArmed(o)}<span class="armtag">sure?</span>{/if}
						</button>
					{/each}
				</div>
				<div class="pmode">
					tap:
					<button class:on={$promptTapMode === 'send'} onclick={() => setPromptTapMode('send')}>send</button>
					<button class:on={$promptTapMode === 'insert'} onclick={() => setPromptTapMode('insert')}>insert</button>
				</div>
			{/if}
			<!-- freetext compose (ADR-015 amendment A6): operator-authored
					text through the validated insert invocation — never the adapter-
					curated answer path, never a commit byte. Visible exactly when the
					card is a freetext wait and the operator opted in. -->
			{#if prompt.kind === 'freetext' && canWrite && ($me?.insert_text ?? false)}
				<PromptCompose
					oninsert={(t) => insertText(t)}
					onapplied={() => term?.focus()}
				/>
			{/if}
		</div>
	{/if}

	{#if ctx}
		<!-- svelte-ignore a11y_no_static_element_interactions — backdrop only -->
		<div class="ctxshade" onpointerdown={() => (ctx = null)} oncontextmenu={(e) => e.preventDefault()}></div>
		<div class="ctx" style:left="{ctx.x}px" style:top="{ctx.y}px" role="menu">
			{#if ctx.sel}
				<button class="cx" role="menuitem" onclick={ctxCopy}>copy</button>
			{/if}
			<button class="cx" role="menuitem" onclick={ctxCopyLine}>copy line</button>
			<button class="cx" role="menuitem" onclick={ctxPaste}>paste</button>
			{#if canTouch}
				<button class="cx" role="menuitem" onclick={ctxSelect}
					>{$touchMode === 'select' ? 'cancel select' : 'select'}</button
				>
			{/if}
			<button class="cx" role="menuitem" onclick={ctxSelectAll}>select all</button>
			{#if ctx.tui}
				<button class="cx" role="menuitem" onclick={ctxRightClick}>send right-click</button>
			{/if}
		</div>
	{/if}

	<div class="tools" class:open={searchOpen}>
		<button
			class="tool"
			aria-label="search"
			onclick={() => {
				searchOpen = !searchOpen;
				if (!searchOpen) clearSearch();
			}}>⌕</button
		>
		{#if searchOpen}
			<input
				class="searchbox"
				bind:value={searchQ}
				oninput={doSearch}
				onkeydown={(e) => {
					if (e.key === 'Enter') {
						e.preventDefault();
						searchNext();
					}
				}}
				placeholder="search buffer — ⏎ next"
				autocapitalize="off"
				autocorrect="off"
			/>
		{/if}
	</div>
</div>

<style>
	.tsurface {
		position: relative;
		height: 100%;
		min-height: 0;
		background: #0a0e14;
		overflow: hidden;
	}
	.term {
		position: absolute;
		inset: 0;
		padding: 4px 6px;
		/* Caps the subtree: xterm's canvases carry their own z-indexes and
		   would otherwise stack above the sibling overlays below. */
		z-index: 0;
	}
	.inactive .term {
		opacity: 0.92;
	}
	/* Armed select (menu episode or a sticky-Shift keybar tap): own the
	   gesture outright. preventDefault can't veto a compositor scroll
	   claim — touch-action can, and it must be set before the gesture
	   starts, which is exactly what the armed classes guarantee. */
	.select-mode .term,
	.shiftarmed .term {
		touch-action: none;
	}
	.term :global(canvas) {
		display: block;
	}
	.searchhit {
		position: absolute;
		z-index: 2;
		pointer-events: none;
		background: rgba(76, 201, 240, 0.22);
		outline: 1px solid rgba(76, 201, 240, 0.8);
		border-radius: 2px;
	}
	.vscroll {
		position: absolute;
		top: 0;
		right: 0;
		bottom: 0;
		width: 12px;
		z-index: 4;
		touch-action: none;
	}
	.vthumb {
		position: absolute;
		left: 2px;
		right: 2px;
		border-radius: 4px;
		background: rgba(255, 255, 255, 0.3);
	}
	.vthumb:hover {
		background: rgba(255, 255, 255, 0.45);
	}
	.ctxshade {
		position: fixed;
		inset: 0;
		z-index: 55;
	}
	.ctx {
		position: fixed;
		z-index: 56;
		min-width: 168px;
		background: #11161f;
		border: 1px solid #2b3b55;
		border-radius: 10px;
		padding: 4px;
		box-shadow: 0 8px 28px rgb(0 0 0 / 0.5);
	}
	.cx {
		display: block;
		width: 100%;
		min-height: 40px;
		padding: 8px 14px;
		border: none;
		border-radius: 7px;
		background: none;
		color: #d7e1f0;
		font: 14px ui-monospace, monospace;
		text-align: left;
	}
	.cx:active,
	.cx:hover {
		background: #1e2a3d;
	}
	.banner {
		position: absolute;
		z-index: 1;
		top: 8px;
		right: 8px;
		background: #4a3419;
		color: #ffd479;
		font: 12px/1 ui-monospace, monospace;
		padding: 6px 10px;
		border-radius: 6px;
		pointer-events: none;
	}
	.banner.dead {
		background: #3a1f1f;
		color: #ff8080;
	}
	.toast {
		position: absolute;
		z-index: 1;
		bottom: 12px;
		left: 50%;
		transform: translateX(-50%);
		background: #1f6f43;
		color: #c9f7dd;
		font: 12px/1 ui-monospace, monospace;
		padding: 7px 12px;
		border-radius: 7px;
		pointer-events: none;
	}
	/* §05 prompt card — input-path actionable row above the term (ADR-009) */
	.poverlay {
		position: absolute;
		z-index: 1;
		bottom: 10px;
		left: 50%;
		transform: translateX(-50%);
		max-width: min(92%, 560px);
		background: #131a26f2;
		border: 1px solid #2b3b55;
		border-radius: 10px;
		padding: 10px 12px;
		box-shadow: 0 6px 24px rgba(0, 0, 0, 0.5);
	}
	.ptitle {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 10px;
		color: #cfe0f5;
		font: 13px/1.35 ui-monospace, monospace;
		margin-bottom: 8px;
		white-space: pre-wrap;
	}
	.px {
		flex: none;
		border: 0;
		background: none;
		color: #7a8aa0;
		font-size: 14px;
		min-width: 44px;
		min-height: 44px;
		margin: -8px -4px;
	}
	.prow {
		display: flex;
		gap: 8px;
		flex-wrap: wrap;
	}
	.popt {
		display: inline-flex;
		align-items: center;
		gap: 8px;
		min-height: 32px;
		padding: 0 12px;
		border: 1px solid #33415c;
		border-radius: 8px;
		background: #1b2536;
		color: #dbe7f7;
		font: 13px/1 ui-monospace, monospace;
	}
	.popt.def {
		background: #1f5c8b;
		border-color: #2f7cb3;
	}
	button.popt {
		cursor: pointer;
	}
	button.popt:disabled {
		cursor: default;
		opacity: 0.55;
	}
	.pmeta {
		font-size: 0.62rem;
		opacity: 0.55;
		padding: 0 0.1rem 0.2rem;
	}
	button.popt.armed {
		border-color: #d97706;
		color: #fbbf24;
	}
	.armtag {
		font-size: 0.62rem;
		margin-left: 0.3rem;
		opacity: 0.9;
	}
	button.popt:not(:disabled):hover {
		border-color: #4cc9f0;
	}
	.pmode {
		display: flex;
		align-items: center;
		gap: 6px;
		margin-top: 8px;
		color: #4a5568;
		font: 10px ui-monospace, monospace;
	}
	.pmode button {
		border: 1px solid #33415c;
		border-radius: 5px;
		background: #0d1420;
		color: #9db2ce;
		font: 10px ui-monospace, monospace;
		padding: 3px 7px;
		cursor: pointer;
	}
	.pmode button.on {
		color: #e6f2ff;
		border-color: #2f7cb3;
		background: #1f5c8b;
	}
	.phint {
		font: 10px/1 ui-monospace, monospace;
		color: #9db2ce;
		border: 1px solid #33415c;
		border-bottom-width: 2px;
		border-radius: 4px;
		padding: 2px 5px;
		background: #0d1420;
	}
	.tools {
		position: absolute;
		z-index: 1;
		top: 6px;
		right: 20px; /* clear of the 12px viewport scrollbar */
		display: flex;
		gap: 6px;
		align-items: center;
	}
	/* Desktop: the tools float over scrollback — reveal on hover only.
	   Touch has no hover, so they stay put there. */
	@media (hover: hover) {
		.tools {
			opacity: 0;
			transition: opacity 0.15s;
		}
		.tsurface:hover .tools,
		.tools.open {
			opacity: 1;
		}
	}
	.tool {
		min-width: 44px;
		min-height: 44px;
		border: 0;
		border-radius: 8px;
		background: rgba(28, 36, 48, 0.75);
		color: #9db2ce;
		font-size: 17px;
	}
	.tool:active {
		background: #33415c;
	}
	.searchbox {
		height: 44px;
		width: 44vw;
		max-width: 220px;
		border: 1px solid #33415c;
		border-radius: 8px;
		background: #11161f;
		color: #e6e6e6;
		padding: 0 10px;
		font: 13px ui-monospace, monospace;
	}
	:global(.domrow) {
		overflow: hidden;
	}
</style>
