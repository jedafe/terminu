// Ref: .teos/sections/07-file-manager.md — browser-level regression for
// the binary-editing corruption shape: invalid UTF-8 and NUL-bearing
// files must never reach a textarea, because decoding non-fatally and
// re-saving rewrites bytes the user never typed.
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import FilesPanel from './FilesPanel.svelte';

const instances = { instances: [{ id: 'local', kind: 'local', label: 'local' }] };
const emptyEntries = { entries: [] };
const emptyList = { bookmarks: [] };
const emptyTransfers = { transfers: [] };

// fetchRouter answers the exact wire shapes the panel consumes. Binary
// and text read payloads are controlled per-test through the readBytes
// slot — the entries listing always offers one file to click.
function installFetch(readBytes: Uint8Array) {
	return vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
		const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
		// The API envelope is {data: ...} — req() unwraps it, so the mock
		// must wrap honestly or the panel sees empty truth.
		const json = (body: unknown) =>
			new Response(JSON.stringify({ data: body }), { status: 200, headers: { 'content-type': 'application/json' } });
		if (url.includes('/api/files/instances/local/read')) {
			return new Response(readBytes.slice().buffer, {
				status: 200,
				headers: { 'content-type': 'application/octet-stream' }
			});
		}
		if (url.includes('/api/files/instances/local/list')) {
			return json({
				entries: [{ name: 'payload.bin', kind: 'file', size: readBytes.length, mod_time: '', target: '' }]
			});
		}
		if (url.endsWith('/api/files/instances')) return json(instances);
		if (url.includes('/api/files/bookmarks')) return json(emptyList);
		if (url.includes('/api/files/transfers')) return json(emptyTransfers);
		return json(emptyEntries);
	});
}

async function openFirstFile() {
	await waitFor(() => screen.getByText('payload.bin'));
	const btn = screen.getByText('payload.bin');
	await fireEvent.click(btn);
	await waitFor(() => screen.getByText('close'));
}

beforeEach(() => {
	vi.restoreAllMocks();
});

// Reselect-and-resume regression: the review pinned that a dropped upload
// offered no continuation path at all. The flow under test is the whole
// honest shape — live row, reselect validation, then continuation at the
// server cursor with never a re-sent committed byte.
describe('FilesPanel upload reselect-resume', () => {
	function installResumeFetch(row: unknown, puts: { off: number; size: number }[]) {
		return vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
			const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
			const json = (body: unknown) =>
				new Response(JSON.stringify({ data: body }), { status: 200, headers: { 'content-type': 'application/json' } });
			if (url.includes('/chunk') && init?.method === 'PUT') {
				const off = Number((init.headers as Record<string, string>)['X-Chunk-Offset']);
				const body = init.body as Blob;
				puts.push({ off, size: body.size });
				return json({});
			}
			if (url.includes('/api/files/transfers')) return json({ transfers: [row] });
			if (url.includes('/api/files/instances/local/list')) return json({ entries: [] });
			if (url.endsWith('/api/files/instances')) return json(instances);
			if (url.includes('/api/files/bookmarks')) return json(emptyList);
			return json({});
		});
	}

	it('reselect validates and resumes at the server cursor — never re-sends committed bytes', async () => {
		const row = {
			id: 't1',
			instance: 'local',
			direction: 'upload',
			path: '/payload.bin',
			state: 'active',
			completed_bytes: 512,
			total_bytes: 1024,
			generation: 1
		};
		const puts: { off: number; size: number }[] = [];
		installResumeFetch(row, puts);
		render(FilesPanel);

		// The dropped-row affordance: reselect, because client byte truth
		// died with the page that started the upload.
		const reselectBtn = await waitFor(() => screen.getByText('reselect'));
		await fireEvent.click(reselectBtn);

		// Pick the same file through the hidden reselect input — the
		// second file input in the panel (first is the fresh-upload one).
		const inputs = document.querySelectorAll('input[type=file]');
		expect(inputs.length).toBe(2);
		const file = new File([new Uint8Array(1024).fill(65)], 'payload.bin');
		await fireEvent.change(inputs[1], { target: { files: [file] } });

		// Resume must continue at exactly the server cursor: one chunk at
		// offset 512 carrying the remaining 512 bytes — never a re-send.
		await waitFor(() => expect(puts.length).toBe(1));
		expect(puts[0].off).toBe(512);
		expect(puts[0].size).toBe(512);
	});

	it('reselect rejects a size-mismatched file before any byte moves', async () => {
		const row = {
			id: 't1',
			instance: 'local',
			direction: 'upload',
			path: '/payload.bin',
			state: 'active',
			completed_bytes: 512,
			total_bytes: 1024,
			generation: 1
		};
		const puts: { off: number; size: number }[] = [];
		installResumeFetch(row, puts);
		render(FilesPanel);
		const reselectBtn = await waitFor(() => screen.getByText('reselect'));
		await fireEvent.click(reselectBtn);
		const inputs = document.querySelectorAll('input[type=file]');
		const wrongSize = new File([new Uint8Array(999).fill(65)], 'payload.bin');
		await fireEvent.change(inputs[1], { target: { files: [wrongSize] } });
		await waitFor(() => screen.getByText(/reselect mismatch/));
		expect(puts.length).toBe(0);
	});

	it('reselect rejects a name-mismatched file before any byte moves', async () => {
		const row = {
			id: 't1',
			instance: 'local',
			direction: 'upload',
			path: '/payload.bin',
			state: 'active',
			completed_bytes: 512,
			total_bytes: 1024,
			generation: 1
		};
		const puts: { off: number; size: number }[] = [];
		installResumeFetch(row, puts);
		render(FilesPanel);
		const reselectBtn = await waitFor(() => screen.getByText('reselect'));
		await fireEvent.click(reselectBtn);
		const inputs = document.querySelectorAll('input[type=file]');
		const wrongName = new File([new Uint8Array(1024).fill(65)], 'other.bin');
		await fireEvent.change(inputs[1], { target: { files: [wrongName] } });
		await waitFor(() => screen.getByText(/reselect mismatch/));
		expect(puts.length).toBe(0);
	});
});

describe('FilesPanel binary editing protection', () => {
	it('invalid UTF-8 never reaches a textarea — the review byte shape', async () => {
		// [65, 255, 66]: non-fatal decoding produces U+FFFD, and saving
		// re-encodes to [65,239,191,189,66] — silent byte rewriting. The
		// overlay must be the download-only shape instead.
		installFetch(new Uint8Array([65, 255, 66]));
		render(FilesPanel);
		await openFirstFile();
		expect(document.querySelector('textarea')).toBeNull();
		expect(screen.getByText(/download\/upload only/)).toBeTruthy();
	});

	it('NUL-bearing files never reach a textarea', async () => {
		const bytes = new Uint8Array([104, 101, 108, 108, 111, 0, 119]);
		installFetch(bytes);
		render(FilesPanel);
		await openFirstFile();
		expect(document.querySelector('textarea')).toBeNull();
	});

	it('plain UTF-8 text still opens the editor', async () => {
		installFetch(new TextEncoder().encode('hello world\n'));
		render(FilesPanel);
		await openFirstFile();
		expect(document.querySelector('textarea')).not.toBeNull();
	});
});
