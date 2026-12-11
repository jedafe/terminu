import { expect, test } from 'bun:test';
import { buildTemplateValues, duplicateChoiceValues, invalidChoiceDefaults, mergeDraftValues, normalizeChoiceDraft, parseBuilderNumberInput, uniqueTemplateKey } from './builderSchema';
import type { BuilderField } from './api';

test('choice normalization preserves significant fragments', () => {
	const options = normalizeChoiceDraft([
		{ value: ' prod ', label: ' Production ', fragment: '\n## Environment\nProduction.\n' },
		{ value: '', label: 'ignored', fragment: 'ignored' }
	]);
	expect(options).toEqual([{ value: 'prod', label: 'Production', fragment: '\n## Environment\nProduction.\n' }]);
});

test('choice duplicate and invalid default detection', () => {
	const options = normalizeChoiceDraft([
		{ value: 'a', label: 'A' },
		{ value: 'a', label: 'Again' },
		{ value: 'b', label: 'B' }
	]);
	expect(duplicateChoiceValues(options)).toEqual(['a']);
	expect(invalidChoiceDefaults('select', options, 'missing')).toEqual(['missing']);
	expect(invalidChoiceDefaults('chips', options, ['a', 'missing'])).toEqual(['missing']);
});

function field(key: string, type: BuilderField['type']): BuilderField {
	return { id: 1, pack: 'p', key, label: key, type, help: '', options: [], fragment: '', default: null, sort: 0, enabled: true, origin: 'custom', seed_version: 0, created_at: '', updated_at: '', version: 1 };
}

test('template values preserve unavailable keys and normalize numbers', () => {
	const values = buildTemplateValues(
		[field('count', 'number')],
		{ count: true },
		{ count: '2.5' },
		{ future: ['kept'] }
	);
	expect(values).toEqual({ future: ['kept'], count: 2.5 });
});

test('draft merging retains only keys for fields that still exist', () => {
	const merged = mergeDraftValues([field('kept', 'text')], { kept: 'default' }, { kept: 'edited', removed: 'gone' });
	expect(merged).toEqual({ kept: 'edited' });
});

test('template copy keys are unique', () => {
	expect(uniqueTemplateKey(['a-copy', 'a-copy-2'], 'a-copy')).toBe('a-copy-3');
});

test('browser number input rejects precision loss instead of silently rounding', () => {
	expect(parseBuilderNumberInput('2.5')).toBe(2.5);
	expect(parseBuilderNumberInput('1e3')).toBe(1000);
	expect(parseBuilderNumberInput('1.2300000000000000')).toBe(1.23);
	expect(parseBuilderNumberInput('')).toBe('');
	expect(() => parseBuilderNumberInput('9007199254740993')).toThrow('too many significant digits');
	expect(() => parseBuilderNumberInput('0.1234567890123456')).toThrow('too many significant digits');
	expect(() => parseBuilderNumberInput('0x10')).toThrow('finite decimal');
	expect(() => parseBuilderNumberInput('1e999')).toThrow('finite decimal');
});
