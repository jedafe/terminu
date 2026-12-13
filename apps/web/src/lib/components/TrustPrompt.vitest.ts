// Ref: .teos/sections/08-infrastructure-view.md — the TOFU decision surface.
// The modal is the only path a host key enters the store through the UI:
// its accept must send the full verification claim (key + fingerprint +
// key_type + endpoint host_port — partial claims are server-rejected by
// design), and the retry must fire only after acceptance, never on decline.
import { fireEvent, render, screen } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';
import TrustPrompt from './TrustPrompt.svelte';
import { trustPrompt } from '../stores';

let fetchMock: ReturnType<typeof vi.fn>;

function jsonResponse(data: unknown = {}) {
	return { ok: true, status: 200, json: async () => ({ data }) } as Response;
}

const detail = {
	key_type: 'ssh-ed25519',
	fingerprint: 'SHA256:presented111',
	stored_fingerprint: 'SHA256:recorded999',
	key: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEtest',
	host_port: 'ops.example.com:22'
};

beforeEach(() => {
	fetchMock = vi.fn().mockResolvedValue(jsonResponse({ trusted: true }));
	vi.stubGlobal('fetch', fetchMock);
	trustPrompt.set(null);
});

describe('TrustPrompt', () => {
	it('renders nothing when no decision is pending', () => {
		const { container } = render(TrustPrompt);
		expect(container.querySelector('.tmodal')).toBeNull();
	});

	it('changed-key rendering shows both fingerprints with the loud warning', async () => {
		trustPrompt.set({ profileId: 7, changed: true, detail });
		render(TrustPrompt);
		expect(screen.getByText(/host key CHANGED/i)).toBeTruthy();
		expect(screen.getByText('SHA256:presented111')).toBeTruthy();
		expect(screen.getByText('SHA256:recorded999')).toBeTruthy();
	});

	it('unknown-key rendering is the first-trust conversation', () => {
		trustPrompt.set({ profileId: 7, changed: false, detail });
		render(TrustPrompt);
		expect(screen.getByText(/trust this host/i)).toBeTruthy();
		expect(screen.queryByText('SHA256:recorded999')).toBeNull();
	});

	it('accept posts the full claim then fires the retry', async () => {
		const retry = vi.fn();
		trustPrompt.set({ profileId: 7, changed: false, detail, retry });
		render(TrustPrompt);
		await fireEvent.click(screen.getByText(/trust & retry/i));
		await vi.waitFor(() => expect(retry).toHaveBeenCalled());
		const [url, init] = fetchMock.mock.calls[0];
		expect(url).toBe('/api/ssh/profiles/7/trust');
		const body = JSON.parse(init.body as string);
		expect(body).toEqual({
			key: detail.key,
			fingerprint: detail.fingerprint,
			key_type: detail.key_type,
			host_port: detail.host_port
		});
		expect(get(trustPrompt)).toBeNull();
	});

	it('decline records nothing and never retries', async () => {
		const retry = vi.fn();
		trustPrompt.set({ profileId: 7, changed: false, detail, retry });
		render(TrustPrompt);
		await fireEvent.click(screen.getByText('cancel'));
		expect(fetchMock).not.toHaveBeenCalled();
		expect(retry).not.toHaveBeenCalled();
		expect(get(trustPrompt)).toBeNull();
	});

	it('a failed trust keeps the prompt open with the error visible', async () => {
		fetchMock.mockResolvedValue({
			ok: false,
			status: 400,
			json: async () => ({ error: { code: 'bad_request', message: 'fingerprint mismatch' } })
		} as Response);
		const retry = vi.fn();
		trustPrompt.set({ profileId: 7, changed: false, detail, retry });
		render(TrustPrompt);
		await fireEvent.click(screen.getByText(/trust & retry/i));
		await vi.waitFor(() => expect(screen.getByText('fingerprint mismatch')).toBeTruthy());
		expect(retry).not.toHaveBeenCalled();
		expect(get(trustPrompt)).not.toBeNull();
	});
});
