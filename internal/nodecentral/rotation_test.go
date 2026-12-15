package nodecentral

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// rotationNode enrolls a node and returns its ID — the base truth every
// recovery test builds durable rotation state on.
func rotationNode(t *testing.T, m *Manager) string {
	t.Helper()
	_, req, _ := mintAndBuildRequest(t, m)
	resp, err := m.ConsumeEnrollment(context.Background(), req)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	return resp.NodeID
}

// writtenFrames decodes every captured control frame in order.
func writtenFrames(t *testing.T, ws *fakeWS) []any {
	t.Helper()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	out := make([]any, 0, len(ws.frames))
	for _, raw := range ws.frames {
		f, err := ncontrol.DecodeControl(raw)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		out = append(out, f)
	}
	return out
}

// findFrame returns the first frame of type T in the written sequence.
func findFrame[T any](frames []any) (T, bool) {
	for _, f := range frames {
		if typed, ok := f.(T); ok {
			return typed, true
		}
	}
	var zero T
	return zero, false
}

func allocateRotation(t *testing.T, q *gen.Queries, nodeID string, nonce string, version int) {
	t.Helper()
	n, err := q.AllocateNodeRotation(context.Background(), gen.AllocateNodeRotationParams{
		PendingKeyVersion: sql.NullInt64{Int64: int64(version), Valid: true},
		PendingKeyNonce:   sql.NullString{String: nonce, Valid: true},
		HighestKeyVersion: int64(version),
		ID:                nodeID,
	})
	if err != nil || n == 0 {
		t.Fatalf("allocate: n=%d err=%v", n, err)
	}
}

// Ref: §15 step 7 — `requested` recovery retransmits the same nonce/version
// because node-side staging is idempotent for exactly that pair.
func TestResumeRotationRequestedRetransmitsSame(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	allocateRotation(t, q, nodeID, "nonce-r", 2)
	ws := &fakeWS{}
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", closed: make(chan struct{})}
	m.resumeRotation(context.Background(), ch)
	frame := ws.last(t)
	rk, ok := frame.(*ncontrol.RotateKey)
	if !ok {
		t.Fatalf("requested recovery must retransmit rotate_key, got %T", frame)
	}
	if rk.RotationNonce != "nonce-r" || rk.NewKeyVersion != 2 {
		t.Fatalf("retransmit must carry the exact durable pair, got nonce=%q version=%d", rk.RotationNonce, rk.NewKeyVersion)
	}
}

// Ref: §15 step 7 — `verified` recovery proceeds to the commit-mark step:
// the node cannot lawfully have activated, so the point-of-no-return write
// plus commit transmission is the correct resumption.
func TestResumeRotationVerifiedProceedsToCommit(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	allocateRotation(t, q, nodeID, "nonce-v", 2)
	// drive the durable state to verified — the response evidence boundary
	v, err := q.VerifyNodeRotation(context.Background(), gen.VerifyNodeRotationParams{
		PendingPublicKey:      sql.NullString{String: "cHVi", Valid: true},
		PendingKeyFingerprint: sql.NullString{String: "fp", Valid: true},
		ID:                    nodeID,
		PendingKeyNonce:       sql.NullString{String: "nonce-v", Valid: true},
	})
	if err != nil || v == 0 {
		t.Fatalf("verify setup: v=%d err=%v", v, err)
	}
	ws := &fakeWS{}
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", closed: make(chan struct{})}
	m.resumeRotation(context.Background(), ch)
	frames := writtenFrames(t, ws)
	commit, ok := findFrame[*ncontrol.RotateKeyCommit](frames)
	if !ok {
		t.Fatalf("verified recovery must transmit commit, got %v", frames)
	}
	if commit.RotationNonce != "nonce-v" || commit.NewKeyVersion != 2 {
		t.Fatalf("commit must carry the exact durable pair: %+v", commit)
	}
	// the durable point of no return was marked BEFORE the transmit
	n, err := q.GetNode(context.Background(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if n.PendingKeyState != "commit_in_progress" {
		t.Fatalf("commit-mark must be durable: state %q", n.PendingKeyState)
	}
}

// Ref: §15 step 6/7 — commit_in_progress with an old-key authentication
// means activation did not occur or the commit was lost: central may
// retransmit the same commit. The rotation remains visibly pending.
func TestResumeRotationCommitInProgressOldKeyRetransmits(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	allocateRotation(t, q, nodeID, "nonce-c", 2)
	if _, err := q.VerifyNodeRotation(context.Background(), gen.VerifyNodeRotationParams{
		PendingPublicKey:      sql.NullString{String: "cHVi", Valid: true},
		PendingKeyFingerprint: sql.NullString{String: "fp", Valid: true},
		ID:                    nodeID,
		PendingKeyNonce:       sql.NullString{String: "nonce-c", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.MarkRotationCommitInProgress(context.Background(), gen.MarkRotationCommitInProgressParams{
		ID:              nodeID,
		PendingKeyNonce: sql.NullString{String: "nonce-c", Valid: true},
	}); err != nil || n == 0 {
		t.Fatalf("mark setup: n=%d err=%v", n, err)
	}
	ws := &fakeWS{}
	// rotationPromoted false — this incarnation authenticated with the old key
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", closed: make(chan struct{})}
	m.resumeRotation(context.Background(), ch)
	commit, ok := findFrame[*ncontrol.RotateKeyCommit](writtenFrames(t, ws))
	if !ok {
		t.Fatal("lost-commit recovery must retransmit commit")
	}
	if commit.RotationNonce != "nonce-c" {
		t.Fatalf("retransmit must carry the same nonce: %+v", commit)
	}
	// the rotation remains visibly pending — never reported complete early
	n, err := q.GetNode(context.Background(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if n.PendingKeyState != "commit_in_progress" || !n.PendingPublicKey.Valid {
		t.Fatalf("pending state must survive retransmit: %+v", n.PendingKeyState)
	}
}

// A commit_in_progress incarnation that already promoted in the handshake
// must not retransmit — promotion is the terminal recovery proof.
func TestResumeRotationPromotedIsQuiet(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	allocateRotation(t, q, nodeID, "nonce-p", 2)
	if _, err := q.VerifyNodeRotation(context.Background(), gen.VerifyNodeRotationParams{
		PendingPublicKey:      sql.NullString{String: "cHVi", Valid: true},
		PendingKeyFingerprint: sql.NullString{String: "fp", Valid: true},
		ID:                    nodeID,
		PendingKeyNonce:       sql.NullString{String: "nonce-p", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.MarkRotationCommitInProgress(context.Background(), gen.MarkRotationCommitInProgressParams{
		ID:              nodeID,
		PendingKeyNonce: sql.NullString{String: "nonce-p", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	ws := &fakeWS{}
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", rotationPromoted: true, closed: make(chan struct{})}
	m.resumeRotation(context.Background(), ch)
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if len(ws.frames) != 0 {
		t.Fatalf("promoted incarnation must not retransmit — wrote %d frames", len(ws.frames))
	}
}

// No pending rotation — recovery is a no-op.
func TestResumeRotationNoneIsNoop(t *testing.T) {
	m, _ := testManager(t)
	nodeID := rotationNode(t, m)
	ws := &fakeWS{}
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", closed: make(chan struct{})}
	m.resumeRotation(context.Background(), ch)
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if len(ws.frames) != 0 {
		t.Fatalf("no pending rotation must write nothing — wrote %d frames", len(ws.frames))
	}
}

// Ref: §15 — at most one rotation per node may be pending; a second
// operator attempt fails rather than overwriting recovery state. This is
// deterministic at the manager boundary — no race window required.
func TestInitiateRotationPendingConflicts(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	ws := &fakeWS{}
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", closed: make(chan struct{})}
	m.channels[nodeID] = ch
	if err := m.InitiateRotation(context.Background(), nodeID); err != nil {
		t.Fatalf("first initiation: %v", err)
	}
	if err := m.InitiateRotation(context.Background(), nodeID); !errors.Is(err, ErrRotationPending) {
		t.Fatalf("second initiation must conflict, got %v", err)
	}
	// recovery state was never overwritten — exactly one allocation exists
	n, err := q.GetNode(context.Background(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if n.PendingKeyVersion.Int64 != 2 || n.HighestKeyVersion != 2 {
		t.Fatalf("conflicting attempt mutated allocation state: pending=%v highest=%d",
			n.PendingKeyVersion, n.HighestKeyVersion)
	}
}

// Initiation requires the online authenticated channel — queueing for an
// offline node would strand durable pending state with no liveness.
func TestInitiateRotationOfflineRefuses(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	if err := m.InitiateRotation(context.Background(), nodeID); !errors.Is(err, ErrRotationOffline) {
		t.Fatalf("offline initiation must refuse, got %v", err)
	}
	// nothing allocated — the refusal precedes any durable mutation
	n, err := q.GetNode(context.Background(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if n.PendingKeyState != "" || n.HighestKeyVersion != 1 {
		t.Fatalf("offline refusal must not allocate: state=%q highest=%d", n.PendingKeyState, n.HighestKeyVersion)
	}
}

// Version monotonicity survives aborts: versions are never reused even
// when a rotation aborts — the highest-issued watermark only advances.
func TestRotationVersionsNeverReused(t *testing.T) {
	m, q := testManager(t)
	nodeID := rotationNode(t, m)
	ws := &fakeWS{}
	ch := &channel{m: m, ws: ws, nodeID: nodeID, connID: "conn-x", closed: make(chan struct{})}
	m.channels[nodeID] = ch
	if err := m.InitiateRotation(context.Background(), nodeID); err != nil {
		t.Fatal(err)
	}
	// abort the pending rotation — version 2 is now permanently spent
	if err := q.AbortNodeRotation(context.Background(), nodeID); err != nil {
		t.Fatal(err)
	}
	if err := m.InitiateRotation(context.Background(), nodeID); err != nil {
		t.Fatalf("post-abort initiation: %v", err)
	}
	n, err := q.GetNode(context.Background(), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if n.PendingKeyVersion.Int64 != 3 {
		t.Fatalf("version reuse — post-abort allocation must be monotonic: got %d", n.PendingKeyVersion.Int64)
	}
}
