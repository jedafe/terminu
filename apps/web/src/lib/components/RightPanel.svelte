<!-- Ref: .teos/plans/2026-11-26-side-panels-design.md — right rail:
     armed-session detail + prompt card + rename (session view),
     hosting the session-aware commands view. Prompt cards are input-path actionable per
     ADR-009. -->
<script lang="ts">
	import { onMount } from 'svelte';
	import { get } from 'svelte/store';
	import { agentStates, prompts, refreshSessions, rightView, commandsVersion, promptTapMode, me } from '$lib/stores';
	import { isLive, needsYou, toolBadge, pinUnv, label, fmtAgo, sessionOf } from '$lib/sessionfmt';
	import { api, ApiError } from '$lib/api';
	import CommandPalette from './CommandPalette.svelte';
	import PromptCompose from './PromptCompose.svelte';
	import { promptOptionBytes } from '$lib/prompt-action';
	import type { PromptOption } from '$lib/ws';

	let {
		sessionId,
		onclose,
		onsendinput,
		oninserttext
	}: {
		sessionId: string;
		onclose: () => void;
		onsendinput?: (sessionId: string, input: string, declaration?: { kind: string; label: string; mode: 'send' | 'insert' }) => boolean;
		oninserttext?: (sessionId: string, payload: string) => Promise<{ outcome: 'applied' | 'denied'; context?: string; reason?: string }>;
	} = $props();

	// Permission answers are the destructive class — first tap arms the
	// exact option, the second inside the window commits (ADR-014).
	// The arm is object-identity scoped: session switches and replacement
	// prompt frames never inherit it even when their text is identical.
	let armedLabel = $state('');
	let armedPrompt: import('$lib/ws').PromptFrame | null = null;
	let toastMsg = $state('');
	let toastTimer: ReturnType<typeof setTimeout> | undefined;
	function toast(m: string) {
		toastMsg = m;
		if (toastTimer) clearTimeout(toastTimer);
		toastTimer = setTimeout(() => (toastMsg = ''), 2400);
	}
	let armedTimer: ReturnType<typeof setTimeout> | null = null;
	function arm(o: PromptOption): boolean {
		if (armedPrompt === prm && armedLabel === o.label) {
			armedLabel = '';
			armedPrompt = null;
			if (armedTimer) clearTimeout(armedTimer);
			return true;
		}
		armedLabel = o.label;
		armedPrompt = prm ?? null;
		if (armedTimer) clearTimeout(armedTimer);
		armedTimer = setTimeout(() => {
			armedLabel = '';
			armedPrompt = null;
		}, 3000);
		return false;
	}
	function isArmed(o: PromptOption): boolean {
		return armedPrompt === prm && armedLabel === o.label;
	}

	function answerPrompt(o: PromptOption) {
		const mode = get(promptTapMode);
		const bytes = promptOptionBytes(o, mode);
		if (!bytes) return;
		if (prm?.kind === 'permission' && !arm(o)) return;
		// The declaration rides with the bytes so the parent can order
		// them on the pane's single connection — audit first, input second.
		const delivered = onsendinput?.(sessionId, bytes, { kind: prm?.kind ?? '', label: o.label, mode }) ?? false;
		if (!delivered) {
			// No pane means no input path — the answer went nowhere. The
			// card stays up and the operator hears why; anything less is
			// a silent lie about a permission they never granted.
			toast('answer not delivered — the session terminal input path is not connected');
			return;
		}
		// Answered is answered — the card's job is done. Clearing the
		// shared store also drops the terminal overlay's copy through its
		// clear subscription; a genuinely new detection re-raises both.
		prompts.update((m) => ({ ...m, [sessionId]: null }));
	}

	let sess = $derived(sessionOf(sessionId));
	let agent = $derived($agentStates[sessionId]);
	let prm = $derived($prompts[sessionId]);

	// Prompt fallback — unattached sessions have no live WS feeding
	// the prompts store; the REST view fills the gap once per select.
	let lastPromptFetch = '';
	$effect(() => {
		if (!sessionId || prm !== undefined || lastPromptFetch === sessionId) return;
		lastPromptFetch = sessionId;
		void api
			.agentPrompt(sessionId)
			.then((r) => {
				prompts.update((m) => ({ ...m, [sessionId]: r.prompt ?? null }));
			})
			.catch(() => {});
	});

	// Context-matched commands surface immediately — the fetch on arm
	// (and again on bind or a server set-change) runs the server-side
	// detection, and a command-bearing result flips the panel to the
	// commands view once per session. A manual flip back isn't
	// overridden; sessions with no matched commands keep the session
	// view. A shell's basic commands count — the panel opens on them.
	let lastCtxKey = '',
		flippedFor = '';
	$effect(() => {
		if (!sessionId) return;
		const key = `${sessionId}:${agent?.tool ?? agent?.process ?? ''}:${$commandsVersion[sessionId] ?? 0}`;
		if (lastCtxKey === key) return;
		lastCtxKey = key;
		void api
			.commandContext(sessionId)
			.then((ctx) => {
				if ((ctx?.commands ?? []).length && flippedFor !== sessionId) {
					flippedFor = sessionId;
					rightView.set('commands');
				}
			})
			.catch(() => {});
	});

	// Rename — PATCH {name}; blank restores the auto label.
	let rn = $state(''),
		rnDirty = $state(false),
		rnErr = $state('');
	let lastRnId = '';
	$effect(() => {
		// A different session discards an unsubmitted rename — showing
		// the old session's draft under a new header would lie.
		if (sessionId !== lastRnId) {
			lastRnId = sessionId;
			rnDirty = false;
			rnErr = '';
		}
		if (!rnDirty) rn = sess?.name ?? '';
	});
	async function saveRename() {
		rnErr = '';
		try {
			await api.rename(sessionId, rn.trim());
			rnDirty = false;
			await refreshSessions();
		} catch (e) {
			rnErr = e instanceof ApiError ? e.message : 'rename failed';
		}
	}
	// Light clock for the "waiting Xm" subline — 15s matches the shell's
	// cadence; runs only while the panel is mounted.
	let now = $state(Date.now());
	onMount(() => {
		const t = setInterval(() => (now = Date.now()), 15000);
		return () => clearInterval(t);
	});
</script>

{#if $rightView === 'session'}
	{#if sess}
		<div class="pwrap">
			<div class="rhead">
				<span class="dot" class:live={isLive(sess)} class:needs={needsYou(sess)} class:dead={!isLive(sess)}></span>
				<span class="rname">{label(sess)}</span>
				{#if toolBadge(sess)}<span class="badge">{toolBadge(sess)}</span>{/if}
				{#if pinUnv(sess.id)}<span class="badge unv">unverified</span>{/if}
				<button class="rx" aria-label="close panel" onclick={onclose}>✕</button>
			</div>
			<div class="rename">
				<input class="mt" placeholder="name" bind:value={rn} oninput={() => (rnDirty = true)} />
				<button
					class="cx sm"
					disabled={!rnDirty || rn.trim() === sess.name}
					onclick={() => void saveRename()}>save</button
				>
			</div>
			{#if rnErr}<div class="merr">{rnErr}</div>{/if}

			<div class="dgrid">
				<span>state</span><span>{sess.state}{agent?.confidence ? ` (${agent.confidence})` : ''}</span>
				<span>process</span><span>{agent?.process ?? '—'}</span>
				{#if agent?.tool}<span>tool</span><span>{agent.tool}</span>{/if}
				<span>cwd</span><span class="trunc" title={sess.cwd}>{sess.cwd || '—'}</span>
				<span>size</span><span>{sess.cols}×{sess.rows}</span>
				<span>created</span><span>{fmtAgo(now, sess.created_at)} ago</span>
				{#if sess.ended_at}<span>ended</span><span
						>{fmtAgo(now, sess.ended_at)} ago ({sess.exit_code ?? '?'})</span
					>{/if}
				{#if sess.detached}<span>watch</span><span>unattended</span>{/if}
				<span>id</span><span class="trunc" title={sess.id}>{sess.id}</span>
			</div>

			{#if prm}
				<div class="ghead"><span>prompt</span></div>
				<div class="pcard">
					<div class="ptitle">{prm.title}</div>
					{#if agent?.confidence}
						<div class="pmeta">
							{agent.confidence} confidence{agent.pin_status === 'unverified' ? ' · unverified pin' : ''}
						</div>
					{/if}
					{#if (prm.options?.length ?? 0) > 0}
						<div class="prow">
							{#each prm.options ?? [] as o}
								<button
									class="popt"
									class:def={o.default}
									class:armed={isArmed(o)}
									disabled={!o.input}
									title={o.input
										? o.hint
											? `input: ${o.hint}`
											: 'answer'
										: $me !== null && $me.prompt_actions === false
											? 'prompt actions are off (operator setting)'
											: 'no verified input sequence for this prompt'}
									onclick={() => answerPrompt(o)}
									>{o.label}{#if o.hint}<kbd class="phint">{o.hint}</kbd>{/if}{#if isArmed(o)}<span class="armtag">sure?</span>{/if}</button
								>
							{/each}
						</div>
						<div class="pmode">
							tap:
							<button class:on={$promptTapMode === 'send'} onclick={() => promptTapMode.set('send')}>send</button>
							<button class:on={$promptTapMode === 'insert'} onclick={() => promptTapMode.set('insert')}>insert</button>
						</div>
					{/if}
					<!-- freetext compose (ADR-015 amendment A6) — the operator-
						authored payload class only, through the validated insert
						invocation exactly as the terminal overlay card performs it. -->
					{#if prm.kind === 'freetext' && ($me?.insert_text ?? false) && oninserttext}
						<PromptCompose oninsert={(t) => oninserttext(sessionId, t)} />
					{/if}
				</div>
			{/if}
		</div>
	{:else}
		<div class="pwrap">
			<div class="rhead">
				<span class="rname">no session selected</span>
				<button class="rx" aria-label="close panel" onclick={onclose}>✕</button>
			</div>
			<div class="empty">tap a session in the left panel</div>
		</div>
	{/if}
{:else}
	<CommandPalette sessionId={sessionId} onclose={onclose} {oninserttext} />
{/if}

{#if toastMsg}
	<div class="rptoast">{toastMsg}</div>
{/if}

<style>
	.pwrap {
		flex: 1;
		min-width: 0;
		min-height: 0;
		display: flex;
		flex-direction: column;
		overflow-y: auto;
		overscroll-behavior: contain;
	}
	.rhead {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 12px 14px;
	}
	.rname {
		flex: 1;
		min-width: 0;
		font: 14px ui-monospace, monospace;
		color: #e6f2ff;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.rx {
		border: 0;
		background: transparent;
		color: #4a5568;
		font-size: 13px;
		min-width: 44px;
		min-height: 44px;
		margin: -10px -8px;
	}
	.rx:active {
		color: #ff8080;
	}
	.dot {
		width: 8px;
		height: 8px;
		border-radius: 50%;
		flex-shrink: 0;
	}
	.dot.live {
		background: #3ddc84;
	}
	.dot.needs {
		background: #f0b429;
		box-shadow: 0 0 6px #f0b42980;
	}
	.dot.dead {
		background: #5a3540;
	}
	.badge {
		flex-shrink: 0;
		font: 10px ui-monospace, monospace;
		color: #4cc9f0;
		border: 1px solid #1d3550;
		border-radius: 5px;
		padding: 1px 6px;
		background: #0e1a26;
	}
	.badge.unv {
		color: #d0a24a;
		border-color: #3d3014;
		background: #1a160c;
	}
	.rename {
		display: flex;
		gap: 6px;
		padding: 0 14px 8px;
	}
	.mt {
		flex: 1;
		min-width: 0;
		background: #0d1117;
		border: 1px solid #22304a;
		border-radius: 7px;
		color: #d7e1f0;
		font: 12px ui-monospace, monospace;
		padding: 8px 10px;
		outline: none;
		min-height: 36px;
	}
	.mt:focus {
		border-color: #4cc9f0;
	}
	.cx.sm {
		border: none;
		border-radius: 7px;
		background: none;
		color: #d7e1f0;
		font: 12px ui-monospace, monospace;
		flex: 0 0 auto;
		width: 52px;
	}
	.cx.sm:disabled {
		opacity: 0.4;
	}
	.cx.sm:active {
		background: #1e2a3d;
	}
	.merr {
		font: 11px ui-monospace, monospace;
		color: #ff8080;
		padding: 0 14px 6px;
	}
	.dgrid {
		display: grid;
		grid-template-columns: auto 1fr;
		gap: 4px 12px;
		padding: 8px 14px;
		font: 12px ui-monospace, monospace;
		color: #9db2ce;
	}
	.dgrid > span:nth-child(odd) {
		color: #3d4d68;
	}
	.trunc {
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.ghead {
		display: flex;
		justify-content: space-between;
		align-items: center;
		padding: 8px 14px 4px;
		color: #3d4d68;
		font: 10px ui-monospace, monospace;
		letter-spacing: 0.18em;
	}
	/* prompt card — same look as the in-pane overlay card (ADR-007:
	   read-only; answering happens in the terminal). */
	.pcard {
		margin: 4px 14px 8px;
		background: #131a26f2;
		border: 1px solid #2b3b55;
		border-radius: 10px;
		padding: 10px 12px;
	}
	.ptitle {
		color: #cfe0f5;
		font: 13px/1.35 ui-monospace, monospace;
		margin-bottom: 8px;
		white-space: pre-wrap;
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
	button.popt {
		cursor: pointer;
	}
	button.popt:disabled {
		cursor: default;
		opacity: 0.55;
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
	.rptoast {
		position: fixed;
		bottom: 18px;
		right: 18px;
		z-index: 60;
		background: #1f5c8b;
		color: #e6f2ff;
		border: 1px solid #2f7cb3;
		border-radius: 6px;
		padding: 7px 12px;
		font: 11px ui-monospace, monospace;
		max-width: 320px;
	}
	.empty {
		padding: 24px;
		text-align: center;
		color: #33415c;
		font: 13px ui-monospace, monospace;
	}
</style>
