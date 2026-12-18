<!--
	Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A6 — the freetext
	prompt-card compose affordance. The operator authors free text in the
	card — the context where the answer is needed is exactly where
	composing is most valuable — and the text inserts through the
	validated insert invocation: sanitized, classified, audited, never
	committed. The payload class separation is the discipline: this
	control is for operator-authored text only, and adapter-curated
	option bytes never pass through it.
-->
<script lang="ts">
	import { insertDenialText, type InsertOutcome } from '$lib/insert-text';

	let {
		oninsert,
		onapplied
	}: {
		oninsert: (text: string) => Promise<InsertOutcome>;
		onapplied?: () => void;
	} = $props();

	let text = $state('');
	let busy = $state(false);
	let denial = $state('');

	async function insert() {
		const payload = text;
		if (payload === '' || busy) return;
		busy = true;
		denial = '';
		try {
			const r = await oninsert(payload);
			if (r.outcome === 'applied') {
				// the text now sits editable in the composer — the card's
				// compose box clears because re-inserting the same text
				// would double it, and focus belongs where the bytes are
				text = '';
				onapplied?.();
			} else {
				denial = insertDenialText(r.reason ?? '');
			}
		} catch {
			denial = 'the invocation never reached the session';
		} finally {
			busy = false;
		}
	}

	function keydown(e: KeyboardEvent) {
		// Enter triggers the invocation — it is never part of the
		// payload: the whole feature is that nothing commits early.
		// Mid-IME-composition Enter confirms the candidate instead —
		// firing then would insert the uncomposed text and swallow the
		// composition's own Enter semantics
		if (e.isComposing) return;
		if (e.key === 'Enter') {
			e.preventDefault();
			void insert();
		}
	}
</script>

<div class="compose">
	<input
		type="text"
		class="cinput"
		placeholder="compose an answer…"
		bind:value={text}
		onkeydown={keydown}
		disabled={busy}
		aria-label="compose answer text"
	/>
	<button class="cgo" disabled={busy || text === ''} onclick={insert}>
		{busy ? '…' : 'insert'}
	</button>
</div>
{#if denial}
	<div class="cdeny">{denial}</div>
{/if}

<style>
	.compose {
		display: flex;
		gap: 6px;
		margin-top: 6px;
	}
	.cinput {
		flex: 1;
		min-width: 0;
		background: var(--bg, #101418);
		color: var(--fg, #d7e0ea);
		border: 1px solid var(--border, #2a3542);
		border-radius: 6px;
		padding: 6px 8px;
		font-size: 13px;
		font-family: inherit;
	}
	.cinput:focus {
		outline: 1px solid var(--accent, #58a6ff);
		outline-offset: 0;
	}
	.cgo {
		background: var(--accent, #58a6ff);
		color: #0b0f14;
		border: 0;
		border-radius: 6px;
		padding: 6px 10px;
		font-size: 12px;
		font-weight: 600;
		cursor: pointer;
	}
	.cgo:disabled {
		opacity: 0.45;
		cursor: default;
	}
	.cdeny {
		margin-top: 4px;
		font-size: 11px;
		color: var(--warn, #e3b341);
	}
</style>
