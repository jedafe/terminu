// Ref: .teos/conventions/api-response-format.md — {data} | {error:{code,message,status}}
export class ApiError extends Error {
	constructor(
		public code: string,
		public status: number,
		msg: string,
		// Structured error payload attached by the server.
		public detail?: unknown
	) {
		super(msg);
	}
}

async function req<T>(path: string, init?: RequestInit): Promise<T> {
	const res = await fetch(path, {
		credentials: 'same-origin',
		headers: init?.body ? { 'Content-Type': 'application/json' } : undefined,
		...init
	});
	const body = await res.json().catch(() => ({}));
	if (!res.ok) {
		const e = body?.error ?? {};
		throw new ApiError(e.code ?? 'internal', res.status, e.message ?? res.statusText, e.detail);
	}
	return body.data as T;
}

export const api = {
	login: (username: string, password: string) =>
		req<{ status: string }>('/api/auth/login', {
			method: 'POST',
			body: JSON.stringify({ username, password })
		}),
	logout: () => req('/api/auth/logout', { method: 'POST' }),
	me: () =>
		req<{
			user_id: number;
			username: string;
			role: string;
			agents_enabled?: boolean;
			prompt_builder_enabled?: boolean;
			files_enabled?: boolean;
			projects_enabled?: boolean;
			files_chunk_bytes?: number;
		}>('/api/auth/me'),
	sessions: () => req<Session[]>('/api/sessions'),
	spawn: (s: SpawnRequest) => req<Session>('/api/sessions', { method: 'POST', body: JSON.stringify(s) }),
	kill: (id: string) => req(`/api/sessions/${id}`, { method: 'DELETE' }),
	clearFinished: () => req<{ cleared: number }>('/api/sessions', { method: 'DELETE' }),
	clearLog: (id: string) => req(`/api/sessions/${id}/log`, { method: 'DELETE' }),
	rename: (id: string, name: string) =>
		req(`/api/sessions/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
	workspaces: () => req<Workspace[]>('/api/workspaces'),
	putWorkspace: (id: number, w: { name: string; layout: string; last_open_session?: string }) =>
		req(`/api/workspaces/${id}`, { method: 'PUT', body: JSON.stringify(w) }),
	agents: () => req<AgentView[]>('/api/agents'),
	alerts: () => req<Alert[]>('/api/alerts'),
	ackAlert: (id: number) => req(`/api/alerts/${id}/ack`, { method: 'POST' }),
	// §04 command intelligence — palette search (context-first when
	// session_id is given) and manifest detail for the cheat-sheet
	// (ADR-007: display only — there is no execute route).
	commands: (q = '', sessionId = '', limit = 50, application = '') => {
		const p = new URLSearchParams({ q, limit: String(limit) });
		if (sessionId) p.set('session_id', sessionId);
		if (application) p.set('application', application);
		return req<CommandSummary[]>(`/api/commands?${p}`);
	},
	// §04 apps modal — the installed-CLI inventory (PATH ∪ registry
	// applications); refreshed at boot + periodically server-side.
	apps: () => req<AppsResult>('/api/apps'),
	// §13 agent bootstrap gallery — backend-owned catalog merged with
	// installed/running/profile status. Mutations return visible sessions.
	agentCatalog: () => req<AgentCatalogResult>('/api/agent-catalog'),
	launchCatalogEntry: (id: string, o: { variant?: string; resume?: boolean; force?: boolean; cols?: number; rows?: number } = {}) =>
		req<CatalogLaunchResult>(`/api/agent-catalog/${encodeURIComponent(id)}/launch`, {
			method: 'POST',
			body: JSON.stringify(o)
		}),
	installCatalogEntry: (id: string, method: string, o: { cols?: number; rows?: number } = {}) =>
		req<CatalogInstallResult>(`/api/agent-catalog/${encodeURIComponent(id)}/install`, {
			method: 'POST',
			body: JSON.stringify({ method, ...o })
		}),
	command: (id: string) => req<CommandManifest>(`/api/commands/${encodeURIComponent(id)}`),
	commandContext: (id: string) =>
		req<ContextResult>(`/api/commands/context/${id}`),
	// §05 prompt card — the REST view for sessions with no live WS
	// attach feeding the prompts store (finished/detached panes).
	agentPrompt: (id: string) =>
		req<AgentPromptResp>(`/api/agents/${id}/prompt`),
	// §14 prompt builder — schema projection, deterministic assembly,
	// redacted session surface, and template persistence. The UI never
	// assembles locally; preview/copy bytes come only from the backend.
	builderSchema: () => req<BuilderSchema>('/api/prompt-builder/schema'),
	builderFields: () => req<BuilderField[]>('/api/prompt-builder/fields'),
	builderTemplates: () => req<BuilderTemplate[]>('/api/prompt-builder/templates'),
	assemblePrompt: (body: { template_id?: number; pack?: string; skeleton?: string; values: Record<string, unknown> }) =>
		req<{ text: string }>('/api/prompt-builder/assemble', { method: 'POST', body: JSON.stringify(body) }),
	builderSurface: (sessionId: string) =>
		req<BuilderSurface>(`/api/prompt-builder/surface/${encodeURIComponent(sessionId)}`),
	createBuilderTemplate: (body: Record<string, unknown>) =>
		req<BuilderTemplate>('/api/prompt-builder/templates', { method: 'POST', body: JSON.stringify(body) }),
	createBuilderField: (body: Record<string, unknown>) =>
		req<BuilderField>('/api/prompt-builder/fields', { method: 'POST', body: JSON.stringify(body) }),
	patchBuilderField: (id: number, body: Record<string, unknown>) =>
		req<BuilderField>(`/api/prompt-builder/fields/${id}`, { method: 'PATCH', body: JSON.stringify(body) }),
	deleteBuilderField: (id: number, version: number) =>
		req<{ status: string }>(`/api/prompt-builder/fields/${id}?expected_version=${version}`, { method: 'DELETE' }),
	patchBuilderTemplate: (id: number, body: Record<string, unknown>) =>
		req<BuilderTemplate>(`/api/prompt-builder/templates/${id}`, { method: 'PATCH', body: JSON.stringify(body) }),
	deleteBuilderTemplate: (id: number, version: number) =>
		req<{ status: string }>(`/api/prompt-builder/templates/${id}?expected_version=${version}`, { method: 'DELETE' }),
	// scrollback is octet-stream (no envelope) — raw tail text for the
	// right panel's preview pane.
	scrollback: async (id: string, tail = 49152) => {
		const res = await fetch(`/api/sessions/${id}/scrollback?tail=${tail}`, {
			credentials: 'same-origin'
		});
		if (!res.ok) throw new ApiError('internal', res.status, res.statusText);
		return res.text();
	},
	discovered: (exe?: string) =>
		req<CommandSummary[]>(exe ? `/api/discovered?exe=${encodeURIComponent(exe)}` : '/api/discovered'),
	adapters: () => req<AdapterPin[]>('/api/adapters'),
	// §05 launch profiles — saved argv+env configs, launched via broker.
	profiles: () => req<LaunchProfile[]>('/api/agents/profiles'),
	createProfile: (p: ProfileInput) =>
		req<LaunchProfile>('/api/agents/profiles', { method: 'POST', body: JSON.stringify(p) }),
	patchProfile: (id: number, p: Partial<ProfileInput>) =>
		req<{ status: string }>(`/api/agents/profiles/${id}`, {
			method: 'PATCH',
			body: JSON.stringify(p)
		}),
	deleteProfile: (id: number) =>
		req<{ status: string }>(`/api/agents/profiles/${id}`, { method: 'DELETE' }),
	launchProfile: (profileId: number, opts: LaunchOpts = {}) =>
		req<LaunchResult>('/api/agents/launch', {
			method: 'POST',
			body: JSON.stringify({ profile_id: profileId, ...opts })
		}),
	// §16 Project OS — operational registry, corpus planning/writes,
	// health scans, and informational scope declarations. The client sends
	// exact backend-shaped metadata; no profile or template content lives here.
	projects: () => req<ProjectListResult>('/api/projects'),
	projectProfiles: () => req<ProjectProfilesResult>('/api/projects/profiles'),
	inspectProject: (path: string, create: boolean, purpose = '') =>
		req<ProjectInspection>('/api/projects/inspect', {
			method: 'POST',
			body: JSON.stringify({ path, create, metadata: { purpose } })
		}),
	createProject: (body: ProjectCreateRequest) =>
		req<ProjectCreateResult>('/api/projects', { method: 'POST', body: JSON.stringify(body) }),
	projectDetail: (id: string) => req<ProjectDetail>(`/api/projects/${encodeURIComponent(id)}`),
	patchProject: (id: string, body: Partial<ProjectMetadata>) =>
		req<{ project: Project }>(`/api/projects/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(body) }),
	deleteProject: (id: string) =>
		req<{ status: string; files_untouched: boolean }>(`/api/projects/${encodeURIComponent(id)}`, { method: 'DELETE' }),
	planProject: (body: ProjectPlanRequest) =>
		req<{ plan: ProjectCorpusPlan | null; enabled?: boolean }>('/api/projects/plan', { method: 'POST', body: JSON.stringify(body) }),
	projectCopyPrompt: (body: ProjectMetadata) =>
		req<{ text: string; source: string }>('/api/projects/copy-prompt', { method: 'POST', body: JSON.stringify(body) }),
	projectCorpusPlan: (id: string, overrides: Record<string, string> = {}) =>
		req<{ plan: ProjectCorpusPlan }>(`/api/projects/${encodeURIComponent(id)}/corpus/plan`, {
			method: 'POST',
			body: JSON.stringify({ overrides })
		}),
	writeProjectCorpus: (id: string, planHash: string, overrides: Record<string, string> = {}) =>
		req<{ status: string; result: ProjectApplyResult; plan_hash: string }>(`/api/projects/${encodeURIComponent(id)}/corpus/write`, {
			method: 'POST',
			body: JSON.stringify({ plan_hash: planHash, overrides, confirm: true })
		}),
	projectHealth: (id: string) =>
		req<{ health: ProjectHealthRun | null; message?: string }>(`/api/projects/${encodeURIComponent(id)}/health`),
	scanProject: (id: string, triggerKind: 'manual' | 'view_open') =>
		req<{ health: ProjectHealthRun }>(`/api/projects/${encodeURIComponent(id)}/scan`, {
			method: 'POST',
			body: JSON.stringify({ trigger_kind: triggerKind })
		}),
	projectScopes: (id: string) =>
		req<{ scopes: ProjectScope[]; overlap_warnings: ProjectOverlapWarning[] }>(`/api/projects/${encodeURIComponent(id)}/scopes`),
	createProjectScope: (id: string, body: ProjectScopeInput) =>
		req<{ scope: ProjectScope }>(`/api/projects/${encodeURIComponent(id)}/scopes`, { method: 'POST', body: JSON.stringify(body) }),
	patchProjectScope: (id: string, scopeId: string, body: Partial<ProjectScopeInput> & { status?: string }) =>
		req<{ scope: ProjectScope }>(`/api/projects/${encodeURIComponent(id)}/scopes/${encodeURIComponent(scopeId)}`, {
			method: 'PATCH',
			body: JSON.stringify(body)
		}),
	deleteProjectScope: (id: string, scopeId: string) =>
		req<{ status: string }>(`/api/projects/${encodeURIComponent(id)}/scopes/${encodeURIComponent(scopeId)}`, { method: 'DELETE' }),
	// §08 SSH target profiles — CRUD plus the connect-test/trust pair.
	// Secret material is write-only in: responses carry has_key/
	// has_password presence booleans, never the material itself.
	// §15 remote node management — every mutation is brokered server-side;
	// operations are asynchronous and recovered through the operations list.
	nodes: () => req<{ nodes: NodeView[] }>('/api/nodes'),
	node: (id: string) => req<NodeView>(`/api/nodes/${id}`),
	enrollments: () => req<{ enrollments: EnrollmentView[] }>('/api/nodes/enrollments'),
	createEnrollment: (ttl_s: number, tls?: { mode: string; spki_sha256?: string; ca_pem?: string }) =>
		req<{ enrollment_id: number; node_id: string; bundle: string; expires_at: string }>(
			'/api/nodes/enrollments',
			{
				method: 'POST',
				body: JSON.stringify({ delivery: 'manual', ttl_s, tls: tls ?? { mode: 'webpki' } })
			}
		),
	revokeEnrollment: (id: number) =>
		req(`/api/nodes/enrollments/${id}`, { method: 'DELETE' }),
	bootstrapNode: (o: { ssh_profile_id: number; artifact_version?: string; allow_session_bound?: boolean }) =>
		req<{ op_id: string }>('/api/nodes/bootstrap', { method: 'POST', body: JSON.stringify(o) }),
	nodeOperations: () => req<{ operations: NodeOperation[] }>('/api/nodes/operations'),
	rotateNodeKey: (id: string) =>
		req(`/api/nodes/${id}/rotate-key`, { method: 'POST', body: '{}' }),
	revokeNode: (id: string) =>
		req(`/api/nodes/${id}/revoke`, { method: 'POST', body: '{}' }),
	forgetNode: (id: string) =>
		req(`/api/nodes/${id}`, { method: 'DELETE' }),
	upgradeNode: (id: string, o: { ssh_profile_id: number; artifact_version?: string; allow_unmanaged_incompatible?: boolean }) =>
		req<{ op_id: string }>(`/api/nodes/${id}/upgrade`, {
			method: 'POST',
			body: JSON.stringify({ method: 'ssh', ...o })
		}),
	uninstallNode: (id: string, o: { ssh_profile_id: number; mode: 'disable' | 'purge'; terminate_sessions: boolean }) =>
		req<{ op_id: string }>(`/api/nodes/${id}/uninstall`, {
			method: 'POST',
			body: JSON.stringify({ method: 'ssh', ...o })
		}),
	renameNode: (id: string, display_name: string) =>
		req(`/api/nodes/${id}`, { method: 'PATCH', body: JSON.stringify({ display_name }) }),
	sshProfiles: () =>
		req<{ profiles: SSHProfile[] }>('/api/ssh/profiles'),
	createSSHProfile: (p: SSHProfileInput) =>
		req<SSHProfile>('/api/ssh/profiles', { method: 'POST', body: JSON.stringify(p) }),
	updateSSHProfile: (id: number, p: Partial<SSHProfileInput>) =>
		req<SSHProfile>(`/api/ssh/profiles/${id}`, { method: 'PATCH', body: JSON.stringify(p) }),
	deleteSSHProfile: (id: number, dropSecrets = false) =>
		req<{ deleted: boolean; secrets_dropped: boolean }>(`/api/ssh/profiles/${id}${dropSecrets ? '?drop_secrets=true' : ''}`, { method: 'DELETE' }),
	connectSSHProfile: (id: number) =>
		req<SSHConnectResult>(`/api/ssh/profiles/${id}/connect`, { method: 'POST' }),
	trustSSHProfile: (id: number, d: SSHTrustDecision) =>
		req<{ trusted: boolean; host_port: string }>(`/api/ssh/profiles/${id}/trust`, {
			method: 'POST',
			// The decision is endpoint-exact: key material proves the
			// fingerprint/key_type claims, and host_port proves this is the
			// endpoint whose prompt the operator actually inspected.
			body: JSON.stringify({
				key: d.key,
				fingerprint: d.fingerprint,
				key_type: d.key_type,
				host_port: d.host_port
			})
		}),
	// §07 file manager — instance-scoped browse/mutation plus the
	// transfer queue. Byte routes (read/download) bypass the JSON
	// envelope entirely; they are fetched raw by the panel.
	fileInstances: () =>
		req<{ instances: FileInstance[] }>('/api/files/instances'),
	fileList: (instance: string, path: string) =>
		req<{ entries: FileEntryView[]; truncated?: boolean }>(
			`/api/files/instances/${encodeURIComponent(instance)}/list?path=${encodeURIComponent(path)}`
		),
	fileStat: (instance: string, path: string) =>
		req<FileEntryView>(
			`/api/files/instances/${encodeURIComponent(instance)}/stat?path=${encodeURIComponent(path)}`
		),
	fileWrite: (instance: string, path: string, content: string) =>
		req<{ written: number }>(
			`/api/files/instances/${encodeURIComponent(instance)}/write?path=${encodeURIComponent(path)}`,
			{ method: 'PUT', body: content, headers: { 'Content-Type': 'text/plain' } }
		),
	fileMkdir: (instance: string, path: string) =>
		req(`/api/files/instances/${encodeURIComponent(instance)}/mkdir`, {
			method: 'POST',
			body: JSON.stringify({ path })
		}),
	fileRename: (instance: string, from: string, to: string) =>
		req(`/api/files/instances/${encodeURIComponent(instance)}/rename`, {
			method: 'POST',
			body: JSON.stringify({ from, to })
		}),
	fileDelete: (instance: string, path: string, recursive: boolean) =>
		req(
			`/api/files/instances/${encodeURIComponent(instance)}?path=${encodeURIComponent(path)}&recursive=${recursive}`,
			{ method: 'DELETE' }
		),
	fileBookmarks: () => req<{ bookmarks: FileBookmark[] }>('/api/files/bookmarks'),
	fileBookmarkCreate: (instance: string, path: string, label: string) =>
		req<FileBookmark>('/api/files/bookmarks', {
			method: 'POST',
			body: JSON.stringify({ instance, path, label })
		}),
	fileBookmarkDelete: (id: string) => req(`/api/files/bookmarks/${id}`, { method: 'DELETE' }),
	fileTransfers: () => req<{ transfers: FileTransfer[] }>('/api/files/transfers'),
	fileTransferCreate: (t: { instance: string; direction: string; path: string; total?: number }) =>
		req<FileTransfer>('/api/files/transfers', { method: 'POST', body: JSON.stringify(t) }),
	fileTransferCancel: (id: string) => req(`/api/files/transfers/${id}/cancel`, { method: 'POST' }),
	fileTransferRetry: (id: string) => req(`/api/files/transfers/${id}/retry`, { method: 'POST' })
};

export interface Session {
	id: string;
	name: string;
	target: { kind: string; id: string };
	project_id?: string;
	cwd: string;
	shell: string;
	state: string;
	exit_code?: number;
	cols: number;
	rows: number;
	created_at: string;
	detached_at?: string;
	ended_at?: string;
	// overlay flag — live session unattended past the reconnect window
	detached?: boolean;
}

// POST /api/sessions contract is {target,cwd,shell,...} — argv/env are
// server-side-only SpawnRequest fields (profile launch); sending them
// here is silently dropped, so they're omitted.
export interface SpawnRequest {
	target?: string;
	project_id?: string;
	cwd?: string;
	shell?: string;
	name?: string;
	cols?: number;
	rows?: number;
}

export interface Workspace {
	id: number;
	name: string;
	layout: string;
	last_open_session?: string;
	updated_at: string;
	project_id?: string;
}

// §05 needs-you row — sessions ordered waiting-first by the server.
export interface AgentView {
	session: Session;
	process: string;
	tool?: string;
	state: string;
	kind?: string;
	confidence?: string;
	since: string;
	pin_status?: string;
	prompt?: AgentPromptBody;
}
export interface AgentPromptBody {
	kind: string;
	title: string;
	// Read-only options — hint is advisory display text (ADR-007).
	options: { label: string; hint?: string; default?: boolean }[];
}

// §05 ack-able alert row — unacknowledged sort first server-side.
export interface Alert {
	id: number;
	session_id: string;
	level: string;
	transition: string;
	process?: string;
	kind?: string;
	confidence?: string;
	acked_at?: string;
	at: string;
}

// ---------- §04 command intelligence ----------

// Palette row — the list route's compact shape; context=true means the
// manifest matched the session's live process/files (context-first).
export interface CommandSummary {
	id: string;
	application: string;
	name: string;
	description?: string;
	tags?: string[];
	source: string; // builtin | custom | discovered
	risk: string; // informational | controlled | confirmed | restricted
	confirmation: boolean;
	context?: boolean;
}

// GET /api/apps — one inventory row per installed/registry application.
export interface AppEntry {
	name: string;
	path?: string;
	installed: boolean;
	manifests: number;
	sources?: string[];
}
export interface AppsResult {
	apps: AppEntry[];
	count: number;
	scanned_at: string;
}

// GET /api/commands/context/{id} — the session's live tool/procs/cwd
// plus the manifests that context matched (the commands view's
// empty-query list).
export interface ContextResult {
	session_id: string;
	processes: string[];
	tool: string;
	pin_status: string;
	cwd: string;
	commands: CommandSummary[];
}

// GET /api/agents/{id}/prompt — current detection + prompt card.
export interface AgentPromptResp {
	state: string;
	kind?: string;
	confidence?: string;
	region?: string;
	evidence?: string;
	prompt?: AgentPromptBody | null;
}

// Full manifest — detail route only (adapter-manifest-format.md).
export interface CommandManifest {
	id: string;
	application: string;
	name: string;
	description: string;
	parameters?: CommandParam[];
	command: { executable: string; arguments: string[] };
	execution: { risk: string; confirmation: boolean; timeout_s: number; working_dir: string };
	context: { processes: string[]; files: string[] };
	tags?: string[];
	source: string;
	shadowed_by?: string;
}

export interface CommandParam {
	name: string;
	type: string; // resource | string | number | boolean | enum
	resource?: string;
	required?: boolean;
	flag?: string; // flag form, e.g. "--force"; absent = positional
	options?: string[];
	default?: unknown;
	description?: string;
}


// ---------- §13 agent bootstrap gallery ----------

export interface AgentLogo {
	src?: string;
	alt?: string;
	fallback?: string;
	color?: string;
}
export interface AgentLinks {
	homepage?: string;
	docs?: string;
	signup?: string;
	affiliate?: string;
}
export interface AgentLaunchSpec {
	argv: string[];
	env?: Record<string, string>;
	cwd?: string;
	resume_cmd?: string[];
	shell?: string;
	variants?: ProfileVariant[];
}
export interface AgentInstallMethod {
	id: string;
	label: string;
	argv?: string[];
	copy?: string;
	notes?: string;
	platforms?: string[];
	mutable?: boolean;
	available: boolean;
	reason?: string;
}
export interface AgentCatalogEntry {
	id: string;
	kind: 'agent' | 'runtime' | 'model' | string;
	name: string;
	tool?: string;
	publisher?: string;
	description?: string;
	executables?: string[];
	runtime?: string;
	model?: string;
	size?: string;
	license?: string;
	requirements?: string;
	min_free_gb?: number;
	reviewed_at?: string;
	disk_free_gb?: number;
	logo: AgentLogo;
	links: AgentLinks;
	launch: AgentLaunchSpec;
	install: AgentInstallMethod[];
	source: string;
	installed: boolean;
	running: boolean;
	runtime_installed?: boolean;
	model_installed?: boolean;
	unverified?: boolean;
	profile_id?: number;
}
export interface AgentCatalogResult {
	enabled: boolean;
	entries: AgentCatalogEntry[];
	count?: number;
	catalog_error?: boolean;
}
export interface CatalogLaunchResult {
	session: Session;
	profile_id: number;
	created_profile: boolean;
	argv: string[];
}
export interface CatalogInstallResult {
	session: Session;
	entry_id: string;
	method: string;
	argv: string[];
}

// ---------- §05 launch profiles ----------

// Named alternate argv — the +new menu's sub-selection rows.
export interface ProfileVariant {
	name: string;
	argv: string[];
}

export interface LaunchProfile {
	id: number;
	name: string;
	tool: string;
	project_id?: string;
	argv: string[];
	env: Record<string, string>;
	cwd: string;
	resume_cmd: string[] | null;
	shell: string;
	variants: ProfileVariant[] | null;
}

export interface ProfileInput {
	name: string;
	tool?: string;
	project_id?: string;
	argv: string[];
	env?: Record<string, string>;
	cwd?: string;
	resume_cmd?: string[];
	shell?: string;
	variants?: ProfileVariant[];
}

export interface LaunchOpts {
	resume?: boolean;
	project_id?: string;
	variant?: string;
	name?: string;
	cwd?: string;
	cols?: number;
	rows?: number;
	// ssh:<profile_id> selects a remote target — the same uniform
	// acceptance as direct spawns (§08); absent means local.
	target?: string;
}

export interface LaunchResult {
	session: Session;
	profile_id: number;
	argv: string[];
}

// ---------- §08 SSH targets ----------

export interface SSHProfile {
	id: number;
	name: string;
	host: string;
	port: number;
	user: string;
	auth_kind: 'agent' | 'key' | 'password';
	shell?: string;
	secret_ref?: string;
	has_key?: boolean;
	has_password?: boolean;
	conn_state?: string;
	conn_reason?: string;
	created_at: string;
	updated_at: string;
}

// key/password are write-only secret material — present means
// store-and-use, absent means untouched. secret_ref deliberately shares
// an already-stored secret across profiles (§08).
export interface SSHProfileInput {
	name: string;
	host: string;
	port?: number;
	user: string;
	auth_kind: 'agent' | 'key' | 'password';
	key?: string;
	password?: string;
	secret_ref?: string;
	shell?: string;
}

export interface SSHConnectResult {
	profile_id: number;
	state: string;
	reason: string;
}

// The 409 trust-decision material — detail of host_key_unknown /
// host_key_changed errors. The UI renders this verbatim: the operator
// verifies the fingerprint out-of-band before trusting, and a changed
// key shows both fingerprints so the mismatch is visible.
export interface SSHTrustDecision {
	key_type: string;
	fingerprint: string;
	stored_fingerprint?: string;
	key: string;
	host_port: string;
}

// isTrustError narrows an ApiError to a trust-decision 409 — the spawn/
// connect paths both surface it, and the trust prompt keys off it.
export function trustDecisionOf(e: unknown): { changed: boolean; detail: SSHTrustDecision } | null {
	if (!(e instanceof ApiError)) return null;
	if (e.code !== 'host_key_unknown' && e.code !== 'host_key_changed') return null;
	const d = e.detail as SSHTrustDecision | undefined;
	if (
		!d ||
		typeof d.fingerprint !== 'string' ||
		typeof d.key !== 'string' ||
		typeof d.key_type !== 'string' ||
		typeof d.host_port !== 'string'
	) {
		return null;
	}
	return { changed: e.code === 'host_key_changed', detail: d };
}

// ---------- §06 adapters ----------

// GET /api/adapters row — pin status feeding the unverified badge.
export interface AdapterPin {
	tool: string;
	constraint: string;
	verified_at: string;
	status: string; // verified | unverified | unknown
	seen_version?: string;
}

// ---------- §14 prompt builder ----------

export interface BuilderOption {
	value: string;
	label: string;
	fragment?: string;
}
export interface BuilderField {
	id: number;
	pack: string;
	key: string;
	label: string;
	type: 'select' | 'chips' | 'text' | 'number' | 'toggle';
	help: string;
	options: BuilderOption[];
	fragment: string;
	default: unknown;
	sort: number;
	enabled: boolean;
	origin: string;
	seed_version: number;
	customized_at?: string | null;
	created_at: string;
	updated_at: string;
	version: number;
}
export interface BuilderTemplate {
	id: number;
	pack: string;
	key: string;
	name: string;
	description: string;
	skeleton: string;
	values: Record<string, unknown>;
	sort: number;
	enabled: boolean;
	origin: string;
	seed_version: number;
	customized_at?: string | null;
	created_at: string;
	updated_at: string;
	version: number;
}
export interface BuilderPack {
	pack: string;
	fields: BuilderField[];
	templates: BuilderTemplate[];
}
export interface BuilderSchema {
	enabled: boolean;
	packs: BuilderPack[];
}
export interface BuilderSurfaceEntry {
	kind: string;
	name: string;
	source: string;
	detail?: string;
	scope?: string;
	transport?: string;
	executable?: string;
}
export interface BuilderSurface {
	enabled?: boolean;
	session_id: string;
	tool: string;
	entries: BuilderSurfaceEntry[];
	partial: boolean;
}

// ---------- §16 Project OS ----------

export interface Project {
	id: string;
	name: string;
	purpose: string;
	stage: string;
	repo_state: string;
	rigor: string;
	corpus_dir: string;
	instance: string;
	root_path: string;
	root_key: string;
	stack: Record<string, string>;
	agents: string[];
	surfaces: string[];
	bridges: string[];
	evidence: string[];
	open_questions: string[];
	created_by: string;
	created_at: string;
	updated_at: string;
	session_count?: number;
	needs_you_count?: number;
	active_scope_count?: number;
	overlap_count?: number;
	health_state?: string;
	health_capped?: boolean;
	health_high_count?: number;
	health_medium_count?: number;
	health_low_count?: number;
	health_info_count?: number;
	health_at?: string;
}

export interface ProjectListResult {
	enabled: boolean;
	projects: Project[];
}

export interface ProjectProfileInfo {
	profile: string;
	version: number;
	description: string;
	files: string[];
	bridges: string[];
}
export interface ProjectProfilesResult {
	enabled: boolean;
	profiles: ProjectProfileInfo[];
}

export interface ProjectEvidenceFact {
	code: string;
	path?: string;
	message: string;
	evidence: string;
}
export interface ProjectInspection {
	enabled?: boolean;
	valid: boolean;
	error?: string;
	path: string;
	root_key?: string;
	exists: boolean;
	is_dir: boolean;
	requires_create: boolean;
	git: boolean;
	existing: Record<string, string>;
	stack_evidence: ProjectEvidenceFact[];
	agents: string[];
	secret_file_count: number;
	enumeration_error?: string;
	open_questions: string[];
}

export interface ProjectMetadata {
	name: string;
	purpose?: string;
	stage?: string;
	repo_state?: string;
	rigor?: string;
	corpus_dir?: string;
	root_path: string;
	stack?: Record<string, string>;
	agents?: string[];
	surfaces?: string[];
	bridges?: string[];
	evidence?: string[];
	open_questions?: string[];
}
export interface ProjectCreateRequest extends ProjectMetadata {
	create_directory?: boolean;
	setup_workspace?: boolean;
	setup_profiles?: boolean;
}
export interface ProjectCreateResult {
	project: Project;
	workspace_id?: number;
	profiles_created: string[];
	profiles_existing: string[];
}

export interface ProjectPlanRequest extends ProjectMetadata {
	overrides?: Record<string, string>;
}
export interface ProjectOperation {
	path: string;
	action: string;
	merge: string;
	base_sha256?: string;
	after_sha256?: string;
	bytes: number;
	diff?: string;
	reason?: string;
}
export interface ProjectCorpusPlan {
	plan_hash: string;
	root_path: string;
	profile: string;
	operations: ProjectOperation[];
	warnings: string[];
}
export interface ProjectApplyResult {
	written: string[];
	bytes: number;
}

export interface ProjectFinding {
	code: string;
	severity: string;
	path: string;
	message: string;
	evidence: string;
	repair: string;
}
export interface ProjectHealthRun {
	id: string;
	project_id: string;
	trigger_kind: string;
	state: string;
	file_count: number;
	byte_count: number;
	capped: boolean;
	findings: ProjectFinding[];
	repair_prompt: string;
	error?: string;
	started_at: string;
	finished_at: string;
}
export interface ProjectScope {
	id: string;
	project_id: string;
	session_id: string;
	task_ref: string;
	scope_text: string;
	paths: string[];
	status: string;
	declared_by: string;
	created_at: string;
	updated_at: string;
	completed_at?: string;
}
export interface ProjectScopeInput {
	session_id: string;
	task_ref?: string;
	scope_text?: string;
	paths?: string[];
}
export interface ProjectOverlapWarning {
	scope_a: string;
	scope_b: string;
	session_a: string;
	session_b: string;
	path_a: string;
	path_b: string;
}
export interface ProjectSession {
	id: string;
	name: string;
	state: string;
	tool?: string;
	cwd?: string;
	created_at: string;
}
export interface ProjectDetail {
	project: Project;
	sessions: ProjectSession[];
	workspaces: Workspace[];
	launch_profiles: LaunchProfile[];
	scopes: ProjectScope[];
	health: ProjectHealthRun | null;
	overlap_warnings: ProjectOverlapWarning[];
}

// §15 node projections — mirrors the server's catalogued list/detail shape.
export interface NodeView {
	id: string;
	display_name: string;
	hostname: string;
	os_user: string;
	key_fingerprint: string;
	key_version: number;
	reachability: string;
	enrolled_at: string;
	build_version?: string;
	goos?: string;
	goarch?: string;
	install_mode?: string;
	control_protocol?: { min: number; max: number };
	host_protocol?: { min: number; max: number };
	pending_key?: { version: number; fingerprint: string };
	revoked_at?: string;
	revoke_reason?: string;
}

export interface EnrollmentView {
	id: number;
	candidate_node_id: string;
	expires_at: string;
	consumed_at?: string;
	consumed_key_fingerprint?: string;
	revoked_at?: string;
	tls_mode: string;
	created_by: string;
}

export interface NodeOperation {
	op_id: string;
	kind: string;
	state: string;
	stage: string;
	created_at: string;
	updated_at: string;
	node_id?: string;
	failure_class?: string;
	endpoint?: { host: string; user: string; port: number };
}

// §07 file manager shapes — entries are name-only (the caller knows the
// directory it listed); kind is the closed vocabulary.
export interface FileInstance {
	id: string;
	kind: string;
	label: string;
}

export interface FileEntryView {
	name: string;
	kind: string; // file | dir | symlink | other
	size: number;
	mod_time?: string;
	target?: string;
}

export interface FileBookmark {
	id: string;
	instance: string;
	path: string;
	label: string;
}

export interface FileTransfer {
	id: string;
	instance: string;
	direction: string;
	path: string;
	state: string; // queued | active | done | error | cancelled
	total_bytes?: number | null;
	completed_bytes: number;
	error?: string;
	generation: number;
	created_at?: string;
	updated_at?: string;
}

// fileReadBytes fetches the preview/read surface raw — the byte routes
// are octet-stream, never envelope JSON. truncated is honest through the
// server header.
export async function fileReadBytes(
	instance: string,
	path: string,
	off = 0
): Promise<{ bytes: Uint8Array; truncated: boolean }> {
	const res = await fetch(
		`/api/files/instances/${encodeURIComponent(instance)}/read?path=${encodeURIComponent(path)}&off=${off}`,
		{ credentials: 'same-origin' }
	);
	if (!res.ok) {
		const body = await res.json().catch(() => ({}));
		const e = body?.error ?? {};
		throw new ApiError(e.code ?? 'internal', res.status, e.message ?? res.statusText);
	}
	return {
		bytes: new Uint8Array(await res.arrayBuffer()),
		truncated: res.headers.get('X-Truncated') === 'true'
	};
}

// fileTransferDownloadURL is the transfer-scoped byte stream — opened
// directly as a navigation/anchor target so the browser streams without
// a memory copy.
export function fileTransferDownloadURL(id: string, off = 0): string {
	return `/api/files/transfers/${id}/download?off=${off}`;
}

// fileAdmitChunk pushes one offset-addressed chunk — pure binary body,
// offset in the catalogued header.
export async function fileAdmitChunk(id: string, off: number, chunk: Blob): Promise<void> {
	const res = await fetch(`/api/files/transfers/${id}/chunk`, {
		method: 'PUT',
		credentials: 'same-origin',
		headers: { 'X-Chunk-Offset': String(off) },
		body: chunk
	});
	if (!res.ok) {
		const body = await res.json().catch(() => ({}));
		const e = body?.error ?? {};
		throw new ApiError(e.code ?? 'internal', res.status, e.message ?? res.statusText);
	}
}
