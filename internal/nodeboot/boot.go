// Ref: .teos/sections/15-remote-node-daemon.md — SSH-assisted bootstrap.
// One brokered confirmed intent decomposes into auditable stages —
// probe, preflight, copy, verify, install, enroll, service, commit —
// each planned as structured executable-plus-argv, never an opaque
// remote shell script. The durable operation snapshots the normalized
// endpoint identity at validation time; every dial re-verifies the
// profile still resolves to exactly that endpoint. Retrying is
// idempotent at install-unit granularity; crashing leaves the op
// interrupted, never reconstructed as success.
package nodeboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/nodedist"
)

// Orchestrator runs assisted lifecycle operations. Operation state is
// durable in node_ops; the in-memory lock map only serializes live
// execution — a central crash leaves durable interrupted truth behind.
type Orchestrator struct {
	q     *gen.Queries
	conn  *conn.Manager
	dist  *nodedist.Store
	nodes *nodecentral.Manager
	br    *broker.Broker
	cfg   *config.Config

	mu      sync.Mutex
	running map[string]string // endpoint key → op id

	// emit fans operation deltas into the events bus — registered
	// `node.operation` frames, exactly the assisted-lifecycle scope
	emit func(map[string]any)
}

// SetEmitter wires the server-side events fanout.
func (o *Orchestrator) SetEmitter(fn func(map[string]any)) { o.emit = fn }

// emitOp projects one operation delta — never at keystroke frequency,
// only at durable lifecycle transitions.
func (o *Orchestrator) emitOp(st *opState, kind, state, stage, errClass string) {
	if o.emit == nil {
		return
	}
	payload := map[string]any{"op_id": st.opID, "kind": kind, "state": state}
	if st.nodeID != "" {
		payload["node_id"] = st.nodeID
	}
	if stage != "" {
		payload["stage"] = stage
	}
	if errClass != "" {
		payload["error_class"] = errClass
	}
	o.emit(payload)
}

func New(q *gen.Queries, cm *conn.Manager, dist *nodedist.Store, nodes *nodecentral.Manager, br *broker.Broker, cfg *config.Config) *Orchestrator {
	return &Orchestrator{
		q: q, conn: cm, dist: dist, nodes: nodes, br: br, cfg: cfg,
		running: map[string]string{},
	}
}

// ErrEndpointBusy is the honest serialization conflict — a concurrent
// assisted operation for the same endpoint never interleaves mutation.
var ErrEndpointBusy = errors.New("another assisted lifecycle operation is already running for this endpoint")

// machineKey is the serialization unit — machine identity as proven by
// verified host-key trust, plus the login user (installations are
// per-user, so distinct users on one machine are independent targets).
// The spelled endpoint is NOT machine identity: the same machine reached
// by different names or addresses must serialize, and trust verification
// means the operation provably interacts with exactly the machine whose
// key it pinned — distinct machines never share an honestly verified
// host key. The residual edge — one machine pinned under different key
// TYPES across spellings — is documented, never silent: coverage is
// strictly stronger than spelling ever was.
func machineKey(hostKeyFP, user string) string {
	return hostKeyFP + "|" + user
}

// InterruptSweep marks boot-time orphaned operations interrupted: a
// central crash dropped the SSH transport and therefore the operation's
// control evidence — central must not reconstruct success from intent.
func (o *Orchestrator) InterruptSweep(ctx context.Context) error {
	return o.q.InterruptActiveAssistedOps(ctx)
}

// stageEvidence is per-stage audit evidence in the op payload.
type stageEvidence struct {
	Name      string `json:"name"`
	StartedAt string `json:"started_at"`
	EndedAt   string `json:"ended_at,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// opState carries one execution's resolved facts.
type opState struct {
	opID       string
	kind       string // bootstrap/upgrade/uninstall — emission identity
	nodeID     string
	enrollID   string
	bundle     string // possession secret — memory only, never durable
	host       string
	port       int
	user       string
	hostKeyFP  string
	artifact   nodedist.Artifact
	acquired   *nodedist.Acquired
	profileID  int64
	remoteUser string // probed remote account — argv truth, never $USER assumption
	stages     []stageEvidence
}

// verifyEndpointUnchanged re-resolves the profile and compares the
// normalized endpoint identity against the durable snapshot — an edited
// or deleted profile is an operation conflict/interruption, never
// silent migration of a confirmed mutation to a different machine.
func (o *Orchestrator) verifyEndpointUnchanged(ctx context.Context, st *opState) error {
	row, err := o.q.GetSSHProfile(ctx, st.profileID)
	if err != nil {
		return fmt.Errorf("profile resolution lost mid-operation — conflict, not migration: %w", err)
	}
	if row.Host != st.host || int(row.Port) != st.port || row.User != st.user {
		return fmt.Errorf("profile endpoint mutated mid-operation (%s@%s:%d → %s@%s:%d) — conflict, never silent migration",
			st.user, st.host, st.port, row.User, row.Host, row.Port)
	}
	return nil
}

// claimEndpoint atomically checks and reserves the machine target — the
// check-and-claim is one critical section, so concurrent same-machine
// requests can never both pass (the durable open-op scan that follows
// covers cross-restart residue; the in-memory claim covers everything
// live). The caller owns the claim until either the executor's defer
// releases it on completion or the caller itself releases on a failure
// path before launch.
func (o *Orchestrator) claimEndpoint(key, opID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, busy := o.running[key]; busy {
		return false
	}
	o.running[key] = opID
	return true
}

// releaseEndpoint drops a claim whose operation never launched — the
// failure-path unwind between claim and executor start.
func (o *Orchestrator) releaseEndpoint(key string) {
	o.mu.Lock()
	delete(o.running, key)
	o.mu.Unlock()
}

// checkDurableBusy refuses when an open assisted operation already
// targets the endpoint — cross-restart residue the in-memory claim
// cannot see. Runs after the claim so the scan itself is serialized.
func (o *Orchestrator) checkDurableBusy(ctx context.Context, key string) error {
	active, err := o.q.ListOpenNodeOps(ctx)
	if err != nil {
		return err
	}
	for _, op := range active {
		if op.Kind == "bootstrap" || op.Kind == "upgrade" || op.Kind == "uninstall" {
			if machineKey(op.HostKeyFp, op.EndpointUser) == key {
				return ErrEndpointBusy
			}
		}
	}
	return nil
}

// mergePayload folds new evidence keys into the durable operation
// payload instead of overwriting — every stage's evidence survives the
// stages that follow it, because the payload is the operation's audit
// trail, not a scratchpad. Unparseable existing payload is preserved
// under a raw key rather than silently dropped.
func (o *Orchestrator) mergePayload(ctx context.Context, opID string, keys map[string]any) {
	existing := map[string]any{}
	if op, err := o.q.GetNodeOp(ctx, opID); err == nil && op.Payload != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(op.Payload), &parsed); err == nil {
			existing = parsed
		} else {
			existing["raw_prior_payload"] = op.Payload
		}
	}
	for k, v := range keys {
		existing[k] = v
	}
	payload, err := json.Marshal(existing)
	if err != nil {
		return
	}
	_ = o.q.UpdateNodeOpPayload(ctx, gen.UpdateNodeOpPayloadParams{
		Payload: string(payload), ID: opID,
	})
}
