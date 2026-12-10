<!-- Ref: .teos/sections/14-prompt-builder.md — brokered plaintext schema editing. -->
<script lang="ts">
	import { untrack } from 'svelte';
	import { api, ApiError, type BuilderField, type BuilderTemplate } from '$lib/api';

	type Row = BuilderField | BuilderTemplate;
	let {
		kind,
		row,
		packFields = [],
		oncancel,
		onsaved
	}: {
		kind: 'field' | 'template';
		row: Row;
		packFields?: BuilderField[];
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
	let optionDraft = $state((fieldRow.options ?? []).map((o) => ({ value: o.value, label: o.label })));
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
	const parsedFieldOptions = $derived(optionDraft.filter((o) => o.value.trim() !== '').map((o) => ({ value: o.value.trim(), label: o.label.trim() || o.value.trim() })));

	function setOption(index: number, key: 'value' | 'label', value: string) {
		optionDraft = optionDraft.map((o, i) => (i === index ? { ...o, [key]: value } : o));
	}
	function removeOption(index: number) {
		optionDraft = optionDraft.filter((_, i) => i !== index);
	}
	function addOption() {
		optionDraft = [...optionDraft, { value: '', label: '' }];
	}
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
	async function save() {
		err = '';
		saving = true;
		try {
			if (kind === 'field') {
				const options = fieldType === 'select' || fieldType === 'chips' ? parsedFieldOptions : [];
				await api.patchBuilderField(row.id, {
					label: label.trim(),
					type: fieldType,
					help,
					options,
					fragment,
					default: fieldDefaultValue(),
					sort: Number(fieldSort) || 0,
					enabled: fieldEnabled
				});
			} else {
				const values: Record<string, unknown> = {};
				for (const f of sortedPackFields) {
					if (!presetOn[f.key]) continue;
					const v = presetValues[f.key];
					if (f.type === 'number' && typeof v === 'string') {
						if (v.trim() !== '') {
							const n = Number(v);
							if (!Number.isFinite(n)) throw new Error(`${f.label} must be a finite number`);
							values[f.key] = n;
						} else values[f.key] = '';
					} else values[f.key] = v ?? (f.type === 'chips' ? [] : f.type === 'toggle' ? false : '');
				}
				await api.patchBuilderTemplate(row.id, {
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
		<div class="sehint">Use the value placeholder where this field’s input belongs; surrounding text is copied exactly.</div>
		{#if fieldType === 'select' || fieldType === 'chips'}
			<div class="selabel">choices</div>
			<div class="sehint">Values are stable internal keys; labels are what users see.</div>
			{#each optionDraft as option, i}
				<div class="optrow">
					<input aria-label="choice value" placeholder="value" value={option.value} oninput={(e) => setOption(i, 'value', e.currentTarget.value)} />
					<input aria-label="choice label" placeholder="display label" value={option.label} oninput={(e) => setOption(i, 'label', e.currentTarget.value)} />
					<button aria-label="remove choice" onclick={() => removeOption(i)}>✕</button>
				</div>
			{/each}
			<button class="addopt" onclick={addOption}>add choice</button>
		{/if}
		<div class="switchrow"><span>set a default value</span><button class="toggle" class:on={hasDefault} onclick={() => (hasDefault = !hasDefault)}>{hasDefault ? 'on' : 'off'}</button></div>
		{#if hasDefault}
			<div class="defaultbox">
				{#if fieldType === 'select'}
					<label>default choice
						<select bind:value={selectDefault}>
							<option value="">none / empty</option>
							{#each parsedFieldOptions as o}<option value={o.value}>{o.label}</option>{/each}
						</select>
					</label>
				{:else if fieldType === 'chips'}
					<div class="selabel">default choices</div>
					<div class="chips">
						{#each parsedFieldOptions as o}
							<button class="chip" class:on={chipsDefault.includes(o.value)} onclick={() => { const i = chipsDefault.indexOf(o.value); if (i >= 0) chipsDefault.splice(i, 1); else chipsDefault.push(o.value); }}>{o.label}</button>
						{/each}
					</div>
				{:else if fieldType === 'text'}
					<label>default text<textarea rows="3" bind:value={textDefault}></textarea></label>
				{:else if fieldType === 'number'}
					<label>default number<input type="number" inputmode="decimal" value={numberDefault} oninput={(e) => (numberDefault = e.currentTarget.value)} /></label>
				{:else}
					<div class="switchrow"><span>default value</span><button class="toggle" class:on={toggleDefault} onclick={() => (toggleDefault = !toggleDefault)}>{toggleDefault ? 'on' : 'off'}</button></div>
				{/if}
			</div>
		{/if}
		<div class="grid2">
			<label>display order<input type="number" bind:value={fieldSort} /></label>
			<div class="switchrow"><span>enabled</span><button class="toggle" class:on={fieldEnabled} onclick={() => (fieldEnabled = !fieldEnabled)}>{fieldEnabled ? 'on' : 'off'}</button></div>
		</div>
	{:else}
		<label>template name<input bind:value={templateName} /></label>
		<label>description<textarea rows="2" bind:value={templateDescription}></textarea></label>
		<label>prompt skeleton<textarea rows="7" bind:value={templateSkeleton}></textarea></label>
		<div class="sehint">Placeholders reference fields in this pack. The backend validates them and assembles the exact final bytes.</div>
		<div class="selabel">preset values</div>
		<div class="sehint">Turn on only the values this template should preset. Leave others off so field defaults or user input apply.</div>
		{#each sortedPackFields as f}
			<div class="presetrow">
				<div class="presethead"><span>{f.label}</span><button class="toggle" class:on={presetOn[f.key] === true} onclick={() => (presetOn[f.key] = presetOn[f.key] !== true)}>{presetOn[f.key] === true ? 'included' : 'off'}</button></div>
				{#if presetOn[f.key]}
					{#if f.type === 'select'}
						<select value={presetSelectValue(f)} onchange={(e) => setPreset(f, e.currentTarget.value)}>
							<option value="">none / empty</option>
							{#each f.options as o}<option value={o.value}>{o.label}</option>{/each}
							{#if presetSelectValue(f) !== '' && !f.options.some((o) => o.value === presetSelectValue(f))}<option value={presetSelectValue(f)}>unavailable: {presetSelectValue(f)}</option>{/if}
						</select>
					{:else if f.type === 'chips'}
						<div class="chips">
							{#each f.options as o}
								<button class="chip" class:on={presetChipValues(f).includes(o.value)} onclick={() => togglePresetChip(f, o.value)}>{o.label}</button>
							{/each}
						</div>
						{#if missingPresetChips(f).length > 0}
							<div class="sehint">unavailable saved choices: {missingPresetChips(f).join(', ')}</div>
							<button class="clearbad" onclick={() => clearMissingPresetChips(f)}>clear unavailable choices</button>
						{/if}
					{:else if f.type === 'text'}
						<textarea rows="2" value={typeof presetValues[f.key] === 'string' ? (presetValues[f.key] as string) : ''} oninput={(e) => setPreset(f, e.currentTarget.value)}></textarea>
					{:else if f.type === 'number'}
						<input type="number" inputmode="decimal" value={typeof presetValues[f.key] === 'number' ? (presetValues[f.key] as number) : (presetValues[f.key] ?? '')} oninput={(e) => setPreset(f, e.currentTarget.value)} />
					{:else}
						<button class="toggle" class:on={presetValues[f.key] === true} onclick={() => setPreset(f, presetValues[f.key] !== true)}>{presetValues[f.key] === true ? 'on' : 'off'}</button>
					{/if}
				{/if}
			</div>
		{/each}
		<div class="grid2">
			<label>display order<input type="number" bind:value={templateSort} /></label>
			<div class="switchrow"><span>enabled</span><button class="toggle" class:on={templateEnabled} onclick={() => (templateEnabled = !templateEnabled)}>{templateEnabled ? 'on' : 'off'}</button></div>
		</div>
	{/if}

	<div class="seactions">
		<button class="primary" disabled={saving} onclick={() => void save()}>{saving ? 'saving…' : 'save changes'}</button>
		<button onclick={oncancel}>cancel</button>
	</div>
</div>

<style>
	.seditor{margin-top:10px;padding:10px;border:1px solid #30486b;border-radius:10px;background:#0b1220}.sehead{display:flex;justify-content:space-between;gap:8px;margin-bottom:8px}.setitle{color:#e6f2ff}.semeta,.sehint{color:#7b8ca3;font-size:10px}.sehead button,.seactions button,.chip,.toggle{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;padding:7px 10px;font:inherit}.seditor label{display:flex;flex-direction:column;gap:4px;margin-top:8px;color:#8fa3bd;font-size:10px}.seditor input,.seditor textarea,.seditor select{box-sizing:border-box;width:100%;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1117;color:#d7e1f0;padding:9px;font:inherit}.seditor textarea{resize:vertical;line-height:1.35}.switchrow,.presethead{display:flex;align-items:center;justify-content:space-between;gap:8px;min-height:44px;margin-top:8px;color:#8fa3bd;font-size:10px}.presethead{margin-top:0}.presethead span{color:#d7e1f0;font-size:12px}.defaultbox,.presetrow{margin-top:8px;padding:8px;border:1px solid #172033;border-radius:8px}.selabel{margin-top:9px;color:#9fc4ff;font-size:11px}.chips{display:flex;flex-wrap:wrap;gap:6px;margin-top:6px}.chip.on,.toggle.on{border-color:#2b7fff;background:#102a4a;color:#e6f2ff}.grid2{display:grid;grid-template-columns:1fr 1fr;gap:8px}.optrow{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr) 44px;gap:6px;margin-top:6px}.optrow button,.addopt{min-width:44px;min-height:44px;border:1px solid #22304a;border-radius:8px;background:#0d1622;color:#c9d7e8;font:inherit}.addopt{width:100%;margin-top:6px}.clearbad{min-width:44px;min-height:44px;margin-top:6px;border:1px solid #664422;border-radius:8px;background:#241b0d;color:#ffd28a;font:inherit}.seactions{display:flex;gap:8px;margin-top:10px}.seactions .primary{flex:1;background:#12395f;color:#e6f2ff}.seerr{margin-top:8px;padding:8px;border:1px solid #663;background:#241b0d;color:#ffd28a}
</style>
