// §16 coordination grouping regression — associated sessions appear under a
// project heading while remaining ordinary sessions; ungrouped work keeps the
// existing needs-you/running/finished buckets.
import { render, screen } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import LeftPanel from './LeftPanel.svelte';
import { agentStates, leftView, me, projects, sessions } from '../stores';
import type { Project, Session } from '../api';

function sess(id: string, projectID = ''): Session {
	return {
		id, name: id, target: { kind: 'local', id: 'local' }, project_id: projectID, cwd: '/x', shell: '/bin/zsh',
		state: 'working', cols: 80, rows: 24, created_at: '2026-01-01T00:00:00Z'
	};
}
function proj(): Project {
	return {
		id: 'prj1', name: 'terminu', purpose: '', stage: 'build', repo_state: 'brownfield', rigor: 'standard', corpus_dir: '.project-os',
		instance: 'local', root_path: '/proj/terminu', root_key: 'root', stack: {}, agents: [], surfaces: [], bridges: [], evidence: [],
		open_questions: [], created_by: 'op', created_at: '', updated_at: ''
	};
}

describe('LeftPanel project grouping', () => {
	beforeEach(() => {
		vi.restoreAllMocks();
		vi.spyOn(globalThis, 'fetch').mockImplementation(async () => ({ ok: true, status: 200, json: async () => ({ data: { profiles: [], enabled: true, projects: [] } }) }) as Response);
		sessions.set([]);
		projects.set([]);
		agentStates.set({});
		leftView.set('sessions');
		me.set({ username: 'op', role: 'operator', projects_enabled: true });
	});

	function renderPanel() {
		return render(LeftPanel, {
			onopen: vi.fn(), onlaunch: vi.fn(), onend: vi.fn(), onpurge: vi.fn(), onclearfin: vi.fn(), onpreset: vi.fn(), now: Date.now()
		});
	}

	it('groups associated sessions under their project without hiding ungrouped sessions', () => {
		sessions.set([sess('s-project', 'prj1'), sess('s-free')]);
		projects.set([proj()]);
		renderPanel();

		expect(screen.getByText('project · terminu')).toBeTruthy();
		expect(screen.getByText('s-project')).toBeTruthy();
		expect(screen.getByText('running')).toBeTruthy();
		expect(screen.getByText('s-free')).toBeTruthy();
	});

	it('renders no project affordance when the feature gate is off', () => {
		me.set({ username: 'op', role: 'operator', projects_enabled: false });
		sessions.set([sess('s-project', 'prj1')]);
		projects.set([proj()]);
		renderPanel();

		expect(screen.queryByText('project · terminu')).toBeNull();
		expect(screen.queryByText('projects')).toBeNull();
		// The session itself remains an ordinary session row — association
		// metadata must not hide it, only the project chrome disappears.
		expect(screen.getByText('s-project')).toBeTruthy();
	});

	it('does not resurrect the projects view from a stale persisted leftView when gated off', () => {
		me.set({ username: 'op', role: 'operator', projects_enabled: false });
		leftView.set('projects');
		sessions.set([sess('s-project', 'prj1')]);
		renderPanel();

		expect(screen.queryByText('+ bootstrap')).toBeNull();
	});

	it('keeps waiting associated sessions inside the project group rather than ownership chrome', () => {
		sessions.set([sess('s-project', 'prj1')]);
		projects.set([proj()]);
		agentStates.set({ 's-project': { state: 'waiting-for-input', confidence: 'high', since: '2026-01-01T00:00:00Z' } });
		renderPanel();

		expect(screen.getByText('project · terminu')).toBeTruthy();
		expect(screen.getByText('1 needs')).toBeTruthy();
		expect(screen.queryByText(/lock/)).toBeNull();
		expect(screen.queryByText(/owner/)).toBeNull();
	});
});
