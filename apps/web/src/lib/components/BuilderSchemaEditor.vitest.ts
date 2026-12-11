import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import BuilderSchemaEditor from './BuilderSchemaEditor.svelte';
import type { BuilderField, BuilderTemplate } from '../api';

type FetchMock = ReturnType<typeof vi.fn>;
let fetchMock: FetchMock;

function jsonResponse(data: unknown = {}) {
	return {
		ok: true,
		status: 200,
		json: async () => ({ data })
	} as Response;
}

beforeEach(() => {
	fetchMock = vi.fn(async () => jsonResponse());
	vi.stubGlobal('fetch', fetchMock);
});

function fieldRow(overrides: Partial<BuilderField> = {}): BuilderField {
	return {
		id: 7,
		pack: 'coding',
		key: 'choice',
		label: 'Choice field',
		type: 'select',
		help: '',
		options: [
			{ value: 'one', label: 'One', fragment: 'first-output' },
			{ value: 'two', label: 'Two', fragment: 'second-output' }
		],
		fragment: '{{value}}',
		default: 'one',
		sort: 10,
		enabled: true,
		origin: 'seed',
		seed_version: 1,
		created_at: '2026-01-01T00:00:00Z',
		updated_at: '2026-01-01T00:00:00Z',
		version: 3,
		...overrides
	};
}

function templateRow(overrides: Partial<BuilderTemplate> = {}): BuilderTemplate {
	return {
		id: 9,
		pack: 'coding',
		key: 'review',
		name: 'Review prompt',
		description: '',
		skeleton: '{{field:summary}}',
		values: { summary: 'visible preset', future_field: 'preserved forward value' },
		sort: 10,
		enabled: true,
		origin: 'custom',
		seed_version: 0,
		created_at: '2026-01-01T00:00:00Z',
		updated_at: '2026-01-01T00:00:00Z',
		version: 4,
		...overrides
	};
}

function textField(key = 'summary'): BuilderField {
	return fieldRow({
		id: 11,
		key,
		label: 'Summary',
		type: 'text',
		options: [],
		default: null,
		fragment: '{{value}}'
	});
}

function requestBody(call = 0) {
	const init = fetchMock.mock.calls[call]?.[1] as RequestInit;
	return JSON.parse(String(init.body));
}

describe('BuilderSchemaEditor component regressions', () => {
	it('round-trips per-option fragments while reordering choices', async () => {
		const onsaved = vi.fn();
		render(BuilderSchemaEditor, {
			kind: 'field',
			row: fieldRow(),
			oncancel: vi.fn(),
			onsaved
		});

		await fireEvent.click(screen.getByRole('button', { name: 'move choice 1 down' }));
		await fireEvent.click(screen.getByRole('button', { name: 'save changes' }));
		await waitFor(() => expect(onsaved).toHaveBeenCalledOnce());

		const body = requestBody();
		expect(body.expected_version).toBe(3);
		expect(body.options).toEqual([
			{ value: 'two', label: 'Two', fragment: 'second-output' },
			{ value: 'one', label: 'One', fragment: 'first-output' }
		]);
	});

	it('preserves forward template preset keys when saving', async () => {
		const onsaved = vi.fn();
		render(BuilderSchemaEditor, {
			kind: 'template',
			row: templateRow(),
			packFields: [textField()],
			fieldsReady: true,
			oncancel: vi.fn(),
			onsaved
		});

		await fireEvent.click(screen.getByRole('button', { name: 'save changes' }));
		await waitFor(() => expect(onsaved).toHaveBeenCalledOnce());

		const body = requestBody();
		expect(body.expected_version).toBe(4);
		expect(body.values).toEqual({ summary: 'visible preset', future_field: 'preserved forward value' });
	});

	it('blocks incomplete template editing until schema rows load', async () => {
		const onsaved = vi.fn();
		render(BuilderSchemaEditor, {
			kind: 'template',
			row: templateRow(),
			packFields: [],
			fieldsReady: false,
			fieldsError: 'schema rows unavailable',
			oncancel: vi.fn(),
			onsaved
		});

		await fireEvent.click(screen.getByRole('button', { name: 'save changes' }));
		expect((await screen.findAllByText('schema rows unavailable')).length).toBeGreaterThan(0);
		expect(fetchMock).not.toHaveBeenCalled();
		expect(onsaved).not.toHaveBeenCalled();
	});

	it('rejects a choice default removed from the available options', async () => {
		const onsaved = vi.fn();
		render(BuilderSchemaEditor, {
			kind: 'field',
			row: fieldRow({ default: 'retired' }),
			oncancel: vi.fn(),
			onsaved
		});

		await fireEvent.click(screen.getByRole('button', { name: 'save changes' }));
		await screen.findByText(/default uses choices that are no longer available/);
		expect(fetchMock).not.toHaveBeenCalled();
		expect(onsaved).not.toHaveBeenCalled();
	});
});
