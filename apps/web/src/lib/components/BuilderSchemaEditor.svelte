<!-- Ref: .teos/sections/14-prompt-builder.md — brokered plaintext schema editing. -->
<script lang="ts">
	import { untrack } from 'svelte';
	import { api, ApiError, type BuilderField, type BuilderTemplate } from '$lib/api';
	import BuilderChoiceEditor, { type BuilderChoice } from './BuilderChoiceEditor.svelte';
	import { buildTemplateValues, duplicateChoiceValues, invalidChoiceDefaults, normalizeChoiceDraft } from '$lib/builderSchema';

	type Row = BuilderField | BuilderTemplate;
	let {
		kind,
		row,
		packFields = [],
		fieldsReady = true,
		fieldsError = '',
		oncancel,
		onsaved
	}: {
		kind: 'field' | 'template';
		row: Row;
		packFields?: BuilderField[];
		fieldsReady?: boolean;
		fieldsError?: string;
		oncancel: () => void;
		onsaved: () => void | Promise<void>;
	} = $props();

	const initialRow = untrack(() => row);
	const initialKind = untrack(() => kind);
	const fieldRow = initialRow as BuilderField;
	const templateRow = initialRow as BuilderTemplate;
	let err = $state('');
	let saving = $state(false);

	let label = $state(fieldRow.label ?? '');
	let fieldType = $state<BuilderField['type']>(fieldRow.type ?? 'text');
	let help = $state(fieldRow.help ?? '');
	let fragment = $state(fieldRow.fragment ?? '{{value}}');
	let fieldSort = $state(fieldRow.sort ?? 0);
	let fieldEnabled = $state(fieldRow.enabled ?? true);
	let optionDraft = $state<BuilderChoice[]>((fieldRow.options ?? []).map((o) => ({ value: o.value, label: o.label, fragment: o.fragment ?? '' })));
	let hasDefault = $state(fieldRow.default !== null && fieldRow.default !== undefined);
	let textDefault = $state(typeof fieldRow.default === 'string' ? fieldRow.default : '');
	let numberDefault = $state(typeof fieldRow.default === 'number' ? String(fieldRow.default) : '');
	let toggleDefault = $state(fieldRow.default === true);
	let selectDefault = $state(typeof fieldRow.default === 'string' ? fieldRow.default : '');
	let chipsDefault = $state<string[]>(Array.isArray(fieldRow.default) ? [...(fieldRow.default as string[])] : []);

	let templateName = $state(templateRow.name ?? '');
	let templateDescription = $state(templateRow.description ?? '');
	let templateSkeleton = $state(templateRow.skeleton ?? '');
	let templateSort = $state(templateRow.sort ?? 0);
	let templateEnabled = $state(templateRow.enabled ?? true);
	const initialPresetOn: Record<string, boolean> = {};
	const initialPresetValues: Record<string, unknown> = {};
	if (initialKind === 'template') {
		for (const key of Object.keys(templateRow.values ?? {})) {
			initialPresetOn[key] = true;
			initialPresetValues[key] = templateRow.values[key];
		}
	}
	let presetOn = $state<Record<string, boolean>>(initialPresetOn);
	let presetValues = $state<Record<string, unknown>>(initialPresetValues);
	const sortedPackFields = $derived([...packFields].sort((a, b) => a.sort - b.sort || a.key.localeCompare(b.key)));
	const parsedFieldOptions = $derived(normalizeChoiceDraft(optionDraft));
	const unavailablePresetKeys = $derived(
		Object.keys(templateRow.values ?? {}).filter((key) => presetOn[key] === true && !sortedPackFields.some((f) => f.key === key))
	);

	function resetFieldDefault() {
		hasDefault = false;
		textDefault = numberDefault = selectDefault = '';
		toggleDefault = false;
		chipsDefault = [];
	}
	function fieldDefaultValue(): unknown {
		if (!hasDefault) return null;
		if (fieldType === 'select') return selectDefault;
		if (fieldType === 'chips') return chipsDefault;
		if (fieldType === 'text') return textDefault;
		if (fieldType === 'number') {
			if (numberDefault.trim() === '') throw new Error('enter a numeric default or turn off the default');
			const n = Number(numberDefault);
			if (!Number.isFinite(n)) throw new Error('default must be a finite number');
			return n;
		}
		return toggleDefault;
	}
	function validateFieldForm(defaultValue: unknown) {
		if (!label.trim()) throw new Error('enter a display label');
		if ((fieldType === 'select' || fieldType === 'chips') && parsedFieldOptions.length === 0) throw new Error('add at least one choice');
		const duplicates = duplicateChoiceValues(parsedFieldOptions);
		if (duplicates.length) throw new Error(`choice values must be unique: ${duplicates.join(', ')}`);
		const invalid = invalidChoiceDefaults(fieldType, parsedFieldOptions, defaultValue);
		if (invalid.length) throw new Error(`default uses choices that are no longer available: ${invalid.join(', ')}`);
	}
	function setPreset(f: BuilderField, value: unknown) {
		presetValues = { ...presetValues, [f.key]: value };
	}
	function presetSelectValue(f: BuilderField): string {
		return typeof presetValues[f.key] === 'string' ? (presetValues[f.key] as string) : '';
	}
	function presetChipValues(f: BuilderField): string[] {
		return Array.isArray(presetValues[f.key]) ? (presetValues[f.key] as string[]) : [];
	}
	function missingPresetChips(f: BuilderField): string[] {
		return presetChipValues(f).filter((v) => !f.options.some((o) => o.value === v));
	}
	function clearMissingPresetChips(f: BuilderField) {
		setPreset(f, presetChipValues(f).filter((v) => f.options.some((o) => o.value === v)));
	}
	function togglePresetChip(f: BuilderField, value: string) {
		const cur = Array.isArray(presetValues[f.key]) ? [...(presetValues[f.key] as string[])] : [];
		const i = cur.indexOf(value);
		if (i >= 0) cur.splice(i, 1);
		else cur.push(value);
		setPreset(f, cur);
	}
	function presetTypeValid(f: BuilderField): boolean {
		if (!presetOn[f.key]) return true;
		const value = presetValues[f.key];
		if (f.type === 'text' || f.type === 'select') return typeof value === 'string' || value === undefined;
		if (f.type === 'number') return typeof value === 'number' || typeof value === 'string' || value === undefined;
		if (f.type === 'toggle') return typeof value === 'boolean' || value === undefined;
		return value === undefined || (Array.isArray(value) && (value as unknown[]).every((item) => typeof item === 'string'));
	}
	function clearInvalidPreset(f: BuilderField) {
		setPreset(f, f.type === 'chips' ? [] : f.type === 'toggle' ? false : '');
	}
	function validateTemplateForm() {
		if (!fieldsReady) throw new Error(fieldsError || 'field schema is still loading');
		if (!templateName.trim()) throw new Error('enter a template name');
		if (!templateSkeleton.trim()) throw new Error('enter a prompt skeleton');
		for (const f of sortedPackFields) {
			if (!presetTypeValid(f)) throw new Error(`${f.label} has a saved value of the wrong type`);
		}
	}
	function preservedTemplateValues() {
		const preserved: Record<string, unknown> = {};
		for (const key of unavailablePresetKeys) preserved[key] = templateRow.values[key];
		return preserved;
	}
	async function save() {
		err = '';
		saving = true;
		try {
			if (kind === 'field') {
				const options = fieldType === 'select' || fieldType === 'chips' ? parsedFieldOptions : [];
				const defaultValue = fieldDefaultValue();
				validateFieldForm(defaultValue);
				await api.patchBuilderField(row.id, {
					expected_version: row.version,
					label: label.trim(),
					type: fieldType,
					help,
					options,
					fragment,
					default: defaultValue,
					sort: Number(fieldSort) || 0,
					enabled: fieldEnabled
				});
			} else {
				validateTemplateForm();
				const values = buildTemplateValues(sortedPackFields, presetOn, presetValues, preservedTemplateValues());
				await api.patchBuilderTemplate(row.id, {
					expected_version: row.version,
					name: templateName.trim(),
					description: templateDescription,
					skeleton: templateSkeleton,
					values,
					sort: Number(templateSort) || 0,
					enabled: templateEnabled
				});
			}
			await onsaved();
		} catch (e) {
			err = e instanceof ApiError ? e.message : e instanceof Error ? e.message : 'schema update failed';
		} finally {
			saving = false;
		}
	}
</script>

<div class="seditor">
	<div class="sehead">
		<div>
			<div class="setitle">edit {kind}</div>
			<div class="semeta">{row.pack}/{row.key} · identity is immutable</div>
		</div>
		<button aria-label="cancel editing" onclick={oncancel}>✕</button>
	</div>
	{#if err}<div class="seerr">{err}</div>{/if}

	{#if kind === 'field'}
		<label>display label<input bind:value={label} /></label>
		<label>input type
			<select value={fieldType} onchange={(e) => { fieldType = e.currentTarget.value as BuilderField['type']; resetFieldDefault(); }}>
				<option value="text">text</option>
				<option value="number">number</option>
				<option value="toggle">toggle</option>
				<option value="select">single choice</option>
				<option value="chips">multiple choices</option>
			</select>
		</label>
		<label>help shown to users<textarea rows="2" bind:value={help}></textarea></label>
		<label>output fragment<textarea rows="2" bind:value={fragment}></textarea></label>
		<div class="sehint">Use placeholders where this field belongs; surrounding text is copied exactly. Choice rows can override the output for each choice.</div>
		{#if fieldType === 'select' || fieldType === 'chips'}
			<div class="selabel">choices</div>
			<div class="sehint">Values are stable internal keys; labels are what users see. Order is significant for multiple-choice output.</div>
			<BuilderChoiceEditor bind:choices={optionDraft} />
		{/if}
		<div class="switchrow"><span>set a default value</span><button class="toggle" aria-pressed={hasDefault} class:on={hasDefault} onclick={() => (hasDefault = !hasDefault)}>{hasDefault ? 'on' : 'off'}</button></div>
		{#if hasDefault}
			<div class="defaultbox">
				{#if fieldType === 'select'}
					<label>default choice
						<select bind:value={selectDefault}>
							<option value="">none / empty</option>
							{#each parsedFieldOptions as o}<option value={o.value}>{o.label}</option>{/each}
							{#if selectDefault !== '' && !parsedFieldOptions.some((o) => o.value === selectDefault)}<option value={selectDefault}>unavailable: {selectDefault}</option>{/if}
						</select>
					</label>
				{:else if fieldType === 'chips'}
					<div class="selabel">default choices</div>
					<div class="chips">
						{#each parsedFieldOptions as o}
							<button class="chip" aria-pressed={chipsDefault.includes(o.value)} class:on={chipsDefault.includes(o.value)} onclick={() => { const i = chipsDefault.indexOf(o.value); if (i >= 0) chipsDefault.splice(i, 1); else chipsDefault.push(o.value); }}>{o.label}</button>
						{/each}
					</div>
					{#if invalidChoiceDefaults(fieldType, parsedFieldOptions, chipsDefault).length > 0}
						<div class="sehint warn">unavailable defaults: {invalidChoiceDefaults(fieldType, parsedFieldOptions, chipsDefault).join(', ')}</div>
						<button class="clearbad" onclick={() => (chipsDefault = chipsDefault.filter((v) => parsedFieldOptions.some((o) => o.value === v)))}>clear unavailable defaults</button>
					{/if}
				{:else if fieldType === 'text'}
					<label>default text<textarea rows="3" bind:value={textDefault}></textarea></label>
				{:else if fieldType === 'number'}
					<label>default number<input type="number" inputmode="decimal" value={numberDefault} oninput={(e) => (numberDefault = e.currentTarget.value)} /></label>
				{:else}
					<div class="switchrow"><span>default value</span><button class="toggle" aria-pressed={toggleDefault} class:on={toggleDefault} onclick={() => (toggleDefault = !toggleDefault)}>{toggleDefault ? 'on' : 'off'}</button></div>
				{/if}
			</div>
		{/if}
		<div class="grid2">
			<label>display order<input type="number" bind:value={fieldSort} /></label>
			<div class="switchrow"><span>enabled</span><button class="toggle" aria-pressed={fieldEnabled} class:on={fieldEnabled} onclick={() => (fieldEnabled = !fieldEnabled)}>{fieldEnabled ? 'on' : 'off'}</button></div>
		</div>
	{:else}
		<label>template name<input bind:value={templateName} /></label>
		<label>description<textarea rows="2" bind:value={templateDescription}></textarea></label>
		<label>prompt skeleton<textarea rows="7" bind:value={templateSkeleton}></textarea></label>
		<div class="sehint">Placeholders reference fields in this pack. The backend validates them and assembles the exact final bytes.</div>
		<div class="selabel">preset values</div>
		{#if !fieldsReady}
			<div class="sehint warn">{fieldsError || 'loading field schema before presets can be edited…'}</div>
		{:else}
			<div class="sehint">Turn on only the values this template should preset. Leave others off so field defaults or user input apply.</div>
			{#each sortedPackFields as f}
				<div class="presetrow" class:disabledfield={!f.enabled}>
					<div class="presethead"><span>{f.label}{!f.enabled ? ' · disabled field' : ''}</span><button class="toggle" aria-pressed={presetOn[f.key] === true} class:on={presetOn[f.key] === true} onclick={() => (presetOn[f.key] = presetOn[f.key] !== true)}>{presetOn[f.key] === true ? 'included' : 'off'}</button></div>
					{#if presetOn[f.key]}
						{#if !presetTypeValid(f)}
							<div class="sehint warn">This saved value no longer matches the field type.</div>
							<button class="clearbad" onclick={() => clearInvalidPreset(f)}>clear invalid preset</button>
						{:else if f.type === 'select'}
							<select value={presetSelectValue(f)} onchange={(e) => setPreset(f, e.currentTarget.value)}>
								<option value="">none / empty</option>
								{#each f.options as o}<option value={o.value}>{o.label}</option>{/each}
								{#if presetSelectValue(f) !== '' && !f.options.some((o) => o.value === presetSelectValue(f))}<option value={presetSelectValue(f)}>unavailable: {presetSelectValue(f)}</option>{/if}
							</select>
						{:else if f.type === 'chips'}
							<div class="chips">
								{#each f.options as o}
									<button class="chip" aria-pressed={presetChipValues(f).includes(o.value)} class:on={presetChipValues(f).includes(o.value)} onclick={() => togglePresetChip(f, o.value)}>{o.label}</button>
								{/each}
							</div>
							{#if missingPresetChips(f).length > 0}
								<div class="sehint warn">unavailable saved choices: {missingPresetChips(f).join(', ')}</div>
								<button class="clearbad" onclick={() => clearMissingPresetChips(f)}>clear unavailable choices</button>
							{/if}
						{:else if f.type === 'text'}
							<textarea rows="2" value={typeof presetValues[f.key] === 'string' ? (presetValues[f.key] as string) : ''} oninput={(e) => setPreset(f, e.currentTarget.value)}></textarea>
						{:else if f.type === 'number'}
							<input type="number" inputmode="decimal" value={typeof presetValues[f.key] === 'number' ? (presetValues[f.key] as number) : (presetValues[f.key] ?? '')} oninput={(e) => setPreset(f, e.currentTarget.value)} />
						{:else}
							<button class="toggle" aria-pressed={presetValues[f.key] === true} class:on={presetValues[f.key] === true} onclick={() => setPreset(f, presetValues[f.key] !== true)}>{presetValues[f.key] === true ? 'on' : 'off'}</button>
						{/if}
					{/if}
				</div>
			{/each}
			{#each unavailablePresetKeys as key}
				<div class="presetrow unavailable">
					<div class="presethead"><span>{key}</span><small>field missing — preset preserved</small></div>
					<div class="sehint">This value is kept unchanged. It becomes editable if the field is recreated; remove it only if it is obsolete.</div>
					<button class="clearbad" onclick={() => (presetOn[key] = false)}>remove unavailable preset</button>
				</div>
			{/each}
		{/if}
		<div class="grid2">
			<label>display order<input type="number" bind:value={templateSort} /></label>
			<div class="switchrow"><span>enabled</span><button class="toggle" aria-pressed={templateEnabled} class:on={templateEnabled} onclick={() => (templateEnabled = !templateEnabled)}>{templateEnabled ? 'on' : 'off'}</button></div>
		</div>
	{/if}

	<div class="seactions">
		<button class="primary" disabled={saving || (kind === 'template' && !fieldsReady)} onclick={() => void save()}>{saving ? 'saving…' : 'save changes'}</button>
		<button onclick={oncancel}>cancel</button>
	</div>
</div>

<style>
	.seditor{margin-top:10px;padding:10px;border:1px solid #30486b;border-radius:10px;background:#0b1220}.sehead{display:flex;justify-content:space-between;gap:8px;margin-bottom:8px}.setitle{color:#e6f2ff}.semeta,.sehint{color:#7b8ca3;font-size:11px;line-height:1.35}.sehint.warn{color:#ffd28a}.sehead button,.seactions button,.chip,.toggle{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;padding:7px 10px;font:inherit}.seditor label{display:flex;flex-direction:column;gap:4px;margin-top:8px;color:#9aabc2;font-size:11px}.seditor input,.seditor textarea,.seditor select{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}.seditor textarea{resize:vertical;line-height:1.35}.switchrow,.presethead{display:flex;align-items:center;justify-content:space-between;gap:8px;min-height:44px;margin-top:8px;color:#9aabc2;font-size:11px}.presethead{margin-top:0}.presethead span{color:#d7e1f0;font-size:12px}.defaultbox,.presetrow{margin-top:8px;padding:8px;border:1px solid #172033;border-radius:8px}.presetrow.disabledfield{opacity:.72}.presetrow.unavailable{border-color:#664422}.selabel{margin-top:9px;color:#9fc4ff;font-size:11px}.chips{display:flex;flex-wrap:wrap;gap:6px;margin-top:6px}.chip.on,.toggle.on{border-color:#2b7fff;background:#102a4a;color:#e6f2ff}.grid2{display:grid;grid-template-columns:1fr 1fr;gap:8px}.clearbad{min-width:44px;min-height:44px;margin-top:6px;border:1px solid #664422;border-radius:8px;background:#241b0d;color:#ffd28a;font:inherit}.seactions{display:flex;gap:8px;margin-top:10px}.seactions .primary{flex:1;background:#12395f;color:#e6f2ff}.seactions button:disabled{opacity:.5}.seerr{margin-top:8px;padding:8px;border:1px solid #663;background:#241b0d;color:#ffd28a}
</style>
