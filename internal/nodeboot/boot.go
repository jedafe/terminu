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

// endpointKey is the serialization unit — the normalized transport
// identity, never a mutable profile row id.
func endpointKey(host string, port int, user string) string {
	return fmt.Sprintf("%s@%s:%d", user, host, port)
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
