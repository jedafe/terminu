// §16 scanner/coordination UI regressions — view-open scans are deliberate,
// manual refresh is explicit, and scope declaration remains human-assigned
// informational metadata rather than an ownership or locking control.
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import ProjectsPanel from './ProjectsPanel.svelte';
import { projectEventsVersion, projects, sessions } from '../stores';
import type { Project, ProjectDetail, ProjectHealthRun, Session } from '../api';

function jsonResponse(data: unknown = {}) {
	return {
		ok: true,
		status: 200,
		json: async () => ({ data })
	} as Response;
}

function project(): Project {
	return {
		id: 'prj1', name: 'terminu', purpose: 'terminal operations', stage: 'build', repo_state: 'brownfield',
		rigor: 'standard', corpus_dir: '.project-os', instance: 'local', root_path: '/proj/terminu', root_key: 'root-key',
		stack: {}, agents: ['devin'], surfaces: [], bridges: ['claude'], evidence: [], open_questions: [],
		created_by: 'op', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
		session_count: 1, needs_you_count: 1, active_scope_count: 0, overlap_count: 0,
		health_state: 'done', health_high_count: 0, health_medium_count: 1, health_low_count: 0, health_info_count: 0
	};
}
function health(trigger: string): ProjectHealthRun {
	return {
		id: 'hea1', project_id: 'prj1', trigger_kind: trigger, state: 'done', file_count: 12, byte_count: 4096,
		capped: false,
		findings: [{
			code: 'broken_master_link', severity: 'high', path: '.project-os/MASTER.md', message: 'master link does not resolve',
			evidence: 'missing.md absent', repair: 'repair the link or remove the row'
		}],
		repair_prompt: 'inspect canon and propose exact repairs',
		started_at: '2026-01-01T00:00:00Z', finished_at: '2026-01-01T00:00:01Z'
	};
}
function detail(): ProjectDetail {
	return {
		project: project(), sessions: [{ id: 's1', name: 'devin', state: 'working', tool: 'devin', created_at: '2026-01-01T00:00:00Z' }],
		workspaces: [], launch_profiles: [], scopes: [], health: health('view_open'),
		overlap_warnings: []
	};
}
function session(): Session {
	return {
		id: 's1', name: 'devin', target: { kind: 'local', id: 'local' }, project_id: 'prj1', cwd: '/x', shell: '/bin/zsh',
		state: 'working', cols: 80, rows: 24, created_at: '2026-01-01T00:00:00Z'
	};
}

describe('ProjectsPanel scanner and coordination surface', () => {
	beforeEach(() => {
		vi.restoreAllMocks();
		projects.set([]);
		sessions.set([]);
		projectEventsVersion.set({});
	});

	function installFetch(scanCalls: string[], scopePosts: unknown[] = [], corpusPlanCalls: unknown[] = [], corpusWriteBodies: unknown[] = [], listRows: Project[] = [project()]) {
		return vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
			const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
			if (url.endsWith('/api/projects/prj1/corpus/plan') && init?.method === 'POST') {
				corpusPlanCalls.push(JSON.parse(String(init.body)));
				return jsonResponse({
					plan: {
						plan_hash: corpusWriteBodies.length ? 'after-write-hash' : 'review-hash', root_path: '/proj/terminu', profile: 'standard', warnings: [],
						operations: [{
							path: 'AGENTS.md', action: 'merge', merge: 'managed_block', base_sha256: 'a'.repeat(64), after_sha256: 'b'.repeat(64),
							bytes: 100, diff: '@@ canon @@\n+managed', reason: 'merge existing truth'
						}]
					}
				});
			}
			if (url.endsWith('/api/projects/prj1/corpus/write') && init?.method === 'POST') {
				corpusWriteBodies.push(JSON.parse(String(init.body)));
				return jsonResponse({ status: 'ok', result: { written: ['AGENTS.md'], bytes: 100 }, plan_hash: 'review-hash' });
			}
			if (url.endsWith('/api/projects/prj1/scopes') && init?.method === 'POST') {
				scopePosts.push(JSON.parse(String(init.body)));
				return jsonResponse({ scope: { id: 'sco1', project_id: 'prj1', session_id: 's1', task_ref: '11.09', scope_text: '', paths: ['src'], status: 'active', declared_by: 'op', created_at: '', updated_at: '' } });
			}
			if (url.endsWith('/api/projects/prj1/scan') && init?.method === 'POST') {
				const body = JSON.parse(String(init.body));
				scanCalls.push(body.trigger_kind);
				return jsonResponse({ health: health(body.trigger_kind) });
			}
			if (url.endsWith('/api/projects/prj1')) return jsonResponse(detail());
			if (url.endsWith('/api/projects')) return jsonResponse({ enabled: true, projects: listRows });
			return jsonResponse({});
		});
	}

	it('runs exactly one view-open scan and makes manual refresh deliberate', async () => {
		const scanCalls: string[] = [];
		installFetch(scanCalls);
		render(ProjectsPanel, { onopensession: vi.fn() });

		await fireEvent.click(await screen.findByText('terminu'));
		await screen.findByText('broken_master_link');
		expect(scanCalls).toEqual(['view_open']);
		expect(screen.getByText(/deterministic repair prompt/)).toBeTruthy();

		await waitFor(() => expect(screen.getByRole('button', { name: 'scan now' })).toBeTruthy());
		await fireEvent.click(screen.getByRole('button', { name: 'scan now' }));
		await waitFor(() => expect(scanCalls).toEqual(['view_open', 'manual']));
	});

	it('declares scopes as human-assigned informational metadata', async () => {
		const scanCalls: string[] = [];
		const scopePosts: any[] = [];
		installFetch(scanCalls, scopePosts);
		sessions.set([session()]);
		render(ProjectsPanel, { onopensession: vi.fn() });

		await fireEvent.click(await screen.findByText('terminu'));
		await screen.findByText(/human-assigned · informational only/);
		expect(screen.getByText(/do not lock files, enforce ownership, auto-assign work, message agents/)).toBeTruthy();

		await fireEvent.change(screen.getByLabelText('session'), { target: { value: 's1' } });
		await fireEvent.input(screen.getByLabelText('task reference'), { target: { value: '11.09' } });
		await fireEvent.input(screen.getByLabelText(/project-relative paths/), { target: { value: 'src\ninternal' } });
		await fireEvent.click(screen.getByRole('button', { name: 'declare scope' }));

		await waitFor(() => expect(scopePosts.length).toBe(1));
		expect(scopePosts[0]).toMatchObject({ session_id: 's1', task_ref: '11.09', paths: ['src', 'internal'] });
	});

	it('keeps the confirmed write outcome visible after the post-write replan', async () => {
		const scanCalls: string[] = [];
		const corpusPlanCalls: any[] = [];
		const corpusWriteBodies: any[] = [];
		installFetch(scanCalls, [], corpusPlanCalls, corpusWriteBodies);
		render(ProjectsPanel, { onopensession: vi.fn() });

		await fireEvent.click(await screen.findByText('terminu'));
		await fireEvent.click(await screen.findByRole('button', { name: 'build plan' }));
		await screen.findByText('existing-file decision');
		await fireEvent.click(screen.getByRole('checkbox'));
		await fireEvent.click(screen.getByRole('button', { name: 'confirm + write corpus' }));

		await screen.findByText(/read-back verified/);
		expect(screen.getByText(/review and commit through the project's normal workflow/)).toBeTruthy();
		expect(corpusWriteBodies).toEqual([{ plan_hash: 'review-hash', overrides: {}, confirm: true }]);
		await waitFor(() => expect(corpusPlanCalls.length).toBe(2));
	});

	it('paints an errored scan as unknown truth, never healthy', async () => {
		// An errored run carries no findings — the severity counts are
		// empty — so the pre-fix tone fallthrough painted scan failure
		// healthy-green. Unknown health is a warning, not an all-clear.
		const errored: Project = { ...project(), health_state: 'error', health_high_count: 0, health_medium_count: 0 };
		installFetch([], [], [], [], [errored]);
		render(ProjectsPanel, { onopensession: vi.fn() });
		const badge = await screen.findByText('error', { selector: '.health' });
		expect(badge.className).toContain('warn');
		expect(badge.className).not.toContain('ok');
	});

});
