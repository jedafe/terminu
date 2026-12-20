<!-- Ref: .teos/plans/2026-11-26-side-panels-design.md — left rail:
     sessions nav + alerts + layout presets (sessions view) and profile
     management (profiles view). Spawning lives in the topbar + menu —
     this panel only carries "manage profiles…". -->
<script lang="ts">
	import { api, ApiError, type LaunchProfile, type Session } from '$lib/api';
	import SSHProfiles from '$lib/components/SSHProfiles.svelte';
	import FilesPanel from '$lib/components/FilesPanel.svelte';
	import NodesPanel from '$lib/components/NodesPanel.svelte';
	import ProjectsPanel from '$lib/components/ProjectsPanel.svelte';
	import {
		orderedSessions,
		sessions,
		alerts,
		ackAlert,
		profiles,
		refreshProfiles,
		leftView,
		grid,
		me,
		refreshSSHProfiles,
		sshProfiles,
		projects,
		projectFocus
	} from '$lib/stores';
	import {
		isLive,
		isFinished,
		needsYou,
		fmtAgo,
		subLabel,
		detachedOf,
		toolBadge,
		pinUnv,
		label
	} from '$lib/sessionfmt';

	let {
		onopen,
		onlaunch,
		onend,
		onpurge,
		onclearfin,
		onpreset,
		now
	}: {
		onopen: (s: Session) => void;
		onlaunch: (id: number, o?: { variant?: string; resume?: boolean }) => Promise<void> | void;
		onend: (id: string, e: Event) => Promise<void> | void;
		onpurge: (id: string, e: Event) => Promise<void> | void;
		onclearfin: (e: Event) => Promise<void> | void;
		onpreset: (shape: number[]) => void;
		now: number;
	} = $props();

	// Layout presets — the grid is a fixed arrangement of slots (≤4).
	const PRESETS: { name: string; shape: number[] }[] = [
		{ name: '1', shape: [1] },
		{ name: '1 | 1', shape: [2] },
		{ name: '1 ⁄ 1', shape: [1, 1] },
		{ name: '1 ⁄ 2', shape: [1, 2] },
		{ name: '2 ⁄ 1', shape: [2, 1] },
		{ name: '2 × 2', shape: [2, 2] },
		{ name: '3', shape: [3] },
		{ name: '1 ⁄ 3', shape: [1, 3] },
		{ name: '3 ⁄ 1', shape: [3, 1] },
		{ name: '4', shape: [4] },
		{ name: '1 ⁄ 1 ⁄ 1', shape: [1, 1, 1] }
	];
	// Portrait touch screens fit full-width stacks only — 1, 1⁄1, 1⁄1⁄1.
	const MOBILE_PRESETS = PRESETS.filter((p) => p.shape.every((n) => n === 1));
	const coarsePtr = () =>
		typeof matchMedia !== 'undefined' && matchMedia('(pointer: coarse)').matches;

	const unacked = $derived($alerts.filter((a) => !a.acked_at));
	// Remote sessions carry their target in the row — an operator must
	// never guess which machine a terminal runs on (§08 honesty).
	const sshName = (s: Session) => {
		const p = $sshProfiles.find((x) => String(x.id) === s.target?.id);
		return p ? `⌁ ${p.name}` : '⌁ ssh';
	};
	// When the §16 gate is off the feature is absent — associations must not
	// hide sessions either, so they fall back to the ordinary buckets.
	const projectsOn = $derived(!!$me?.projects_enabled);
	const unassigned = $derived($orderedSessions.filter((s) => !s.project_id || !projectsOn));
	const needs = $derived(unassigned.filter(needsYou));
	const running = $derived(unassigned.filter((s) => isLive(s) && !needsYou(s)));
	const finished = $derived(unassigned.filter(isFinished));
	// §16 coordination grouping: project association is operational grouping
	// metadata, never ownership. needs-you ordering inside each project still
	// comes from orderedSessions, so a waiting agent surfaces first without
	// impersonating enforcement or scheduling.
	const projectGroups = $derived.by(() => {
		if (!projectsOn) return [];
		const byID = new Map<string, Session[]>();
		for (const sess of $orderedSessions) {
			if (!sess.project_id) continue;
			byID.set(sess.project_id, [...(byID.get(sess.project_id) ?? []), sess]);
		}
		return [...byID.entries()]
			.map(([id, rows]) => ({
				id,
				name: $projects.find((p) => p.id === id)?.name ?? id,
				rows,
				needs: rows.filter(needsYou).length
			}))
			.sort((a, b) => b.needs - a.needs || a.name.localeCompare(b.name));
	});
	function showProject(id: string) {
		projectFocus.set(id);
		leftView.set('projects');
	}

	// pick() wraps a profile launch — failures surface inline under the
	// list; spawning itself lives in the topbar + menu (NewMenu).
	let err = $state('');
	const argvText = (pr: LaunchProfile) => (pr.argv ?? []).join(' ') || pr.shell;
	// The profiles/ssh views need their lists — lazy on view entry.
	$effect(() => {
		if ($leftView === 'profiles') void refreshProfiles();
		if ($leftView === 'ssh') void refreshSSHProfiles();
		if ($leftView === 'nodes') void refreshSSHProfiles(); // bootstrap/uninstall pickers resolve profiles here
		if ($leftView === 'sessions') void refreshSSHProfiles(); // target badges resolve names here too
	});
	async function pick(fn: () => Promise<void> | void) {
		err = '';
		try {
			await fn();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'launch failed';
		}
	}

	// ---- profiles view: create/edit form + list ----
	let fName = $state(''),
		fShell = $state(''),
		fArgv = $state(''),
		fCwd = $state(''),
		fResume = $state('');
	let fVars = $state<{ name: string; argv: string }[]>([]);
	let fErr = $state(''),
		editId = $state(0);
	const argvOf = (s: string) => s.trim().split(/\s+/).filter(Boolean);
	const dupeVar = $derived.by(() => {
		const names = fVars.map((v) => v.name.trim()).filter(Boolean);
		return new Set(names).size !== names.length;
	});
	const valid = $derived(
		fName.trim() !== '' &&
			!dupeVar &&
			(fArgv.trim() !== '' || fShell !== '' || fVars.some((v) => v.argv.trim() !== ''))
	);
	async function saveProfile() {
		fErr = '';
		const body = {
			name: fName.trim(),
			shell: fShell,
			argv: argvOf(fArgv),
			cwd: fCwd.trim() || undefined,
			resume_cmd: argvOf(fResume),
			variants: fVars
				.filter((v) => v.name.trim() && v.argv.trim())
				.map((v) => ({ name: v.name.trim(), argv: argvOf(v.argv) }))
		};
		try {
			if (editId) await api.patchProfile(editId, body);
			else await api.createProfile(body);
			resetForm();
			await refreshProfiles();
		} catch (e) {
			fErr = e instanceof ApiError ? e.message : 'save failed';
		}
	}
	function editProfile(pr: LaunchProfile) {
		editId = pr.id;
		fName = pr.name;
		fShell = pr.shell ?? '';
		fArgv = (pr.argv ?? []).join(' ');
		fCwd = pr.cwd;
		fResume = (pr.resume_cmd ?? []).join(' ');
		fVars = (pr.variants ?? []).map((v) => ({ name: v.name, argv: v.argv.join(' ') }));
	}
	function resetForm() {
		editId = 0;
		fName = fShell = fArgv = fCwd = fResume = '';
		fVars = [];
	}
	async function delProfile(id: number, e: Event) {
		e.stopPropagation();
		fErr = '';
		try {
			await api.deleteProfile(id);
			if (editId === id) resetForm();
			await refreshProfiles();
		} catch (ex) {
			fErr = ex instanceof ApiError ? ex.message : 'delete failed';
		}
	}
</script>

<div class="pwrap">
	{#if $leftView === 'projects' && $me?.projects_enabled}
		<div class="dhead">
			<button class="tb" onclick={() => leftView.set('sessions')}>‹ back</button>
			<span>projects</span>
		</div>
		<ProjectsPanel onopensession={onopen} />
	{:else if $leftView === 'files'}
		<div class="dhead">
			<button class="tb" onclick={() => leftView.set('sessions')}>‹ back</button>
			<span>files</span>
		</div>
		<FilesPanel />
	{:else if $leftView === 'nodes'}
		<div class="dhead">
			<button class="tb" onclick={() => leftView.set('sessions')}>‹ back</button>
			<span>nodes</span>
		</div>
		<NodesPanel />
	{:else if $leftView === 'ssh'}
		<div class="dhead">
			<button class="tb" onclick={() => leftView.set('sessions')}>‹ back</button>
			<span>ssh targets</span>
		</div>
		<SSHProfiles />
	{:else if $leftView === 'profiles'}
		<div class="dhead">
			<button class="tb" onclick={() => leftView.set('sessions')}>‹ back</button>
			<span>profiles</span>
		</div>

		<div class="pform">
			<input class="mt" placeholder="name" bind:value={fName} />
			<select class="mt" bind:value={fShell}>
				<option value="">direct exec</option>
				<option value="/bin/bash">bash</option>
				<option value="/bin/zsh">zsh</option>
				<option value="/bin/fish">fish</option>
			</select>
			<input
				class="mt"
				placeholder="argv — e.g. devin --cloud (empty = shell session)"
				autocapitalize="off"
				autocorrect="off"
				spellcheck="false"
				bind:value={fArgv}
			/>
			<input class="mt" placeholder="cwd (optional)" autocapitalize="off" bind:value={fCwd} />
			<input class="mt" placeholder="resume cmd (optional)" bind:value={fResume} />
			<div class="vhead">
				<span>launch variants</span>
				<button class="cx sm" onclick={() => (fVars = [...fVars, { name: '', argv: '' }])}
					>+ variant</button
				>
			</div>
			{#each fVars as v, i}
				<div class="vrow">
					<input class="mt" placeholder="label" bind:value={v.name} />
					<input class="mt" placeholder="argv" bind:value={v.argv} />
					<button class="cx sm" onclick={() => (fVars = fVars.filter((_, j) => j !== i))}>✕</button>
				</div>
			{/each}
			{#if dupeVar}<div class="merr">variant names must be unique</div>{/if}
			{#if fErr}<div class="merr">{fErr}</div>{/if}
			<div class="mcta">
				<button class="msave" disabled={!valid} onclick={() => void saveProfile()}>
					{editId ? 'update' : 'save'}
				</button>
				{#if editId}<button class="mcx" onclick={resetForm}>cancel edit</button>{/if}
			</div>
		</div>
		{#if err}<div class="merr plist-err">{err}</div>{/if}

		{#each $profiles as pr (pr.id)}
			<div class="mrow">
				<button class="cx" onclick={() => void pick(() => onlaunch(pr.id))}>
					{pr.name}
					<span class="marg">
						{argvText(pr)}{pr.variants?.length ? ` · ${pr.variants.length} variants` : ''}
					</span>
				</button>
				{#if pr.resume_cmd?.length}
					<button
						class="cx sm"
						title="resume — {pr.resume_cmd.join(' ')}"
						onclick={() => void pick(() => onlaunch(pr.id, { resume: true }))}>↻</button
					>
				{/if}
				<button class="cx sm" title="edit" onclick={() => editProfile(pr)}>✎</button>
				<button class="cx sm" title="delete" onclick={(e) => void delProfile(pr.id, e)}>✕</button>
			</div>
		{/each}
	{:else}
		<div class="dhead">
			<span>sessions</span>
			<span class="dnav">
				{#if $me?.files_enabled}
					<button class="tb" onclick={() => leftView.set('files')}>files</button>
				{/if}
				{#if $me?.projects_enabled}
					<button class="tb" onclick={() => leftView.set('projects')}>projects</button>
				{/if}
				<button class="tb" onclick={() => leftView.set('nodes')}>nodes</button>
				<button class="tb" onclick={() => leftView.set('ssh')}>ssh</button>
				<button class="tb" onclick={() => leftView.set('profiles')}>profiles</button>
			</span>
		</div>

		<div class="ghead"><span>layout</span></div>
		<div class="presets">
			{#each coarsePtr() ? MOBILE_PRESETS : PRESETS as pre (pre.name)}
				{@const cur = $grid.map((r) => r.cells.length).join(',') === pre.shape.join(',')}
				<button class="preset" class:cur title={pre.name} onclick={() => onpreset(pre.shape)}>
					<span class="pg">
						{#each pre.shape as n}<span class="pgrow"
								>{#each Array(n) as _}<i></i>{/each}</span
							>{/each}
					</span>
				</button>
			{/each}
		</div>

		{#if $me?.projects_enabled}
			{#each projectGroups as group (group.id)}
				<div class="ghead">
					<button class="projectlink" onclick={() => showProject(group.id)}>project · {group.name}</button>
					<span>{group.needs ? `${group.needs} needs` : `${group.rows.length}`}</span>
				</div>
				{#each group.rows as s (s.id)}
					{@render srow(s)}
				{/each}
			{/each}
		{/if}

		{#if unacked.length > 0}
			<div class="ghead"><span>alerts</span></div>
			{#each unacked as a (a.id)}
				<div class="arow">
					<span
						class="dot"
						class:live={a.level === 'action'}
						class:dead={a.level === 'warn'}
						class:needs={a.level === 'action'}
					></span>
					<span class="smain">
						<span class="sname">{a.transition}</span>
						<span class="ssub">{a.process || a.session_id} · {fmtAgo(now, a.at)}</span>
					</span>
					<button
						class="sact hist"
						title="acknowledge alert"
						onclick={(e) => {
							e.stopPropagation();
							void ackAlert(a.id);
						}}>ack</button
					>
				</div>
			{/each}
		{/if}

		{#if needs.length > 0}
			<div class="ghead">needs you</div>
			{#each needs as s (s.id)}
				{@render srow(s)}
			{/each}
		{/if}

		{#if running.length > 0}
			<div class="ghead">running</div>
			{#each running as s (s.id)}
				{@render srow(s)}
			{/each}
		{/if}

		{#if finished.length > 0}
			<div class="ghead">
				<span>finished</span>
				<button class="clearall" onclick={onclearfin}>clear all</button>
			</div>
			{#each finished as s (s.id)}
				{@render srow(s)}
			{/each}
		{/if}

		{#if $sessions.length === 0}
			<div class="empty">no sessions — tap + in the topbar</div>
		{/if}
	{/if}
</div>

<!-- one session row — dot, name + tool badge, state/wait subline, and the
     lifecycle action (live → end, finished → del). -->
{#snippet srow(s: Session)}
	<div
		class="srow"
		class:needs={needsYou(s)}
		role="button"
		tabindex="0"
		onclick={() => onopen(s)}
		onkeydown={(e) => {
			if (e.key === 'Enter' || e.key === ' ') {
				e.preventDefault();
				onopen(s);
			}
		}}
	>
		<span class="dot" class:live={isLive(s)} class:dead={isFinished(s)} class:needs={needsYou(s)}
		></span>
		<span class="smain">
			<span class="stop">
				<span class="sname">{label(s)}</span>
				{#if s.target?.kind === 'ssh'}<span class="badge ssh" title="ssh target">{sshName(s)}</span>{/if}
				{#if toolBadge(s)}<span class="badge">{toolBadge(s)}</span>{/if}
				{#if pinUnv(s.id)}<span
						class="badge unv"
						title="adapter pin unverified — binary version outside the tested constraint"
						>unverified</span
					>{/if}
			</span>
			<span class="ssub" class:needs={needsYou(s)}>
				{subLabel(s, now)}{#if detachedOf(s)}<span class="det"> · unattended</span>{/if}
			</span>
		</span>
		{#if isLive(s)}
			<button
				class="sact end"
				title="terminate session — keeps the log row"
				onclick={(e) => onend(s.id, e)}>end</button
			>
		{:else}
			<button
				class="sact hist"
				title="purge state history only — keeps row + output"
				onclick={(e) => onpurge(s.id, e)}>hist</button
			>
			<button
				class="sact del"
				title="delete session + log + output"
				onclick={(e) => onend(s.id, e)}>del</button
			>
		{/if}
	</div>
{/snippet}

<style>
	.pwrap {
		flex: 1;
		min-width: 0;
		min-height: 0;
		display: flex;
		flex-direction: column;
		overflow-y: auto;
		overflow-y: overlay;
		overscroll-behavior: contain;
	}
	.dhead {
		display: flex;
		justify-content: space-between;
		align-items: center;
		padding: 10px 14px;
		color: #6b7f9e;
		font: 12px ui-monospace, monospace;
		letter-spacing: 0.15em;
		flex-shrink: 0;
	}
	.dnav {
		display: flex;
		gap: 4px;
	}
	.tb {
		min-width: 44px;
		height: 44px;
		border: 1px solid #22304a;
		border-radius: 9px;
		background: #141b26;
		color: #9db2ce;
		font: 15px/1 ui-monospace, monospace;
	}
	.tb:active {
		background: #2a3956;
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
	.cx.sm {
		flex: 0 0 auto;
		width: 44px;
	}
	.mrow {
		display: flex;
		align-items: stretch;
	}
	.mrow .cx {
		flex: 1;
		min-width: 0;
	}
	.marg {
		display: block;
		font-size: 10px;
		color: #4a5568;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.srow,
	.arow {
		display: flex;
		align-items: center;
		gap: 10px;
		padding: 12px 14px;
		border-top: 1px solid #141b26;
		cursor: pointer;
	}
	.srow:active {
		background: #141b26;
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
	.srow.needs {
		background: #1a160c;
	}
	.smain {
		flex: 1;
		min-width: 0;
		display: flex;
		flex-direction: column;
		gap: 2px;
	}
	.stop {
		display: flex;
		align-items: center;
		gap: 8px;
		min-width: 0;
	}
	.sname {
		font: 14px ui-monospace, monospace;
		color: #e6e6e6;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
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
	.badge.ssh {
		color: #6cb6ff;
	}
	.badge.unv {
		color: #d0a24a;
		border-color: #3d3014;
		background: #1a160c;
	}
	.ssub {
		font: 11px ui-monospace, monospace;
		color: #4a5568;
	}
	.ssub.needs {
		color: #f0b429;
	}
	.det {
		color: #7a5aa0;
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
	.presets {
		display: flex;
		flex-wrap: wrap;
		gap: 4px;
		padding: 4px 10px 6px;
	}
	.preset {
		display: flex;
		align-items: center;
		justify-content: center;
		border: 1px solid #1c2634;
		border-radius: 8px;
		background: #0d1117;
		color: #6b7f9e;
		padding: 6px 9px;
		font: 10px ui-monospace, monospace;
		min-height: 40px;
	}
	.preset.cur {
		border-color: #4cc9f0;
		color: #e6f2ff;
	}
	.preset:active {
		background: #1c2a44;
	}
	.pg {
		display: flex;
		flex-direction: column;
		gap: 2px;
		width: 26px;
	}
	.pgrow {
		display: flex;
		gap: 2px;
		flex: 1;
	}
	.pgrow i {
		flex: 1;
		height: 9px;
		background: currentColor;
		opacity: 0.55;
		border-radius: 1px;
	}
	.projectlink {
		border: 0;
		background: transparent;
		color: #4cc9f0;
		font: inherit;
		letter-spacing: inherit;
		text-align: left;
		padding: 10px 0;
		min-height: 44px;
	}
	.projectlink:active {
		color: #e6f2ff;
	}
	.clearall {
		border: 0;
		background: transparent;
		color: #8a4a5a;
		font: 10px ui-monospace, monospace;
		letter-spacing: 0.12em;
		padding: 12px 10px;
		min-height: 44px;
	}
	.clearall:active {
		color: #ff8080;
	}
	.sact {
		min-width: 44px;
		height: 44px;
		border: 1px solid #22304a;
		border-radius: 8px;
		background: #141b26;
		font: 11px ui-monospace, monospace;
		flex-shrink: 0;
	}
	.sact.end {
		color: #d0a24a;
	}
	.sact.end:active {
		background: #2a2410;
	}
	.sact.hist {
		color: #6b7f9e;
	}
	.sact.hist:active {
		background: #1c2a44;
		color: #9db2ce;
	}
	.sact.del {
		color: #8a4a5a;
	}
	.sact.del:active {
		background: #3a1f1f;
		color: #ff8080;
	}
	.empty {
		padding: 24px;
		text-align: center;
		color: #33415c;
		font: 13px ui-monospace, monospace;
	}
	/* profile form + variant editor */
	.pform {
		padding: 4px 14px 10px;
		display: flex;
		flex-direction: column;
		gap: 6px;
		border-bottom: 1px solid #141b26;
	}
	.mt {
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
	select.mt {
		appearance: none;
	}
	.merr {
		font: 11px ui-monospace, monospace;
		color: #ff8080;
		padding: 0 2px;
	}
	.plist-err {
		padding: 6px 14px;
	}
	.mcta {
		display: flex;
		gap: 6px;
		justify-content: flex-end;
	}
	.msave {
		min-height: 38px;
		padding: 0 16px;
		border: 1px solid #1d3550;
		border-radius: 8px;
		background: #0e1a26;
		color: #4cc9f0;
		font: 12px ui-monospace, monospace;
	}
	.msave:disabled {
		opacity: 0.4;
	}
	.mcx {
		min-height: 38px;
		padding: 0 12px;
		border: 0;
		background: transparent;
		color: #6b7f9e;
		font: 12px ui-monospace, monospace;
	}
	.vhead {
		display: flex;
		justify-content: space-between;
		align-items: center;
		padding: 6px 0 2px;
		color: #3d4d68;
		font: 10px ui-monospace, monospace;
		letter-spacing: 0.18em;
	}
	.vhead .cx {
		width: auto;
		min-height: 32px;
		padding: 4px 10px;
	}
	.vrow {
		display: flex;
		gap: 6px;
	}
	.vrow .mt {
		flex: 1;
		min-width: 0;
	}
</style>
