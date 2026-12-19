// Ref: .teos/sections/15-remote-node-daemon.md — machine control frames.
// The node-control WebSocket vocabulary shared by central and the node.
// Control frames are compact JSON text messages; terminal payloads are
// binary stream frames. Unknown types, malformed required fields, or
// downgrade attempts are protocol errors, never tolerated drift.
package ncontrol

// ProtoMin/ProtoMax bound the control protocol range this implementation
// speaks; the host protocol range is negotiated independently. v1 is the
// Phase-07 machine protocol. v2 is additive: it carries the insert-no-enter
// classify round trip. Keeping the floor at 1 lets mixed generations share
// the original substrate; feature frames must be gated on the selected
// protocol rather than sent merely because the peer connected.
const (
	ProtoMin     = 1
	ProtoMax     = 2
	HostProtoMin = 1
	HostProtoMax = 2
)

// Control type vocabulary — the registered catalog names exactly.
const (
	// node→central
	THello             = "hello"
	TAuthResponse      = "auth_response"
	TInventory         = "inventory"
	TStreamState       = "stream_state"
	TStreamLoss        = "stream_loss"
	TInputAck          = "input_ack"
	TDetection         = "detection"
	TProbeRequest      = "probe_request"
	TProbeResult       = "probe_result"
	TSpawnResult       = "spawn_result"
	TExit              = "exit"
	TOpAck             = "op_ack"
	THostStatus        = "host_status"
	TRotateKeyResponse = "rotate_key_response"
	TClassifyResult    = "classify_result"
	// central→node
	TChallenge       = "challenge"
	TReady           = "ready"
	TInventoryAck    = "inventory_ack"
	TSpawn           = "spawn"
	TTerminate       = "terminate"
	TResize          = "resize"
	TStreamResume    = "stream_resume"
	TStreamClose     = "stream_close"
	TOutputGrant     = "output_grant"
	TInputFinalAck   = "input_final_ack"
	TScanRequest     = "scan_request"
	TClassifyRequest = "classify_request"
	TProbePermit     = "probe_permit"
	TProbeDeny       = "probe_deny"
	TRotateKey       = "rotate_key"
	TRotateKeyCommit = "rotate_key_commit"
	TRotateKeyAbort  = "rotate_key_abort"
	// both
	TError = "error"
)

// Binary stream types — input is central→node, output/snapshot node→central.
const (
	BOutput   = "output"
	BInput    = "input"
	BSnapshot = "snapshot"
)

// Envelope opens every control frame.
type Envelope struct {
	V    int    `json:"v"`
	Type string `json:"type"`
}

// ProtoRange is an inclusive min/max protocol span.
type ProtoRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// Build facts are node-reported operational metadata — display and
// diagnosis, never authorization proof.
type Build struct {
	Version string `json:"version"`
	GOOS    string `json:"goos"`
	GOARCH  string `json:"goarch"`
}

// Host facts ride hello/enrollment as reported metadata.
type HostFacts struct {
	Hostname string `json:"hostname"`
	OSUser   string `json:"os_user"`
	BootID   string `json:"boot_id"`
}

// Hello is the node's first frame: identity, protocol ranges, key
// version, random conn/nonce material, and diagnostic instance facts.
// Hostname/os-user facts are enrollment-time operational metadata; they
// do not ride the channel handshake.
type Hello struct {
	Envelope
	NodeID          string     `json:"node_id"`
	ControlProtocol ProtoRange `json:"control_protocol"`
	HostProtocol    ProtoRange `json:"host_protocol"`
	Build           Build      `json:"build"`
	KeyVersion      int        `json:"key_version"`
	ConnID          string     `json:"conn_id"`
	BootID          string     `json:"boot_id"`
	Instance        string     `json:"instance"`
	NodeNonce       string     `json:"node_nonce"`
}

// Challenge is central's nonce reply plus its own range/build.
type Challenge struct {
	Envelope
	CentralNonce    string     `json:"central_nonce"`
	ControlProtocol ProtoRange `json:"control_protocol"`
	Build           Build      `json:"build"`
}

// AuthResponse carries the maximum-overlap selection and the transcript
// signature proving possession of the node private key.
type AuthResponse struct {
	Envelope
	SelectedProtocol int    `json:"selected_protocol"`
	Signature        string `json:"signature"`
}

// Ready activates the channel: central time/build, negotiated protocol,
// and the key version central currently accepts.
type Ready struct {
	Envelope
	SelectedProtocol int   `json:"selected_protocol"`
	CentralTimeMS    int64 `json:"central_time_ms"`
	Build            Build `json:"build"`
	KeyVersion       int   `json:"key_version"`
}

// InputFinal is one finalized epoch's terminal positions.
type InputFinal struct {
	Epoch   uint64 `json:"epoch"`
	Seen    uint64 `json:"seen"`
	Applied uint64 `json:"applied"`
}

// InventorySession is one live session's reconciliation truth.
type InventorySession struct {
	SessionID    string       `json:"session_id"`
	Generation   string       `json:"generation_key"`
	Instance     string       `json:"generation_instance"`
	Cols         int          `json:"cols"`
	Rows         int          `json:"rows"`
	BaseSeq      uint64       `json:"base_seq"`
	NextSeq      uint64       `json:"next_seq"`
	InputEpoch   *uint64      `json:"input_epoch"`
	InputSeen    *uint64      `json:"input_seen"`
	InputApplied *uint64      `json:"input_applied"`
	InputFinal   []InputFinal `json:"input_final,omitempty"`
	// InputFinalEvictedThrough is the nullable eviction marker — positions
	// at/below it are bounded-coarse uncertainty, never exact-zero claims.
	InputFinalEvictedThrough *uint64 `json:"input_final_evicted_through,omitempty"`
}

// Tombstone is bounded exit evidence retained for reconciliation.
type Tombstone struct {
	SessionID   string `json:"session_id"`
	Generation  string `json:"generation_key"`
	Instance    string `json:"generation_instance"`
	Outcome     string `json:"outcome"`
	CodePresent bool   `json:"code_present"`
	Code        *int   `json:"code"`
	ExitedAt    string `json:"exited_at"` // node-local RFC3339 exit time
	BaseSeq     uint64 `json:"base_seq"`
	NextSeq     uint64 `json:"next_seq"`
}

// GenerationState is one host generation's lifecycle evidence — state
// exactly adopting/live/retiring/unmanaged/dead_crashed/dead_on_older_boot.
type GenerationState struct {
	Generation       string     `json:"generation_key"`
	Instance         string     `json:"generation_instance"`
	State            string     `json:"state"`
	BootID           string     `json:"boot_id"`
	Build            Build      `json:"build"`
	HostProtocol     ProtoRange `json:"host_protocol"`
	LiveSessions     int        `json:"live_sessions"`
	MetadataDegraded bool       `json:"metadata_degraded,omitempty"`
}

// SpawnEvidence is durable spawn-acceptance truth for acceptances still
// in flight or failed before PTY ownership — live/exited acceptances are
// represented by their session/tombstone entries instead.
type SpawnEvidence struct {
	SessionID string `json:"session_id"`
	Digest    string `json:"digest"`
	State     string `json:"state"` // in_flight|failed_before_ownership
}

// Inventory is the one logical reconciliation source per channel —
// ordered part/last fragmented under the inventory cap.
type Inventory struct {
	Envelope
	Part               int                `json:"part"`
	Last               bool               `json:"last"`
	BootID             string             `json:"boot_id,omitempty"`
	ControlBuild       Build              `json:"control_build,omitempty"`
	InstallMode        string             `json:"install_mode,omitempty"`
	Sessions           []InventorySession `json:"sessions,omitempty"`
	Tombstones         []Tombstone        `json:"tombstones,omitempty"`
	Generations        []GenerationState  `json:"generations,omitempty"`
	SpawnEvidence      []SpawnEvidence    `json:"spawn_evidence,omitempty"`
	InputFinalOverflow bool               `json:"input_final_overflow,omitempty"`
	MetadataLoss       bool               `json:"metadata_loss,omitempty"`
	TombstoneOverflow  bool               `json:"tombstone_overflow,omitempty"`
	JournalDegraded    bool               `json:"journal_degraded,omitempty"`
}

// InventoryEntryAck acknowledges input-final evidence per session.
type InventoryEntryAck struct {
	SessionID    string `json:"session_id"`
	ThroughEpoch uint64 `json:"through_epoch"`
}

// GenerationAck identifies one exact generation incarnation.
type GenerationAck struct {
	Generation string `json:"generation_key"`
	Instance   string `json:"generation_instance"`
}

// InventoryAck is crash-safe incorporation acknowledgment — sent only
// after central has durably recorded the evidence.
type InventoryAck struct {
	Envelope
	ConnID             string              `json:"conn_id"`
	ReconciledSessions []string            `json:"reconciled_sessions,omitempty"`
	TombstonesAcked    []string            `json:"tombstones_acked,omitempty"`
	GenerationsAcked   []GenerationAck     `json:"generations_acked,omitempty"`
	InputFinalAcked    []InventoryEntryAck `json:"input_final_acked,omitempty"`
}

// Spawn is the idempotent brokered process-spawn intent.
type Spawn struct {
	Envelope
	OpID       string            `json:"op_id"`
	SessionID  string            `json:"session_id"`
	Shell      string            `json:"shell"`
	Argv       []string          `json:"argv"`
	Env        map[string]string `json:"env,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Cols       int               `json:"cols"`
	Rows       int               `json:"rows"`
	InputEpoch uint64            `json:"input_epoch"`
	Output     SpawnOutput       `json:"output"`
	BoundTool  string            `json:"bound_tool,omitempty"`
	Detection  SpawnDetection    `json:"detection,omitempty"`
}

// SpawnDetection propagates central's trigger-gate/scan-scope runtime
// policy — never process-spawn identity.
type SpawnDetection struct {
	QuiescenceMS   int `json:"quiescence_ms,omitempty"`
	ScanBottomRows int `json:"scan_bottom_rows,omitempty"`
}

// SpawnOutput is the initial mirror/credit policy of a spawn.
type SpawnOutput struct {
	Cursor    uint64 `json:"cursor"`
	GrantUpto uint64 `json:"grant_upto"`
	BufferKB  int    `json:"buffer_kb,omitempty"`
}

// SpawnResult is spawn truth: spawned means PTY created and ownership
// accepted — never prompt or aliveness claims.
type SpawnResult struct {
	Envelope
	OpID       string  `json:"op_id"`
	SessionID  string  `json:"session_id"`
	Generation string  `json:"generation_key"`
	Instance   string  `json:"generation_instance"`
	Outcome    string  `json:"outcome"` // exactly spawned|failed
	ErrorClass *string `json:"error_class"`
}

// Terminate is termination intent — idempotent at the session level.
type Terminate struct {
	Envelope
	OpID      string `json:"op_id"`
	SessionID string `json:"session_id"`
}

// OpAck means the instruction reached the owning control/host path —
// never process-exit truth.
type OpAck struct {
	Envelope
	OpID       string  `json:"op_id"`
	SessionID  string  `json:"session_id,omitempty"`
	Accepted   bool    `json:"accepted"`
	ErrorClass *string `json:"error_class"`
}

// Resize carries desired dimensions — latest-wins within one channel.
type Resize struct {
	Envelope
	SessionID string `json:"session_id"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// StreamResume is the mandatory per-live-session reconciliation frame:
// byte cursor, credit grant, snapshot intent, and the new input epoch
// in one atomic boundary. A null cursor is the cold-central-start form:
// node first sends stream_state plus snapshot when available, then
// replays only retained ring bytes from base_seq.
type StreamResume struct {
	Envelope
	SessionID  string  `json:"session_id"`
	Cursor     *uint64 `json:"cursor"`
	GrantUpto  uint64  `json:"grant_upto"`
	Snapshot   bool    `json:"want_snapshot"`
	InputEpoch uint64  `json:"input_epoch"`
}

// StreamState is per-session resume truth.
type StreamState struct {
	Envelope
	SessionID                string       `json:"session_id"`
	Generation               string       `json:"generation_key"`
	Instance                 string       `json:"generation_instance"`
	Cols                     int          `json:"cols"`
	Rows                     int          `json:"rows"`
	BaseSeq                  uint64       `json:"base_seq"`
	NextSeq                  uint64       `json:"next_seq"`
	InputEpoch               *uint64      `json:"input_epoch"`
	InputSeen                *uint64      `json:"input_seen"`
	InputApplied             *uint64      `json:"input_applied"`
	InputFinal               []InputFinal `json:"input_final,omitempty"`
	InputFinalEvictedThrough *uint64      `json:"input_final_evicted_through,omitempty"`
	SnapshotID               *string      `json:"snapshot_id"`
	SnapshotErr              *string      `json:"snapshot_error"`
}

// StreamClose is mirror flow control — never process termination.
type StreamClose struct {
	Envelope
	SessionID string `json:"session_id"`
}

// StreamLoss is the explicit output-loss frame.
type StreamLoss struct {
	Envelope
	SessionID   string  `json:"session_id"`
	LostFrom    uint64  `json:"lost_from"`
	LostTo      uint64  `json:"lost_to"`
	BaseSeq     uint64  `json:"base_seq"`
	NextSeq     uint64  `json:"next_seq"`
	RepairSeq   uint64  `json:"repair_seq"`
	SnapshotID  *string `json:"snapshot_id"`
	SnapshotErr *string `json:"snapshot_error"`
}

// OutputGrant is the absolute-exclusive credit frontier increment.
type OutputGrant struct {
	Envelope
	SessionID string `json:"session_id"`
	GrantUpto uint64 `json:"grant_upto"`
}

// InputAck is the cumulative input-acceptance acknowledgment.
type InputAck struct {
	Envelope
	SessionID  string `json:"session_id"`
	Epoch      uint64 `json:"epoch"`
	AppliedSeq uint64 `json:"applied_seq"`
}

// InputFinalAck is the only message letting the node drop finalized
// epoch evidence.
type InputFinalAck struct {
	Envelope
	SessionID    string `json:"session_id"`
	ThroughEpoch uint64 `json:"through_epoch"`
}

// Exit is process-death truth: exact outcome, no invented codes.
type Exit struct {
	Envelope
	SessionID   string `json:"session_id"`
	Generation  string `json:"generation_key"`
	Instance    string `json:"generation_instance"`
	Outcome     string `json:"outcome"` // exit|terminated|host_lost
	CodePresent bool   `json:"code_present"`
	Code        *int   `json:"code"`
	ExitedAt    string `json:"exited_at"` // node-local RFC3339 exit time
	BaseSeq     uint64 `json:"base_seq"`
	NextSeq     uint64 `json:"next_seq"`
}

// ScanRequest is the browser/view-driven on-demand scan.
type ScanRequest struct {
	Envelope
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// ClassifyRequest is central's insert-no-enter input-context
// classification request (ADR-015 amendment) — node-local evaluation,
// class labels only ever cross the wire, never screen content or argv.
type ClassifyRequest struct {
	Envelope
	OpID      string `json:"op_id"`
	SessionID string `json:"session_id"`
}

// ClassifyResult is the classification answer — exactly one of Class
// (canonical_input, shell_line_editing, agent_composer) or Denial (the
// shared insert denial vocabulary, plus unknown_session when the node
// owns no such session).
type ClassifyResult struct {
	Envelope
	OpID      string `json:"op_id"`
	SessionID string `json:"session_id"`
	Class     string `json:"class,omitempty"`
	Denial    string `json:"denial,omitempty"`
}

// Detection is edge-triggered evaluated detection — the small evaluated
// metadata shape, never bulk screen content. Positions correlate the
// evaluation to exact output/input truth; the node timestamp is
// diagnostic only (central receipt time orders).
type Detection struct {
	Envelope
	SessionID       string            `json:"session_id"`
	GateID          string            `json:"gate_id,omitempty"`
	Trigger         string            `json:"trigger"`
	State           string            `json:"state"`
	Kind            string            `json:"kind,omitempty"`
	Confidence      string            `json:"confidence,omitempty"`
	Evidence        string            `json:"evidence,omitempty"`
	Process         *DetectionProcess `json:"process,omitempty"`
	Tool            string            `json:"tool,omitempty"`
	Pin             *DetectionPin     `json:"pin,omitempty"`
	Prompt          *DetectionPrompt  `json:"prompt,omitempty"`
	OutputSeq       uint64            `json:"output_seq"`
	InputEpoch      uint64            `json:"input_epoch,omitempty"`
	InputAppliedSeq uint64            `json:"input_applied_seq,omitempty"`
	TimeMS          int64             `json:"time_ms"`
}

// DetectionProcess is the foreground binding — name/pid/pgid, never argv.
type DetectionProcess struct {
	PID  int    `json:"pid"`
	PGID int    `json:"pgid"`
	Name string `json:"name"`
}

// DetectionPin is target-correct pin evidence for the remote executable —
// central never substitutes its local adapter_pins truth for a node.
type DetectionPin struct {
	Constraint      string `json:"constraint,omitempty"`
	VerifiedAt      string `json:"verified_at,omitempty"`
	InputVerifiedAt string `json:"input_verified_at,omitempty"`
	Status          string `json:"status"`
	SeenVersion     string `json:"seen_version,omitempty"`
}

// DetectionPrompt is the extracted question — the same small
// adapter-produced shape used locally. Exact input bytes ride only when
// a verified target-correct pin enables them (§15); they remain display
// metadata — the browser sends them through the ordinary input path.
type DetectionPrompt struct {
	Kind    string                  `json:"kind"`
	Title   string                  `json:"title"`
	Options []DetectionPromptOption `json:"options"`
}

// DetectionPromptOption is one presented choice.
type DetectionPromptOption struct {
	Label   string `json:"label"`
	Hint    string `json:"hint,omitempty"`
	Input   string `json:"input,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// ProbeRequest is the adapter pin-probe approval request — the probe ID
// is the idempotence key across reconnects; the executable must be the
// absolute target-process executable truth, never a PATH guess.
type ProbeRequest struct {
	Envelope
	ProbeID    string   `json:"probe_id"`
	SessionID  string   `json:"session_id"`
	Tool       string   `json:"tool"`
	Executable string   `json:"executable"`
	ArgvShape  []string `json:"argv_shape"`
	Reason     string   `json:"reason"`
}

// ProbePermit is the single-use channel-incarnation-scoped license.
type ProbePermit struct {
	Envelope
	ProbeID string `json:"probe_id"`
}

// ProbeDeny refuses the probe with a stable reason class.
type ProbeDeny struct {
	Envelope
	ProbeID string `json:"probe_id"`
	Reason  string `json:"reason"`
}

// ProbeResult is parsed version/status class — never raw output.
type ProbeResult struct {
	Envelope
	ProbeID    string `json:"probe_id"`
	SessionID  string `json:"session_id"`
	Outcome    string `json:"outcome"`
	Version    string `json:"version,omitempty"`
	ErrorClass string `json:"error_class,omitempty"`
}

// HostStatus is generation-scoped lifecycle evidence.
type HostStatus struct {
	Envelope
	Generation   string `json:"generation_key"`
	Instance     string `json:"generation_instance"`
	Lifecycle    string `json:"lifecycle"`
	LiveSessions int    `json:"live_sessions"`
	Reason       string `json:"reason,omitempty"`
	TimeMS       int64  `json:"time_ms"`
}

// RotateKey initiates or idempotently continues the rotation state
// machine; nonce is 16 random bytes as 32 lowercase hex.
type RotateKey struct {
	Envelope
	RotationNonce string `json:"rotation_nonce"`
	NewKeyVersion int    `json:"new_key_version"`
}

// RotateKeyResponse is the node's dual-signed rotation proof — both the
// old and new key sign the canonical rotation transcript.
type RotateKeyResponse struct {
	Envelope
	RotationNonce string `json:"rotation_nonce"`
	OldKeyVersion int    `json:"old_key_version"`
	NewKeyVersion int    `json:"new_key_version"`
	NewPublicKey  string `json:"new_public_key"` // base64url raw key
	OldSignature  string `json:"old_signature"`  // base64url
	NewSignature  string `json:"new_signature"`  // base64url
}

// RotateKeyCommit promotes the pending key.
type RotateKeyCommit struct {
	Envelope
	RotationNonce string `json:"rotation_nonce"`
	NewKeyVersion int    `json:"new_key_version"`
}

// RotateKeyAbort abandons the staged rotation before commit_in_progress.
type RotateKeyAbort struct {
	Envelope
	RotationNonce string `json:"rotation_nonce"`
	NewKeyVersion int    `json:"new_key_version"`
}

// Error is the shared error object — stable machine class, bounded
// secret-free diagnostic text.
type Error struct {
	Envelope
	Code      string `json:"code"`
	Message   string `json:"message"`
	OpID      string `json:"op_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// BinaryHeader is the JSON header of a binary stream frame. Every stream
// header carries v/type/session_id/seq; input adds epoch; snapshots add
// snapshot_id/purpose/encoding.
type BinaryHeader struct {
	V          int    `json:"v"`
	Type       string `json:"type"`
	SessionID  string `json:"session_id"`
	Seq        uint64 `json:"seq"`
	Epoch      uint64 `json:"epoch,omitempty"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	Purpose    string `json:"purpose,omitempty"`
	Encoding   string `json:"encoding,omitempty"`
}
