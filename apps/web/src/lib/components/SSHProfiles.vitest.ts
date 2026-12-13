// Ref: .teos/sections/08-infrastructure-view.md — profile connectivity is
// rendered from the REST snapshot plus ssh.connection deltas, never hidden
// in transient connect-test text.
import { render, screen } from '@testing-library/svelte';
import { beforeEach, describe, expect, it } from 'vitest';
import SSHProfiles from './SSHProfiles.svelte';
import { sshProfiles } from '../stores';
import type { SSHProfile } from '../api';

const profile: SSHProfile = {
	id: 7,
	name: 'ops',
	host: 'ops.example.com',
	port: 22,
	user: 'deploy',
	auth_kind: 'agent',
	conn_state: 'failed',
	conn_reason: 'host_key_changed',
	created_at: '2026-01-01T00:00:00Z',
	updated_at: '2026-01-01T00:00:00Z'
};

beforeEach(() => {
	sshProfiles.set([]);
});

describe('SSHProfiles connectivity rendering', () => {
	it('renders the transport state and failure reason from the profile snapshot', () => {
		sshProfiles.set([{ ...profile }]);
		render(SSHProfiles);
		const chip = screen.getByText('transport: failed');
		expect(chip).toBeTruthy();
		expect(chip.getAttribute('title')).toBe('host_key_changed');
	});

	it('falls back honestly to disconnected when the wire shape has no state yet', () => {
		const withoutState = { ...profile, conn_state: undefined, conn_reason: undefined };
		sshProfiles.set([withoutState]);
		render(SSHProfiles);
		const chip = screen.getByText('transport: disconnected');
		expect(chip).toBeTruthy();
		expect(chip.getAttribute('title')).toBe('disconnected');
	});
});
