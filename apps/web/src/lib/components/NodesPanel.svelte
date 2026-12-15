<!-- Ref: .teos/sections/15-remote-node-daemon.md — node management UI.
     Every mutation is brokered server-side; this panel renders intent and
     outcome honestly. Assisted operations are asynchronous — the op_id is
     proof of durable acceptance, never of remote application; the
     operations list is how browsers recover that truth across reloads.
     Destructive actions render their exact consequence before the second
     click — a refusal is honest, never a clickable-through warning. -->
<script lang="ts">
	import {
		api,
		ApiError,
		type NodeView,
		type EnrollmentView,
		type NodeOperation,
		type SSHProfile
	} from '$lib/api';
	import { nodes, nodeOperations, refreshNodes, refreshNodeOperations, sshProfiles, leftView } from '$lib/stores';
	import { onMount, onDestroy } from 'svelte';

	let err = $state('');
	let notice = $state('');

	// polling — operations are asynchronous; the list is the recovery surface
	let timer: ReturnType<typeof setInterval> | undefined;
	onMount(() => {
		void refreshNodes();
		void refreshNodeOperations();
		void loadEnrollments();
		timer = setInterval(() => {
			void refreshNodes();
			void refreshNodeOperations();
		}, 5000);
	});
	onDestroy(() => {
		if (timer) clearInterval(timer);
	});

	// ---- enrollment creation ----
	let ttl = $state('3600');
	let tlsMode = $state('webpki');
	let tlsPin = $state('');
	let tlsCAPEM = $state('');
	let bundle = $state('');
	let enrollmentErr = $state('');
	let enrollments = $state<EnrollmentView[]>([]);

	async function loadEnrollments() {
		try {
			const res = await api.enrollments();
			enrollments = res.enrollments;
		} catch {
			// enrollment list failure degrades silently — the create flow
			// still reports its own errors directly
		}
	}

	async function createEnrollment() {
		enrollmentErr = '';
		bundle = '';
		const ttlN = parseInt(ttl, 10);
		if (!Number.isFinite(ttlN) || ttlN < 60 || ttlN > 86400) {
			enrollmentErr = 'ttl must be a number of seconds between 60 and 86400';
			return;
		}
		if (tlsMode === 'pin' && !/^[0-9a-f]{64}$/.test(tlsPin.trim())) {
			enrollmentErr = 'pin mode requires the spki sha-256 as exactly 64 lowercase hex characters — never silently downgraded';
			return;
		}
		if (tlsMode === 'ca' && !tlsCAPEM.trim()) {
			enrollmentErr = 'ca mode requires the PEM of your private CA — never silently downgraded';
			return;
		}
		const tls =
			tlsMode === 'pin'
				? { mode: 'pin', spki_sha256: tlsPin.trim() }
				: tlsMode === 'ca'
					? { mode: 'ca', ca_pem: tlsCAPEM.trim() }
					: { mode: 'webpki' };
		try {
			const res = await api.createEnrollment(ttlN, tls);
			// the bundle is returned exactly once — render it now or never
			bundle = res.bundle;
			await loadEnrollments();
		} catch (e) {
			enrollmentErr = e instanceof ApiError ? `${e.message} (${e.code})` : 'enrollment creation failed';
		}
	}

	async function revokeEnrollment(id: number) {
		enrollmentErr = '';
		try {
			await api.revokeEnrollment(id);
			await loadEnrollments();
		} catch (e) {
			enrollmentErr = e instanceof ApiError ? e.message : 'revoke failed';
		}
	}

	let copied = $state(false);
	async function copyBundle() {
		try {
			await navigator.clipboard.writeText(bundle);
			copied = true;
			setTimeout(() => (copied = false), 2000);
		} catch {
			// clipboard denial is environmental — the text remains selectable
		}
	}

	// ---- bootstrap ----
	let bootProfile = $state(0);
	let bootErr = $state('');
	let bootOp = $state('');
	async function bootstrap() {
		bootErr = '';
		bootOp = '';
		if (!bootProfile) {
			bootErr = 'choose an ssh profile';
			return;
		}
		try {
			const res = await api.bootstrapNode({ ssh_profile_id: bootProfile });
			// queued — never remote application; the operations list is truth
			bootOp = res.op_id;
			await refreshNodeOperations();
		} catch (e) {
			bootErr = e instanceof ApiError ? `${e.message} (${e.code})` : 'bootstrap failed';
		}
	}

	// ---- node actions ----
	let actionErr = $state<Record<string, string>>({});
	let expanded = $state<Record<string, boolean>>({});

	function setErr(id: string, msg: string) {
		actionErr = { ...actionErr, [id]: msg };
	}

	async function rotate(n: NodeView) {
		setErr(n.id, '');
		try {
			await api.rotateNodeKey(n.id);
			notice = `rotation initiated for ${n.display_name} — completion is proven only by the re-authenticated channel`;
			await refreshNodes();
		} catch (e) {
			setErr(n.id, e instanceof ApiError ? e.message : 'rotation failed');
		}
	}

	// rename follows the codebase's inline-input discipline — never the
	// browser prompt() alien
	let renameFor = $state('');
	let renameVal = $state('');
	function startRename(n: NodeView) {
		renameFor = n.id;
		renameVal = n.display_name;
	}
	async function saveRename(n: NodeView) {
		setErr(n.id, '');
		try {
			await api.renameNode(n.id, renameVal.trim());
			renameFor = '';
			await refreshNodes();
		} catch (e) {
			setErr(n.id, e instanceof ApiError ? e.message : 'rename failed');
		}
	}

	// two-step destructive confirmations — the first click arms and renders
	// the exact consequence; the second executes. Never a vague "are you sure".
	let arming = $state<{ node: string; action: string } | null>(null);

	function arm(node: string, action: string) {
		arming = { node, action };
	}
	function disarm() {
		arming = null;
	}
	function armed(node: string, action: string) {
		return arming?.node === node && arming?.action === action;
	}

	async function revoke(n: NodeView) {
		setErr(n.id, '');
		try {
			await api.revokeNode(n.id);
			arming = null;
			notice = `${n.display_name} revoked — central trust is retired; remote processes and files are untouched`;
			await refreshNodes();
		} catch (e) {
			setErr(n.id, e instanceof ApiError ? e.message : 'revoke failed');
		}
	}

	async function forget(n: NodeView) {
		setErr(n.id, '');
		try {
			await api.forgetNode(n.id);
			arming = null;
			await refreshNodes();
		} catch (e) {
			setErr(n.id, e instanceof ApiError ? `${e.message} (${e.code})` : 'forget failed');
		}
	}

	// ---- upgrade / uninstall flows ----
	let upgradeFor = $state('');
	let upProfile = $state(0);
	let upVersion = $state('');
	let upAllowIncompatible = $state(false);

	async function doUpgrade(n: NodeView) {
		setErr(n.id, '');
		if (!upProfile) {
			setErr(n.id, 'choose an ssh profile');
			return;
		}
		try {
			await api.upgradeNode(n.id, {
				ssh_profile_id: upProfile,
				artifact_version: upVersion.trim() || undefined,
				allow_unmanaged_incompatible: upAllowIncompatible
			});
			upgradeFor = '';
			notice = `upgrade queued for ${n.display_name} — the operations list carries the truth`;
			await refreshNodeOperations();
		} catch (e) {
			setErr(n.id, e instanceof ApiError ? `${e.message} (${e.code})` : 'upgrade failed');
		}
	}

	let uninstallFor = $state('');
	let unProfile = $state(0);
	let unMode = $state<'disable' | 'purge'>('disable');
	let unTerminate = $state(false);

	async function doUninstall(n: NodeView) {
		setErr(n.id, '');
		if (!unProfile) {
			setErr(n.id, 'choose an ssh profile');
			return;
		}
		try {
			await api.uninstallNode(n.id, {
				ssh_profile_id: unProfile,
				mode: unMode,
				terminate_sessions: unTerminate
			});
			uninstallFor = '';
			notice = `uninstall (${unMode}) queued for ${n.display_name} — the operations list carries the truth`;
			await refreshNodeOperations();
		} catch (e) {
			setErr(n.id, e instanceof ApiError ? `${e.message} (${e.code})` : 'uninstall failed');
		}
	}

	// ---- rendering helpers ----
	function reachLabel(r: string): string {
		return (
			{
				online: 'online',
				offline: 'offline',
				unknown: 'unknown',
				revoked: 'revoked'
			}[r] ?? r
		);
	}

	function installModeLabel(m?: string): string {
		return (
			{
				systemd_persistent: 'systemd · persistent',
				systemd_session_bound: 'systemd · session-bound',
				manual: 'manual'
			}[m ?? ''] ?? (m || '')
		);
	}

	function opLabel(op: NodeOperation): string {
		const target = op.endpoint ? `${op.endpoint.user}@${op.endpoint.host}` : (op.node_id ?? '');
		return `${op.kind} ${target}`;
	}

	const activeOps = $derived($nodeOperations.filter((o) => o.state === 'queued' || o.state === 'running'));
	const recentOps = $derived(
		$nodeOperations.filter((o) => o.state !== 'queued' && o.state !== 'running').slice(0, 8)
	);
</script>

<div class="nodeswrap">
	{#if err}<div class="errline">{err}</div>{/if}
	{#if notice}<div class="noticeline">{notice}</div>{/if}

	<!-- enroll section: manual bundle once + ssh-assisted bootstrap -->
	<div class="sect">
		<div class="secthead">enroll a node</div>
		<div class="enrollrow">
			<input class="mt sm" type="text" bind:value={ttl} title="bundle ttl seconds" placeholder="ttl s" />
			<select class="mt sm" bind:value={tlsMode} title="tls verification mode for the enrolling node">
				<option value="webpki">public ca</option>
				<option value="pin">cert pin</option>
				<option value="ca">private ca</option>
			</select>
			<button class="cx" onclick={createEnrollment}>create manual bundle</button>
		</div>
		{#if tlsMode === 'pin'}
			<div class="enrollrow">
				<input class="mt" type="text" bind:value={tlsPin} placeholder="spki sha-256 pin — 64 lowercase hex characters" />
			</div>
		{:else if tlsMode === 'ca'}
			<div class="enrollrow">
				<input class="mt" type="text" bind:value={tlsCAPEM} placeholder="PEM of the private CA signing this server's certificate" />
			</div>
		{/if}
		{#if enrollmentErr}<div class="errline">{enrollmentErr}</div>{/if}
		{#if bundle}
			<div class="bundlebox">
				<div class="bundlenote">
					this bundle is shown exactly once — it is never retrievable again. paste it on the node:
				</div>
				<code class="bundlecmd">terminu-node enroll '{bundle}'</code>
				<button class="cx sm" onclick={copyBundle}>{copied ? 'copied' : 'copy'}</button>
			</div>
		{/if}
		{#if enrollments.length}
			<div class="enrollist">
				{#each enrollments as en (en.id)}
					<div class="enrolline">
						<span class="enrstate">
							{en.revoked_at ? 'revoked' : en.consumed_at ? 'consumed' : 'pending'}
						</span>
						<span class="enrmeta">
							{en.consumed_at ? `node ${en.candidate_node_id ?? ''}` : `expires ${new Date(en.expires_at).toLocaleString()}`}
						</span>
						{#if !en.revoked_at && !en.consumed_at}
							<button class="tb" onclick={() => revokeEnrollment(en.id)}>revoke</button>
						{/if}
					</div>
				{/each}
			</div>
		{/if}

		<div class="secthead sub">ssh-assisted bootstrap</div>
		<div class="enrollrow">
			<select class="mt" bind:value={bootProfile}>
				<option value={0}>choose ssh profile…</option>
				{#each $sshProfiles as p (p.id)}
					<option value={p.id}>{p.name} ({p.user}@{p.host})</option>
				{/each}
			</select>
			<button class="cx" onclick={bootstrap} disabled={!bootProfile}>bootstrap</button>
		</div>
		{#if bootErr}<div class="errline">{bootErr}</div>{/if}
		{#if bootOp}<div class="noticeline">queued as operation {bootOp.slice(0, 8)} — progress below, never implied remote completion</div>{/if}
	</div>

	<!-- operations: the asynchronous recovery surface -->
	{#if activeOps.length || recentOps.length}
		<div class="sect">
			<div class="secthead">operations</div>
			{#each activeOps as op (op.op_id)}
				<div class="opline active">
					<span class="opstate {op.state}">{op.state}</span>
					<span class="opdesc">{opLabel(op)}</span>
					<span class="opstage">{op.stage || '—'}</span>
				</div>
			{/each}
			{#each recentOps as op (op.op_id)}
				<div class="opline">
					<span class="opstate {op.state}">{op.state}</span>
					<span class="opdesc">{opLabel(op)}</span>
					<span class="opstage">{op.failure_class || op.stage || ''}</span>
				</div>
			{/each}
		</div>
	{/if}

	<!-- node list -->
	<div class="sect">
		<div class="secthead">nodes ({$nodes.length})</div>
		{#if !$nodes.length}
			<div class="emptyline">no nodes enrolled yet</div>
		{/if}
		{#each $nodes as n (n.id)}
			<div class="noderow">
				<button class="nodehead" onclick={() => (expanded = { ...expanded, [n.id]: !expanded[n.id] })}>
					<span class="reachdot {n.reachability}" title={reachLabel(n.reachability)}></span>
					<span class="nodename">{n.display_name}</span>
					<span class="nodemeta">
						{n.build_version ?? ''}
						{installModeLabel(n.install_mode)}
					</span>
					{#if n.pending_key}
						<span class="rotatebadge" title="key rotation in flight">rotating</span>
					{/if}
				</button>
				{#if expanded[n.id]}
					<div class="nodedetail">
						{#if actionErr[n.id]}<div class="errline">{actionErr[n.id]}</div>{/if}
						<div class="factline"><span>host</span>{n.os_user}@{n.hostname} · {n.goos}/{n.goarch}</div>
						<div class="factline">
							<span>key</span>v{n.key_version} · {n.key_fingerprint.slice(0, 16)}…
							{#if n.pending_key}
								— rotation to v{n.pending_key.version} in flight
							{/if}
						</div>
						{#if n.control_protocol}
							<div class="factline">
								<span>protocols</span>control {n.control_protocol.min}-{n.control_protocol.max} · host {n.host_protocol?.min}-{n.host_protocol?.max}
							</div>
						{/if}
						{#if n.revoked_at}
							<div class="factline revoked"><span>revoked</span>{n.revoked_at} — {n.revoke_reason}</div>
						{/if}

						{#if renameFor === n.id}
							<div class="enrollrow">
								<input class="mt" bind:value={renameVal} placeholder="display name" />
								<button class="cx sm" onclick={() => saveRename(n)}>save</button>
								<button class="tb" onclick={() => (renameFor = '')}>cancel</button>
							</div>
						{/if}

						<div class="actionrow">
							<button class="tb" onclick={() => startRename(n)}>rename</button>
							{#if !n.revoked_at}
								<button class="tb" onclick={() => rotate(n)} disabled={!!n.pending_key}>rotate key</button>
								<button class="tb" onclick={() => { upgradeFor = upgradeFor === n.id ? '' : n.id; uninstallFor = ''; }}>upgrade…</button>
								<button class="tb" onclick={() => { uninstallFor = uninstallFor === n.id ? '' : n.id; upgradeFor = ''; }}>uninstall…</button>
								{#if armed(n.id, 'revoke')}
									<button class="tb danger armed" onclick={() => revoke(n)}>confirm revoke — irreversible trust retirement</button>
									<button class="tb" onclick={disarm}>cancel</button>
								{:else}
									<button class="tb danger" onclick={() => arm(n.id, 'revoke')}>revoke</button>
								{/if}
							{:else if armed(n.id, 'forget')}
								<button class="tb danger armed" onclick={() => forget(n)}>confirm forget — central record deleted</button>
								<button class="tb" onclick={disarm}>cancel</button>
							{:else}
								<button class="tb danger" onclick={() => arm(n.id, 'forget')}>forget</button>
							{/if}
						</div>

						{#if upgradeFor === n.id}
							<div class="flowbox">
								<div class="flownote">
									ssh-assisted upgrade — the node restarts; existing sessions' fate follows the compatibility gate. a breaking host-protocol change with live generations refuses unless explicitly overridden.
								</div>
								<div class="enrollrow">
									<select class="mt" bind:value={upProfile}>
										<option value={0}>ssh profile…</option>
										{#each $sshProfiles as p (p.id)}
											<option value={p.id}>{p.name}</option>
										{/each}
									</select>
									<input class="mt sm" placeholder="version (latest)" bind:value={upVersion} />
								</div>
								<label class="checkline">
									<input type="checkbox" bind:checked={upAllowIncompatible} />
									allow unmanaged incompatible — old PTYs survive unmanaged; rollback required to manage them again
								</label>
								<button class="cx" onclick={() => doUpgrade(n)} disabled={!upProfile}>queue upgrade</button>
							</div>
						{/if}

						{#if uninstallFor === n.id}
							<div class="flowbox">
								<div class="flownote">
									{#if unMode === 'disable'}
										disable stops and disables the service — enrollment, keys, and binary survive; running PTY hosts may survive unmanaged, explicitly.
									{:else}
										purge terminates managed sessions, revokes central trust BEFORE deleting credentials (the point of no return), and removes exactly the owned artifacts. central revocation happens inside the operation — purge is never a silent local delete.
									{/if}
								</div>
								<div class="enrollrow">
									<select class="mt" bind:value={unMode}>
										<option value="disable">disable — service stopped, everything else survives</option>
										<option value="purge">purge — revoke + remove everything owned</option>
									</select>
									<select class="mt" bind:value={unProfile}>
										<option value={0}>ssh profile…</option>
										{#each $sshProfiles as p (p.id)}
											<option value={p.id}>{p.name}</option>
										{/each}
									</select>
								</div>
								{#if unMode === 'purge'}
									<label class="checkline">
										<input type="checkbox" bind:checked={unTerminate} />
										terminate sessions first — required when any session-owning generation exists; refusal otherwise, never a warning
									</label>
								{/if}
								<button class="cx" onclick={() => doUninstall(n)} disabled={!unProfile}>queue uninstall</button>
							</div>
						{/if}
					</div>
				{/if}
			</div>
		{/each}
	</div>
</div>

<style>
	.nodeswrap {
		display: flex;
		flex-direction: column;
		gap: 10px;
		padding: 6px;
		font-size: 12px;
	}
	.sect {
		display: flex;
		flex-direction: column;
		gap: 6px;
	}
	.secthead {
		font-weight: 600;
		opacity: 0.7;
		text-transform: lowercase;
		letter-spacing: 0.04em;
	}
	.secthead.sub {
		margin-top: 6px;
		font-weight: 400;
	}
	.errline {
		color: var(--danger, #e5534b);
		font-size: 11px;
	}
	.noticeline {
		color: var(--accent, #58a6ff);
		font-size: 11px;
	}
	.enrollrow {
		display: flex;
		gap: 4px;
		align-items: center;
	}
	.mt {
		background: var(--surface2, #161b22);
		border: 1px solid var(--border, #30363d);
		color: inherit;
		border-radius: 4px;
		padding: 4px 6px;
		font-size: 12px;
		flex: 1;
		min-width: 0;
	}
	.mt.sm {
		max-width: 90px;
		flex: 0 0 auto;
	}
	.cx {
		background: var(--accent, #58a6ff);
		color: #fff;
		border: none;
		border-radius: 4px;
		padding: 4px 10px;
		font-size: 12px;
		cursor: pointer;
	}
	.cx:disabled {
		opacity: 0.4;
		cursor: default;
	}
	.cx.sm {
		padding: 2px 6px;
	}
	.tb {
		background: none;
		border: none;
		color: var(--accent, #58a6ff);
		font-size: 11px;
		cursor: pointer;
		padding: 2px 4px;
	}
	.tb.danger {
		color: var(--danger, #e5534b);
	}
	.tb.armed {
		text-decoration: underline;
		font-weight: 600;
	}
	.bundlebox {
		border: 1px solid var(--border, #30363d);
		border-radius: 4px;
		padding: 6px;
		display: flex;
		flex-direction: column;
		gap: 4px;
	}
	.bundlenote {
		font-size: 11px;
		opacity: 0.8;
	}
	.bundlecmd {
		font-size: 10px;
		word-break: break-all;
		background: var(--surface2, #161b22);
		padding: 4px;
		border-radius: 3px;
		display: block;
	}
	.enrollist {
		display: flex;
		flex-direction: column;
		gap: 2px;
	}
	.enrolline {
		display: flex;
		gap: 6px;
		align-items: center;
		font-size: 11px;
	}
	.enrstate {
		font-weight: 600;
		min-width: 56px;
	}
	.enrmeta {
		opacity: 0.7;
		flex: 1;
	}
	.opline {
		display: flex;
		gap: 6px;
		align-items: center;
		font-size: 11px;
		opacity: 0.75;
	}
	.opline.active {
		opacity: 1;
	}
	.opstate {
		font-weight: 600;
		min-width: 60px;
	}
	.opstate.failed {
		color: var(--danger, #e5534b);
	}
	.opstate.succeeded {
		color: var(--ok, #3fb950);
	}
	.opstate.running,
	.opstate.queued {
		color: var(--accent, #58a6ff);
	}
	.opdesc {
		flex: 1;
	}
	.opstage {
		opacity: 0.6;
		font-size: 10px;
	}
	.noderow {
		border: 1px solid var(--border, #30363d);
		border-radius: 4px;
	}
	.nodehead {
		display: flex;
		align-items: center;
		gap: 6px;
		width: 100%;
		background: none;
		border: none;
		color: inherit;
		padding: 6px;
		cursor: pointer;
		font-size: 12px;
		text-align: left;
	}
	.nodename {
		font-weight: 600;
	}
	.nodemeta {
		opacity: 0.6;
		font-size: 10px;
		flex: 1;
	}
	.reachdot {
		width: 8px;
		height: 8px;
		border-radius: 50%;
		flex: 0 0 auto;
	}
	.reachdot.online {
		background: var(--ok, #3fb950);
	}
	.reachdot.offline {
		background: var(--danger, #e5534b);
	}
	.reachdot.unknown {
		background: var(--muted, #8b949e);
	}
	.reachdot.revoked {
		background: transparent;
		border: 1px solid var(--danger, #e5534b);
	}
	.rotatebadge {
		font-size: 9px;
		border: 1px solid var(--accent, #58a6ff);
		border-radius: 3px;
		padding: 1px 4px;
		color: var(--accent, #58a6ff);
	}
	.nodedetail {
		border-top: 1px solid var(--border, #30363d);
		padding: 6px;
		display: flex;
		flex-direction: column;
		gap: 4px;
	}
	.factline {
		font-size: 11px;
		opacity: 0.85;
		display: flex;
		gap: 8px;
	}
	.factline span {
		opacity: 0.5;
		min-width: 52px;
	}
	.factline.revoked {
		color: var(--danger, #e5534b);
	}
	.actionrow {
		display: flex;
		flex-wrap: wrap;
		gap: 2px;
		margin-top: 2px;
	}
	.flowbox {
		border: 1px solid var(--border, #30363d);
		border-radius: 4px;
		padding: 6px;
		display: flex;
		flex-direction: column;
		gap: 6px;
		margin-top: 4px;
	}
	.flownote {
		font-size: 11px;
		opacity: 0.8;
		line-height: 1.4;
	}
	.checkline {
		display: flex;
		gap: 6px;
		align-items: flex-start;
		font-size: 11px;
		opacity: 0.9;
		cursor: pointer;
	}
	.checkline input {
		margin-top: 2px;
	}
	.emptyline {
		opacity: 0.5;
		font-size: 11px;
	}
</style>
