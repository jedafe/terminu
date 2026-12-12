// Ref: .teos/sections/08-infrastructure-view.md — the trust gate surfacing.
// trustDecisionOf is the single narrowing point every spawn/launch/connect
// path funnels through — its exactness is the security surface: a mistyped
// or missing field must refuse the prompt, never half-open it.
import { describe, it, expect } from 'vitest';
import { ApiError, trustDecisionOf } from './api';

const goodDetail = {
	key_type: 'ssh-ed25519',
	fingerprint: 'SHA256:abc123',
	key: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE x',
	host_port: 'ops.example.com:22'
};

describe('trustDecisionOf', () => {
	it('narrows host_key_unknown with full material', () => {
		const e = new ApiError('host_key_unknown', 409, 'unknown key', goodDetail);
		const td = trustDecisionOf(e);
		expect(td).not.toBeNull();
		expect(td!.changed).toBe(false);
		expect(td!.detail.fingerprint).toBe('SHA256:abc123');
	});

	it('marks host_key_changed as changed and keeps the stored fingerprint', () => {
		const e = new ApiError('host_key_changed', 409, 'changed', {
			...goodDetail,
			stored_fingerprint: 'SHA256:old999'
		});
		const td = trustDecisionOf(e);
		expect(td!.changed).toBe(true);
		expect(td!.detail.stored_fingerprint).toBe('SHA256:old999');
	});

	it('refuses other error codes entirely', () => {
		expect(trustDecisionOf(new ApiError('ssh_auth_failed', 502, 'no', goodDetail))).toBeNull();
		expect(trustDecisionOf(new ApiError('internal', 500, 'no'))).toBeNull();
		expect(trustDecisionOf(new Error('plain'))).toBeNull();
		expect(trustDecisionOf('string')).toBeNull();
	});

	it('refuses trust codes with missing material — a half-open prompt is worse than none', () => {
		expect(trustDecisionOf(new ApiError('host_key_unknown', 409, 'x'))).toBeNull();
		expect(
			trustDecisionOf(new ApiError('host_key_unknown', 409, 'x', { key_type: 'ssh-ed25519' }))
		).toBeNull();
		expect(
			trustDecisionOf(
				new ApiError('host_key_unknown', 409, 'x', { fingerprint: 42, key: 'k' })
			)
		).toBeNull();
	});
});
