import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import BuilderPanel from './BuilderPanel.svelte';
import { me } from '../stores';
import type { BuilderField, BuilderSchema, BuilderTemplate } from '../api';

let fetchMock: ReturnType<typeof vi.fn>;
let assemblyText = 'preview';

function jsonResponse(data: unknown = {}) {
	return {
		ok: true,
		status: 200,
		json: async () => ({ data })
	} as Response;
}

function field(pack: string, key: string, label: string): BuilderField {
	return {
		id: key.length + pack.length,
		pack,
		key,
		label,
		type: 'text',
		help: '',
		options: [],
		fragment: '{{value}}',
		default: null,
		sort: 10,
		enabled: true,
		origin: 'custom',
		seed_version: 0,
		created_at: '2026-01-01T00:00:00Z',
		updated_at: '2026-01-01T00:00:00Z',
		version: 1
	};
}

function template(pack: string): BuilderTemplate {
	return {
		id: pack.length,
		pack,
		key: 'default',
		name: `${pack} template`,
		description: '',
		skeleton: `{{field:${pack === 'coding' ? 'coding_summary' : 'content_topic'}}}`,
		values: {},
		sort: 10,
		enabled: true,
		origin: 'custom',
		seed_version: 0,
		created_at: '2026-01-01T00:00:00Z',
		updated_at: '2026-01-01T00:00:00Z',
		version: 1
	};
}

const schema: BuilderSchema = {
	enabled: true,
	packs: [
		{ pack: 'coding', fields: [field('coding', 'coding_summary', 'Coding summary')], templates: [template('coding')] },
		{ pack: 'content-creation', fields: [field('content-creation', 'content_topic', 'Content topic')], templates: [template('content-creation')] }
	]
};

beforeEach(() => {
	me.set(null);
	assemblyText = 'preview';
	fetchMock = vi.fn(async (input: RequestInfo | URL) => {
		const path = String(input);
		if (path.includes('/api/prompt-builder/schema')) return jsonResponse(schema);
		if (path.includes('/api/prompt-builder/assemble')) return jsonResponse({ text: assemblyText });
		if (path.includes('/api/prompt-builder/surface/')) {
			return jsonResponse({
				session_id: 's1',
				tool: 'claude',
				partial: false,
				entries: [
					{ kind: 'mcp_server', name: 'japa', source: 'user', scope: 'local', transport: 'stdio', executable: 'node' },
					{ kind: 'slash_command', name: '/review', source: 'skills' }
				]
			});
		}
		return jsonResponse([]);
	});
	vi.stubGlobal('fetch', fetchMock);
});

describe('BuilderPanel pack visibility', () => {
	it('shows only the active pack form and swaps it when the pack changes', async () => {
		render(BuilderPanel, { sessionId: '', onclose: vi.fn() });

		await screen.findByText('Coding summary');
		expect(screen.queryByText('Content topic')).toBeNull();

		const packSelect = screen.getByLabelText('workload pack') as HTMLSelectElement;
		await fireEvent.change(packSelect, { target: { value: 'content-creation' } });

		await screen.findByText('Content topic');
		expect(screen.queryByText('Coding summary')).toBeNull();
	});

	it('restores the active pack draft after switching away and back', async () => {
		render(BuilderPanel, { sessionId: '', onclose: vi.fn() });

		await screen.findByText('Coding summary');
		const packSelect = screen.getByLabelText('workload pack') as HTMLSelectElement;
		await fireEvent.change(packSelect, { target: { value: 'content-creation' } });
		await screen.findByText('Content topic');
		await fireEvent.input(screen.getByRole('textbox'), { target: { value: 'pack-local draft' } });

		await fireEvent.change(packSelect, { target: { value: 'coding' } });
		await screen.findByText('Coding summary');
		await fireEvent.change(packSelect, { target: { value: 'content-creation' } });
		await screen.findByText('Content topic');

		expect((screen.getByRole('textbox') as HTMLTextAreaElement).value).toBe('pack-local draft');
	});

	it('labels awareness as detected and shows effective MCP scope metadata', async () => {
		render(BuilderPanel, { sessionId: 's1', onclose: vi.fn() });

		await screen.findByText('japa');
		expect(screen.getByText(/detected commands & connectors/)).toBeTruthy();
		expect(screen.queryByText(/available commands & connectors/)).toBeNull();
		expect(screen.getByText('mcp server · user · local · stdio')).toBeTruthy();
		expect(screen.getByText('/review')).toBeTruthy();
	});


	it('offers insert for an eligible single-line prompt without sending it', async () => {
		me.set({ username: 'op', role: 'operator', insert_text: true });
		const oninserttext = vi.fn(async () => ({ outcome: 'applied' as const, context: 'shell_line_editing' }));
		render(BuilderPanel, { sessionId: 's1', onclose: vi.fn(), oninserttext });

		const button = await screen.findByRole('button', { name: 'insert' });
		await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
		await fireEvent.click(button);
		await waitFor(() => expect(oninserttext).toHaveBeenCalledWith('s1', 'preview'));
		await screen.findByText(/review there; nothing was sent/);
	});

	it('keeps multiline prompts copy-only instead of attempting control-byte insertion', async () => {
		me.set({ username: 'op', role: 'operator', insert_text: true });
		assemblyText = 'line one\nline two';
		const oninserttext = vi.fn(async () => ({ outcome: 'applied' as const }));
		render(BuilderPanel, { sessionId: 's1', onclose: vi.fn(), oninserttext });

		const button = await screen.findByRole('button', { name: 'insert' });
		await waitFor(() => expect(screen.getByText(/multiline prompts are copy-only/)).toBeTruthy());
		expect((button as HTMLButtonElement).disabled).toBe(true);
		expect(oninserttext).not.toHaveBeenCalled();
	});

});
