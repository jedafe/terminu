<!-- Ref: .teos/sections/16-project-os.md — projects surface, health scanner
     UI, and informational coordination surface. Scope declarations are
     human-assigned operational metadata only: no locks, ownership enforcement,
     auto-assignment, agent messaging, or autonomous continuation controls. -->
<script lang="ts">
	import { onMount } from 'svelte';
	import {
		api,
		ApiError,
		type Project,
		type ProjectCorpusPlan,
		type ProjectDetail,
		type ProjectScope,
		type Session
	} from '$lib/api';
	import {
		projectEventsVersion,
		projectFocus,
		projects,
		refreshProjects,
		sessions
	} from '$lib/stores';
	import { isLive, needsYou, label as sessionLabel } from '$lib/sessionfmt';
	import { copyText } from '$lib/clipboard';
	import ProjectPlanReview from './ProjectPlanReview.svelte';
	import ProjectWizard from './ProjectWizard.svelte';

	let { onopensession }: { onopensession: (s: Session) => void } = $props();

	let loading = $state(true);
	let err = $state('');
	let wizardOpen = $state(false);
	let selectedID = $state('');
	let detail = $state<ProjectDetail | null>(null);
	let detailLoading = $state(false);
	let scanningIDs = $state<Record<string, boolean>>({});
	let detailSeq = 0;
	let copiedRepair = $state(false);
	let deleteArmed = $state(false);
	let deleteTimer: ReturnType<typeof setTimeout> | undefined;

	let corpusOpen = $state(false);
	let corpusPlan = $state<ProjectCorpusPlan | null>(null);
	let corpusOverrides = $state<Record<string, string>>({});
	let corpusBusy = $state(false);
	let corpusReviewed = $state(false);
	let corpusMsg = $state('');
	let corpusPartial = $state<string[] | null>(null);
	let corpusSeq = 0;

	let scopeSession = $state('');
	let scopeTask = $state('');
	let scopeText = $state('');
	let scopePaths = $state('');
	let editingScopeID = $state('');
	let scopeBusy = $state(false);
	let deleteScopeID = $state('');

	const projectRows = $derived($projects);
	const selectedSummary = $derived(projectRows.find((p) => p.id === selectedID));
	const scopeSessionValid = $derived(scopeSession.trim() !== '');

	onMount(() => {
		void (async () => {
			loading = true;
			await refreshProjects();
			loading = false;
		})();
	});

	// A project row/heading elsewhere in the shell can focus this surface.
	let focusSeen = '';
	$effect(() => {
		const id = $projectFocus;
		if (id && id !== focusSeen) {
			focusSeen = id;
			projectFocus.set(null);
			void openProject(id);
		}
	});

	// project.scope/project.health frames are hints only. Their version bump
	// causes exactly one REST detail refresh; reconnect recovery remains REST.
	let eventSeen = 0;
	$effect(() => {
		const version = selectedID ? ($projectEventsVersion[selectedID] ?? 0) : 0;
		if (selectedID && version !== eventSeen) {
			eventSeen = version;
			void loadDetail(selectedID);
		}
	});

	function apiErr(e: unknown, fallback: string) {
		return e instanceof ApiError ? e.message : fallback;
	}
	// §16 partial-write truth: a failed write is never implied-rolled-back —
	// the exact verified file list reaches the operator and a fresh reviewed
	// plan is required before any further write.
	function partialWriteOf(e: unknown): string[] | null {
		if (!(e instanceof ApiError)) return null;
		const d = e.detail as { partial_written?: unknown } | undefined;
		return Array.isArray(d?.partial_written) && d.partial_written.length > 0
			? (d.partial_written as string[])
			: null;
	}
	function sevRank(sev: string): number {
		return sev === 'high' ? 0 : sev === 'medium' ? 1 : sev === 'low' ? 2 : 3;
	}
	function fmtBytes(n: number): string {
		return n >= 1048576 ? `${(n / 1048576).toFixed(1)} MiB` : n >= 1024 ? `${(n / 1024).toFixed(1)} KiB` : `${n} B`;
	}
	function healthTone(p: Project): string {
		// An errored scan is unknown health truth wearing a terminal state:
		// the run carries no findings because it never completed, so the
		// severity counts are empty — and the old fallthrough painted that
		// exact shape healthy-green. Error is warn, never ok: the corpus
		// may be fine, but the deployment could not prove it.
		if (p.health_state === 'error') return 'warn';
		if ((p.health_high_count ?? 0) > 0) return 'bad';
		if ((p.health_medium_count ?? 0) > 0) return 'warn';
		if (p.health_state === 'done') return 'ok';
		return '';
	}
	function openFullSession(id: string) {
		const full = $sessions.find((s) => s.id === id);
		if (full) onopensession(full);
	}
	function fullSession(id: string): Session | undefined {
		return $sessions.find((s) => s.id === id);
	}
	function displaySessionID(id: string): string {
		const full = fullSession(id);
		return full ? sessionLabel(full) : id;
	}
	// List-row counts derive from the live session registry rather than the
	// server's snapshot: the shell's needs-you rule (live + waiting +
	// non-low confidence) is client-side truth and never goes stale between
	// project-list refreshes.
	function liveSessionCount(projectID: string): number {
		return $sessions.filter((s) => s.project_id === projectID).length;
	}
	function liveNeedsCount(projectID: string): number {
		return $sessions.filter((s) => s.project_id === projectID && needsYou(s)).length;
	}

	function pathsFromInput(text: string): string[] {
		return text.split(/[\n,]+/).map((x) => x.trim()).filter(Boolean);
	}

	async function loadDetail(id: string) {
		const seq = ++detailSeq;
		detailLoading = true;
		err = '';
		try {
			const next = await api.projectDetail(id);
			if (seq !== detailSeq) return;
			detail = next;
		} catch (e) {
			if (seq === detailSeq) err = apiErr(e, 'project detail failed to load');
		} finally {
			if (seq === detailSeq) detailLoading = false;
		}
	}

	// Scan serialization is per project, never global: a slow scan on one
	// project must not suppress the exactly-one view-open scan of another.
	async function scan(id: string, trigger: 'manual' | 'view_open') {
		if (scanningIDs[id]) return;
		scanningIDs = { ...scanningIDs, [id]: true };
		err = '';
		try {
			const r = await api.scanProject(id, trigger);
			if (detail?.project.id === id) detail = { ...detail, health: r.health };
			await refreshProjects();
		} catch (e) {
			if (detail?.project.id === id || !detail) err = apiErr(e, 'project scan failed');
		} finally {
			const next = { ...scanningIDs };
			delete next[id];
			scanningIDs = next;
		}
	}
	function scanningProject(id: string): boolean {
		return !!scanningIDs[id];
	}

	async function openProject(id: string) {
		wizardOpen = false;
		selectedID = id;
		detail = null;
		corpusOpen = false;
		corpusPlan = null;
		corpusOverrides = {};
		corpusReviewed = false;
		corpusMsg = '';
		corpusPartial = null;
		resetScopeForm();
		eventSeen = $projectEventsVersion[id] ?? 0;
		await loadDetail(id);
		// View-open scans are synchronous backend scans but intentionally not a
		// poller: exactly one invocation per operator-initiated detail open.
		void scan(id, 'view_open');
	}
	function backToList() {
		selectedID = '';
		detail = null;
		corpusOpen = false;
		void refreshProjects();
	}
	function created(id: string) {
		void refreshProjects();
	}
	function openCreated(id: string) {
		void openProject(id);
	}

	async function confirmDeleteProject() {
		if (!detail) return;
		if (!deleteArmed) {
			deleteArmed = true;
			if (deleteTimer) clearTimeout(deleteTimer);
			deleteTimer = setTimeout(() => (deleteArmed = false), 3000);
			return;
		}
		deleteArmed = false;
		err = '';
		try {
			await api.deleteProject(detail.project.id);
			backToList();
		} catch (e) {
			err = apiErr(e, 'project delete failed');
		}
	}

	async function rebuildCorpusPlan(): Promise<boolean> {
		if (!detail) return false;
		const seq = ++corpusSeq;
		corpusBusy = true;
		err = '';
		corpusMsg = '';
		try {
			const r = await api.projectCorpusPlan(detail.project.id, corpusOverrides);
			if (seq !== corpusSeq) return false;
			// A changed plan is different review evidence: the prior explicit
			// confirmation applied to bytes the operator is no longer looking
			// at, so it never carries across a rebuild.
			if (!corpusPlan || r.plan.plan_hash !== corpusPlan.plan_hash) corpusReviewed = false;
			corpusPlan = r.plan;
			return true;
		} catch (e) {
			if (seq === corpusSeq) err = apiErr(e, 'corpus plan failed');
			return false;
		} finally {
			if (seq === corpusSeq) corpusBusy = false;
		}
	}
	async function openCorpus() {
		corpusOpen = true;
		corpusPlan = null;
		corpusOverrides = {};
		corpusReviewed = false;
		corpusMsg = '';
		corpusPartial = null;
		await rebuildCorpusPlan();
	}
	async function corpusDecision(path: string, mode: 'merge' | 'replace' | 'skip') {
		corpusOverrides = { ...corpusOverrides, [path]: mode };
		await rebuildCorpusPlan();
	}
	async function writeCorpus() {
		if (!detail || !corpusPlan || !corpusReviewed || corpusBusy) return;
		corpusBusy = true;
		err = '';
		corpusMsg = '';
		corpusPartial = null;
		try {
			const r = await api.writeProjectCorpus(detail.project.id, corpusPlan.plan_hash, corpusOverrides);
			const successMsg = `${r.result.written.length} files written, ${r.result.bytes} bytes read-back verified — prior scan findings may predate this write; scan now for fresh truth, then review and commit through the project's normal workflow`;
			corpusReviewed = false;
			await rebuildCorpusPlan();
			// The post-write replan proves the new exact state, but it must not
			// erase the write outcome the operator is meant to act on next.
			corpusMsg = successMsg;
		} catch (e) {
			corpusPartial = partialWriteOf(e);
			err = apiErr(e, 'corpus write failed');
		} finally {
			corpusBusy = false;
		}
	}

	function resetScopeForm() {
		scopeSession = '';
		scopeTask = '';
		scopeText = '';
		scopePaths = '';
		editingScopeID = '';
		deleteScopeID = '';
	}
	function editScope(scope: ProjectScope) {
		editingScopeID = scope.id;
		scopeSession = scope.session_id;
		scopeTask = scope.task_ref;
		scopeText = scope.scope_text;
		scopePaths = scope.paths.join('\n');
	}
	async function saveScope() {
		if (!detail || !scopeSessionValid || scopeBusy) return;
		scopeBusy = true;
		err = '';
		try {
			const body = {
				session_id: scopeSession,
				task_ref: scopeTask.trim(),
				scope_text: scopeText.trim(),
				paths: pathsFromInput(scopePaths)
			};
			if (editingScopeID) await api.patchProjectScope(detail.project.id, editingScopeID, body);
			else await api.createProjectScope(detail.project.id, body);
			resetScopeForm();
			await loadDetail(detail.project.id);
			await refreshProjects();
		} catch (e) {
			err = apiErr(e, 'scope save failed');
		} finally {
			scopeBusy = false;
		}
	}
	async function setScopeStatus(scope: ProjectScope, status: 'active' | 'completed' | 'cancelled') {
		if (!detail || scopeBusy) return;
		scopeBusy = true;
		err = '';
		try {
			await api.patchProjectScope(detail.project.id, scope.id, { status });
			await loadDetail(detail.project.id);
			await refreshProjects();
		} catch (e) {
			err = apiErr(e, 'scope correction failed');
		} finally {
			scopeBusy = false;
		}
	}
	async function deleteScope(scope: ProjectScope) {
		if (!detail || scopeBusy) return;
		if (deleteScopeID !== scope.id) {
			deleteScopeID = scope.id;
			setTimeout(() => {
				if (deleteScopeID === scope.id) deleteScopeID = '';
			}, 3000);
			return;
		}
		deleteScopeID = '';
		scopeBusy = true;
		err = '';
		try {
			await api.deleteProjectScope(detail.project.id, scope.id);
			if (editingScopeID === scope.id) resetScopeForm();
			await loadDetail(detail.project.id);
			await refreshProjects();
		} catch (e) {
			err = apiErr(e, 'scope delete failed');
		} finally {
			scopeBusy = false;
		}
	}
	async function copyRepairPrompt() {
		if (!detail?.health?.repair_prompt) return;
		try {
			await copyText(detail.health.repair_prompt);
			copiedRepair = true;
			setTimeout(() => (copiedRepair = false), 1600);
		} catch {
			err = 'clipboard copy failed — select the repair prompt manually';
		}
	}
</script>

<div class="projwrap">
	{#if wizardOpen}
		<ProjectWizard oncreated={created} onopen={openCreated} oncancel={() => (wizardOpen = false)} />
	{:else if selectedID && detail}
		<div class="phead">
			<button class="tb" onclick={backToList}>‹ projects</button>
			<span class="ptitle">{detail.project.name}</span>
			<button class="danger" onclick={() => void confirmDeleteProject()}>{deleteArmed ? 'sure?' : 'delete'}</button>
		</div>
		{#if err}<div class="perr">{err}</div>{/if}
		{#if detailLoading}<div class="muted">refreshing…</div>{/if}

		<section class="card">
			<div class="sectitle">project truth</div>
			<div class="meta">
				<span>root</span><code>{detail.project.root_path}</code>
				<span>purpose</span><b>{detail.project.purpose || 'unresolved'}</b>
				<span>stage</span><b>{detail.project.stage}</b>
				<span>repository</span><b>{detail.project.repo_state}</b>
				<span>rigor</span><b>{detail.project.rigor} · {detail.project.corpus_dir}</b>
				<span>agents</span><b>{detail.project.agents.join(', ') || 'none declared'}</b>
				<span>bridges</span><b>{detail.project.bridges.join(', ') || 'none'}</b>
			</div>
			{#if detail.project.open_questions.length > 0}
				<div class="minortitle">open questions</div>
				{#each detail.project.open_questions as q}<div class="question">{q}</div>{/each}
			{/if}
		</section>

		<section class="card">
			<div class="sech">
				<span class="sectitle">health scan</span>
				<button disabled={scanningProject(selectedID)} onclick={() => void scan(selectedID, 'manual')}>{scanningProject(selectedID) ? 'scanning…' : 'scan now'}</button>
			</div>
			{#if detail.health}
				<div class="healthsum">
					<span class="pill" class:bad={detail.health.state === 'error' || detail.health.findings.some((f) => f.severity === 'high')} class:warn={detail.health.findings.some((f) => f.severity === 'medium')} class:ok={detail.health.state === 'done'}>{detail.health.state}</span>
					<span>{detail.health.file_count} files · {fmtBytes(detail.health.byte_count)}{detail.health.capped ? ' · capped' : ''}</span>
				</div>
				{#if detail.health.error}<div class="perr">{detail.health.error}</div>{/if}
				{#if detail.health.findings.length === 0 && detail.health.state === 'done'}
					<div class="okline">no deterministic findings</div>
				{:else}
					{#each [...detail.health.findings].sort((a, b) => sevRank(a.severity) - sevRank(b.severity)) as f}
						<div class="finding">
							<div><span class="sev {f.severity}">{f.severity}</span><code>{f.code}</code>{#if f.path}<span class="fpath">{f.path}</span>{/if}</div>
							<p>{f.message}</p>
							{#if f.evidence}<small>evidence: {f.evidence}</small>{/if}
							{#if f.repair}<small>repair: {f.repair}</small>{/if}
						</div>
					{/each}
				{/if}
				{#if detail.health.repair_prompt}
					<details class="repair">
						<summary>deterministic repair prompt</summary>
						<pre>{detail.health.repair_prompt}</pre>
						<button onclick={() => void copyRepairPrompt()}>{copiedRepair ? 'copied' : 'copy repair prompt'}</button>
					</details>
				{/if}
			{:else}
				<div class="muted">no health scan has run{scanningProject(selectedID) ? ' — first view-open scan in progress' : ''}</div>
			{/if}
		</section>

		<section class="card">
			<div class="sech">
				<span class="sectitle">corpus plan/write</span>
				{#if !corpusOpen}<button onclick={() => void openCorpus()}>build plan</button>{/if}
			</div>
			{#if corpusOpen}
				{#if corpusMsg}<div class="okline">{corpusMsg}</div>{/if}
				{#if corpusPartial}
					<div class="partialwrite" role="alert">
						<b>partial write — not rolled back:</b> {corpusPartial.length} file{corpusPartial.length === 1 ? '' : 's'} were written and read-back verified before the failure:
						{#each corpusPartial as path}<code>{path}</code>{/each}
						<span>Reconcile repository truth, then review a fresh plan — never assume either success or clean rollback.</span>
					</div>
				{/if}
				<ProjectPlanReview plan={corpusPlan} overrides={corpusOverrides} busy={corpusBusy} ondecision={(path, mode) => void corpusDecision(path, mode)} />
				{#if corpusPlan}
					<label class="confirm"><input type="checkbox" bind:checked={corpusReviewed} /> I reviewed the exact plan/diff and approve these repository writes</label>
					<div class="actions">
						<button disabled={corpusBusy} onclick={() => void rebuildCorpusPlan()}>regenerate plan</button>
						<button class="primary" disabled={corpusBusy || !corpusReviewed} onclick={() => void writeCorpus()}>{corpusBusy ? 'working…' : 'confirm + write corpus'}</button>
					</div>
				{/if}
			{/if}
		</section>

		<section class="card">
			<div class="sectitle">coordination — human-assigned · informational only</div>
			<div class="truthnote">Declarations do not lock files, enforce ownership, auto-assign work, message agents, or continue autonomously.</div>
			{#if detail.overlap_warnings.length > 0}
				<div class="overlaps">
					{#each detail.overlap_warnings as ow}
						<div>overlap: {ow.session_a} `{ow.path_a}` ↔ {ow.session_b} `{ow.path_b}`</div>
					{/each}
				</div>
			{/if}
			<div class="scopeform">
				<div class="minortitle">{editingScopeID ? 'correct declaration' : 'declare scope'}</div>
				<label>session
					<select bind:value={scopeSession}>
						<option value="">choose session</option>
						{#each $sessions as s}
							<option value={s.id}>{sessionLabel(s)} · {s.state}</option>
						{/each}
					</select>
				</label>
				<label>task reference<input bind:value={scopeTask} placeholder="11.05 / roadmap item" autocapitalize="off" /></label>
				<label>scope text<textarea rows="2" bind:value={scopeText} placeholder="human-readable boundary; prose is never interpreted"></textarea></label>
				<label>project-relative paths (one per line or comma-separated)<textarea rows="3" bind:value={scopePaths} placeholder="src/api&#10;docs"></textarea></label>
				<div class="actions">
					<button class="primary" disabled={scopeBusy || !scopeSessionValid} onclick={() => void saveScope()}>{scopeBusy ? 'saving…' : editingScopeID ? 'save correction' : 'declare scope'}</button>
					{#if editingScopeID}<button onclick={resetScopeForm}>cancel edit</button>{/if}
				</div>
			</div>
			{#each detail.scopes as scope (scope.id)}
				<div class="scope" class:inactive={scope.status !== 'active'}>
					<div class="scopehead">
						<button class="sessionlink" onclick={() => openFullSession(scope.session_id)}>{displaySessionID(scope.session_id)}</button>
						<span class="pill">{scope.status}</span>
					</div>
					{#if scope.task_ref}<div class="scopetask">{scope.task_ref}</div>{/if}
					{#if scope.scope_text}<p>{scope.scope_text}</p>{/if}
					<div class="paths">{scope.paths.length ? scope.paths.join(' · ') : 'unscoped / unknown'}</div>
					<small>declared by {scope.declared_by} · human-assigned · informational</small>
					<div class="rowactions">
						<button onclick={() => editScope(scope)}>edit</button>
						{#if scope.status === 'active'}<button onclick={() => void setScopeStatus(scope, 'completed')}>complete</button>{/if}
						{#if scope.status !== 'cancelled'}<button onclick={() => void setScopeStatus(scope, 'cancelled')}>cancel</button>{/if}
						{#if scope.status !== 'active'}<button onclick={() => void setScopeStatus(scope, 'active')}>reactivate</button>{/if}
						<button class="danger" onclick={() => void deleteScope(scope)}>{deleteScopeID === scope.id ? 'sure?' : 'delete'}</button>
					</div>
				</div>
			{:else}
				<div class="muted">no scope declarations</div>
			{/each}
		</section>

		<section class="card">
			<div class="sectitle">grouped sessions</div>
			{#each detail.sessions as sess}
				{@const full = fullSession(sess.id)}
				<button class="sessrow" onclick={() => openFullSession(sess.id)}>
					<span class="dot" class:live={full ? isLive(full) : false} class:needs={full ? needsYou(full) : false}></span>
					<span>{sess.name || sess.id}</span>
					<small>{sess.state}{sess.tool ? ` · ${sess.tool}` : ''}{full && needsYou(full) ? ' · needs you' : ''}</small>
				</button>
			{:else}
				<div class="muted">no associated sessions — launch a project-associated profile</div>
			{/each}
			<div class="splitgrid">
				<div>
					<div class="minortitle">workspaces</div>
					{#each detail.workspaces as ws}<div class="smallrow">#{ws.id} {ws.name}</div>{:else}<div class="muted">none</div>{/each}
				</div>
				<div>
					<div class="minortitle">launch profiles</div>
					{#each detail.launch_profiles as prof}<div class="smallrow">{prof.name}</div>{:else}<div class="muted">none</div>{/each}
				</div>
			</div>
		</section>
	{:else}
		<div class="phead listhead">
			<span class="ptitle">projects</span>
			<button class="primary" onclick={() => (wizardOpen = true)}>+ bootstrap</button>
		</div>
		{#if err}<div class="perr">{err}</div>{/if}
		{#if loading}
			<div class="muted">loading projects…</div>
		{:else if projectRows.length === 0}
			<div class="empty">no projects yet — bootstrap an existing or new directory</div>
		{:else}
			{#each projectRows as p (p.id)}
				<button class="prow" onclick={() => void openProject(p.id)}>
					<span class="pmain">
						<span class="pname">{p.name}</span>
						<code>{p.root_path}</code>
						<small>{p.stage} · {p.repo_state} · {p.rigor}</small>
					</span>
					<span class="pstats">
						<span>{liveSessionCount(p.id)} sess</span>
						{#if liveNeedsCount(p.id) > 0}<span class="needs">{liveNeedsCount(p.id)} needs</span>{/if}
						<span>{p.active_scope_count ?? 0} scopes</span>
						{#if (p.overlap_count ?? 0) > 0}<span class="needs">{p.overlap_count} overlaps</span>{/if}
						{#if p.health_state}<span class="health {healthTone(p)}">{p.health_state}</span>{/if}
					</span>
				</button>
			{/each}
		{/if}
	{/if}
</div>

<style>
	.projwrap{display:flex;flex-direction:column;gap:10px;min-height:0;color:#d7e1f0;font:13px ui-monospace,monospace}.phead{display:flex;align-items:center;gap:7px}.ptitle{flex:1;min-width:0;color:#e6f2ff;font-size:14px;font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.listhead{padding-bottom:2px}.tb,.phead button,.sech button,.actions button,.rowactions button,.repair button{min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;padding:7px 10px;font:inherit}.primary{background:#12395f!important;color:#e6f2ff}.danger{color:#ff9b9b!important}.perr{padding:8px;border:1px solid #664422;border-radius:8px;background:#241b0d;color:#ffd28a;font-size:11px}.partialwrite{display:flex;flex-direction:column;gap:5px;padding:9px;border:1px solid #8a3030;border-radius:8px;background:#2a1212;color:#ff9b9b;font-size:11px;line-height:1.4}.partialwrite code{color:#ffd28a;overflow-wrap:anywhere}.partialwrite span{color:#e8b9b9;font-size:10px}.muted,.empty,.truthnote,.scope small,.paths,.smallrow{color:#7b8ca3;font-size:10px;line-height:1.35}.empty{padding:28px 4px}.prow{display:flex;align-items:flex-start;justify-content:space-between;gap:8px;width:100%;min-height:64px;border:1px solid #22304a;border-radius:9px;background:#0d1622;color:#d7e1f0;padding:9px;text-align:left;font:inherit}.pmain{display:flex;min-width:0;flex-direction:column;gap:2px}.pname{color:#e6f2ff;font-weight:600}.pmain code,.pmain small{color:#7b8ca3;font-size:10px;overflow-wrap:anywhere}.pstats{display:flex;flex:0 0 auto;flex-direction:column;align-items:flex-end;gap:2px;color:#8fa3bd;font-size:9px}.needs{color:#f0b429}.health.ok{color:#83e0aa}.health.warn{color:#ffd28a}.health.bad{color:#ff9b9b}.card{border:1px solid #22304a;border-radius:10px;background:#0a101a;padding:9px}.sectitle{color:#9fc4ff;font-size:11px;font-weight:600}.sech{display:flex;align-items:center;justify-content:space-between;gap:8px}.meta{display:grid;grid-template-columns:auto 1fr;gap:5px 10px;margin-top:7px;font-size:11px}.meta span{color:#7b8ca3}.meta b,.meta code{min-width:0;color:#d7e1f0;font-weight:400;overflow-wrap:anywhere}.minortitle{color:#9aabc2;font-size:10px;font-weight:600;margin-top:8px}.question{border-bottom:1px solid #172033;padding:5px 0;color:#c9d7e8;font-size:11px}.healthsum{display:flex;align-items:center;gap:8px;margin:7px 0;color:#8fa3bd;font-size:11px}.pill{border:1px solid #22304a;border-radius:6px;padding:2px 6px;color:#8fa3bd;font-size:10px}.pill.ok,.okline{color:#83e0aa}.pill.warn{color:#ffd28a}.pill.bad{color:#ff9b9b}.finding{margin-top:7px;border-top:1px solid #172033;padding-top:7px}.finding>div{display:flex;flex-wrap:wrap;gap:6px;align-items:center}.finding code{color:#d7e1f0}.fpath{color:#7b8ca3;font-size:10px}.sev{border-radius:5px;padding:1px 5px;font-size:9px}.sev.high{background:#3a1519;color:#ff9b9b}.sev.medium{background:#3a2b12;color:#ffd28a}.sev.low{background:#172b45;color:#9fc4ff}.sev.info{background:#172033;color:#8fa3bd}.finding p{margin:4px 0;font-size:11px}.finding small{display:block;color:#7b8ca3;font-size:9px;line-height:1.35}.repair summary{min-height:44px;color:#9fc4ff}.repair pre{max-height:180px;overflow:auto;white-space:pre-wrap;overflow-wrap:anywhere;border-radius:7px;background:#070b10;padding:8px;font-size:10px}.confirm{display:flex;align-items:center;gap:9px;min-height:44px;margin-top:8px;border:1px solid #664422;border-radius:8px;background:#241b0d;padding:8px;color:#ffd28a;font-size:11px}.confirm input{width:20px;min-height:20px}.actions{display:flex;gap:7px;margin-top:8px}.actions button{flex:1}.actions button:disabled,.sech button:disabled{opacity:.45}.overlaps{margin:7px 0;padding:8px;border:1px solid #664422;border-radius:8px;background:#241b0d;color:#ffd28a;font-size:10px}.scopeform{display:flex;flex-direction:column;gap:7px;border-top:1px solid #172033;margin-top:8px;padding-top:7px}label{display:flex;flex-direction:column;gap:4px;color:#9aabc2;font-size:10px}input,select,textarea{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}textarea{resize:vertical;line-height:1.35}.scope{margin-top:8px;border-top:1px solid #172033;padding-top:8px}.scope.inactive{opacity:.65}.scopehead{display:flex;align-items:center;justify-content:space-between;gap:8px}.sessionlink{min-height:44px;border:0;background:transparent;color:#9fc4ff;font:inherit;text-align:left;padding:0}.scopetask{color:#e6f2ff;font-size:11px;margin-top:3px}.scope p{margin:4px 0;font-size:11px}.rowactions{display:flex;flex-wrap:wrap;gap:4px;margin-top:6px}.rowactions button{min-height:44px;padding:4px 8px;font-size:10px}.sessrow{display:flex;align-items:center;gap:8px;width:100%;min-height:44px;border:0;border-bottom:1px solid #172033;background:transparent;color:#d7e1f0;padding:6px 0;text-align:left;font:inherit}.sessrow>span:nth-child(2){flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.sessrow small{color:#7b8ca3;font-size:9px}.dot{width:8px;height:8px;border-radius:50%;background:#5a3540;flex:0 0 auto}.dot.live{background:#3ddc84}.dot.needs{background:#f0b429}.splitgrid{display:grid;grid-template-columns:1fr 1fr;gap:8px;margin-top:8px}.smallrow{padding:3px 0;overflow-wrap:anywhere}
</style>
