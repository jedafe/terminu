<!-- Ref: .teos/sections/14-prompt-builder.md — touch-native composition.
     All schema, surface, assembly, and persistence data comes from backend
     routes; no prompt is assembled locally. Copy is explicit and browser-local. -->
<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { get } from 'svelte/store';
	import { api, ApiError, type BuilderField, type BuilderPack, type BuilderSchema, type BuilderSurface, type BuilderTemplate } from '$lib/api';
	import { me } from '$lib/stores';
	import { copyText } from '$lib/clipboard';
	import { insertDenialText, type InsertOutcome } from '$lib/insert-text';
	import BuilderChoiceEditor, { type BuilderChoice } from './BuilderChoiceEditor.svelte';
	import { duplicateChoiceValues, mergeDraftValues, normalizeChoiceDraft, parseBuilderNumberInput, uniqueTemplateKey } from '$lib/builderSchema';

	let {
		sessionId = '',
		onclose,
		oninserttext
	}: {
		sessionId?: string;
		onclose: () => void;
		oninserttext?: (sessionId: string, payload: string) => Promise<InsertOutcome>;
	} = $props();

	type DeleteTarget = { kind: 'field'; row: BuilderField } | { kind: 'template'; row: BuilderTemplate };
	type SchemaEditorComponent = typeof import('./BuilderSchemaEditor.svelte').default;


	let schema = $state<BuilderSchema | null>(null);
	let allFields = $state<BuilderField[]>([]);
	let allTemplates = $state<BuilderTemplate[]>([]);
	let adminRowsState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
	let adminRowsError = $state('');
	let surface = $state<BuilderSurface | null>(null);
	let err = $state('');
	let notice = $state('');
	let packKey = $state('');
	let templateId = $state(0);
	let values = $state<Record<string, unknown>>({});
	let drafts = $state<Record<string, Record<string, unknown>>>({});
	let templateDrafts = $state<Record<string, number>>({});
	let preview = $state('');
	let assembling = $state(false);
	let assemblyValid = $state(false);
	let stale = $state(false);
	let copied = $state(false);
	let insertBusy = $state(false);
	let insertNote = $state('');
	let openPacks = $state<Record<string, boolean>>({});
	let activeField = $state('');
	let saveKey = $state('');
	let saveName = $state('');
	let addOpen = $state(false);
	let addTemplateOpen = $state(false);
	let fieldPack = $state('');
	let fieldKey = $state('');
	let fieldLabel = $state('');
	let fieldType = $state<BuilderField['type']>('text');
	let fieldHelp = $state('');
	let fieldFragment = $state('{{value}}');
	let addOptionDraft = $state<BuilderChoice[]>([]);
	let newTemplatePack = $state('');
	let newTemplateKey = $state('');
	let newTemplateName = $state('');
	let newTemplateDescription = $state('');
	let newTemplateSkeleton = $state('');
	let editKind = $state<'field' | 'template' | ''>('');
	let editID = $state(0);
	let editRow = $state<BuilderField | BuilderTemplate | null>(null);
	let pendingDelete = $state<DeleteTarget | null>(null);
	let adminBusy = $state(false);
	let SchemaEditorComponent = $state<SchemaEditorComponent | null>(null);
	let schemaEditorPromise: Promise<void> | null = null;
	let asmTimer: ReturnType<typeof setTimeout> | undefined;
	let assembleSeq = 0;
	let loadSeq = 0;
	let adminSeq = 0;
	let surfaceSeq = 0;

	const pack = $derived(schema?.packs.find((p) => p.pack === packKey) ?? schema?.packs[0]);
	const template = $derived(pack?.templates.find((t) => t.id === templateId) ?? pack?.templates[0]);
	const isAdmin = $derived($me?.role === 'admin');
	const fieldsReadyForEditor = $derived(adminRowsState === 'ready');
	// ADR-015 insert-no-enter is a single-line operator-review affordance.
	// Project OS prompts are usually multiline, so copy remains the baseline;
	// when the text is single-line the backend classifier still makes the
	// final context decision and its denial vocabulary is rendered verbatim.
	const previewBytes = $derived(new TextEncoder().encode(preview).length);
	const previewMultiline = $derived(preview.includes('\n') || preview.includes('\r'));
	const insertPayloadLimit = 4096; // wire-catalogued ADR-015 cap, not a tunable
	const insertUnavailable = $derived(
		!sessionId || !oninserttext || !($me?.insert_text ?? false) || !assemblyValid || stale || assembling ||
			preview === '' || previewMultiline || previewBytes > insertPayloadLimit
	);

	async function loadAdminRows() {
		const seq = ++adminSeq;
		if (get(me)?.role !== 'admin') {
			allFields = [];
			allTemplates = [];
			adminRowsState = 'ready';
			adminRowsError = '';
			return;
		}
		adminRowsState = 'loading';
		adminRowsError = '';
		try {
			const [fields, templates] = await Promise.all([api.builderFields(), api.builderTemplates()]);
			if (seq !== adminSeq) return;
			allFields = fields;
			allTemplates = templates;
			adminRowsState = 'ready';
		} catch (e) {
			if (seq !== adminSeq) return;
			adminRowsState = 'error';
			adminRowsError = e instanceof ApiError ? e.message : 'schema administration rows failed to load';
		}
	}

	function ensureSchemaEditor() {
		if (SchemaEditorComponent || schemaEditorPromise) return;
		schemaEditorPromise = import('./BuilderSchemaEditor.svelte')
			.then((mod) => {
				SchemaEditorComponent = mod.default;
			})
			.catch(() => {
				schemaEditorPromise = null;
				err = 'schema editor failed to load — retry';
			});
	}

	async function load() {
		const seq = ++loadSeq;
		err = '';
		try {
			const next = await api.builderSchema();
			if (seq !== loadSeq) return;
			schema = next;
			for (const p of next.packs) if (openPacks[p.pack] === undefined) openPacks[p.pack] = true;
			const selected = next.packs.find((p) => p.pack === packKey) ?? next.packs[0];
			if (selected) packKey = selected.pack;
			const desiredTemplate = selected?.templates.find((t) => t.id === templateId) ?? selected?.templates[0];
			chooseTemplate(desiredTemplate, selected, true);
			void loadAdminRows();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'schema load failed';
		}
	}

	function initialValues(t: BuilderTemplate | undefined, p: BuilderPack | undefined) {
		const initial: Record<string, unknown> = {};
		for (const f of p?.fields ?? []) if (f.default !== null && f.default !== undefined) initial[f.key] = f.default;
		return { ...initial, ...(t?.values ?? {}) };
	}
	function rememberDraft(p = pack) {
		if (!p) return;
		drafts = { ...drafts, [p.pack]: { ...values } };
	}
	function chooseTemplate(t?: BuilderTemplate, p?: BuilderPack, useDraft = false) {
		templateId = t?.id ?? 0;
		const base = initialValues(t, p);
		values = useDraft && p ? mergeDraftValues(p.fields, base, drafts[p.pack]) : base;
		if (p) {
			drafts = { ...drafts, [p.pack]: { ...values } };
			if (t) templateDrafts = { ...templateDrafts, [p.pack]: t.id };
		}
		if (t && p) {
			const baseKey = `${t.key}-copy`;
			saveKey = uniqueTemplateKey(allTemplates.filter((x) => x.pack === p.pack).map((x) => x.key), baseKey);
			saveName = `${t.name} copy`;
		} else {
			saveKey = '';
			saveName = '';
		}
		scheduleAssemble();
	}
	function selectPack(key: string) {
		packKey = key;
		const p = schema?.packs.find((x) => x.pack === key);
		const remembered = p?.templates.find((t) => t.id === templateDrafts[key]);
		chooseTemplate(remembered ?? p?.templates[0], p, true);
	}
	function setVal(f: BuilderField, v: unknown) {
		if (v === undefined) {
			const n = { ...values };
			delete n[f.key];
			values = n;
		} else values = { ...values, [f.key]: v };
		activeField = f.key;
		rememberDraft();
		scheduleAssemble();
	}
	function setNumberVal(f: BuilderField, raw: string) {
		try {
			setVal(f, parseBuilderNumberInput(raw, f.label));
		} catch (e) {
			err = e instanceof Error ? e.message : 'invalid number';
			setVal(f, raw);
		}
	}
	function toggleChip(f: BuilderField, v: string) {
		const cur = Array.isArray(values[f.key]) ? [...(values[f.key] as string[])] : [];
		const i = cur.indexOf(v);
		if (i >= 0) cur.splice(i, 1);
		else cur.push(v);
		setVal(f, cur);
	}
	function scheduleAssemble() {
		clearTimeout(asmTimer);
		stale = true;
		copied = false;
		insertNote = '';
		const seq = ++assembleSeq;
		asmTimer = setTimeout(() => void assemble(seq), 180);
	}
	async function assemble(seq: number) {
		if (!template || !pack) {
			if (seq === assembleSeq) {
				preview = '';
				stale = false;
				assemblyValid = false;
			}
			return;
		}
		assembling = true;
		err = '';
		try {
			const out = await api.assemblePrompt({ template_id: template.id, values });
			if (seq === assembleSeq) {
				preview = out.text;
				stale = false;
				assemblyValid = true;
			}
		} catch (e) {
			if (seq === assembleSeq) {
				err = e instanceof ApiError ? e.message : 'assembly failed';
				preview = '';
				assemblyValid = false;
				stale = false;
			}
		} finally {
			if (seq === assembleSeq) assembling = false;
		}
	}
	async function copyPreview() {
		if (!assemblyValid || stale || assembling) return;
		copied = false;
		err = '';
		try {
			await copyText(preview);
			copied = true;
			setTimeout(() => (copied = false), 1600);
		} catch {
			err = 'copy failed — clipboard permission denied';
		}
	}
	async function insertPreview() {
		if (insertUnavailable || insertBusy || !oninserttext) return;
		insertBusy = true;
		insertNote = '';
		err = '';
		try {
			const r = await oninserttext(sessionId, preview);
			if (r.outcome === 'applied') {
				insertNote = 'inserted into the terminal input buffer — review there; nothing was sent';
			} else {
				insertNote = insertDenialText(r.reason ?? '');
			}
		} catch {
			insertNote = 'the invocation never reached the session';
		} finally {
			insertBusy = false;
		}
	}

	function insertSurface(name: string) {
		const f = pack?.fields.find((x) => x.key === activeField);
		if (!f || f.type !== 'text') {
			notice = `activate a text field before inserting ${name}`;
			return;
		}
		const cur = typeof values[f.key] === 'string' ? (values[f.key] as string) : '';
		setVal(f, cur ? `${cur}\n${name}` : name);
		notice = `inserted ${name}`;
	}
	async function saveTemplate() {
		if (!pack || !template || adminBusy) return;
		if (!saveKey.trim() || !saveName.trim()) {
			err = 'enter both a template key and display name';
			return;
		}
		adminBusy = true;
		err = '';
		try {
			await api.createBuilderTemplate({
				pack: pack.pack,
				key: saveKey.trim(),
				name: saveName.trim(),
				description: template.description,
				skeleton: template.skeleton,
				values,
				sort: template.sort + 1
			});
			notice = 'template saved — templates are plaintext, never credentials';
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'template save failed';
		} finally {
			adminBusy = false;
		}
	}
	async function addField() {
		if (adminBusy) return;
		const targetPack = (fieldPack || pack?.pack || '').trim();
		if (!targetPack || !fieldKey.trim() || !fieldLabel.trim()) {
			err = 'enter a pack, key, and display label';
			return;
		}
		const options = fieldType === 'select' || fieldType === 'chips' ? normalizeChoiceDraft(addOptionDraft) : [];
		const duplicates = duplicateChoiceValues(options);
		if (duplicates.length) {
			err = `choice values must be unique: ${duplicates.join(', ')}`;
			return;
		}
		adminBusy = true;
		err = '';
		try {
			await api.createBuilderField({
				pack: targetPack,
				key: fieldKey.trim(),
				label: fieldLabel.trim(),
				type: fieldType,
				help: fieldHelp,
				options,
				fragment: fieldFragment,
				sort: (schema?.packs.find((p) => p.pack === targetPack)?.fields.at(-1)?.sort ?? 0) + 10
			});
			addOpen = false;
			fieldKey = fieldLabel = fieldHelp = '';
			addOptionDraft = [];
			packKey = targetPack;
			notice = 'field added';
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'field add failed';
		} finally {
			adminBusy = false;
		}
	}
	async function addTemplate() {
		if (adminBusy) return;
		const targetPack = (newTemplatePack || pack?.pack || '').trim();
		if (!targetPack || !newTemplateKey.trim() || !newTemplateName.trim() || !newTemplateSkeleton.trim()) {
			err = 'enter a pack, key, name, and prompt skeleton';
			return;
		}
		adminBusy = true;
		err = '';
		try {
			const created = await api.createBuilderTemplate({
				pack: targetPack,
				key: newTemplateKey.trim(),
				name: newTemplateName.trim(),
				description: newTemplateDescription,
				skeleton: newTemplateSkeleton,
				values: {},
				sort: (allTemplates.filter((t) => t.pack === targetPack).at(-1)?.sort ?? 0) + 10
			});
			addTemplateOpen = false;
			newTemplateKey = newTemplateName = newTemplateDescription = newTemplateSkeleton = '';
			packKey = targetPack;
			templateId = created.id;
			notice = 'template added';
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'template add failed';
		} finally {
			adminBusy = false;
		}
	}
	async function toggleField(f: BuilderField) {
		if (adminBusy) return;
		adminBusy = true;
		try {
			await api.patchBuilderField(f.id, { enabled: !f.enabled, expected_version: f.version });
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'field update failed';
		} finally {
			adminBusy = false;
		}
	}
	async function toggleTemplate(t: BuilderTemplate) {
		if (adminBusy) return;
		adminBusy = true;
		try {
			await api.patchBuilderTemplate(t.id, { enabled: !t.enabled, expected_version: t.version });
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'template update failed';
		} finally {
			adminBusy = false;
		}
	}
	function requestDelete(target: DeleteTarget) {
		pendingDelete = target;
	}
	async function confirmDelete() {
		if (!pendingDelete || adminBusy) return;
		const target = pendingDelete;
		adminBusy = true;
		err = '';
		try {
			if (target.kind === 'field') await api.deleteBuilderField(target.row.id, target.row.version);
			else await api.deleteBuilderTemplate(target.row.id, target.row.version);
			notice = `${target.kind} deleted`;
			pendingDelete = null;
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : `${target.kind} delete failed`;
		} finally {
			adminBusy = false;
		}
	}
	function openEditor(kind: 'field' | 'template', row: BuilderField | BuilderTemplate) {
		err = '';
		ensureSchemaEditor();
		editKind = kind;
		editID = row.id;
		editRow = row;
	}
	function closeEditor() {
		editKind = '';
		editID = 0;
		editRow = null;
	}
	async function editorSaved() {
		closeEditor();
		notice = 'schema row updated';
		await load();
	}
	function surfaceScopeLabel(e: NonNullable<BuilderSurface>['entries'][number]) {
		return e.scope && e.scope !== e.source ? ` · ${e.scope}` : '';
	}
	function surfaceTitle(e: NonNullable<BuilderSurface>['entries'][number]) {
		return `${e.kind} · ${e.source}${surfaceScopeLabel(e)} · ${e.detail ?? 'unspecified'}${e.transport ? ` · ${e.transport}` : ''}${e.executable ? ` · ${e.executable}` : ''}`;
	}
	let surfaceFor = '';
	function loadSurface(id: string) {
		const seq = ++surfaceSeq;
		surface = null;
		void api
			.builderSurface(id)
			.then((s) => {
				if (seq === surfaceSeq) surface = s;
			})
			.catch(() => {
				if (seq === surfaceSeq) surface = { session_id: id, tool: '', entries: [], partial: true };
			});
	}
	$effect(() => {
		if (isAdmin) ensureSchemaEditor();
	});
	$effect(() => {
		if (!sessionId) {
			surfaceSeq++;
			surfaceFor = '';
			surface = null;
			return;
		}
		if (surfaceFor === sessionId) return;
		surfaceFor = sessionId;
		loadSurface(sessionId);
	});
	onMount(() => {
		void load();
	});
	onDestroy(() => clearTimeout(asmTimer));
</script>

<div class="bwrap">
	<div class="bhead">
		<div>
			<div class="btitle">prompt builder</div>
			<div class="bsub">{sessionId ? 'scoped to armed session' : 'unscoped composition'}</div>
		</div>
		<button class="bx" aria-label="close panel" onclick={onclose}>✕</button>
	</div>
	{#if err}<div class="berr">{err}</div>{/if}
	{#if notice}<div class="bnote">{notice}</div>{/if}
	{#if !schema}
		<div class="bempty">loading schema…</div>
	{:else if !schema.enabled}
		<div class="bempty">prompt builder is disabled</div>
	{:else}
		<div class="surf">
			<div class="slabel surfhead"><span>detected commands & connectors {surface?.partial ? '· partial' : ''}</span>{#if sessionId}<button class="surfrefresh" onclick={() => loadSurface(sessionId)}>refresh</button>{/if}</div>
			{#if !sessionId}<div class="smuted">unscoped — no foreground agent</div>
			{:else if !surface}<div class="smuted">loading…</div>
			{:else if surface.entries.length === 0}<div class="smuted">no redacted entries found</div>
			{:else}
				<div class="chips">
					{#each surface.entries as e}
						<button class="chip surface" title={surfaceTitle(e)} onclick={() => insertSurface(e.name)}>
							<span>{e.name}</span>
							<small>{e.kind.replace('_', ' ')} · {e.source}{surfaceScopeLabel(e)}{e.transport ? ` · ${e.transport}` : ''}</small>
						</button>
					{/each}
				</div>
			{/if}
		</div>

		<div class="picker">
			<label>workload pack
				<select value={packKey} onchange={(e) => selectPack(e.currentTarget.value)}>
					{#each schema.packs as p}<option value={p.pack}>{p.pack}</option>{/each}
				</select>
			</label>
			<label>prompt template
				<select value={templateId} onchange={(e) => chooseTemplate(pack?.templates.find((t) => t.id === Number(e.currentTarget.value)), pack, false)}>
					{#each pack?.templates ?? [] as t}<option value={t.id}>{t.name}</option>{/each}
				</select>
			</label>
		</div>
		{#if template?.description}<div class="tdesc">{template.description}</div>{/if}
		{#if pack && !template}<div class="bempty">no enabled template in this pack — create or enable one below</div>{/if}

		{#if pack}
			<section class="packsec">
				<button class="sechead" aria-expanded={openPacks[pack.pack] === true} onclick={() => (openPacks[pack.pack] = !openPacks[pack.pack])}>{openPacks[pack.pack] ? '▾' : '▸'} {pack.pack}</button>
				{#if openPacks[pack.pack]}
					{#each pack.fields as f}
						<div class="field">
							<div class="flabel"><span>{f.label}</span>{#if isAdmin}<span class="fadmin"><button disabled={adminBusy} onclick={(e) => {e.stopPropagation(); void toggleField(f)}}>{f.enabled ? 'disable' : 'enable'}</button>{#if f.origin === 'custom'}<button disabled={adminBusy} onclick={(e) => {e.stopPropagation(); requestDelete({kind:'field',row:f})}}>delete</button>{/if}<button onclick={(e) => {e.stopPropagation(); openEditor('field', f)}}>edit</button></span>{/if}</div>
							{#if f.help}<div class="fhelp">{f.help}</div>{/if}
							{#if f.type === 'select'}
								<div class="chips">
									{#each f.options as o}<button class="chip" aria-pressed={values[f.key] === o.value} class:on={values[f.key] === o.value} onclick={() => setVal(f, values[f.key] === o.value ? '' : o.value)}>{o.label}</button>{/each}
								</div>
							{:else if f.type === 'chips'}
								<div class="chips">
									{#each f.options as o}<button class="chip" aria-pressed={Array.isArray(values[f.key]) && (values[f.key] as string[]).includes(o.value)} class:on={Array.isArray(values[f.key]) && (values[f.key] as string[]).includes(o.value)} onclick={() => toggleChip(f, o.value)}>{o.label}</button>{/each}
								</div>
							{:else if f.type === 'text'}
								<textarea rows={/(long|detail|context|notes|prompt)/i.test(`${f.label} ${f.help}`) ? 4 : 2} onfocus={() => (activeField = f.key)} value={typeof values[f.key] === 'string' ? (values[f.key] as string) : ''} oninput={(e) => setVal(f, e.currentTarget.value)}></textarea>
							{:else if f.type === 'number'}
								<input inputmode="decimal" type="number" onfocus={() => (activeField = f.key)} value={typeof values[f.key] === 'number' || typeof values[f.key] === 'string' ? (values[f.key] as string | number) : ''} oninput={(e) => setNumberVal(f, e.currentTarget.value)} />
							{:else if f.type === 'toggle'}
								<button class="toggle" aria-pressed={values[f.key] === true} class:on={values[f.key] === true} onclick={() => setVal(f, values[f.key] !== true)}>{values[f.key] === true ? 'on' : 'off'}</button>
							{/if}
						</div>
					{/each}
				{/if}
			</section>
		{/if}

		<div class="previewhead">exact prompt preview {assembling ? '…' : ''}</div>
		<pre class="preview">{preview}</pre>
		<div class="delivery">copy is always available — Terminu never pastes, types, or sends automatically{stale ? '; update pending' : ''}</div>
		<div class="deliverrow">
			<button class="copy" disabled={!assemblyValid || stale || assembling} onclick={() => void copyPreview()}>{copied ? 'copied' : 'copy prompt'}</button>
			{#if sessionId && oninserttext && ($me?.insert_text ?? false)}
				<button class="insert" disabled={insertUnavailable || insertBusy} onclick={() => void insertPreview()}>{insertBusy ? 'inserting…' : 'insert'}</button>
			{/if}
		</div>
		{#if sessionId && oninserttext && ($me?.insert_text ?? false)}
			<div class="insertnote">
				{#if previewMultiline}
					multiline prompts are copy-only — insert-no-enter never injects control bytes
				{:else if previewBytes > insertPayloadLimit}
					prompt exceeds the insert payload budget — copy instead
				{:else}
					insert leaves text editable in the terminal; it never presses Enter
				{/if}
				{#if insertNote}<span>{insertNote}</span>{/if}
			</div>
		{/if}

		{#if isAdmin}
			<details class="adminbox">
				<summary>prompt structure management — plaintext, never credentials</summary>
				{#if pendingDelete}
					<div class="confirmdelete">
						<span>delete custom {pendingDelete.kind} {pendingDelete.row.pack}/{pendingDelete.row.key}?</span>
						<button disabled={adminBusy} onclick={() => void confirmDelete()}>confirm delete</button>
						<button disabled={adminBusy} onclick={() => (pendingDelete = null)}>cancel</button>
					</div>
				{/if}
				{#if adminRowsState === 'loading'}<div class="smuted">loading complete schema administration rows…</div>{/if}
				{#if adminRowsState === 'error'}
					<div class="berr">{adminRowsError}</div>
					<button onclick={() => void loadAdminRows()}>retry schema administration load</button>
				{/if}
				<div class="adminintro">Adjust reusable prompt structure here. Keys are stable identifiers; templates and values are plaintext, never credentials.</div>
				<div class="slabel">copy current composition</div>
				<label>key for copied template<input aria-label="copy template key" bind:value={saveKey} /></label>
				<label>display name<input aria-label="copy template name" bind:value={saveName} /></label>
				<button disabled={!template || adminBusy} onclick={() => void saveTemplate()}>save current values as template</button>
				<div class="slabel">create fields or templates</div>
				<div class="adminactions">
					<button disabled={adminBusy} onclick={() => { addOpen = !addOpen; if (!fieldPack) fieldPack = pack?.pack ?? ''; }}>{addOpen ? 'hide' : 'add'} field</button>
					<button disabled={adminBusy} onclick={() => { addTemplateOpen = !addTemplateOpen; if (!newTemplatePack) newTemplatePack = pack?.pack ?? ''; }}>{addTemplateOpen ? 'hide' : 'add'} template</button>
				</div>

				{#if editKind && editRow}
					{#key `${editKind}:${editID}`}
						{#if SchemaEditorComponent}
							<SchemaEditorComponent kind={editKind} row={editRow} packFields={allFields.filter((f) => f.pack === editRow?.pack)} fieldsReady={fieldsReadyForEditor} fieldsError={adminRowsError} oncancel={closeEditor} onsaved={editorSaved} />
						{:else}
							<div class="smuted">loading schema editor…</div>
						{/if}
					{/key}
				{/if}
				{#if adminRowsState === 'ready'}
					<div class="slabel">existing templates</div>
					{#each allTemplates as t}
						<div class="disabledrow"><span>{t.name} <small>{t.pack}/{t.key}{t.enabled ? '' : ' · disabled'}</small></span><span><button disabled={adminBusy} onclick={() => void toggleTemplate(t)}>{t.enabled ? 'disable' : 'enable'}</button>{#if t.origin === 'custom'}<button disabled={adminBusy} onclick={() => requestDelete({kind:'template',row:t})}>delete</button>{/if}<button onclick={() => openEditor('template', t)}>edit</button></span></div>
					{/each}
					{#if allFields.some((f) => !f.enabled)}
						<div class="slabel">disabled fields</div>
						{#each allFields.filter((f) => !f.enabled) as f}
							<div class="disabledrow"><span>{f.pack}/{f.key} disabled</span><span><button disabled={adminBusy} onclick={() => void toggleField(f)}>enable</button>{#if f.origin === 'custom'}<button disabled={adminBusy} onclick={() => requestDelete({kind:'field',row:f})}>delete</button>{/if}<button onclick={() => openEditor('field', f)}>edit</button></span></div>
						{/each}
					{/if}
				{/if}
				{#if addOpen}
					<div class="slabel">new field</div>
					<label>workload pack<input aria-label="new field pack" bind:value={fieldPack} placeholder="existing-or-new-pack" /></label>
					<label>stable key<input aria-label="new field key" bind:value={fieldKey} placeholder="lowercase-key" /></label>
					<label>label<input aria-label="new field label" bind:value={fieldLabel} /></label>
					<label>type<select bind:value={fieldType}><option value="text">text</option><option value="number">number</option><option value="toggle">toggle</option><option value="select">single choice</option><option value="chips">multiple choices</option></select></label>
					<label>help<input aria-label="new field help" bind:value={fieldHelp} /></label>
					<label>output fragment<input aria-label="new field fragment" bind:value={fieldFragment} /></label>
					{#if fieldType === 'select' || fieldType === 'chips'}
						<BuilderChoiceEditor bind:choices={addOptionDraft} />
					{/if}
					<button disabled={adminBusy} onclick={() => void addField()}>create field</button>
				{/if}
				{#if addTemplateOpen}
					<div class="slabel">new template</div>
					<label>workload pack<input aria-label="new template pack" bind:value={newTemplatePack} placeholder="existing-or-new-pack" /></label>
					<label>stable key<input aria-label="new template key" bind:value={newTemplateKey} placeholder="lowercase-key" /></label>
					<label>display name<input aria-label="new template name" bind:value={newTemplateName} /></label>
					<label>description<textarea aria-label="new template description" rows="2" bind:value={newTemplateDescription}></textarea></label>
					<label>prompt skeleton<textarea aria-label="new template skeleton" rows="6" bind:value={newTemplateSkeleton} placeholder={'Use {{field:key}} placeholders'}></textarea></label>
					<div class="smuted">Preset values can be edited after the template is created.</div>
					<button disabled={adminBusy} onclick={() => void addTemplate()}>create template</button>
				{/if}
			</details>
		{/if}
	{/if}
</div>

<style>
	.bwrap{flex:1;min-height:0;overflow-y:auto;overscroll-behavior:contain;padding:10px 12px 18px;color:#d7e1f0;font:13px ui-monospace,monospace}
	.bhead{display:flex;align-items:start;gap:8px}.btitle{font-size:14px;color:#e6f2ff}.bsub,.smuted,.fhelp,.tdesc,.adminintro{color:#7b8ca3;font-size:11px;line-height:1.35}.bx{margin-left:auto;min-width:44px;min-height:44px;border:0;background:transparent;color:#4a5568}.berr{margin:6px 0;padding:8px;border:1px solid #663;background:#241b0d;color:#ffd28a}.bnote{margin:6px 0;color:#83e0aa}.bempty{padding:28px 8px;color:#7b8ca3}.surf,.packsec,.previewhead{margin-top:10px}.slabel{font-size:11px;color:#9fc4ff;margin:10px 0 6px;font-weight:600}.surfhead{display:flex;align-items:center;justify-content:space-between;gap:8px}.surfrefresh{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;font:inherit}.chips{display:flex;flex-wrap:wrap;gap:6px}.chip,.copy,.toggle,.adminbox button,.fadmin button{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;padding:7px 10px;font:inherit}.chip.on,.toggle.on{border-color:#2b7fff;background:#102a4a;color:#e6f2ff}.chip.surface{display:flex;flex-direction:column;align-items:flex-start;gap:1px;border-style:dashed;color:#9bd5ff}.chip.surface small{font-size:9px;color:#7da2c2}.picker{display:grid;grid-template-columns:1fr;gap:8px;margin-top:12px}.picker label,.adminbox label{display:flex;flex-direction:column;gap:4px;color:#9aabc2;font-size:11px}select,input,textarea{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}textarea{resize:vertical;line-height:1.35}.sechead{width:100%;min-height:44px;text-align:left;border:0;background:transparent;color:#9fc4ff;font:inherit}.field{border-top:1px solid #172033;padding:9px 0}.flabel{display:flex;flex-wrap:wrap;justify-content:space-between;gap:8px;color:#d7e1f0;margin-bottom:5px}.flabel>span:first-child{min-width:0;overflow-wrap:anywhere}.fadmin{display:flex;flex-wrap:wrap;justify-content:flex-end;gap:3px}.fadmin button{min-height:44px;padding:2px 9px;font-size:12px}.preview{white-space:pre-wrap;word-break:break-word;min-height:130px;max-height:36vh;overflow:auto;margin:7px 0;padding:10px;border:1px solid #22304a;border-radius:8px;background:#090d13;color:#e6f2ff;line-height:1.4}.delivery{font-size:10px;color:#7b8ca3;margin:-3px 0 6px}.deliverrow{display:grid;grid-template-columns:1fr auto;gap:7px}.copy{width:100%;color:#e6f2ff;background:#12395f}.copy:disabled,.insert:disabled{opacity:.45}.insert{min-width:76px;border:1px solid #1f5b38;border-radius:8px;background:#0d2418;color:#83e0aa;font:inherit}.insertnote{margin:-2px 0 5px;color:#7b8ca3;font-size:10px;line-height:1.35}.insertnote span{display:block;color:#ffd28a;margin-top:2px}.adminbox{margin-top:12px;border:1px solid #22304a;border-radius:10px;background:#0a101a;padding:8px}.adminbox summary{min-height:44px;color:#d0a24a;font-size:13px;font-weight:600}.adminactions{display:grid;grid-template-columns:1fr 1fr;gap:6px}.adminbox>*{margin-top:8px}.disabledrow{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;color:#8fa3bd}.disabledrow>span:first-child{flex:1 1 120px;min-width:0;overflow-wrap:anywhere}.disabledrow>span:last-child{display:flex;flex-wrap:wrap;gap:3px}.disabledrow button{min-height:44px}.confirmdelete{display:grid;grid-template-columns:minmax(0,1fr) auto auto;gap:6px;align-items:center;padding:8px;border:1px solid #664422;border-radius:8px;background:#241b0d;color:#ffd28a}.confirmdelete span{min-width:0;overflow-wrap:anywhere}@media(max-width:560px){.confirmdelete{grid-template-columns:1fr 1fr}.confirmdelete span{grid-column:1/-1}}.adminbox button:disabled,.fadmin button:disabled{opacity:.45}
</style>
