<!-- Ref: .teos/sections/07-file-manager.md — the file-manager surface.
     Browser for provider instances with bookmark/transfer-queue truth.
     Remote edit is buffer-save within the catalogued cap — there is no
     embedded editor; larger movement is transfers by contract. -->
<script lang="ts">
	import { onMount } from 'svelte';
	import {
		api,
		fileReadBytes,
		fileAdmitChunk,
		fileTransferDownloadURL,
		type FileInstance,
		type FileEntryView,
		type FileBookmark,
		type FileTransfer,
		ApiError
	} from '$lib/api';
	import { fileTransfersLive, me } from '$lib/stores';
	import { detectBinary } from '$lib/file-binary';

	// ---- state --------------------------------------------------------
	let instances: FileInstance[] = [];
	let instance = ''; // selected instance id
	let cwd = '/'; // provider-posix path — never host-shaped
	let entries: FileEntryView[] = [];
	let listTruncated = false;
	let bookmarks: FileBookmark[] = [];
	let transfers: FileTransfer[] = [];
	let error = '';
	let notice = '';
	let loading = false;

	// preview/buffer-save overlay. binaryReason set means the file is
	// download/upload-only by contract — the textarea must never exist
	// for it, because non-fatal UTF-8 decoding plus re-encoding silently
	// rewrites bytes on save.
	let preview: {
		path: string;
		text: string;
		truncated: boolean;
		dirty: boolean;
		binaryReason?: string;
	} | null = null;
	let previewBusy = false;

	// Upload loops in flight right now, by transfer id. Reactive copies
	// drive the affordances; the set itself is loop bookkeeping. A live
	// row with no running loop is exactly the dropped-upload shape the
	// resume affordance exists for.
	let activeLoops: Set<string> = new Set();
	function loopEnter(id: string) {
		activeLoops = new Set(activeLoops).add(id);
	}
	function loopLeave(id: string) {
		const next = new Set(activeLoops);
		next.delete(id);
		activeLoops = next;
	}

	// Reselect-and-resume byte truth: after a browser reload the File
	// object is gone, so the row's bytes cannot continue until the user
	// points at the same file again. reselectFor is the transfer id the
	// picker is currently serving.
	let reselectFor: string | null = null;
	let reselectInput: HTMLInputElement;

	// upload input
	let fileInput: HTMLInputElement;
	// Pending upload byte truth: the File objects keyed by transfer id.
	// Upload resume is impossible without them — the cursor is server
	// truth but the BYTES are client truth. Entries die with the page,
	// which is exactly when client byte truth dies too.
	const pendingUploads = new Map<string, File>();

	// Chunk size is server-published through /api/auth/me — the upload
	// protocol's ceiling is operator-tunable (TU_FILE_TRANSFER_CHUNK_KB)
	// and a client-side constant would silently break uploads the moment
	// it is tuned down. The fallback is the type-safety floor for the
	// impossible-in-practice case (uploads require files_enabled, which
	// ships with the value); it errs small so a chunk never exceeds the
	// server default ceiling either.
	function chunkBytes(): number {
		const published = $me?.files_chunk_bytes;
		return published && published > 0 ? published : 256 * 1024;
	}

	function joinPath(base: string, name: string): string {
		if (base === '/') return '/' + name;
		return base.replace(/\/+$/, '') + '/' + name;
	}
	function parentPath(p: string): string {
		if (p === '/' || p === '') return '/';
		const trimmed = p.replace(/\/+$/, '');
		const i = trimmed.lastIndexOf('/');
		return i <= 0 ? '/' : trimmed.slice(0, i);
	}
	function breadcrumbs(p: string): { label: string; path: string }[] {
		if (p === '/') return [{ label: '/', path: '/' }];
		const parts = p.split('/').filter(Boolean);
		const out = [{ label: '/', path: '/' }];
		let acc = '';
		for (const part of parts) {
			acc += '/' + part;
			out.push({ label: part, path: acc });
		}
		return out;
	}

	async function refreshInstances() {
		try {
			const res = await api.fileInstances();
			instances = res.instances;
			if (!instance && instances.length > 0) instance = instances[0].id;
		} catch (e) {
			if (e instanceof ApiError && e.code === 'not_found') {
				instances = []; // feature off — the panel renders honest-empty
			} else {
				error = e instanceof Error ? e.message : String(e);
			}
		}
	}

	async function refreshBookmarks() {
		try {
			const res = await api.fileBookmarks();
			bookmarks = res.bookmarks;
		} catch {
			bookmarks = [];
		}
	}

	async function refreshTransfers() {
		try {
			const res = await api.fileTransfers();
			transfers = res.transfers;
		} catch {
			transfers = [];
		}
	}

	async function browse(path: string) {
		if (!instance) return;
		loading = true;
		error = '';
		try {
			const res = await api.fileList(instance, path);
			listTruncated = res.truncated === true;
			entries = res.entries.slice().sort((a, b) => {
				if ((a.kind === 'dir') !== (b.kind === 'dir')) return a.kind === 'dir' ? -1 : 1;
				return a.name.localeCompare(b.name);
			});
			cwd = path;
		} catch (e) {
			entries = [];
			error = e instanceof Error ? e.message : String(e);
		} finally {
			loading = false;
		}
	}

	function selectInstance(id: string) {
		instance = id;
		cwd = '/';
		void browse('/');
	}

	// ---- bookmarks ------------------------------------------------------
	async function bookmarkCwd() {
		try {
			await api.fileBookmarkCreate(instance, cwd, cwd);
			await refreshBookmarks();
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		}
	}
	async function removeBookmark(id: string) {
		await api.fileBookmarkDelete(id).catch(() => {});
		await refreshBookmarks();
	}

	// ---- preview / buffer-save -------------------------------------------
	async function openPreview(entry: FileEntryView) {
		const path = joinPath(cwd, entry.name);
		previewBusy = true;
		error = '';
		try {
			const { bytes, truncated } = await fileReadBytes(instance, path);
			const verdict = detectBinary(bytes);
			if (verdict.binary) {
				// Binary is download/upload-only — never decode, never a
				// textarea. The non-fatal-decode shape is the corruption
				// vector: U+FFFD replacement characters re-encode to
				// different bytes, so merely opening and saving rewrote
				// the file before this guard existed.
				preview = { path, text: '', truncated, dirty: false, binaryReason: verdict.reason };
				return;
			}
			const text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
			preview = { path, text, truncated, dirty: false };
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		} finally {
			previewBusy = false;
		}
	}
	async function savePreview() {
		if (!preview) return;
		previewBusy = true;
		error = '';
		try {
			await api.fileWrite(instance, preview.path, preview.text);
			preview.dirty = false;
			notice = `saved ${preview.path}`;
			setTimeout(() => (notice = ''), 3000);
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		} finally {
			previewBusy = false;
		}
	}

	// ---- mutations --------------------------------------------------------
	async function newFolder() {
		const name = prompt('new folder name');
		if (!name) return;
		try {
			await api.fileMkdir(instance, joinPath(cwd, name));
			await browse(cwd);
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		}
	}
	async function renameEntry(entry: FileEntryView) {
		const name = prompt('rename to', entry.name);
		if (!name || name === entry.name) return;
		try {
			await api.fileRename(instance, joinPath(cwd, entry.name), joinPath(cwd, name));
			await browse(cwd);
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		}
	}
	async function deleteEntry(entry: FileEntryView) {
		const recursive = entry.kind === 'dir';
		// Confirmed-risk surface: exact instance/path and what recursive
		// means — the audit row is the confirmed intent record.
		const full = joinPath(cwd, entry.name);
		const what = recursive
			? `the directory ${full} on ${instance} and everything inside it, recursively`
			: `the file ${full} on ${instance}`;
		if (!confirm(`delete ${what}?

there is no undo`)) return;
		try {
			await api.fileDelete(instance, joinPath(cwd, entry.name), recursive);
			await browse(cwd);
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		}
	}

	// ---- transfers ---------------------------------------------------------
	async function startDownload(entry: FileEntryView) {
		await downloadPath(joinPath(cwd, entry.name), entry.name);
	}

	async function downloadPath(path: string, name: string) {
		error = '';
		try {
			const t = await api.fileTransferCreate({
				instance,
				direction: 'download',
				path
			});
			await refreshTransfers();
			// Browser-native streaming — no memory copy; the engine tracks
			// served bytes in the row.
			const a = document.createElement('a');
			a.href = fileTransferDownloadURL(t.id);
			a.download = name;
			a.click();
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
		}
	}

	async function startUploads(filesList: FileList | null) {
		if (!filesList) return;
		for (const f of Array.from(filesList)) {
			void uploadOne(f);
		}
		fileInput.value = '';
	}

	async function uploadOne(f: File) {
		error = '';
		try {
			const t = await api.fileTransferCreate({
				instance,
				direction: 'upload',
				path: joinPath(cwd, f.name),
				total: f.size
			});
			pendingUploads.set(t.id, f);
			await refreshTransfers();
			await chunkUpload(t.id, f, 0);
			await refreshTransfers();
			await browse(cwd);
		} catch (e) {
			error = `upload ${f.name}: ` + (e instanceof Error ? e.message : String(e));
			await refreshTransfers();
		}
	}

	// chunkUpload walks the client byte truth in offset order starting at
	// the server cursor — initial uploads start at zero, resumes start
	// wherever committed truth ends. Never re-sends committed bytes.
	// Loop registration keeps the resume affordance honest: a row whose
	// loop is still running is not droppable-resumable, and double loops
	// would fight over the cursor in chunk conflicts.
	async function chunkUpload(id: string, f: File, resumeFrom: number) {
		// Throws to the caller — error display is the caller's job, once.
		loopEnter(id);
		try {
			let off = resumeFrom;
			while (off < f.size) {
				const end = Math.min(off + chunkBytes(), f.size);
				await fileAdmitChunk(id, off, f.slice(off, end));
				off = end;
			}
			pendingUploads.delete(id);
		} finally {
			loopLeave(id);
		}
	}

	// resumeUpload continues a LIVE row — the drop-resume contract: a
	// dropped connection leaves the row active server-side with the
	// cursor intact, and the client reads detail and continues at server
	// truth. Retry is for terminal rows, never for drops.
	async function resumeUpload(id: string) {
		error = '';
		const f = pendingUploads.get(id);
		if (!f) {
			error = 'upload byte truth lives in the client — re-select the file to continue.';
			return;
		}
		if (activeLoops.has(id)) return;
		try {
			const res = await api.fileTransfers();
			const row = res.transfers.find((t) => t.id === id);
			if (!row) {
				error = 'transfer row is gone';
				return;
			}
			if (row.state !== 'queued' && row.state !== 'active') {
				// The row moved on since the render — terminal rows resume
				// through retry, not the live continuation path.
				await retryTransfer(id);
				return;
			}
			await chunkUpload(id, f, row.completed_bytes ?? 0);
			await refreshTransfers();
			await browse(cwd);
		} catch (e) {
			error = `resume ${f.name}: ` + (e instanceof Error ? e.message : String(e));
			await refreshTransfers();
		}
	}

	// reselectUpload opens the picker for a row whose client byte truth
	// died with the page. Validation is honest about what it proves:
	// name and size equality are strong practical evidence, not a content
	// proof — a same-name same-size different file would splice, and the
	// confirmation copy says so rather than pretending certainty.
	function reselectUpload(id: string) {
		reselectFor = id;
		reselectInput.value = '';
		reselectInput.click();
	}

	async function reselectPicked(filesList: FileList | null) {
		const id = reselectFor;
		reselectFor = null;
		if (!id || !filesList || filesList.length === 0) return;
		const f = filesList[0];
		const row = transfers.find((t) => t.id === id);
		if (!row) {
			error = 'transfer row is gone';
			return;
		}
		const base = row.path.split('/').pop() ?? '';
		if (f.name !== base) {
			error = `reselect mismatch: the transfer is for ${base}, not ${f.name} — cancel and upload fresh if this is a different file`;
			return;
		}
		if (row.total_bytes != null && f.size !== row.total_bytes) {
			error = `reselect mismatch: ${f.name} is ${f.size} bytes but the transfer expects ${row.total_bytes} — cancel and upload fresh if the file changed`;
			return;
		}
		pendingUploads.set(id, f);
		if (row.state === 'queued' || row.state === 'active') {
			await resumeUpload(id);
		} else {
			await retryTransfer(id);
		}
	}

	async function cancelTransfer(id: string) {
		await api.fileTransferCancel(id).catch(() => {});
		await refreshTransfers();
	}
	async function retryTransfer(id: string) {
		error = '';
		// Byte truth is checked BEFORE opening the generation: a retried
		// row goes live immediately, and a live row no bytes can ever
		// reach is a zombie — worse, it holds the live-target index, so
		// re-selecting the same file would conflict against it. The
		// honest sequence is truth first, generation second.
		const row = transfers.find((t) => t.id === id);
		const pending = pendingUploads.get(id);
		if (
			row?.direction === 'upload' &&
			!pending &&
			(row.completed_bytes ?? 0) < (row.total_bytes ?? 0)
		) {
			error =
				'upload byte truth lives in the client — re-select the original file to resume, or cancel and upload fresh.';
			return;
		}
		try {
			await api.fileTransferRetry(id);
		} catch (e) {
			error = e instanceof Error ? e.message : String(e);
			await refreshTransfers();
			return;
		}
		if (row?.direction === 'upload' && pending) {
			const res = await api.fileTransfers();
			const fresh = res.transfers.find((t) => t.id === id);
			try {
				await chunkUpload(id, pending, fresh?.completed_bytes ?? 0);
			} catch (e) {
				error = `resume ${pending.name}: ` + (e instanceof Error ? e.message : String(e));
			}
		}
		await refreshTransfers();
	}

	// live progress merge: frames override the snapshot rows
	$: liveTransfers = transfers.map((t) => {
		const live = $fileTransfersLive[t.id];
		return live ? { ...t, ...live, path: t.path } : t;
	});

	function fmtSize(n: number): string {
		if (n < 1024) return `${n} B`;
		if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
		if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
		return `${(n / 1024 / 1024 / 1024).toFixed(2)} GB`;
	}
	function pct(t: { completed_bytes: number; total_bytes?: number | null }): number | null {
		if (!t.total_bytes) return null;
		return Math.min(100, Math.round((t.completed_bytes / t.total_bytes) * 100));
	}

	onMount(async () => {
		await refreshInstances();
		await refreshBookmarks();
		await refreshTransfers();
		if (instance) void browse('/');
	});
</script>

<div class="files-panel">
	{#if instances.length === 0}
		<div class="empty">
			<p>file manager is not enabled</p>
			<p class="hint">set TU_FILES_ENABLED=true and declare TU_FILE_LOCAL_ROOTS to browse</p>
		</div>
	{:else}
		<div class="instance-bar">
			<select bind:value={instance} onchange={() => selectInstance(instance)}>
				{#each instances as inst}
					<option value={inst.id}>{inst.kind}: {inst.label}</option>
				{/each}
			</select>
			<button class="mini" onclick={() => fileInput.click()} title="upload into current directory">upload</button>
			<button class="mini" onclick={newFolder} title="new folder">+ dir</button>
			<button class="mini" onclick={bookmarkCwd} title="bookmark this path">☆</button>
			<input bind:this={fileInput} type="file" multiple hidden onchange={(e) => startUploads(e.currentTarget.files)} />
			<input bind:this={reselectInput} type="file" hidden onchange={(e) => reselectPicked(e.currentTarget.files)} />
		</div>

		{#if bookmarks.filter((b) => b.instance === instance).length > 0}
			<div class="bookmarks">
				{#each bookmarks.filter((b) => b.instance === instance) as b}
					<span class="bookmark">
						<button class="bm" onclick={() => browse(b.path)} title={b.path}>★ {b.label}</button>
						<button class="x" onclick={() => removeBookmark(b.id)} title="remove bookmark">×</button>
					</span>
				{/each}
			</div>
		{/if}

		<div class="crumbs">
			{#each breadcrumbs(cwd) as c, i}
				{#if i > 0}<span class="sep">/</span>{/if}
				<button class="crumb" onclick={() => browse(c.path)}>{c.label}</button>
			{/each}
		</div>

		{#if error}<div class="error">{error}</div>{/if}
		{#if notice}<div class="notice">{notice}</div>{/if}

		<div class="entries">
			{#if cwd !== '/'}
				<button class="entry up" onclick={() => browse(parentPath(cwd))}>
					<span class="icon">↩</span> ..
				</button>
			{/if}
			{#each entries as entry}
				<div class="entry">
					{#if entry.kind === 'dir'}
						<button class="name" onclick={() => browse(joinPath(cwd, entry.name))}>
							<span class="icon">📁</span> {entry.name}
						</button>
					{:else}
						<button class="name file" onclick={() => openPreview(entry)} title="preview / edit">
							<span class="icon">{entry.kind === 'symlink' ? '🔗' : '📄'}</span> {entry.name}
							{#if entry.kind === 'symlink' && entry.target}<span class="target">→ {entry.target}</span>{/if}
						</button>
					{/if}
					<span class="size">{entry.kind === 'file' ? fmtSize(entry.size) : ''}</span>
					<span class="ops">
						{#if entry.kind === 'file'}
							<button class="mini" onclick={() => startDownload(entry)} title="download">↓</button>
						{/if}
						<button class="mini" onclick={() => renameEntry(entry)} title="rename">✎</button>
						<button class="mini danger" onclick={() => deleteEntry(entry)} title="delete">×</button>
					</span>
				</div>
			{/each}
			{#if entries.length === 0 && !loading}
				<div class="hint center">empty directory</div>
			{/if}
			{#if listTruncated}
				<div class="hint center">listing truncated at 10000 entries — this directory is larger than the file manager honestly serves</div>
			{/if}
			{#if loading}<div class="hint center">loading…</div>{/if}
		</div>

		{#if liveTransfers.length > 0}
			<div class="queue">
				<div class="queue-title">transfers</div>
				{#each liveTransfers as t}
					<div class="transfer">
						<div class="t-head">
							<span class="t-dir">{t.direction === 'upload' ? '↑' : '↓'}</span>
							<span class="t-path" title={t.path}>{t.path}</span>
							<span class="t-state state-{t.state}">{t.state}</span>
						</div>
						<div class="t-bar">
							{#if pct(t) !== null}
								<div class="t-fill" style="width: {pct(t)}%"></div>
							{:else}
								<div class="t-fill indeterminate"></div>
							{/if}
						</div>
						<div class="t-foot">
							<span>{fmtSize(t.completed_bytes)}{t.total_bytes ? ` / ${fmtSize(t.total_bytes)}` : ''}</span>
							{#if t.error}<span class="t-error">{t.error}</span>{/if}
							<span class="t-ops">
								{#if $me?.role === 'viewer'}
									<!-- queue control is operator-tier; the stream stays viewer-legal -->
								{:else if t.state === 'queued' || t.state === 'active'}
									{#if t.direction === 'upload' && !activeLoops.has(t.id)}
										{#if pendingUploads.has(t.id)}
											<button class="mini" onclick={() => resumeUpload(t.id)} title="continue at the server cursor">resume</button>
										{:else}
											<button class="mini" onclick={() => reselectUpload(t.id)} title="re-select the original file to continue">reselect</button>
										{/if}
									{/if}
									<button class="mini" onclick={() => cancelTransfer(t.id)}>cancel</button>
								{/if}
								{#if t.state === 'error' || t.state === 'cancelled'}
									{#if t.direction === 'upload' && !pendingUploads.has(t.id) && (t.completed_bytes ?? 0) < (t.total_bytes ?? 0)}
										<button class="mini" onclick={() => reselectUpload(t.id)} title="re-select the original file to resume">reselect</button>
									{:else}
										<button class="mini" onclick={() => retryTransfer(t.id)}>retry</button>
									{/if}
								{/if}
							</span>
						</div>
					</div>
				{/each}
			</div>
		{/if}
	{/if}
</div>

{#if preview}
	<!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
	<div class="overlay" onclick={(e) => { if (e.target === e.currentTarget) preview = null; }} role="presentation">
		<div class="editor">
			<div class="ed-head">
				<span class="ed-path">{preview.path}</span>
				{#if preview.truncated && !preview.binaryReason}<span class="warn">truncated at preview cap — saving disabled</span>{/if}
				<span class="ed-ops">
					{#if preview.binaryReason}
						<button
							class="mini"
							onclick={() => {
								if (preview) downloadPath(preview.path, preview.path.split('/').pop() ?? 'download');
							}}>download</button>
					{:else if preview.dirty && !preview.truncated}
						<button class="mini" disabled={previewBusy} onclick={savePreview}>save</button>
					{/if}
					<button class="mini" onclick={() => (preview = null)}>close</button>
				</span>
			</div>
			{#if preview.binaryReason}
				<div class="ed-binary">
					<p>{preview.binaryReason}</p>
					<p class="hint">editing is disabled because decoding binary bytes as text and re-saving would silently rewrite the file's bytes. download it, or edit-in-terminal.</p>
				</div>
			{:else}
				<textarea
					class="ed-body"
					bind:value={preview.text}
					readonly={preview.truncated}
					oninput={() => preview && (preview.dirty = true)}
					spellcheck="false"
				></textarea>
			{/if}
		</div>
	</div>
{/if}

<style>
	.files-panel {
		display: flex;
		flex-direction: column;
		height: 100%;
		font-size: 12px;
		color: var(--fg, #ccc);
		overflow: hidden;
	}
	.empty {
		padding: 16px;
		text-align: center;
		opacity: 0.7;
	}
	.hint {
		opacity: 0.5;
		font-size: 11px;
	}
	.center {
		text-align: center;
		padding: 8px;
	}
	.instance-bar {
		display: flex;
		gap: 4px;
		padding: 6px;
		border-bottom: 1px solid var(--border, #333);
	}
	.instance-bar select {
		flex: 1;
		background: var(--bg2, #1a1a1a);
		color: inherit;
		border: 1px solid var(--border, #333);
		border-radius: 3px;
		font-size: 11px;
		min-width: 0;
	}
	.bookmarks {
		display: flex;
		flex-wrap: wrap;
		gap: 4px;
		padding: 4px 6px;
		border-bottom: 1px solid var(--border, #333);
	}
	.bookmark {
		display: inline-flex;
		align-items: center;
	}
	.bookmark .bm {
		background: var(--bg2, #1a1a1a);
		border: 1px solid var(--border, #333);
		border-radius: 3px 0 0 3px;
		color: inherit;
		font-size: 10px;
		padding: 2px 6px;
		cursor: pointer;
		max-width: 140px;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.bookmark .x {
		background: var(--bg2, #1a1a1a);
		border: 1px solid var(--border, #333);
		border-left: none;
		border-radius: 0 3px 3px 0;
		color: inherit;
		font-size: 10px;
		padding: 2px 4px;
		cursor: pointer;
		opacity: 0.6;
	}
	.crumbs {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		padding: 4px 6px;
		border-bottom: 1px solid var(--border, #333);
		overflow: hidden;
	}
	.crumb {
		background: none;
		border: none;
		color: var(--accent, #7aa2f7);
		cursor: pointer;
		font-size: 11px;
		padding: 1px 2px;
	}
	.sep {
		opacity: 0.4;
	}
	.error {
		color: var(--red, #f7768e);
		padding: 4px 8px;
		font-size: 11px;
		word-break: break-all;
	}
	.notice {
		color: var(--green, #9ece6a);
		padding: 4px 8px;
		font-size: 11px;
	}
	.entries {
		flex: 1;
		overflow-y: auto;
		padding: 2px 0;
	}
	.entry {
		display: flex;
		align-items: center;
		padding: 2px 6px;
		gap: 6px;
	}
	.entry:hover {
		background: var(--bg2, #1a1a1a);
	}
	.entry .name {
		background: none;
		border: none;
		color: inherit;
		cursor: pointer;
		font-size: 12px;
		text-align: left;
		flex: 1;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		padding: 2px 0;
	}
	.entry .name.file {
		color: var(--fg, #ccc);
	}
	.entry .icon {
		margin-right: 2px;
	}
	.target {
		opacity: 0.5;
		font-size: 10px;
	}
	.size {
		opacity: 0.5;
		font-size: 10px;
		min-width: 52px;
		text-align: right;
	}
	.ops {
		display: flex;
		gap: 2px;
		opacity: 0;
	}
	.entry:hover .ops {
		opacity: 1;
	}
	button.mini {
		background: var(--bg2, #1a1a1a);
		border: 1px solid var(--border, #333);
		border-radius: 3px;
		color: inherit;
		font-size: 10px;
		padding: 1px 6px;
		cursor: pointer;
	}
	button.mini:hover {
		border-color: var(--accent, #7aa2f7);
	}
	button.mini.danger:hover {
		border-color: var(--red, #f7768e);
		color: var(--red, #f7768e);
	}
	.queue {
		border-top: 1px solid var(--border, #333);
		max-height: 40%;
		overflow-y: auto;
	}
	.queue-title {
		padding: 4px 8px;
		opacity: 0.6;
		font-size: 10px;
		text-transform: uppercase;
		letter-spacing: 0.5px;
	}
	.transfer {
		padding: 4px 8px;
		border-top: 1px solid var(--border, #222);
	}
	.t-head {
		display: flex;
		gap: 6px;
		align-items: center;
	}
	.t-path {
		flex: 1;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font-size: 11px;
	}
	.t-state {
		font-size: 10px;
		opacity: 0.7;
	}
	.state-done {
		color: var(--green, #9ece6a);
	}
	.state-error {
		color: var(--red, #f7768e);
	}
	.t-bar {
		height: 3px;
		background: var(--bg2, #1a1a1a);
		border-radius: 2px;
		margin: 4px 0;
		overflow: hidden;
	}
	.t-fill {
		height: 100%;
		background: var(--accent, #7aa2f7);
		transition: width 0.3s;
	}
	.t-fill.indeterminate {
		width: 30%;
		animation: slide 1.2s infinite;
	}
	@keyframes slide {
		0% {
			margin-left: 0;
		}
		100% {
			margin-left: 70%;
		}
	}
	.t-foot {
		display: flex;
		gap: 8px;
		font-size: 10px;
		opacity: 0.7;
		align-items: center;
	}
	.t-error {
		color: var(--red, #f7768e);
		flex: 1;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
	}
	.t-ops {
		margin-left: auto;
		display: flex;
		gap: 4px;
	}
	.overlay {
		position: fixed;
		inset: 0;
		background: rgba(0, 0, 0, 0.6);
		display: flex;
		align-items: center;
		justify-content: center;
		z-index: 100;
	}
	.editor {
		width: min(760px, 92vw);
		height: min(560px, 86vh);
		background: var(--bg, #111);
		border: 1px solid var(--border, #333);
		border-radius: 6px;
		display: flex;
		flex-direction: column;
		overflow: hidden;
	}
	.ed-head {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 6px 10px;
		border-bottom: 1px solid var(--border, #333);
		font-size: 11px;
	}
	.ed-path {
		flex: 1;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.warn {
		color: var(--yellow, #e0af68);
		font-size: 10px;
	}
	.ed-ops {
		display: flex;
		gap: 4px;
	}
	.ed-binary {
		padding: 24px 16px;
		font-size: 12px;
		line-height: 1.5;
	}
	.ed-binary .hint {
		margin-top: 8px;
	}
	.ed-body {
		flex: 1;
		background: transparent;
		color: inherit;
		border: none;
		resize: none;
		padding: 8px 10px;
		font-family: monospace;
		font-size: 12px;
		outline: none;
	}
</style>
