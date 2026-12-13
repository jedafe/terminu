<!-- Ref: .teos/sections/08-infrastructure-view.md — SSH profile management.
     The panel manages; it never spawns. Secret material is write-only:
     the form collects it for storage but never reads it back — presence
     booleans are all the server ever returns, and the edit form says so
     honestly. Deletion offers secret collection explicitly; nothing is
     silently dropped. -->
<script lang="ts">
	import { api, ApiError, trustDecisionOf, type SSHProfile } from '$lib/api';
	import { refreshSSHProfiles, sshProfiles, trustPrompt } from '$lib/stores';

	let err = $state('');
	let connState = $state<Record<number, string>>({});

	// ---- create/edit form state ----
	let editId = $state(0);
	let fName = $state(''),
		fHost = $state(''),
		fPort = $state('22'),
		fUser = $state(''),
		fKind = $state<'agent' | 'key' | 'password'>('agent'),
		fKey = $state(''),
		fPassword = $state(''),
		fShell = $state('');

	const valid = $derived(
		fName.trim() !== '' &&
			fHost.trim() !== '' &&
			fUser.trim() !== '' &&
			(fKind === 'agent' ||
				editId !== 0 || // edit: absent material means untouched
				(fKind === 'key' ? fKey.trim() !== '' : fPassword !== ''))
	);

	function resetForm() {
		editId = 0;
		fName = fHost = fUser = fKey = fPassword = fShell = '';
		fPort = '22';
		fKind = 'agent';
	}

	function editProfile(p: SSHProfile) {
		editId = p.id;
		fName = p.name;
		fHost = p.host;
		fPort = String(p.port);
		fUser = p.user;
		fKind = p.auth_kind;
		fShell = p.shell ?? '';
		// Secret fields stay empty deliberately: the server never returns
		// material, so the form cannot prefill it — empty means untouched.
		fKey = '';
		fPassword = '';
	}

	async function save() {
		err = '';
		notice = '';
		const port = parseInt(fPort, 10) || 22;
		const body: Record<string, unknown> = {
			name: fName.trim(),
			host: fHost.trim(),
			user: fUser.trim(),
			port,
			auth_kind: fKind
		};
		if (fShell.trim()) body.shell = fShell.trim();
		// Material is sent only when the operator typed it — an empty
		// field is absence (untouched), never an overwrite with empty.
		if (fKind === 'key' && fKey.trim()) body.key = fKey;
		if (fKind === 'password' && fPassword) body.password = fPassword;
		try {
			if (editId) await api.updateSSHProfile(editId, body);
			else await api.createSSHProfile(body as never);
			resetForm();
			await refreshSSHProfiles();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'save failed';
			notice = '';
		}
	}

	// Two-step delete: the first click arms the row, the second confirms.
	// The secret-drop choice is explicit per §08 — never a silent default.
	let arming = $state(0);
	let dropSecrets = $state(false);
	let notice = $state('');
	async function del(p: SSHProfile) {
		err = '';
		notice = '';
		try {
			const askedDrop = dropSecrets;
			const r = await api.deleteSSHProfile(p.id, dropSecrets);
			arming = 0;
			dropSecrets = false;
			if (editId === p.id) resetForm();
			// The response's secrets_dropped is the truth the operator
			// needs most when it differs from what they asked for: a
			// shared secret survives, and believing it gone is false
			// confidence. A profile with no stored secret must not read
			// as "kept because shared" — that answer is for a secret
			// that exists.
			if (askedDrop) {
				notice = !p.secret_ref
					? 'profile deleted — no stored secret to drop'
					: r.secrets_dropped
						? 'profile deleted — stored secret deleted too'
						: 'profile deleted — secret kept: still shared with another profile';
			}
			await refreshSSHProfiles();
		} catch (e) {
			err = e instanceof ApiError ? e.message : 'delete failed';
		}
	}

	// Connect-test — the same typed errors as spawn. A trust 409 opens
	// the global prompt with the retest as the retry operation.
	async function testConn(p: SSHProfile) {
		err = '';
		notice = '';
		connState = { ...connState, [p.id]: '…' };
		try {
			const r = await api.connectSSHProfile(p.id);
			connState = { ...connState, [p.id]: r.state };
			sshProfiles.update((rows) =>
				rows.map((row) => (row.id === p.id ? { ...row, conn_state: r.state, conn_reason: r.reason } : row))
			);
		} catch (e) {
			const td = trustDecisionOf(e);
			if (td) {
				connState = { ...connState, [p.id]: '' };
				trustPrompt.set({
					profileId: p.id,
					changed: td.changed,
					detail: td.detail,
					retry: () => testConn(p)
				});
				return;
			}
			connState = { ...connState, [p.id]: '' };
			err = e instanceof ApiError ? e.message : 'connect failed';
			notice = '';
		}
	}
</script>

<div class="pform">
	<input class="mt" placeholder="profile name" bind:value={fName} />
	<input class="mt" placeholder="host — e.g. ops.example.com" autocapitalize="off" autocorrect="off" spellcheck="false" bind:value={fHost} />
	<div class="frow">
		<input class="mt port" placeholder="port" bind:value={fPort} />
		<input class="mt" placeholder="user" autocapitalize="off" bind:value={fUser} />
	</div>
	<select class="mt" bind:value={fKind}>
		<option value="agent">ssh agent</option>
		<option value="key">private key</option>
		<option value="password">password</option>
	</select>
	{#if fKind === 'key'}
		<textarea
			class="mt secret"
			rows="4"
			placeholder={editId ? 'private key PEM — empty keeps the stored key' : 'private key PEM (unencrypted)'}
			autocapitalize="off"
			autocorrect="off"
			spellcheck="false"
			bind:value={fKey}
		></textarea>
	{:else if fKind === 'password'}
		<input
			class="mt"
			type="password"
			placeholder={editId ? 'password — empty keeps the stored one' : 'password'}
			bind:value={fPassword}
		/>
	{/if}
	<input class="mt" placeholder="remote shell (optional — e.g. /bin/bash)" autocapitalize="off" bind:value={fShell} />
	{#if err}<div class="merr">{err}</div>{/if}
	{#if notice}<div class="mnote">{notice}</div>{/if}
	<div class="mcta">
		<button class="msave" disabled={!valid} onclick={() => void save()}>
			{editId ? 'update' : 'save'}
		</button>
		{#if editId}<button class="mcx" onclick={resetForm}>cancel edit</button>{/if}
	</div>
</div>

{#each $sshProfiles as p (p.id)}
	<div class="mrow">
		<div class="srow">
			<span class="sname">{p.name}</span>
			<span class="smarg">
				{p.user}@{p.host}:{p.port} · {p.auth_kind}{p.shell ? ` · ${p.shell}` : ''}
			</span>
			<span
				class={`smarg connst ${p.conn_state || 'disconnected'}`}
				title={p.conn_reason || p.conn_state || 'disconnected'}
			>
				transport: {p.conn_state || 'disconnected'}
			</span>
		</div>
		<button class="cx sm" title="connect test" onclick={() => void testConn(p)}>
			{connState[p.id] || '⌁'}
		</button>
		<button class="cx sm" title="edit" onclick={() => editProfile(p)}>✎</button>
		{#if arming === p.id}
			<button class="cx sm danger" title="confirm delete" onclick={() => void del(p)}>sure?</button>
		{:else}
			<button class="cx sm" title="delete" onclick={() => (arming = p.id)}>✕</button>
		{/if}
	</div>
	{#if arming === p.id && (p.has_key || p.has_password)}
		<label class="dropopt">
			<input type="checkbox" bind:checked={dropSecrets} />
			also delete the stored secret (kept if shared with another profile)
		</label>
	{/if}
{/each}
{#if $sshProfiles.length === 0}
	<div class="sempty">no ssh targets yet — remote hosts you save here become spawn targets</div>
{/if}

<style>
	/* Panel-shared form chrome — the exact rules LeftPanel scopes to
	   itself; Svelte scoping means each component carries its own copy. */
	.mnote {
		color: #7ee2a8;
		font-size: 11px;
		padding: 4px 2px;
	}
	.mt {
		background: #0d1117;
		border: 1px solid #22304a;
		border-radius: 7px;
		color: #d7e1f0;
		font: 12px ui-monospace, monospace;
		padding: 8px 10px;
		outline: none;
		min-height: 36px;
	}
	.mrow {
		display: flex;
		align-items: stretch;
	}
	.mrow .cx {
		flex: 1;
		min-width: 0;
	}
	.pform {
		padding: 4px 14px 10px;
		display: flex;
		flex-direction: column;
		gap: 6px;
		border-bottom: 1px solid #141b26;
	}
	.msave {
		min-height: 38px;
		padding: 0 16px;
		border: 1px solid #1d3550;
		border-radius: 8px;
		background: #0e1a26;
		color: #4cc9f0;
		font: 12px ui-monospace, monospace;
	}
	.mcx {
		min-height: 38px;
		padding: 0 12px;
		border: 0;
		background: transparent;
		color: #6b7f9e;
		font: 12px ui-monospace, monospace;
	}
	.mcta {
		display: flex;
		gap: 6px;
		justify-content: flex-end;
	}
	.merr {
		font: 11px ui-monospace, monospace;
		color: #ff8080;
		padding: 0 2px;
	}
	.cx {
		display: block;
		width: 100%;
		min-height: 40px;
		padding: 8px 14px;
		border: none;
		border-radius: 7px;
		background: none;
		color: #d7e1f0;
		font: 14px ui-monospace, monospace;
		text-align: left;
	}
	.cx.sm {
		flex: 0 0 auto;
		width: 44px;
	}
	.frow {
		display: flex;
		gap: 6px;
	}
	.frow .port {
		width: 72px;
		flex: none;
	}
	.frow .mt:not(.port) {
		flex: 1;
	}
	.secret {
		font-family: monospace;
		font-size: 11px;
		resize: vertical;
	}
	.srow {
		flex: 1;
		display: flex;
		flex-direction: column;
		min-width: 0;
		padding: 4px 0;
	}
	.sname {
		font-size: 13px;
	}
	.smarg {
		font-size: 11px;
		opacity: 0.55;
		white-space: nowrap;
		overflow: hidden;
		text-overflow: ellipsis;
	}
	.connst.connected {
		color: #7ee2a8;
		opacity: 0.8;
	}
	.connst.connecting {
		color: #4cc9f0;
		opacity: 0.8;
	}
	.connst.failed {
		color: var(--danger, #e5534b);
		opacity: 0.85;
	}
	.danger {
		color: var(--danger, #e5534b);
	}
	.dropopt {
		display: flex;
		gap: 6px;
		align-items: center;
		font-size: 12px;
		padding: 4px 8px 8px;
		opacity: 0.85;
	}
	.sempty {
		padding: 12px 8px;
		font-size: 12px;
		opacity: 0.55;
	}
</style>
