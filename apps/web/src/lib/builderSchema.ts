import type { BuilderField, BuilderOption } from './api';

export interface BuilderChoice {
	value: string;
	label: string;
	fragment?: string;
}

// Fragment whitespace is significant prompt bytes: trim identity/display
// metadata, never the fragment itself.
export function normalizeChoiceDraft(choices: BuilderChoice[]): BuilderOption[] {
	return choices
		.map((choice) => ({
			value: choice.value.trim(),
			label: choice.label.trim() || choice.value.trim(),
			fragment: choice.fragment ?? ''
		}))
		.filter((choice) => choice.value !== '');
}

export function duplicateChoiceValues(options: BuilderOption[]): string[] {
	const seen = new Set<string>();
	const duplicates = new Set<string>();
	for (const option of options) {
		if (seen.has(option.value)) duplicates.add(option.value);
		seen.add(option.value);
	}
	return [...duplicates];
}

export function invalidChoiceDefaults(type: BuilderField['type'], options: BuilderOption[], value: unknown): string[] {
	const valid = new Set(options.map((option) => option.value));
	if (type === 'select' && typeof value === 'string' && value !== '' && !valid.has(value)) return [value];
	if (type === 'chips' && Array.isArray(value)) return (value as unknown[]).filter((item): item is string => typeof item === 'string' && !valid.has(item));
	return [];
}

export function buildTemplateValues(
	fields: BuilderField[],
	presetOn: Record<string, boolean>,
	presetValues: Record<string, unknown>,
	preservedValues: Record<string, unknown>
): Record<string, unknown> {
	const visible = new Set(fields.map((field) => field.key));
	const values: Record<string, unknown> = {};
	for (const [key, value] of Object.entries(preservedValues)) {
		if (!visible.has(key)) values[key] = value;
	}
	for (const field of [...fields].sort((a, b) => a.sort - b.sort || a.key.localeCompare(b.key))) {
		if (!presetOn[field.key]) continue;
		const value = presetValues[field.key];
		if (field.type === 'number' && typeof value === 'string') {
			if (value.trim() === '') values[field.key] = '';
			else {
				const n = Number(value);
				if (!Number.isFinite(n)) throw new Error(`${field.label} must be a finite number`);
				values[field.key] = n;
			}
		} else values[field.key] = value ?? (field.type === 'chips' ? [] : field.type === 'toggle' ? false : '');
	}
	return values;
}

export function mergeDraftValues(fields: BuilderField[], base: Record<string, unknown>, draft: Record<string, unknown> | undefined): Record<string, unknown> {
	const merged = { ...base };
	if (!draft) return merged;
	for (const field of fields) {
		if (Object.prototype.hasOwnProperty.call(draft, field.key)) merged[field.key] = draft[field.key];
	}
	return merged;
}

export function uniqueTemplateKey(existingKeys: Iterable<string>, desired: string): string {
	const used = new Set(existingKeys);
	if (!used.has(desired)) return desired;
	for (let i = 2; ; i++) {
		const candidate = `${desired}-${i}`;
		if (!used.has(candidate)) return candidate;
	}
}
