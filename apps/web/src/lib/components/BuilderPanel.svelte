<!-- Ref: .teos/sections/14-prompt-builder.md — touch-native composition.
     All schema, surface, assembly, and persistence data comes from backend
     routes; no prompt is assembled locally. Copy is explicit and browser-local. -->
<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { api, ApiError, type BuilderField, type BuilderPack, type BuilderSchema, type BuilderSurface, type BuilderTemplate } from '$lib/api';
	import { me } from '$lib/stores';
	import { copyText } from '$lib/clipboard';
	import BuilderSchemaEditor from './BuilderSchemaEditor.svelte';

	let { sessionId = '', onclose }: { sessionId?: string; onclose: () => void } = $props();

	let schema = $state<BuilderSchema | null>(null);
	let allFields = $state<BuilderField[]>([]);
	let allTemplates = $state<BuilderTemplate[]>([]);
	let surface = $state<BuilderSurface | null>(null);
	let err = $state('');
	let notice = $state('');
	let packKey = $state('');
	let templateId = $state(0);
	let values = $state<Record<string, unknown>>({});
	let preview = $state('');
	let assembling = $state(false);
	let stale = $state(false);
	let copied = $state(false);
	let openPacks = $state<Record<string, boolean>>({});
	let activeField = $state('');
	let saveKey = $state('');
	let saveName = $state('');
	let addOpen = $state(false);
	let fieldKey = $state('');
	let fieldLabel = $state('');
	let fieldType = $state<BuilderField['type']>('text');
	let fieldHelp = $state('');
	let fieldFragment = $state('{{value}}');
	let addOptionDraft = $state<{ value: string; label: string }[]>([]);
	let editKind = $state<'field'|'template'|''>('');
	let editID = $state(0);
	let editRow = $state<BuilderField | BuilderTemplate | null>(null);
	let asmTimer: ReturnType<typeof setTimeout> | undefined;
	let assembleSeq = 0;
	let loadSeq = 0;

	const pack = $derived(schema?.packs.find((p) => p.pack === packKey) ?? schema?.packs[0]);
	const template = $derived(pack?.templates.find((t) => t.id === templateId) ?? pack?.templates[0]);
	const isAdmin = $derived($me?.role === 'admin');

	async function load() {
		const seq = ++loadSeq;
		err = '';
		try {
			const next = await api.builderSchema();
			if (seq !== loadSeq) return;
			schema = next;
			void api.builderFields().then((rows) => (allFields = rows)).catch(() => {});
			void api.builderTemplates().then((rows) => (allTemplates = rows)).catch(() => {});
			const first = next.packs[0]?.pack ?? '';
			if (!next.packs.some((p) => p.pack === packKey)) packKey = first;
			for (const p of next.packs) if (openPacks[p.pack] === undefined) openPacks[p.pack] = true;
			chooseTemplate(schema?.packs.find((p) => p.pack === packKey)?.templates[0], schema?.packs.find((p) => p.pack === packKey));
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'schema load failed';
		}
	}
	function chooseTemplate(t?: BuilderTemplate, p?: BuilderPack) {
		templateId = t?.id ?? 0;
		const initial: Record<string, unknown> = {};
		for (const f of p?.fields ?? []) if (f.default !== null && f.default !== undefined) initial[f.key] = f.default;
		values = { ...initial, ...(t?.values ?? {}) };
		saveKey = t ? `${t.key}-copy` : '';
		saveName = t ? `${t.name} copy` : '';
		scheduleAssemble();
	}
	function setVal(f: BuilderField, v: unknown) {
		if (v === undefined) {
			const n = { ...values };
			delete n[f.key];
			values = n;
		} else values = { ...values, [f.key]: v };
		activeField = f.key;
		scheduleAssemble();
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
		const seq = ++assembleSeq;
		asmTimer = setTimeout(() => void assemble(seq), 180);
	}
	async function assemble(seq: number) {
		if (!template || !pack) {
			preview = '';
			stale = false;
			return;
		}
		assembling = true;
		err = '';
		try {
			const out = await api.assemblePrompt({ template_id: template.id, values });
			if (seq === assembleSeq) {
				preview = out.text;
				stale = false;
			}
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'assembly failed';
			preview = '';
		} finally {
			if (seq === assembleSeq) assembling = false;
		}
	}
	async function copyPreview() {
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
		if (!pack || !template || !saveKey.trim() || !saveName.trim()) return;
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
		}
	}
	function parsedOptions() {
		return addOptionDraft
			.map((o) => ({ value: o.value.trim(), label: o.label.trim() || o.value.trim() }))
			.filter((o) => o.value !== '');
	}
	function setAddOption(index: number, key: 'value' | 'label', value: string) {
		addOptionDraft = addOptionDraft.map((o, i) => (i === index ? { ...o, [key]: value } : o));
	}
	function removeAddOption(index: number) {
		addOptionDraft = addOptionDraft.filter((_, i) => i !== index);
	}
	async function addField() {
		if (!pack) return;
		err = '';
		try {
			await api.createBuilderField({
				pack: pack.pack,
				key: fieldKey.trim(),
				label: fieldLabel.trim(),
				type: fieldType,
				help: fieldHelp,
				options: fieldType === 'select' || fieldType === 'chips' ? parsedOptions() : [],
				fragment: fieldFragment,
				sort: (pack.fields.at(-1)?.sort ?? 0) + 10
			});
			addOpen = false;
			fieldKey = fieldLabel = fieldHelp = '';
			addOptionDraft = [];
			notice = 'field added';
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'field add failed';
		}
	}
	async function toggleField(f: BuilderField) {
		try {
			await api.patchBuilderField(f.id, { enabled: !f.enabled });
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'field update failed';
		}
	}
	async function removeField(f: BuilderField) {
		if (!confirm(`delete custom field ${f.key}?`)) return;
		try {
			await api.deleteBuilderField(f.id);
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'field delete failed';
		}
	}

	async function toggleTemplate(t: BuilderTemplate) {
		try {
			await api.patchBuilderTemplate(t.id, { enabled: !t.enabled });
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'template update failed';
		}
	}
	async function removeTemplate(t: BuilderTemplate) {
		if (!confirm(`delete custom template ${t.key}?`)) return;
		try {
			await api.deleteBuilderTemplate(t.id);
			await load();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'template delete failed';
		}
	}

	function openEditor(kind: 'field' | 'template', row: BuilderField | BuilderTemplate) {
		err = '';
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
	let surfaceFor = '';
	$effect(() => {
		if (!sessionId || surfaceFor === sessionId) return;
		surfaceFor = sessionId;
		surface = null;
		void api
			.builderSurface(sessionId)
			.then((s) => (surface = s))
			.catch(() => (surface = { session_id: sessionId, tool: '', entries: [], partial: true }));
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
			<div class="slabel">surface {surface?.partial ? '· inferred/partial' : ''}</div>
			{#if !sessionId}<div class="smuted">unscoped — no foreground agent</div>
			{:else if !surface}<div class="smuted">loading…</div>
			{:else if surface.entries.length === 0}<div class="smuted">no redacted entries found</div>
			{:else}
				<div class="chips">
					{#each surface.entries as e}
						<button class="chip surface" title={`${e.kind} · ${e.source} · ${e.detail}${e.transport ? ` · ${e.transport}` : ``}${e.executable ? ` · ${e.executable}` : ``}`} onclick={() => insertSurface(e.name)}>{e.name}</button>
					{/each}
				</div>
			{/if}
		</div>

		<div class="picker">
			<label>pack
				<select value={packKey} onchange={(e) => { packKey = e.currentTarget.value; chooseTemplate(schema?.packs.find((p) => p.pack === packKey)?.templates[0], schema?.packs.find((p) => p.pack === packKey)); }}>
					{#each schema.packs as p}<option value={p.pack}>{p.pack}</option>{/each}
				</select>
			</label>
			<label>template
				<select value={templateId} onchange={(e) => chooseTemplate(pack?.templates.find((t) => t.id === Number(e.currentTarget.value)), pack)}>
					{#each pack?.templates ?? [] as t}<option value={t.id}>{t.name}</option>{/each}
				</select>
			</label>
		</div>
		{#if template?.description}<div class="tdesc">{template.description}</div>{/if}

		{#each schema.packs as p}
			<section class="packsec">
				<button class="sechead" onclick={() => (openPacks[p.pack] = !openPacks[p.pack])}>{openPacks[p.pack] ? '▾' : '▸'} {p.pack}</button>
				{#if openPacks[p.pack]}
					{#if p.pack !== packKey}<div class="smuted">composition uses the selected pack</div>{/if}
					{#each p.fields as f}
						<div class="field" class:inactive={p.pack !== packKey}>
							<div class="flabel"><span>{f.label}</span>{#if isAdmin}<span class="fadmin"><button onclick={(e) => {e.stopPropagation(); void toggleField(f)}}>{f.enabled ? 'disable' : 'enable'}</button>{#if f.origin === 'custom'}<button onclick={(e) => {e.stopPropagation(); void removeField(f)}}>delete</button>{/if}<button onclick={(e) => {e.stopPropagation(); openEditor('field', f)}}>edit</button></span>{/if}</div>
							{#if f.help}<div class="fhelp">{f.help}</div>{/if}
							{#if p.pack === packKey}
								{#if f.type === 'select'}
									<div class="chips">
										{#each f.options as o}<button class="chip" class:on={values[f.key] === o.value} onclick={() => setVal(f, values[f.key] === o.value ? '' : o.value)}>{o.label}</button>{/each}
									</div>
								{:else if f.type === 'chips'}
									<div class="chips">
										{#each f.options as o}<button class="chip" class:on={Array.isArray(values[f.key]) && (values[f.key] as string[]).includes(o.value)} onclick={() => toggleChip(f, o.value)}>{o.label}</button>{/each}
									</div>
								{:else if f.type === 'text'}
									<textarea rows={/(long|detail|context|notes|prompt)/i.test(`${f.label} ${f.help}`) ? 4 : 2} onfocus={() => (activeField = f.key)} value={typeof values[f.key] === 'string' ? (values[f.key] as string) : ''} oninput={(e) => setVal(f, e.currentTarget.value)}></textarea>
								{:else if f.type === 'number'}
									<input inputmode="decimal" type="number" onfocus={() => (activeField = f.key)} value={typeof values[f.key] === 'number' ? (values[f.key] as number) : ''} oninput={(e) => setVal(f, e.currentTarget.value === '' ? '' : Number(e.currentTarget.value))} />
								{:else if f.type === 'toggle'}
									<button class="toggle" class:on={values[f.key] === true} onclick={() => setVal(f, values[f.key] === true ? false : true)}>{values[f.key] === true ? 'on' : 'off'}</button>
								{/if}
							{/if}
						</div>
					{/each}
				{/if}
			</section>
		{/each}

		<div class="previewhead">exact backend preview {assembling ? '…' : ''}</div>
		<pre class="preview">{preview}</pre>
		<div class="delivery">copy-only delivery — Terminu never pastes, types, or sends automatically{stale ? '; update pending' : ''}</div>
		<button class="copy" disabled={!preview || stale || assembling} onclick={() => void copyPreview()}>{copied ? 'copied' : 'copy prompt'}</button>

		{#if isAdmin}
			<details class="adminbox">
				<summary>template/schema management — plaintext, never credentials</summary>
				<label>new template key<input bind:value={saveKey} /></label>
				<label>new template name<input bind:value={saveName} /></label>
				<button disabled={!template} onclick={() => void saveTemplate()}>save current values as template</button>
				<button onclick={() => (addOpen = !addOpen)}>{addOpen ? 'hide' : 'add'} field</button>

				{#if editKind && editRow}
					{#key `${editKind}:${editID}`}
						<BuilderSchemaEditor kind={editKind} row={editRow} packFields={allFields.filter((f) => f.pack === editRow?.pack)} oncancel={closeEditor} onsaved={editorSaved} />
					{/key}
				{/if}
				{#each allTemplates.filter((t) => t.pack === pack?.pack) as t}
					<div class="disabledrow"><span>{t.name} <small>{t.key}{t.enabled ? '' : ' · disabled'}</small></span><span><button onclick={() => void toggleTemplate(t)}>{t.enabled ? 'disable' : 'enable'}</button>{#if t.origin === 'custom'}<button onclick={() => void removeTemplate(t)}>delete</button>{/if}<button onclick={() => openEditor('template', t)}>edit</button></span></div>
				{/each}
				{#each allFields.filter((f) => !f.enabled) as f}
					<div class="disabledrow"><span>{f.pack}/{f.key} disabled</span><span><button onclick={() => void toggleField(f)}>enable</button><button onclick={() => openEditor('field', f)}>edit</button></span></div>
				{/each}
				{#if addOpen}
					<label>key<input bind:value={fieldKey} placeholder="lowercase-key" /></label>
					<label>label<input bind:value={fieldLabel} /></label>
					<label>type<select bind:value={fieldType}><option value="text">text</option><option value="number">number</option><option value="toggle">toggle</option><option value="select">single choice</option><option value="chips">multiple choices</option></select></label>
					<label>help<input bind:value={fieldHelp} /></label>
					<label>fragment<input bind:value={fieldFragment} /></label>
					{#if fieldType === 'select' || fieldType === 'chips'}
					<div class="slabel">choices</div>
					{#each addOptionDraft as option, i}
						<div class="addoptrow"><input aria-label="choice value" placeholder="value" value={option.value} oninput={(e) => setAddOption(i, 'value', e.currentTarget.value)} /><input aria-label="choice label" placeholder="display label" value={option.label} oninput={(e) => setAddOption(i, 'label', e.currentTarget.value)} /><button aria-label="remove choice" onclick={() => removeAddOption(i)}>✕</button></div>
					{/each}
					<button onclick={() => (addOptionDraft = [...addOptionDraft, { value: '', label: '' }])}>add choice</button>
				{/if}
					<button onclick={() => void addField()}>create field</button>
				{/if}
			</details>
		{/if}
	{/if}
</div>

<style>
	.bwrap{flex:1;min-height:0;overflow-y:auto;overscroll-behavior:contain;padding:10px 12px 18px;color:#d7e1f0;font:12px ui-monospace,monospace}
	.bhead{display:flex;align-items:start;gap:8px}.btitle{font-size:14px;color:#e6f2ff}.bsub,.smuted,.fhelp,.tdesc{color:#7b8ca3;font-size:10px}.bx{margin-left:auto;min-width:44px;min-height:44px;border:0;background:transparent;color:#4a5568}.berr{margin:6px 0;padding:8px;border:1px solid #663;background:#241b0d;color:#ffd28a}.bnote{margin:6px 0;color:#83e0aa}.bempty{padding:28px 8px;color:#7b8ca3}.surf,.packsec,.previewhead{margin-top:10px}.slabel{font-size:10px;color:#8fa3bd;margin-bottom:5px}.chips{display:flex;flex-wrap:wrap;gap:6px}.chip,.copy,.toggle,.adminbox button,.fadmin button{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;padding:7px 10px;font:inherit}.chip.on,.toggle.on{border-color:#2b7fff;background:#102a4a;color:#e6f2ff}.chip.surface{border-style:dashed;color:#9bd5ff}.picker{display:grid;grid-template-columns:1fr;gap:8px;margin-top:12px}.picker label,.adminbox label{display:flex;flex-direction:column;gap:4px;color:#8fa3bd;font-size:10px}select,input,textarea{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}textarea{resize:vertical;line-height:1.35}.sechead{width:100%;min-height:44px;text-align:left;border:0;background:transparent;color:#9fc4ff;font:inherit}.field{border-top:1px solid #172033;padding:9px 0}.field.inactive{opacity:.55}.flabel{display:flex;flex-wrap:wrap;justify-content:space-between;gap:8px;color:#d7e1f0;margin-bottom:5px}.flabel>span:first-child{min-width:0;overflow-wrap:anywhere}.fadmin{display:flex;flex-wrap:wrap;justify-content:flex-end;gap:3px}.fadmin button{min-height:44px;padding:2px 8px;font-size:11px}.preview{white-space:pre-wrap;word-break:break-word;min-height:130px;max-height:36vh;overflow:auto;margin:7px 0;padding:10px;border:1px solid #22304a;border-radius:8px;background:#090d13;color:#e6f2ff;line-height:1.4}.delivery{font-size:10px;color:#7b8ca3;margin:-3px 0 6px}.copy{width:100%;color:#e6f2ff;background:#12395f}.copy:disabled{opacity:.45}.adminbox{margin-top:12px;border-top:1px solid #172033;padding-top:10px}.adminbox summary{min-height:44px;color:#d0a24a}.adminbox>*{margin-top:8px}.disabledrow{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;color:#8fa3bd}.disabledrow>span:first-child{flex:1 1 120px;min-width:0;overflow-wrap:anywhere}.disabledrow>span:last-child{display:flex;flex-wrap:wrap;gap:3px}.disabledrow button{min-height:44px}.addoptrow{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr) 44px;gap:6px;margin-top:6px}
</style>
