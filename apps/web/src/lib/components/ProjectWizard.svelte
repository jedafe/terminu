<!-- Ref: .teos/sections/16-project-os.md — bootstrap wizard UI.
     Seven explicit steps: root → inspect → metadata → copy/direct choice →
     evidence preview → optional workspace/profile setup → confirmation. All
     corpus profiles, plans, diffs, and prompt bytes are backend responses. -->
<script lang="ts">
	import { onMount } from 'svelte';
	import {
		api,
		ApiError,
		type ProjectCorpusPlan,
		type ProjectInspection,
		type ProjectMetadata,
		type ProjectProfileInfo
	} from '$lib/api';
	import { projects, refreshProjects } from '$lib/stores';
	import { copyText } from '$lib/clipboard';
	import ProjectPlanReview from './ProjectPlanReview.svelte';

	let {
		oncreated,
		onopen,
		oncancel
	}: {
		oncreated: (id: string) => void;
		onopen: (id: string) => void;
		oncancel: () => void;
	} = $props();

	const stepNames = ['root', 'inspect', 'metadata', 'delivery', 'preview', 'setup', 'confirm'];
	const stages = ['uncertain', 'idea', 'build', 'operating', 'maintenance'];
	const repoStates = ['uncertain', 'greenfield', 'brownfield', 'damaged'];
	const bridgeNames: Record<string, string> = {
		claude: 'CLAUDE.md',
		devin: '.devin',
		cursor: '.cursor',
		opencode: '.opencode'
	};

	let step = $state(0);
	let mode = $state<'existing' | 'new'>('existing');
	let rootPath = $state('');
	let inspection = $state<ProjectInspection | null>(null);
	let profileInfos = $state<ProjectProfileInfo[]>([]);
	let err = $state('');
	let notice = $state('');
	let busy = $state(false);

	let name = $state('');
	let purpose = $state('');
	let stage = $state('uncertain');
	let repoState = $state('uncertain');
	let rigor = $state('standard');
	let corpusDir = $state('.project-os');
	let surfacesText = $state('');
	let agentCustom = $state('');
	let selectedAgents = $state<string[]>([]);
	let selectedBridges = $state<string[]>([]);
	let evidenceText = $state('');
	let openQuestionsText = $state('');
	let stackRows = $state<{ key: string; command: string }[]>([]);

	let delivery = $state<'direct' | 'copy'>('direct');
	let plan = $state<ProjectCorpusPlan | null>(null);
	let overrides = $state<Record<string, string>>({});
	let copyPrompt = $state('');
	let copySource = $state('');
	let copied = $state(false);
	let setupWorkspace = $state(true);
	let setupProfiles = $state(true);
	let reviewed = $state(false);
	let createdID = $state('');
	let outcomeLines = $state<string[]>([]);
	let writeResult = $state('');
	let writePartial = $state<string[] | null>(null);
	let planSeq = 0;

	const selectedProfile = $derived(profileInfos.find((p) => p.profile === rigor));
	const canInspect = $derived(rootPath.trim().startsWith('/') && !busy);
	const metadataValid = $derived(name.trim() !== '' && corpusDir.trim().startsWith('.') && !corpusDir.includes('/'));
	const existingRegistration = $derived(
		$projects.find((p) => p.root_path === rootPath.trim() || (inspection?.root_key && p.root_key === inspection.root_key))
	);
	const writeCount = $derived(plan?.operations.filter((op) => ['create', 'merge', 'replace'].includes(op.action)).length ?? 0);

	onMount(async () => {
		try {
			const r = await api.projectProfiles();
			profileInfos = r.enabled ? (r.profiles ?? []) : [];
			if (!profileInfos.some((p) => p.profile === rigor)) rigor = profileInfos[0]?.profile ?? rigor;
			selectedBridges = [...(profileInfos.find((p) => p.profile === rigor)?.bridges ?? [])];
		} catch {
			err = 'project profiles failed to load';
		}
	});

	function apiErr(e: unknown, fallback: string) {
		return e instanceof ApiError ? e.message : fallback;
	}
	// §16 partial-write truth — never imply either success or clean rollback.
	function partialWriteOf(e: unknown): string[] | null {
		if (!(e instanceof ApiError)) return null;
		const d = e.detail as { partial_written?: unknown } | undefined;
		return Array.isArray(d?.partial_written) && d.partial_written.length > 0
			? (d.partial_written as string[])
			: null;
	}
	function lines(text: string): string[] {
		return text.split(/\n+/).map((x) => x.trim()).filter(Boolean);
	}
	function listText(text: string): string[] {
		return text.split(/[\n,]+/).map((x) => x.trim()).filter(Boolean);
	}
	function unique(items: string[]): string[] {
		return [...new Set(items.map((x) => x.trim()).filter(Boolean))].sort();
	}
	function basename(path: string): string {
		const clean = path.replace(/\/+$/, '');
		return clean.split('/').pop() ?? '';
	}
	function metadataBody(): ProjectMetadata {
		const stack: Record<string, string> = {};
		for (const row of stackRows) {
			const key = row.key.trim();
			if (key) stack[key] = row.command.trim();
		}
		return {
			name: name.trim(),
			purpose: purpose.trim(),
			stage,
			repo_state: repoState,
			rigor,
			corpus_dir: corpusDir.trim(),
			root_path: rootPath.trim(),
			stack,
			agents: unique([...selectedAgents, ...listText(agentCustom)]),
			surfaces: unique(listText(surfacesText)),
			bridges: unique(selectedBridges),
			evidence: lines(evidenceText),
			open_questions: lines(openQuestionsText)
		};
	}

	async function runInspect() {
		err = '';
		notice = '';
		busy = true;
		try {
			inspection = await api.inspectProject(rootPath.trim(), mode === 'new', purpose.trim());
			if (!inspection.valid) {
				err = inspection.error || 'root inspection failed';
				return;
			}
			step = 1;
		} catch (e) {
			err = apiErr(e, 'root inspection failed');
		} finally {
			busy = false;
		}
	}

	function prefillMetadata() {
		if (!inspection) return;
		if (!name) name = basename(rootPath);
		if (!evidenceText) {
			evidenceText = inspection.stack_evidence.map((f) => `${f.message} — ${f.evidence}`).join('\n');
		}
		if (!openQuestionsText) openQuestionsText = inspection.open_questions.join('\n');
		if (stackRows.length === 0) {
			stackRows = inspection.stack_evidence.map((f) => ({ key: f.code.replaceAll('_', '-'), command: '' }));
		}
		if (selectedAgents.length === 0) selectedAgents = [...inspection.agents];
	}

	function selectRigor(next: string) {
		rigor = next;
		selectedBridges = [...(profileInfos.find((p) => p.profile === next)?.bridges ?? [])];
	}
	function toggleItem(list: string[], item: string): string[] {
		return list.includes(item) ? list.filter((x) => x !== item) : [...list, item];
	}

	// Copy-mode is a Project OS baseline path: the backend assembles the
	// canonical embedded seed shape without requiring the prompt-builder
	// feature. Nothing is pasted, typed, or sent — the text is inert.
	async function prepareCopyPrompt(): Promise<boolean> {
		copyPrompt = '';
		copySource = '';
		try {
			const assembled = await api.projectCopyPrompt(metadataBody());
			copyPrompt = assembled.text;
			copySource = assembled.source;
			return true;
		} catch (e) {
			err = apiErr(e, 'copy-mode prompt assembly failed');
			return false;
		}
	}

	async function rebuildPlan(): Promise<boolean> {
		const seq = ++planSeq;
		err = '';
		busy = true;
		try {
			const r = await api.planProject({ ...metadataBody(), overrides });
			if (seq !== planSeq) return false;
			// A changed plan is different review evidence — the prior explicit
			// confirmation never carries across a rebuild.
			if (!r.plan || !plan || r.plan.plan_hash !== plan.plan_hash) reviewed = false;
			plan = r.plan;
			if (!plan) {
				err = 'project planning is unavailable';
				return false;
			}
			return true;
		} catch (e) {
			if (seq === planSeq) err = apiErr(e, 'corpus plan failed');
			return false;
		} finally {
			if (seq === planSeq) busy = false;
		}
	}

	async function nextStep() {
		err = '';
		notice = '';
		if (step === 0) {
			await runInspect();
			return;
		}
		if (step === 1) {
			prefillMetadata();
			step = 2;
			return;
		}
		if (step === 2) {
			if (!metadataValid) {
				err = 'project name and one hidden relative corpus directory are required';
				return;
			}
			step = 3;
			return;
		}
		if (step === 3) {
			if (delivery === 'direct') {
				if (await rebuildPlan()) step = 4;
			} else if (await prepareCopyPrompt()) {
				step = 4;
			}
			return;
		}
		if (step === 4) {
			step = 5;
			return;
		}
		if (step === 5) {
			step = 6;
		}
	}
	function backStep() {
		err = '';
		if (step > 0) step--;
	}
	async function decision(path: string, decisionMode: 'merge' | 'replace' | 'skip') {
		overrides = { ...overrides, [path]: decisionMode };
		await rebuildPlan();
	}

	async function execute() {
		if (busy || (delivery === 'direct' && (!plan || !reviewed))) return;
		err = '';
		busy = true;
		createdID = '';
		outcomeLines = [];
		writeResult = '';
		writePartial = null;
		try {
			const created = await api.createProject({
				...metadataBody(),
				create_directory: mode === 'new',
				setup_workspace: setupWorkspace,
				setup_profiles: setupProfiles
			});
			createdID = created.project.id;
			outcomeLines = [
				`project ${created.project.id} registered`,
				created.workspace_id ? `workspace #${created.workspace_id} associated` : 'no workspace created',
				created.profiles_created.length ? `launch profiles created: ${created.profiles_created.join(', ')}` : 'no launch profiles created',
				created.profiles_existing.length ? `existing profiles reused: ${created.profiles_existing.join(', ')}` : ''
			].filter(Boolean);
			if (delivery === 'direct' && plan) {
				const written = await api.writeProjectCorpus(created.project.id, plan.plan_hash, overrides);
				writeResult = `${written.result.written.length} files written, ${written.result.bytes} bytes verified`;
			}
			await refreshProjects();
			oncreated(created.project.id);
		} catch (e) {
			writePartial = partialWriteOf(e);
			err = apiErr(e, 'project setup failed');
		} finally {
			busy = false;
		}
	}
	async function copyPromptNow() {
		if (!copyPrompt) return;
		try {
			await copyText(copyPrompt);
			copied = true;
			setTimeout(() => (copied = false), 1800);
		} catch {
			err = 'clipboard copy failed — select the prompt text manually';
		}
	}
</script>

<div class="wiz">
	<div class="whead">
		<div>
			<div class="wtitle">project bootstrap</div>
			<div class="wstep">step {step + 1} of 7 · {stepNames[step]}</div>
		</div>
		<button class="wx" aria-label="close wizard" onclick={oncancel}>✕</button>
	</div>
	<div class="wdots" aria-hidden="true">
		{#each stepNames as _, i}<span class:on={i <= step}></span>{/each}
	</div>
	{#if err}<div class="werr">{err}</div>{/if}
	{#if writePartial}
		<div class="werr" role="alert">
			<b>partial write — not rolled back:</b> {writePartial.length} file{writePartial.length === 1 ? '' : 's'} were written and read-back verified before the failure:
			{#each writePartial as path}<code class="pwpath">{path}</code>{/each}
			Reconcile repository truth, then review a fresh plan from the project detail surface.
		</div>
	{/if}
	{#if notice}<div class="wnote">{notice}</div>{/if}

	{#if step === 0}
		<div class="wsec">
			<div class="wlabel">project directory</div>
			<div class="modegrid">
				<button class:on={mode === 'existing'} onclick={() => (mode = 'existing')}>existing directory</button>
				<button class:on={mode === 'new'} onclick={() => (mode = 'new')}>new empty directory</button>
			</div>
			<label>provider root path
				<input bind:value={rootPath} placeholder="/projects/my-repo" autocapitalize="off" autocorrect="off" spellcheck="false" />
			</label>
			<div class="whint">Use a path under a declared local file root. Project OS does not clone, initialize git, or scaffold application code.</div>
		</div>
	{:else if step === 1}
		{#if inspection}
			<div class="wsec">
				<div class="wlabel">inspection truth</div>
				<div class="facts">
					<span>path</span><code>{inspection.path}</code>
					<span>exists</span><b>{inspection.exists ? 'yes' : 'no'}</b>
					<span>directory</span><b>{inspection.is_dir ? 'yes' : 'no'}</b>
					<span>creation required</span><b>{inspection.requires_create ? 'yes' : 'no'}</b>
					<span>git present</span><b>{inspection.git ? 'yes' : 'no'}</b>
					<span>secret-shaped files</span><b>{inspection.enumeration_error ? 'unknown' : inspection.secret_file_count}</b>
				</div>
				{#if inspection.enumeration_error}
					<div class="werr">root directory could not be fully enumerated ({inspection.enumeration_error}) — secret-file count and top-level truth are partial, not zero</div>
				{/if}
				{#if existingRegistration}
					<div class="werr">this root is already registered as {existingRegistration.name}; continuing will conflict at creation</div>
				{/if}
				<div class="wlabel">existing instruction/corpus truth</div>
				<div class="kvlist">
					{#each Object.entries(inspection.existing) as [path, state]}
						<div><code>{path}</code><span>{state}</span></div>
					{/each}
				</div>
				<div class="wlabel">stack evidence</div>
				{#if inspection.stack_evidence.length === 0}<div class="whint">no stack marker files detected — commands remain operator-confirmed</div>{/if}
				{#each inspection.stack_evidence as fact}
					<div class="evrow"><b>{fact.message}</b><span>{fact.evidence}</span></div>
				{/each}
				<div class="wlabel">installed agents</div>
				<div class="chiplist">{#each inspection.agents as agent}<span>{agent}</span>{:else}<em>none detected</em>{/each}</div>
				{#if inspection.open_questions.length > 0}
					<div class="wlabel">open questions</div>
					{#each inspection.open_questions as q}<div class="question">{q}</div>{/each}
				{/if}
			</div>
		{/if}
	{:else if step === 2}
		<div class="wsec">
			<div class="wlabel">confirm metadata — empty facts stay open questions</div>
			<label>project name<input bind:value={name} autocapitalize="off" /></label>
			<label>purpose / goal<textarea rows="3" bind:value={purpose} placeholder="operator-confirmed outcome; leave unresolved facts open"></textarea></label>
			<div class="twocol">
				<label>stage<select bind:value={stage}>{#each stages as x}<option value={x}>{x}</option>{/each}</select></label>
				<label>repository state<select bind:value={repoState}>{#each repoStates as x}<option value={x}>{x}</option>{/each}</select></label>
			</div>
			<div class="twocol">
				<label>rigor<select value={rigor} onchange={(e) => selectRigor(e.currentTarget.value)}>
					{#each profileInfos as p}<option value={p.profile}>{p.profile} · v{p.version}</option>{/each}
				</select></label>
				<label>corpus directory<input bind:value={corpusDir} autocapitalize="off" /></label>
			</div>
			{#if selectedProfile}<div class="whint">{selectedProfile.description} · {selectedProfile.files.length} canonical files</div>{/if}
			<div class="wlabel">compatibility bridges — pointers only, never duplicated canon</div>
			<div class="chips">
				{#each selectedProfile?.bridges ?? [] as bridge}
					<button class:on={selectedBridges.includes(bridge)} onclick={() => (selectedBridges = toggleItem(selectedBridges, bridge))}>{bridgeNames[bridge] ?? bridge}</button>
				{/each}
			</div>
			<div class="wlabel">agent CLIs for handoffs/profile setup</div>
			<div class="chips">
				{#each inspection?.agents ?? [] as agent}
					<button class:on={selectedAgents.includes(agent)} onclick={() => (selectedAgents = toggleItem(selectedAgents, agent))}>{agent}</button>
				{/each}
			</div>
			<label>additional agents (comma-separated)<input bind:value={agentCustom} autocapitalize="off" placeholder="agent-cli" /></label>
			<label>surfaces (comma-separated)<input bind:value={surfacesText} autocapitalize="off" placeholder="web, api, cli" /></label>
			<div class="wlabel">stack facts — presence evidence is real; exact commands remain operator-confirmed</div>
			{#each stackRows as row, i}
				<div class="stackrow">
					<input aria-label={`stack key ${i + 1}`} bind:value={row.key} placeholder="go" autocapitalize="off" />
					<input aria-label={`stack command ${i + 1}`} bind:value={row.command} placeholder="verification command or blank" autocapitalize="off" />
					<button aria-label="remove stack row" onclick={() => (stackRows = stackRows.filter((_, j) => j !== i))}>✕</button>
				</div>
			{/each}
			<button class="secondary" onclick={() => (stackRows = [...stackRows, { key: '', command: '' }])}>+ stack fact</button>
			<label>evidence facts (one per line)<textarea rows="4" bind:value={evidenceText}></textarea></label>
			<label>open questions (one per line)<textarea rows="4" bind:value={openQuestionsText}></textarea></label>
		</div>
	{:else if step === 3}
		<div class="wsec">
			<div class="wlabel">choose delivery</div>
			<button class="choice" class:on={delivery === 'direct'} onclick={() => (delivery = 'direct')}>
				<b>direct-write plan</b>
				<span>backend-generated exact plan/diff; explicit confirmation; brokered and audited write</span>
			</button>
			<button class="choice" class:on={delivery === 'copy'} onclick={() => (delivery = 'copy')}>
				<b>copy-mode prompt</b>
				<span>backend-assembled prompt for the operator to copy into an agent; Terminu never sends it</span>
			</button>
		</div>
	{:else if step === 4}
		{#if delivery === 'direct'}
			<div class="wsec">
				<div class="wlabel">review exact plan and per-file decisions</div>
				<ProjectPlanReview {plan} {overrides} {busy} ondecision={(path, mode) => void decision(path, mode)} />
			</div>
		{:else}
			<div class="wsec">
				<div class="wlabel">copy-mode prompt · {copySource}</div>
				<pre class="prompt">{copyPrompt}</pre>
				<button class="secondary wide" onclick={() => void copyPromptNow()}>{copied ? 'copied' : 'copy prompt'}</button>
				<div class="whint">Copy is explicit and browser-local. Nothing is pasted, typed, or sent automatically.</div>
			</div>
		{/if}
	{:else if step === 5}
		<div class="wsec">
			<div class="wlabel">optional workspace/profile setup</div>
			<label class="check"><input type="checkbox" bind:checked={setupWorkspace} /> create/reuse a project-associated workspace</label>
			<label class="check"><input type="checkbox" bind:checked={setupProfiles} /> create project-associated launch profiles for selected agents</label>
			<div class="whint">Profiles are ordinary §05 launch profiles with the project root as cwd. They do not auto-start or control agents.</div>
		</div>
	{:else}
		<div class="wsec">
			{#if !createdID}
				<div class="wlabel">explicit confirmation</div>
				<div class="summary">
					<div><span>project</span><b>{name}</b></div>
					<div><span>root</span><code>{rootPath}</code></div>
					<div><span>delivery</span><b>{delivery === 'direct' ? `${writeCount} planned corpus writes` : 'copy-mode prompt only'}</b></div>
					<div><span>setup</span><b>{setupWorkspace ? 'workspace' : 'no workspace'} · {setupProfiles ? `${metadataBody().agents?.length ?? 0} agent profiles` : 'no profiles'}</b></div>
				</div>
				{#if delivery === 'direct'}
					<label class="check confirmcheck"><input type="checkbox" bind:checked={reviewed} /> I reviewed the exact plan/diff and understand repository files will be written</label>
				{:else}
					<label class="check confirmcheck"><input type="checkbox" bind:checked={reviewed} /> I understand Terminu registers operational metadata only; corpus authoring remains a reviewed agent workflow</label>
				{/if}
			{:else}
				<div class="wlabel">bootstrap result</div>
				{#each outcomeLines as line}<div class="resultrow">{line}</div>{/each}
				{#if writeResult}<div class="resultrow write">{writeResult}</div>{/if}
				<div class="commitnote">Review the repository diff and commit through the project's normal workflow. Terminu never commits or hides repository truth.</div>
				{#if delivery === 'copy' && copyPrompt}
					<pre class="prompt small">{copyPrompt}</pre>
					<button class="secondary wide" onclick={() => void copyPromptNow()}>{copied ? 'copied' : 'copy prompt again'}</button>
				{/if}
				<button class="primary wide" onclick={() => onopen(createdID)}>open project detail</button>
			{/if}
		</div>
	{/if}

	<div class="wnav">
		<button class="secondary" disabled={step === 0 || busy || createdID !== ''} onclick={backStep}>back</button>
		{#if !createdID}
			{#if step < 6}
				<button class="primary" disabled={busy || (step === 0 && !canInspect) || (step === 2 && !metadataValid)} onclick={() => void nextStep()}>{step === 0 ? 'inspect' : 'continue'}</button>
			{:else}
				<button class="primary" disabled={busy || !reviewed || (delivery === 'direct' && !plan)} onclick={() => void execute()}>{busy ? 'working…' : delivery === 'direct' ? 'create + write corpus' : 'create project'}</button>
			{/if}
		{:else}
			<button class="secondary" onclick={oncancel}>close</button>
		{/if}
	</div>
</div>

<style>
	.wiz{display:flex;flex-direction:column;min-height:0;flex:1;color:#d7e1f0;font:13px ui-monospace,monospace}.whead{display:flex;align-items:flex-start;gap:8px;padding:2px 2px 8px}.wtitle{color:#e6f2ff;font-size:14px;font-weight:600}.wstep,.whint{color:#7b8ca3;font-size:10px;line-height:1.35}.wx{margin-left:auto;min-width:44px;min-height:44px;border:0;background:transparent;color:#4a5568}.wdots{display:grid;grid-template-columns:repeat(7,1fr);gap:4px;margin-bottom:10px}.wdots span{height:3px;border-radius:2px;background:#172033}.wdots span.on{background:#2b7fff}.werr{margin:6px 0;padding:8px;border:1px solid #664422;border-radius:8px;background:#241b0d;color:#ffd28a;font-size:11px}.wnote{color:#83e0aa;font-size:11px}.wsec{display:flex;flex-direction:column;gap:9px;padding-bottom:12px}.wlabel{color:#9fc4ff;font-size:11px;font-weight:600;margin-top:4px}label{display:flex;flex-direction:column;gap:4px;color:#9aabc2;font-size:11px}input,select,textarea{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}textarea{resize:vertical;line-height:1.35}.modegrid,.twocol{display:grid;grid-template-columns:1fr 1fr;gap:7px}.modegrid button,.chips button,.secondary,.primary,.choice,.stackrow button{min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;padding:8px 10px;font:inherit}.modegrid button.on,.chips button.on,.choice.on{border-color:#2b7fff;background:#102a4a;color:#e6f2ff}.facts{display:grid;grid-template-columns:auto 1fr;gap:5px 10px;font-size:11px}.facts span,.kvlist span{color:#7b8ca3}.facts code,.kvlist code,.summary code{color:#d7e1f0;overflow-wrap:anywhere}.kvlist{display:grid;grid-template-columns:1fr 1fr;gap:5px}.kvlist div{display:flex;justify-content:space-between;gap:8px;border-bottom:1px solid #172033;padding:4px 0}.evrow,.question,.resultrow{padding:6px 0;border-bottom:1px solid #172033}.evrow b{display:block;font-size:11px}.evrow span{color:#7b8ca3;font-size:10px}.chiplist{display:flex;flex-wrap:wrap;gap:5px}.chiplist span,.chiplist em{border:1px solid #22304a;border-radius:6px;padding:5px 8px;color:#9aabc2}.chips{display:flex;flex-wrap:wrap;gap:6px}.stackrow{display:grid;grid-template-columns:1fr 1.4fr 44px;gap:5px;align-items:center}.choice{display:flex;flex-direction:column;align-items:flex-start;gap:5px;text-align:left}.choice span{color:#7b8ca3;font-size:10px;line-height:1.35}.pwpath{display:block;color:#ffd28a;overflow-wrap:anywhere;margin-top:2px}.prompt{white-space:pre-wrap;overflow-wrap:anywhere;max-height:38vh;overflow:auto;margin:0;padding:10px;border:1px solid #22304a;border-radius:8px;background:#090d13;color:#e6f2ff;font-size:10px;line-height:1.4}.prompt.small{max-height:24vh}.check{display:flex;flex-direction:row;align-items:center;gap:9px;min-height:44px;color:#d7e1f0}.check input{width:20px;min-height:20px}.confirmcheck{border:1px solid #664422;border-radius:8px;background:#241b0d;padding:8px;color:#ffd28a}.summary{display:flex;flex-direction:column;gap:6px}.summary div{display:flex;justify-content:space-between;gap:10px;border-bottom:1px solid #172033;padding:5px 0}.summary span{color:#7b8ca3}.summary b{text-align:right}.resultrow.write{color:#83e0aa}.commitnote{padding:9px;border:1px solid #1f5b38;border-radius:8px;background:#0d2418;color:#83e0aa;line-height:1.4}.wnav{position:sticky;bottom:0;display:grid;grid-template-columns:1fr 1fr;gap:8px;padding:10px 0 2px;background:#0a0f16}.primary{background:#12395f;color:#e6f2ff}.primary:disabled,.secondary:disabled{opacity:.45}.wide{width:100%}
</style>
