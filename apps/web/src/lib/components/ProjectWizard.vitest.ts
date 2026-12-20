// §16 bootstrap wizard regression — the direct-write path must preserve the
// exact backend plan hash/overrides into project creation + confirmed write.
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import ProjectWizard from './ProjectWizard.svelte';
import { projects } from '../stores';

function jsonResponse(data: unknown = {}) {
	return {
		ok: true,
		status: 200,
		json: async () => ({ data })
	} as Response;
}

function plan(hash: string) {
	return {
		plan_hash: hash,
		root_path: '/proj/repo',
		profile: 'standard',
		warnings: [],
		operations: [
			{
				path: 'AGENTS.md', action: 'merge', merge: 'managed_block', base_sha256: 'a'.repeat(64), after_sha256: 'b'.repeat(64),
				bytes: 100, diff: '@@ existing @@\n+managed', reason: 'existing file merged through managed block'
			},
			{
				path: '.project-os/MASTER.md', action: 'create', merge: 'managed_block', after_sha256: 'c'.repeat(64),
				bytes: 80, diff: '@@ new @@\n+master', reason: 'file absent'
			}
		]
	};
}

describe('ProjectWizard direct-write flow', () => {
	beforeEach(() => {
		vi.restoreAllMocks();
		projects.set([]);
	});

	it('carries exact per-file decisions from diff review into the confirmed write', async () => {
		const planBodies: any[] = [];
		let createBody: any = null;
		let writeBody: any = null;
		vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
			const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
			if (url.endsWith('/api/projects/profiles')) {
				return jsonResponse({ enabled: true, profiles: [{ profile: 'standard', version: 1, description: 'standard corpus', files: ['AGENTS.md'], bridges: ['claude'] }] });
			}
			if (url.endsWith('/api/projects/inspect')) {
				return jsonResponse({
					valid: true, path: '/proj/repo', root_key: 'root', exists: true, is_dir: true, requires_create: false,
					git: true, existing: { 'AGENTS.md': 'file' }, stack_evidence: [], agents: ['devin'], secret_file_count: 0,
					open_questions: ['what is the project purpose?']
				});
			}
			if (url.endsWith('/api/projects/plan')) {
				const body = JSON.parse(String(init?.body));
				planBodies.push(body);
				return jsonResponse({ plan: plan(planBodies.length === 1 ? 'hash-merge' : 'hash-replace') });
			}
			if (url.endsWith('/api/projects') && init?.method === 'POST') {
				createBody = JSON.parse(String(init.body));
				return jsonResponse({ project: { id: 'prj1', name: createBody.name }, workspace_id: 2, profiles_created: ['devin'], profiles_existing: [] });
			}
			if (url.endsWith('/api/projects/prj1/corpus/write')) {
				writeBody = JSON.parse(String(init?.body));
				return jsonResponse({ status: 'ok', result: { written: ['AGENTS.md'], bytes: 100 }, plan_hash: 'hash-replace' });
			}
			return jsonResponse({});
		});

		render(ProjectWizard, { oncreated: vi.fn(), onopen: vi.fn(), oncancel: vi.fn() });
		await fireEvent.input(await screen.findByLabelText(/provider root path/), { target: { value: '/proj/repo' } });
		await fireEvent.click(screen.getByRole('button', { name: 'inspect' }));
		await screen.findByText('inspection truth');
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));

		await screen.findByText(/confirm metadata/);
		expect((screen.getByLabelText('project name') as HTMLInputElement).value).toBe('repo');
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));

		await screen.findByText('choose delivery');
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));
		await screen.findByText('review exact plan and per-file decisions');
		expect(planBodies.length).toBe(1);
		expect(planBodies[0].overrides).toEqual({});

		await fireEvent.click(screen.getByRole('button', { name: 'replace' }));
		await waitFor(() => expect(planBodies.length).toBe(2));
		expect(planBodies[1].overrides).toEqual({ 'AGENTS.md': 'replace' });
		await screen.findByText(/plan hash-replace/);

		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));
		await screen.findByText('optional workspace/profile setup');
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));
		await screen.findByText('explicit confirmation');
		await fireEvent.click(screen.getByRole('checkbox'));
		await fireEvent.click(screen.getByRole('button', { name: 'create + write corpus' }));

		await waitFor(() => expect(writeBody).not.toBeNull());
		expect(createBody).toMatchObject({
			name: 'repo', root_path: '/proj/repo', rigor: 'standard', create_directory: false,
			setup_workspace: true, setup_profiles: true, agents: ['devin'], bridges: ['claude']
		});
		expect(writeBody).toEqual({ plan_hash: 'hash-replace', overrides: { 'AGENTS.md': 'replace' }, confirm: true });
		await screen.findByText(/Review the repository diff and commit/);
	});

	it('reaches exact plan review for a new empty greenfield root before creation', async () => {
		let planBody: any = null;
		vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
			const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
			if (url.endsWith('/api/projects/profiles')) {
				return jsonResponse({ enabled: true, profiles: [{ profile: 'standard', version: 1, description: 'standard corpus', files: ['AGENTS.md'], bridges: ['claude'] }] });
			}
			if (url.endsWith('/api/projects/inspect')) {
				return jsonResponse({
					valid: true, path: '/proj/newrepo', root_key: 'root', exists: false, is_dir: false, requires_create: true,
					git: false, existing: {}, stack_evidence: [], agents: [], secret_file_count: 0,
					open_questions: ['what application scaffold should the operator create outside Project OS?']
				});
			}
			if (url.endsWith('/api/projects/plan')) {
				planBody = JSON.parse(String(init?.body));
				return jsonResponse({
					plan: {
						plan_hash: 'green-hash', root_path: '/proj/newrepo', profile: 'standard', warnings: [],
						operations: [{ path: 'AGENTS.md', action: 'create', merge: 'managed_block', after_sha256: 'b'.repeat(64), bytes: 100, diff: '@@ new @@\n+managed', reason: 'file absent' }]
					}
				});
			}
			return jsonResponse({});
		});

		render(ProjectWizard, { oncreated: vi.fn(), onopen: vi.fn(), oncancel: vi.fn() });
		await fireEvent.click(await screen.findByRole('button', { name: 'new empty directory' }));
		await fireEvent.input(screen.getByLabelText(/provider root path/), { target: { value: '/proj/newrepo' } });
		await fireEvent.click(screen.getByRole('button', { name: 'inspect' }));
		await screen.findByText('inspection truth');
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));
		await screen.findByText(/confirm metadata/);
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));
		await screen.findByText('choose delivery');
		await fireEvent.click(screen.getByRole('button', { name: 'continue' }));

		await screen.findByText('review exact plan and per-file decisions');
		expect(planBody.root_path).toBe('/proj/newrepo');
		expect(planBody.create_directory).toBeUndefined(); // planning remains read-tier; creation belongs to the confirmed create route
		expect(screen.getByText('create')).toBeTruthy();
	});

});
