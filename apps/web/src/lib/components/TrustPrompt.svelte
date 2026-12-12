<!-- Ref: .teos/sections/08-infrastructure-view.md — TOFU trust decisions.
     The only path by which a host key enters the store: the operator
     sees the fingerprint, decides, and the presented key bytes — never
     a bare assertion — are what acceptance records. A changed key is a
     different conversation: both fingerprints visible, the warning loud,
     because silent continuity here is the exact failure TOFU exists to
     prevent. -->
<script lang="ts">
	import { api, ApiError } from '$lib/api';
	import { trustPrompt } from '$lib/stores';

	let busy = $state(false);
	let err = $state('');

	// Cancel is a complete decision — the operator declined, the op does
	// not retry, nothing is recorded. There is no dismiss-and-continue.
	function decline() {
		trustPrompt.set(null);
		err = '';
	}

	async function accept() {
		const p = $trustPrompt;
		if (!p || busy) return;
		busy = true;
		err = '';
		try {
			await api.trustSSHProfile(p.profileId, p.detail);
			trustPrompt.set(null);
			// Trust, then retry — the original operation reruns verbatim.
			await p.retry?.();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'trust failed';
		} finally {
			busy = false;
		}
	}
</script>

{#if $trustPrompt}
	{@const p = $trustPrompt}
	<!-- svelte-ignore a11y_no_static_element_interactions — modal scrim -->
	<div class="tback" onpointerdown={decline} oncontextmenu={(e) => e.preventDefault()}></div>
	<div class="tmodal" role="alertdialog" aria-labelledby="trust-title">
		{#if p.changed}
			<div class="ttitle warn" id="trust-title">host key CHANGED</div>
			<div class="twarn">
				The host at <code>{p.detail.host_port}</code> presented a different key than the one
				recorded. This can mean a reimaged host or rekeyed sshd — or a man-in-the-middle.
				Verify the new fingerprint out-of-band before accepting.
			</div>
		{:else}
			<div class="ttitle" id="trust-title">trust this host?</div>
			<div class="tsub">
				First connection to <code>{p.detail.host_port}</code>. Verify the fingerprint against
				the host out-of-band — accepting records exactly this key.
			</div>
		{/if}

		<div class="trow"><span class="tk">key type</span><code>{p.detail.key_type}</code></div>
		<div class="trow"><span class="tk">presented</span><code class="fp">{p.detail.fingerprint}</code></div>
		{#if p.changed && p.detail.stored_fingerprint}
			<div class="trow"><span class="tk">recorded</span><code class="fp">{p.detail.stored_fingerprint}</code></div>
		{/if}

		{#if err}<div class="terr">{err}</div>{/if}
		<div class="tcta">
			<button class="ttrust" class:warncta={p.changed} disabled={busy} onclick={() => void accept()}>
				{p.changed ? 'replace key & retry' : 'trust & retry'}
			</button>
			<button class="tcx" onclick={decline}>cancel</button>
		</div>
	</div>
{/if}

<style>
	.tback {
		position: fixed;
		inset: 0;
		background: rgba(0, 0, 0, 0.55);
		z-index: 90;
	}
	.tmodal {
		position: fixed;
		top: 50%;
		left: 50%;
		transform: translate(-50%, -50%);
		z-index: 91;
		width: min(460px, 92vw);
		background: var(--panel, #1a1c22);
		border: 1px solid var(--border, #333);
		border-radius: 10px;
		padding: 18px;
		display: flex;
		flex-direction: column;
		gap: 10px;
	}
	.ttitle {
		font-size: 16px;
		font-weight: 650;
	}
	.ttitle.warn {
		color: var(--danger, #e5534b);
	}
	.twarn {
		font-size: 13px;
		line-height: 1.45;
		color: var(--danger, #e5534b);
	}
	.tsub {
		font-size: 13px;
		line-height: 1.45;
		opacity: 0.85;
	}
	.trow {
		display: flex;
		gap: 10px;
		align-items: baseline;
		font-size: 13px;
	}
	.tk {
		min-width: 72px;
		opacity: 0.6;
	}
	.fp {
		word-break: break-all;
		font-size: 12px;
	}
	.terr {
		color: var(--danger, #e5534b);
		font-size: 12px;
	}
	.tcta {
		display: flex;
		gap: 8px;
		margin-top: 4px;
	}
	.ttrust,
	.tcx {
		min-height: 44px;
		padding: 0 16px;
		border-radius: 8px;
		border: 1px solid var(--border, #333);
		cursor: pointer;
		font-size: 14px;
	}
	.ttrust {
		background: var(--accent, #3b82f6);
		color: #fff;
		border: none;
		font-weight: 600;
	}
	.ttrust.warncta {
		background: var(--danger, #e5534b);
	}
	.ttrust:disabled {
		opacity: 0.5;
	}
	.tcx {
		background: transparent;
		color: inherit;
	}
</style>
