// Frame type vocabulary — the registered host-control IPC contract
// (.teos/conventions/websocket-message-catalog.md). Field spellings follow
// §15's prose names exactly; both planes are versioned together.
package hcontrol

// Protocol is the independently versioned host-control protocol. v1 is the
// initial contract; v2 is additive and carries insert-no-enter input-context
// classification. Selection is maximum-overlap with downgrade rejection;
// v2-only frames must never be sent on a v1 connection.
const (
	ProtoMin = 1
	ProtoMax = 2
)

// Control frame types — control→host.
const (
	THostReady       = "host_ready"
	TSpawn           = "spawn"
	TTerminate       = "terminate"
	TResize          = "resize"
	TStreamResume    = "stream_resume"
	TStreamClose     = "stream_close"
	TOutputGrant     = "output_grant"
	TInputReset      = "input_reset"
	TInputFinalAck   = "input_final_ack"
	TScanRequest     = "scan_request"
	TSnapshotRequest = "snapshot_request"
	TClassifyRequest = "classify_request"
	TRetireWhenEmpty = "retire_when_empty"
)

// Control frame types — host→control.
const (
	THostHello        = "host_hello"
	THostInventory    = "host_inventory"
	TSpawnResult      = "spawn_result"
	TExit             = "exit"
	TStreamState      = "stream_state"
	TStreamLoss       = "stream_loss"
	TInputAck         = "input_ack"
	TGateEvent        = "gate_event"
	TClassifyEvidence = "classify_evidence"
	THostStatus       = "host_status"
	TError            = "error"
)

// Binary stream types.
const (
	BInput    = "input"
	BOutput   = "output"
	BSnapshot = "snapshot"
)

// Snapshot purposes — repair is the only valid purpose central-side;
// detection rides host IPC only (7.06).
const (
	PurposeRepair    = "repair"
	PurposeDetection = "detection"
)

// Snapshot encodings.
const EncodingGridGzip = "screen-grid.v1+gzip"

// Exit outcomes — a missing code is never replaced with zero.
const (
	OutcomeExit       = "exit"
	OutcomeTerminated = "terminated"
)

// Spawn outcomes.
const (
	Spawned = "spawned"
	Failed  = "failed"
)

// Generation lifecycle values (§15).
const (
	LifecycleAdopting  = "adopting"
	LifecycleLive      = "live"
	LifecycleRetiring  = "retiring"
	LifecycleUnmanaged = "unmanaged"
)

// Envelope is the common control-frame prefix: v is the frame-envelope
// schema version (not the negotiated protocol) and type is required.
type Envelope struct {
	V    int    `json:"v"`
	Type string `json:"type"`
}

// HostHello is the host's first frame: exact generation/instance/boot/
// build/protocol facts control validates before answering host_ready.
type HostHello struct {
	Envelope
	Generation string `json:"generation"`
	Instance   string `json:"instance"`
	BootID     string `json:"boot_id"`
	Build      string `json:"build"`
	ProtoMin   int    `json:"proto_min"`
	ProtoMax   int    `json:"proto_max"`
}

// HostReady completes the handshake: independently recomputed selected
// protocol plus control build/protocol metadata.
type HostReady struct {
	Envelope
	Protocol        int    `json:"protocol"`
	ControlBuild    string `json:"control_build"`
	ControlProtoMin int    `json:"control_proto_min"`
	ControlProtoMax int    `json:"control_proto_max"`
}

// Spawn is the brokered process-spawn intent — the exact §15 envelope.
type Spawn struct {
	Envelope
	OpID       string            `json:"op_id"`
	SessionID  string            `json:"session_id"`
	Cols       int               `json:"cols"`
	Rows       int               `json:"rows"`
	Cwd        string            `json:"cwd"`
	Shell      string            `json:"shell"`
	Argv       []string          `json:"argv"`
	Env        map[string]string `json:"env"`
	BoundTool  string            `json:"bound_tool"`
	InputEpoch uint64            `json:"input_epoch"`
	Output     SpawnOutput       `json:"output"`
	Detection  SpawnDetection    `json:"detection"`
}

// SpawnOutput carries cursor/credit/ring-cap transport policy — never
// process-spawn identity.
type SpawnOutput struct {
	Cursor    uint64 `json:"cursor"`
	GrantUpto uint64 `json:"grant_upto"`
	BufferKB  int    `json:"buffer_kb"`
}

// SpawnDetection propagates central's trigger-gate/scan-scope runtime
// policy — evaluation itself lands in 7.06.
type SpawnDetection struct {
	QuiescenceMS   int `json:"quiescence_ms"`
	ScanBottomRows int `json:"scan_bottom_rows"`
}

// SpawnResult is host-plane spawn truth: spawned means PTY created,
// ownership accepted, exec initiation observed — nothing more.
type SpawnResult struct {
	Envelope
	OpID       string `json:"op_id"`
	SessionID  string `json:"session_id"`
	Outcome    string `json:"outcome"` // spawned | failed
	ErrorClass string `json:"error_class,omitempty"`
	Generation string `json:"generation"`
	Instance   string `json:"instance"`
}

// Terminate is operator termination intent — real PTY process-group
// semantics (TERM → grace → KILL).
type Terminate struct {
	Envelope
	OpID      string `json:"op_id"`
	SessionID string `json:"session_id"`
}

// Resize carries already-clamped desired dimensions; the host re-clamps
// to the protocol maximum and reports applied truth.
type Resize struct {
	Envelope
	SessionID string `json:"session_id"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// StreamResume carries the output cursor/credit/snapshot intent half of
// central's atomic resume boundary (input_reset carries the epoch half).
type StreamResume struct {
	Envelope
	SessionID string `json:"session_id"`
	Cursor    uint64 `json:"cursor"`
	GrantUpto uint64 `json:"grant_upto"`
	Snapshot  bool   `json:"snapshot"`
}

// StreamClose pauses output relay only — never PTY death, ring stop, or
// input-truth closure.
type StreamClose struct {
	Envelope
	SessionID string `json:"session_id"`
}

// OutputGrant advances the absolute exclusive credit frontier.
type OutputGrant struct {
	Envelope
	SessionID string `json:"session_id"`
	GrantUpto uint64 `json:"grant_upto"`
}

// InputReset is the reconciled epoch open plus the central conn_id
// boundary authorizing finalization of the prior epoch.
type InputReset struct {
	Envelope
	SessionID  string `json:"session_id"`
	InputEpoch uint64 `json:"input_epoch"`
	ConnID     string `json:"conn_id"`
}

// InputFinalAck drops finalized epoch evidence through the named epoch.
type InputFinalAck struct {
	Envelope
	SessionID    string `json:"session_id"`
	ThroughEpoch uint64 `json:"through_epoch"`
}

// ScanRequest forwards an on-demand scan to the host gate (evaluation
// lands in 7.06; the frame is protocol-complete now).
type ScanRequest struct {
	Envelope
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// SnapshotRequest asks for a fresh repair capture at the host-selected
// frontier. The host assigns the snapshot ID at capture time.
type SnapshotRequest struct {
	Envelope
	SessionID string `json:"session_id"`
	Purpose   string `json:"purpose"`
}

// ClassifyRequest asks the host to classify the session's live input
// context for an insert-no-enter invocation (ADR-015 amendment) — master
// line discipline, foreground binding, and screen state gathered at
// invocation time, never cached.
type ClassifyRequest struct {
	Envelope
	OpID      string `json:"op_id"`
	SessionID string `json:"session_id"`
}

// ClassifyEvidence is the host's base classification answer — the class
// or denial from the shared insert vocabulary plus the foreground
// identity control's composer evaluation needs. Name/pid/pgid only —
// argv never crosses the host boundary, exactly the machine socket's
// privacy shape.
type ClassifyEvidence struct {
	Envelope
	OpID      string `json:"op_id"`
	SessionID string `json:"session_id"`
	Class     string `json:"class,omitempty"`
	Denial    string `json:"denial,omitempty"`
	FgPID     int    `json:"fg_pid,omitempty"`
	FgPGID    int    `json:"fg_pgid,omitempty"`
	FgName    string `json:"fg_name,omitempty"`
	// ScanGateID correlates the invocation-time composer capture the host
	// emits immediately after a base denial. The capture is synchronous at
	// classification handling time; control must never settle composer
	// evidence from an uncorrelated scan already queued before invocation.
	ScanGateID string `json:"scan_gate_id,omitempty"`
}

// RetireWhenEmpty asks the generation to drain: no new sessions, exit
// after the last exit — never a forced kill.
type RetireWhenEmpty struct {
	Envelope
}

// InputFinal is one finalized epoch's terminal positions.
type InputFinal struct {
	Epoch   uint64 `json:"epoch"`
	Seen    uint64 `json:"seen"`
	Applied uint64 `json:"applied"`
}

// InventorySession is one live/starting session's reconciliation truth.
type InventorySession struct {
	SessionID    string       `json:"session_id"`
	Cols         int          `json:"cols"`
	Rows         int          `json:"rows"`
	BaseSeq      uint64       `json:"base_seq"`
	NextSeq      uint64       `json:"next_seq"`
	InputEpoch   *uint64      `json:"input_epoch"` // null after local finalization
	InputSeen    *uint64      `json:"input_seen"`  // positions in the open epoch
	InputApplied *uint64      `json:"input_applied"`
	InputFinal   []InputFinal `json:"input_final,omitempty"`
	// InputFinalEvictedThrough names the highest evicted epoch when cap
	// eviction dropped exact evidence for this session — null means no
	// eviction. Central treats positions at/below it as bounded-coarse
	// uncertainty, never as exact zero input.
	InputFinalEvictedThrough *uint64 `json:"input_final_evicted_through,omitempty"`
}

// Tombstone is bounded exit evidence retained for reconciliation.
type Tombstone struct {
	SessionID   string `json:"session_id"`
	Generation  string `json:"generation"`
	Instance    string `json:"instance"`
	Outcome     string `json:"outcome"`
	CodePresent bool   `json:"code_present"`
	Code        *int   `json:"code"`
	ExitTimeMS  int64  `json:"exit_time_ms"`
	BaseSeq     uint64 `json:"base_seq"`
	NextSeq     uint64 `json:"next_seq"`
}

// FailedSpawn is spawn-acceptance evidence for a spawn that failed before
// PTY ownership.
type FailedSpawn struct {
	SessionID  string `json:"session_id"`
	Digest     string `json:"digest"`
	ErrorClass string `json:"error_class"`
}

// HostInventory is the one logical local reconciliation source per
// connection — ordered part/last fragmentation, empty means explicit
// absence rather than timing ambiguity.
type HostInventory struct {
	Envelope
	Part         int                `json:"part"`
	Last         bool               `json:"last"`
	Generation   string             `json:"generation"`
	Instance     string             `json:"instance"`
	BootID       string             `json:"boot_id"`
	Build        string             `json:"build"`
	ProtoMin     int                `json:"proto_min"`
	ProtoMax     int                `json:"proto_max"`
	Retiring     bool               `json:"retiring"`
	Sessions     []InventorySession `json:"sessions,omitempty"`
	Tombstones   []Tombstone        `json:"tombstones,omitempty"`
	FailedSpawns []FailedSpawn      `json:"failed_spawns,omitempty"`
	// Degradation facts — absence is not proof of health.
	TombstoneOverflow  bool `json:"tombstone_overflow,omitempty"`
	InputFinalOverflow bool `json:"input_final_overflow,omitempty"`
	MetadataLoss       bool `json:"metadata_loss,omitempty"`
}

// Exit is host-reported session exit truth.
type Exit struct {
	Envelope
	SessionID   string `json:"session_id"`
	Outcome     string `json:"outcome"` // exit | terminated
	CodePresent bool   `json:"code_present"`
	Code        *int   `json:"code"`
	ExitTimeMS  int64  `json:"exit_time_ms"`
	BaseSeq     uint64 `json:"base_seq"`
	NextSeq     uint64 `json:"next_seq"`
}

// StreamState is per-session resume truth.
type StreamState struct {
	Envelope
	SessionID    string       `json:"session_id"`
	Generation   string       `json:"generation"`
	Instance     string       `json:"instance"`
	Cols         int          `json:"cols"`
	Rows         int          `json:"rows"`
	BaseSeq      uint64       `json:"base_seq"`
	NextSeq      uint64       `json:"next_seq"`
	InputEpoch   *uint64      `json:"input_epoch"`
	InputSeen    *uint64      `json:"input_seen"`
	InputApplied *uint64      `json:"input_applied"`
	InputFinal   []InputFinal `json:"input_final,omitempty"`
	// InputFinalEvictedThrough carries the same per-session eviction
	// marker as inventory — resume truth is incomplete without it.
	InputFinalEvictedThrough *uint64 `json:"input_final_evicted_through,omitempty"`
	SnapshotID               string  `json:"snapshot_id,omitempty"`
	SnapshotErr              string  `json:"snapshot_error,omitempty"`
}

// StreamLoss is the explicit output-loss frame: inclusive lost interval,
// absolute exclusive repair frontier, nullable snapshot identity/error.
type StreamLoss struct {
	Envelope
	SessionID   string `json:"session_id"`
	LostFrom    uint64 `json:"lost_from"`
	LostTo      uint64 `json:"lost_to"`
	BaseSeq     uint64 `json:"base_seq"`
	NextSeq     uint64 `json:"next_seq"`
	RepairSeq   uint64 `json:"repair_seq"`
	SnapshotID  string `json:"snapshot_id,omitempty"`
	SnapshotErr string `json:"snapshot_error,omitempty"`
}

// GateEvent is the correlated trigger evidence for one authorized scan —
// the host owns the trigger surface; node-control evaluates adapters over
// the accompanying detection snapshot. When Snapshot is "available" the
// next ordered binary frame for the session is the detection-purpose
// snapshot whose header carries the same gate_id and whose seq equals
// OutputSeq exactly — a mismatch discards the evaluation as inconsistent.
type GateEvent struct {
	Envelope
	SessionID       string      `json:"session_id"`
	GateID          string      `json:"gate_id"`
	Trigger         string      `json:"trigger"`
	OutputSeq       uint64      `json:"output_seq"`
	InputEpoch      uint64      `json:"input_epoch,omitempty"`
	InputAppliedSeq uint64      `json:"input_applied_seq,omitempty"`
	Process         GateProcess `json:"process"`
	Snapshot        string      `json:"snapshot"` // "available" | "unavailable"
	SnapshotErr     string      `json:"snapshot_error,omitempty"`
}

// GateProcess is the foreground binding evidence at trigger time —
// name/pid/pgid only, never argv.
type GateProcess struct {
	PID  int    `json:"pid"`
	PGID int    `json:"pgid"`
	Name string `json:"name"`
}

// InputAck is the cumulative input-acceptance acknowledgment.
type InputAck struct {
	Envelope
	SessionID string `json:"session_id"`
	Epoch     uint64 `json:"epoch"`
	Applied   uint64 `json:"applied"`
}

// HostStatus is generation-scoped lifecycle/degradation edge evidence.
type HostStatus struct {
	Envelope
	Generation   string `json:"generation"`
	Instance     string `json:"instance"`
	BootID       string `json:"boot_id"`
	Build        string `json:"build"`
	ProtoMin     int    `json:"proto_min"`
	ProtoMax     int    `json:"proto_max"`
	Lifecycle    string `json:"lifecycle"`
	LiveSessions int    `json:"live_sessions"`
	Reason       string `json:"reason,omitempty"`
	TimeMS       int64  `json:"time_ms"`
}

// Error is the shared error object — code is a stable machine-protocol
// class; message is bounded secret-free diagnostic text.
type Error struct {
	Envelope
	Code      string `json:"code"`
	Message   string `json:"message"`
	OpID      string `json:"op_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// BinaryHeader is the JSON header of a class-2 frame. Every stream header
// carries v/type/session_id/seq; input adds epoch; snapshots add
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
	// GateID correlates a detection-purpose snapshot to its gate event —
	// present only when purpose is "detection".
	GateID string `json:"gate_id,omitempty"`
}
