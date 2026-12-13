// Ref: .teos/conventions/websocket-message-catalog.md — ssh.connection is
// a live delta over the REST profile snapshot, not a polling replacement.
import { beforeEach, describe, expect, it } from 'vitest';
import { get } from 'svelte/store';
import { applySSHConnectionEvent, sshProfiles } from './stores';
import type { SSHProfile } from './api';

const base: SSHProfile = {
	id: 7,
	name: 'ops',
	host: 'ops.example.com',
	port: 22,
	user: 'deploy',
	auth_kind: 'agent',
	conn_state: 'disconnected',
	conn_reason: '',
	created_at: '2026-01-01T00:00:00Z',
	updated_at: '2026-01-01T00:00:00Z'
};

beforeEach(() => {
	sshProfiles.set([{ ...base }]);
});

describe('ssh.connection application', () => {
	it('merges wire deltas into the matching profile snapshot', () => {
		applySSHConnectionEvent('7', 'connecting');
		expect(get(sshProfiles)[0].conn_state).toBe('connecting');
		applySSHConnectionEvent('7', 'failed', 'host_key_unknown');
		const row = get(sshProfiles)[0];
		expect(row.conn_state).toBe('failed');
		expect(row.conn_reason).toBe('host_key_unknown');
		applySSHConnectionEvent('7', 'connected', '');
		expect(get(sshProfiles)[0].conn_reason).toBe('');
	});

	it('ignores malformed or unknown profile ids without inventing rows', () => {
		applySSHConnectionEvent('not-a-number', 'connected');
		applySSHConnectionEvent('', 'connected');
		applySSHConnectionEvent(0, 'connected');
		applySSHConnectionEvent('99', 'connected');
		const rows = get(sshProfiles);
		expect(rows).toHaveLength(1);
		expect(rows[0].conn_state).toBe('disconnected');
	});

	it('ignores states outside the catalogued connection registry', () => {
		applySSHConnectionEvent('7', 'half-open');
		expect(get(sshProfiles)[0].conn_state).toBe('disconnected');
	});
});
