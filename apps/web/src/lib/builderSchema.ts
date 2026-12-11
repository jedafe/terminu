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


const browserDecimalNumberRe = /^-?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$/i;

export function significantDecimalDigits(raw: string): number | null {
	const s = raw.trim();
	if (!browserDecimalNumberRe.test(s)) return null;
	const mantissa = s.replace(/^[+-]/, '').split(/[eE]/, 1)[0];
	let digits = mantissa.replace('.', '').replace(/^0+/, '').replace(/0+$/, '');
	if (digits === '') return 0;
	return digits.length;
}

export function parseBuilderNumberInput(raw: string, label = 'number'): number | '' {
	const s = raw.trim();
	if (s === '') return '';
	const digits = significantDecimalDigits(s);
	const n = Number(s);
	if (digits === null || !Number.isFinite(n)) throw new Error(`${label} must be a finite decimal number`);
	if (digits > 15) throw new Error(`${label} has too many significant digits for the browser editor (max 15)`);
	if (n === 0 && digits > 0) throw new Error(`${label} is too small for the browser editor`);
	return n;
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
			values[field.key] = parseBuilderNumberInput(value, field.label);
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
