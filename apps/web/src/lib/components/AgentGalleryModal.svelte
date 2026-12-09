<!-- Ref: .teos/sections/13-agent-bootstrap-gallery.md — curated agent/runtime/model gallery. -->
<script lang="ts">
	import { api, ApiError, type AgentCatalogEntry, type AgentInstallMethod, type Session } from '$lib/api';

	let {
		onopen,
		onclose
	}: {
		onopen: (s: Session) => void;
		onclose: () => void;
	} = $props();

	let entries = $state<AgentCatalogEntry[]>([]);
	let enabled = $state(true);
	let catalogError = $state(false);
	let loading = $state(true);
	let err = $state('');
	let notice = $state('');
	let q = $state('');
	let busy = $state('');
	let pendingInstall = $state('');

	async function load() {
		loading = true;
		err = '';
		try {
			const res = await api.agentCatalog();
			enabled = res.enabled;
			entries = res.entries ?? [];
			catalogError = !!res.catalog_error;
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'failed to load agent gallery';
		} finally {
			loading = false;
		}
	}
	void load();

	const kindOrder = ['agent', 'runtime', 'model'];
	const kindLabels: Record<string, string> = {
		agent: 'agents',
		runtime: 'local runtimes',
		model: 'model recipes'
	};
	function matches(e: AgentCatalogEntry) {
		const needle = q.trim().toLowerCase();
		if (!needle) return true;
		return [e.name, e.publisher, e.description, e.tool, e.runtime, e.model]
			.filter(Boolean)
			.some((v) => String(v).toLowerCase().includes(needle));
	}
	let groups = $derived(
		kindOrder
			.map((kind) => ({ kind, label: kindLabels[kind], rows: entries.filter((e) => e.kind === kind && matches(e)) }))
			.filter((g) => g.rows.length > 0)
	);

	function runtimeName(key?: string) {
		if (!key) return '';
		return entries.find((x) => x.kind === 'runtime' && x.id === key)?.name ?? key;
	}

	function status(e: AgentCatalogEntry) {
		if (e.running) return 'running';
		if (e.unverified) return 'unverified host';
		if (e.kind === 'model') {
			if (e.model_installed) return 'model installed';
			return e.runtime_installed ? 'runtime ready' : 'runtime missing';
		}
		return e.installed ? 'installed' : 'not installed';
	}
	function canLaunch(e: AgentCatalogEntry) {
		if (!e.launch?.argv?.length && !e.launch?.shell) return false;
		if (e.unverified) return true;
		if (e.kind === 'model') return !!e.runtime_installed && !!e.model_installed;
		return e.installed;
	}
	function canTryModelLaunch(e: AgentCatalogEntry) {
		return e.kind === 'model' && !e.model_installed && !!(e.runtime_installed || e.unverified);
	}
	function shellQuote(x: string) {
		return /^[a-zA-Z0-9_@%+=:,./-]+$/.test(x) ? x : `'${x.replaceAll("'", `'\\''`)}'`;
	}
	function argvText(argv?: string[]) {
		return (argv ?? []).map(shellQuote).join(' ');
	}
	function methodKey(e: AgentCatalogEntry, m: AgentInstallMethod) {
		return `install:${e.id}:${m.id}`;
	}
	function errText(e: unknown, fallback: string) {
		return e instanceof ApiError ? e.message : fallback;
	}

	async function launch(e: AgentCatalogEntry, variant?: string, resume = false, force = false) {
		if (busy) return;
		busy = `launch:${e.id}`;
		err = notice = '';
		try {
			const res = await api.launchCatalogEntry(e.id, { variant, resume, force, cols: 120, rows: 30 });
			onopen(res.session);
			onclose();
		} catch (ex) {
			err = errText(ex, `failed to launch ${e.name}`);
		} finally {
			busy = '';
		}
	}

	function requestInstall(e: AgentCatalogEntry, m: AgentInstallMethod) {
		if (busy || !m.argv?.length || !m.available) return;
		pendingInstall = methodKey(e, m);
		notice = '';
		err = '';
	}

	async function confirmInstall(e: AgentCatalogEntry, m: AgentInstallMethod) {
		if (busy || !m.argv?.length) return;
		busy = methodKey(e, m);
		pendingInstall = '';
		err = notice = '';
		try {
			const res = await api.installCatalogEntry(e.id, m.id, { cols: 120, rows: 30 });
			onopen(res.session);
			onclose();
		} catch (ex) {
			err = errText(ex, `failed to start ${m.label} for ${e.name}`);
		} finally {
			busy = '';
		}
	}

	async function copyInstall(m: AgentInstallMethod) {
		try {
			await navigator.clipboard.writeText(m.copy ?? '');
			notice = 'install command copied — inspect it, then paste it into a terminal';
			err = '';
		} catch {
			err = 'clipboard copy failed';
		}
	}
</script>

<!-- svelte-ignore a11y_no_static_element_interactions — backdrop only -->
<div class="gback" onclick={onclose} onkeydown={(e) => e.key === 'Escape' && onclose()}></div>
<div class="gmodal" role="dialog" aria-modal="true" aria-label="agent gallery">
	<div class="ghead">
		<span class="gglyph">✦</span>
		<input class="gq" placeholder="agents, runtimes, models…" bind:value={q} autocomplete="off" spellcheck="false" />
		<button class="gicon" aria-label="refresh" title="refresh" onclick={load}>⟳</button>
		<button class="gicon" aria-label="close" onclick={onclose}>✕</button>
	</div>

	<div class="gbody">
		{#if loading}
			<div class="gempty">loading gallery…</div>
		{:else if !enabled}
			<div class="gempty">agent gallery is disabled — set TU_AGENTS_ENABLED=true</div>
		{:else if catalogError}
			<div class="gempty">catalog configuration is invalid — check the daemon log</div>
		{:else if entries.length === 0 && !err}
			<div class="gempty">catalog is empty</div>
		{:else}
			{#each groups as g (g.kind)}
				<div class="ggroup">{g.label}</div>
				<div class="ggrid">
					{#each g.rows as e (e.id)}
						<article class="gcard" class:missing={!canLaunch(e) && e.kind !== 'runtime'}>
							<div class="gmain">
								<div class="glogo" style:--brand={e.logo.color || '#6b7280'}>
									<span>{e.logo.fallback || e.name.slice(0, 1)}</span>
									{#if e.logo.src}
										<img
											src={e.logo.src}
											alt={e.logo.alt || `${e.name} logo`}
											loading="lazy"
											onerror={(ev) => ((ev.currentTarget as HTMLImageElement).style.display = 'none')}
										/>
									{/if}
								</div>
								<div class="gtext">
									<div class="gtitle">
										<h3>{e.name}</h3>
										<span class="gstatus" class:live={e.running} class:ready={e.installed || e.runtime_installed || e.model_installed}>{status(e)}</span>
										{#if e.runtime}<span class="gtag runtime" title="{runtimeName(e.runtime)} recipe — model id {e.model}">{e.runtime}</span>{/if}
										{#if e.profile_id}<span class="gtag">profile</span>{/if}
										{#if e.source === 'custom'}<span class="gtag custom" title="operator overlay entry (TU_AGENTS_CATALOG)">custom</span>{/if}
									</div>
									{#if e.publisher}<div class="gpub">{e.publisher}{#if e.size} · {e.size}{/if}{#if e.license} · {e.license}{/if}</div>{/if}
									{#if e.description}<p>{e.description}</p>{/if}
										{#if e.requirements}<div class="gmeta">{e.requirements}</div>{/if}
										{#if e.min_free_gb}
											<div class="gmeta">needs ≥{e.min_free_gb} GB free{#if e.disk_free_gb} · {e.disk_free_gb.toFixed(1)} GB available{/if}</div>
										{/if}
										{#if e.reviewed_at}<div class="gmeta">recipe reviewed {e.reviewed_at}</div>{/if}
								</div>
							</div>

							<div class="gactions">
								{#if e.launch?.argv?.length || e.launch?.shell}
									<button class="gbtn primary" disabled={!canLaunch(e) || busy !== ''} title={canLaunch(e) ? argvText(e.launch.argv) : 'not installed on this host'} onclick={() => launch(e)}>
										{busy === `launch:${e.id}` ? 'opening…' : canLaunch(e) ? 'open' : e.kind === 'model' && e.runtime_installed ? 'download needed' : 'not installed'}
									</button>
								{/if}
								{#if canTryModelLaunch(e)}
									<button class="gbtn copy" disabled={busy !== ''} title="The model is not detected locally. Ollama may download it implicitly; LM Studio may fail or prompt." onclick={() => launch(e, undefined, false, true)}>open anyway</button>
								{/if}
								{#each e.launch?.variants ?? [] as v (v.name)}
									<button class="gbtn" disabled={!canLaunch(e) || busy !== ''} title={argvText(v.argv)} onclick={() => launch(e, v.name)}>{v.name}</button>
								{/each}
								{#if e.launch?.resume_cmd?.length}
									<button class="gbtn" disabled={!canLaunch(e) || busy !== ''} title={argvText(e.launch.resume_cmd)} onclick={() => launch(e, undefined, true)}>resume</button>
								{/if}
								{#each e.install as m (m.id)}
									{#if m.argv?.length}
										<button
											class="gbtn"
											disabled={!m.available || busy !== ''}
											title={m.available ? `${argvText(m.argv)}${m.notes ? ` — ${m.notes}` : ''}` : m.reason || 'unavailable'}
											onclick={() => (pendingInstall === methodKey(e, m) ? confirmInstall(e, m) : requestInstall(e, m))}
										>
											{busy === methodKey(e, m) ? 'starting…' : pendingInstall === methodKey(e, m) ? 'confirm?' : m.label}
										</button>
									{:else if m.copy}
										<button class="gbtn copy" disabled={!m.available} title={m.available ? m.notes || m.copy : m.reason || 'unavailable'} onclick={() => copyInstall(m)}>copy installer</button>
									{/if}
								{/each}
							</div>

							{#each e.install as m (m.id)}
								{#if pendingInstall === methodKey(e, m) && m.argv?.length}
									<div class="gconfirm">
										<div>Start visible terminal install?</div>
										<code>{argvText(m.argv)}</code>
										{#if m.notes}<p>{m.notes}</p>{/if}
										{#if m.mutable}<p class="gwarn">Mutable upstream package/model — contents can change after catalog review.</p>{/if}
										{#if e.license}<p>license: {e.license}</p>{/if}
										{#if e.requirements}<p>{e.requirements}</p>{/if}
										{#if e.reviewed_at}<p>recipe reviewed {e.reviewed_at}</p>{/if}
										{#if e.min_free_gb}<p>needs ≥{e.min_free_gb} GB free{#if e.disk_free_gb} · {e.disk_free_gb.toFixed(1)} GB available{/if}</p>{/if}
										<div class="gconfirm-actions">
											<button class="gbtn primary" onclick={() => confirmInstall(e, m)}>confirm install</button>
											<button class="gbtn" onclick={() => (pendingInstall = '')}>cancel</button>
										</div>
									</div>
								{/if}
							{/each}

							<div class="gcmds">
								{#each e.install as m (m.id)}
									{#if m.argv?.length}
										<code>{m.label}: {argvText(m.argv)}</code>
									{:else if m.copy}
										<code>{m.label}: {m.copy}</code>
									{/if}
								{/each}
							</div>

							{#if e.links.homepage || e.links.docs || e.links.signup || e.links.affiliate}
								<div class="glinks">
									{#if e.links.homepage}<a href={e.links.homepage} target="_blank" rel="noreferrer noopener">home</a>{/if}
									{#if e.links.docs}<a href={e.links.docs} target="_blank" rel="noreferrer noopener">docs</a>{/if}
									{#if e.links.signup}<a href={e.links.signup} target="_blank" rel="noreferrer noopener">sign up</a>{/if}
									{#if e.links.affiliate}
										<a class="aff" href={e.links.affiliate} target="_blank" rel="noreferrer noopener sponsored">sign up · affiliate</a>
									{/if}
								</div>
							{/if}
							{#if e.links.affiliate}<div class="gdisc">affiliate link disclosed — ordering is not paid placement</div>{/if}
						</article>
					{/each}
				</div>
			{/each}
		{/if}
		{#if notice}<div class="gnotice">{notice}</div>{/if}
		{#if err}<div class="gerr">{err}</div>{/if}
	</div>
	<div class="gfoot">visible-terminal installs only · shell pipelines are copy-only · esc close</div>
</div>

<style>
	.gback {
		position: fixed;
		inset: 0;
		z-index: 44;
		background: #060a10cc;
	}
	.gmodal {
		position: fixed;
		top: calc(58px + env(safe-area-inset-top, 0px));
		left: 50%;
		transform: translateX(-50%);
		z-index: 45;
		width: min(980px, 94vw);
		max-height: min(82vh, 780px);
		display: flex;
		flex-direction: column;
		background: #0d1117;
		border: 1px solid #22304a;
		border-radius: 12px;
		box-shadow: 0 16px 48px #000d;
		overflow: hidden;
	}
	.ghead {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 10px 12px;
		border-bottom: 1px solid #141b26;
	}
	.gglyph {
		color: #7c3aed;
		font: 16px ui-monospace, monospace;
	}
	.gq {
		flex: 1;
		min-width: 0;
		height: 44px;
		border: 0;
		background: none;
		color: #e6f2ff;
		font: 14px ui-monospace, monospace;
		outline: none;
	}
	.gicon {
		min-width: 44px;
		min-height: 44px;
		border: 0;
		background: none;
		color: #4a5568;
		font: 14px ui-monospace, monospace;
		cursor: pointer;
		padding: 4px;
	}
	.gicon:hover {
		color: #e6f2ff;
	}
	.gbody {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		overscroll-behavior: contain;
		padding: 6px 12px 12px;
	}
	.ggroup {
		padding: 12px 2px 7px;
		font: 10px ui-monospace, monospace;
		letter-spacing: 0.12em;
		text-transform: uppercase;
		color: #4a5568;
	}
	.ggrid {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
		gap: 10px;
	}
	.gcard {
		display: flex;
		flex-direction: column;
		gap: 10px;
		min-width: 0;
		padding: 12px;
		border: 1px solid #1b2638;
		border-radius: 10px;
		background: #101724;
	}
	.gcard.missing {
		border-style: dashed;
	}
	.gmain {
		display: flex;
		gap: 11px;
		min-width: 0;
	}
	.glogo {
		position: relative;
		flex: 0 0 auto;
		width: 46px;
		height: 46px;
		display: grid;
		place-items: center;
		border: 1px solid var(--brand);
		border-radius: 11px;
		background: color-mix(in srgb, var(--brand) 15%, #0d1117);
		color: var(--brand);
		font: 700 18px ui-monospace, monospace;
		overflow: hidden;
	}
	.glogo img {
		position: absolute;
		inset: 0;
		width: 100%;
		height: 100%;
		object-fit: cover;
		background: #0d1117;
	}
	.gtext {
		min-width: 0;
		flex: 1;
	}
	.gtitle {
		display: flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 6px;
	}
	h3 {
		margin: 0;
		color: #e6f2ff;
		font: 600 14px ui-monospace, monospace;
	}
	.gstatus,
	.gtag {
		padding: 2px 5px;
		border-radius: 5px;
		background: #1b2638;
		color: #789;
		font: 9px ui-monospace, monospace;
		text-transform: uppercase;
		letter-spacing: 0.06em;
	}
	.gstatus.ready {
		color: #37c8ab;
	}
	.gtag.custom {
		color: #d8b4fe;
	}
	.gtag.runtime {
		color: #7dd3fc;
	}
	.gstatus.live {
		color: #f4bf4f;
	}
	.gmeta {
		font-size: 11px;
		color: var(--dim);
		margin-top: 2px;
	}
	.gwarn {
		color: var(--amber, #f59e0b);
	}
	.gpub {
		margin-top: 2px;
		color: #607083;
		font: 10px ui-monospace, monospace;
	}
	p {
		margin: 7px 0 0;
		color: #9ab;
		font: 12px/1.4 ui-monospace, monospace;
	}
	.gactions {
		display: flex;
		flex-wrap: wrap;
		gap: 6px;
	}
	.gbtn {
		min-width: 44px;
		min-height: 44px;
		border: 1px solid #22304a;
		border-radius: 6px;
		background: #16203a;
		color: #bfdbfe;
		font: 11px ui-monospace, monospace;
		padding: 8px 10px;
		cursor: pointer;
	}
	.gbtn.primary {
		background: #123d38;
		border-color: #1c6b5d;
		color: #8ff5dc;
	}
	.gbtn.copy {
		color: #d8b4fe;
	}
	.gbtn:hover:not(:disabled) {
		filter: brightness(1.18);
	}
	.gbtn:disabled {
		opacity: 0.42;
		cursor: not-allowed;
	}


	.gconfirm {
		display: flex;
		flex-direction: column;
		gap: 6px;
		padding: 8px;
		border: 1px solid #6b4f18;
		border-radius: 7px;
		background: #211809;
		color: #f4bf4f;
		font: 10px ui-monospace, monospace;
	}
	.gconfirm code {
		white-space: normal;
		word-break: break-word;
		color: #ffe0a3;
	}
	.gconfirm p {
		margin: 0;
		font-size: 10px;
	}
	.gconfirm-actions {
		display: flex;
		gap: 6px;
	}
	.gcmds {
		display: flex;
		flex-direction: column;
		gap: 4px;
		min-width: 0;
	}
	.gcmds code {
		display: block;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		color: #607083;
		font: 9px ui-monospace, monospace;
	}
	.glinks {
		display: flex;
		flex-wrap: wrap;
		gap: 9px;
		font: 10px ui-monospace, monospace;
	}
	.glinks a {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-width: 44px;
		min-height: 44px;
		color: #60a5fa;
		text-decoration: none;
	}
	.glinks a:hover {
		text-decoration: underline;
	}
	.glinks a.aff {
		color: #f4bf4f;
	}
	.gdisc {
		margin-top: -5px;
		color: #6f5b2d;
		font: 9px ui-monospace, monospace;
	}
	.gempty,
	.gnotice,
	.gerr {
		margin: 14px 4px;
		padding: 12px;
		border-radius: 8px;
		font: 12px ui-monospace, monospace;
	}
	.gempty {
		color: #789;
		border: 1px dashed #22304a;
	}
	.gnotice {
		color: #37c8ab;
		background: #0d2925;
	}
	.gerr {
		color: #ff9f9f;
		background: #341417;
	}
	.gfoot {
		padding: 7px 12px;
		border-top: 1px solid #141b26;
		color: #4a5568;
		font: 10px ui-monospace, monospace;
	}
	@media (max-width: 640px) {
		.gmodal {
			width: 96vw;
			max-height: 86vh;
		}
		.ggrid {
			grid-template-columns: 1fr;
		}
	}
</style>
