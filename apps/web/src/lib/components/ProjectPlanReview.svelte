<!-- Ref: .teos/sections/16-project-os.md — exact corpus plan/diff review.
     The plan, operations, hashes, and diffs are backend-generated evidence;
     this component only renders them and forwards explicit per-file decisions. -->
<script lang="ts">
	import type { ProjectCorpusPlan, ProjectOperation } from '$lib/api';

	let {
		plan,
		overrides = {},
		busy = false,
		ondecision
	}: {
		plan: ProjectCorpusPlan | null;
		overrides?: Record<string, string>;
		busy?: boolean;
		ondecision: (path: string, mode: 'merge' | 'replace' | 'skip') => void;
	} = $props();

	const shortHash = (v?: string) => (v ? v.slice(0, 12) : '—');
	const writeCount = $derived(plan?.operations.filter((op) => ['create', 'merge', 'replace'].includes(op.action)).length ?? 0);
	const conflictCount = $derived(plan?.operations.filter((op) => op.action === 'conflict').length ?? 0);
	const decisionFor = (op: ProjectOperation): 'merge' | 'replace' | 'skip' => {
		const explicit = overrides[op.path];
		if (explicit === 'merge' || explicit === 'replace' || explicit === 'skip') return explicit;
		if (op.action === 'replace' || op.action === 'skip') return op.action;
		return 'merge';
	};
</script>

{#if plan}
	<div class="planbox" aria-live="polite">
		<div class="plansum">
			<span>{plan.operations.length} files · {writeCount} writes planned</span>
			{#if conflictCount > 0}<span class="conf">{conflictCount} conflicts preserved</span>{/if}
		</div>
		<div class="hash">plan {shortHash(plan.plan_hash)} · root <code>{plan.root_path}</code> · {plan.profile}</div>
		{#if plan.warnings.length > 0}
			<div class="warnings">
				{#each plan.warnings as warning}
					<div>{warning}</div>
				{/each}
			</div>
		{/if}
		{#each plan.operations as op (op.path)}
			<section class="op">
				<div class="oph">
					<code class="opp">{op.path}</code>
					<span class="act" class:write={['create','merge','replace'].includes(op.action)} class:conf={op.action === 'conflict'}>{op.action}</span>
				</div>
				<div class="opmeta">
					{op.bytes} bytes · base {shortHash(op.base_sha256)} → after {shortHash(op.after_sha256)}
				</div>
				{#if op.reason}<div class="opreason">{op.reason}</div>{/if}
				{#if op.base_sha256}
					<div class="decision">
						<span>existing-file decision</span>
						<div class="dbtns" role="group" aria-label={`decision for ${op.path}`}>
							{#each ['merge', 'replace', 'skip'] as mode}
								<button
									class:on={decisionFor(op) === mode}
									disabled={busy}
									onclick={() => ondecision(op.path, mode as 'merge' | 'replace' | 'skip')}
								>{mode}</button>
							{/each}
						</div>
					</div>
				{/if}
				{#if op.diff}
					<details class="diffbox">
						<summary>unified diff</summary>
						<pre>{op.diff}</pre>
					</details>
				{/if}
			</section>
		{/each}
	</div>
{/if}

<style>
	.planbox{display:flex;flex-direction:column;gap:8px}.plansum{display:flex;flex-wrap:wrap;gap:8px;color:#e6f2ff;font-weight:600}.conf,.warnings{color:#ffd28a}.hash,.opmeta,.opreason{color:#7b8ca3;font-size:10px;overflow-wrap:anywhere}.warnings{padding:8px;border:1px solid #664422;border-radius:8px;background:#241b0d;font-size:11px}.op{border:1px solid #22304a;border-radius:9px;background:#0a101a;padding:8px}.oph{display:flex;align-items:flex-start;justify-content:space-between;gap:8px}.opp{min-width:0;color:#d7e1f0;overflow-wrap:anywhere}.act{flex:0 0 auto;border:1px solid #22304a;border-radius:5px;padding:2px 6px;color:#8fa3bd;font-size:10px}.act.write{border-color:#1f5b38;background:#0d2418;color:#83e0aa}.act.conf{border-color:#664422;background:#241b0d;color:#ffd28a}.decision{margin-top:8px}.decision>span{display:block;color:#9aabc2;font-size:10px;margin-bottom:4px}.dbtns{display:grid;grid-template-columns:repeat(3,1fr);gap:5px}.dbtns button{min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;font:inherit}.dbtns button.on{border-color:#2b7fff;background:#102a4a;color:#e6f2ff}.dbtns button:disabled{opacity:.5}.diffbox{margin-top:7px}.diffbox summary{min-height:44px;color:#9fc4ff}.diffbox pre{max-height:260px;overflow:auto;margin:4px 0 0;padding:8px;border-radius:7px;background:#070b10;color:#c9d7e8;font-size:10px;line-height:1.35;white-space:pre-wrap;overflow-wrap:anywhere}
</style>
