// The central mirror is per-node-session truth in TWO never-conflated
// namespaces: node byte positions (resume cursors with the node) and the
// client-facing item sequence (browser frames). Byte chunks and loss/
// checkpoint barriers both occupy client-facing positions; eviction must
// respect the causal structure — a byte suffix never masquerades as a
// complete mirror without its checkpoint.
package nodecentral

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/jedafe/terminu/internal/node/gridv1"
)

// item kinds in the client-facing ordered sequence.
const (
	itemBytes      = 'b' // terminal output payload
	itemLoss       = 'l' // explicit loss barrier
	itemCheckpoint = 'c' // repair/checkpoint barrier (cold start or reopen)
)

// item is one ordered mirror entry. A byte chunk of len N occupies N
// client-facing positions (matching the byte-offset dedup discipline
// browser clients already implement); a barrier consumes exactly one.
type item struct {
	seq  uint64 // first client-facing position this item occupies
	kind byte
	data []byte

	// nodeFrom/nodeTo (exclusive) are the node byte positions a bytes
	// item covers — never exposed to clients as ordering truth, used
	// only for node-resume cursor bookkeeping.
	nodeFrom uint64
	nodeTo   uint64

	// barrier payload — loss interval is nil for a checkpoint without
	// byte loss; repairSeq is the node-byte frontier the barrier resets to.
	lostFrom    *uint64
	lostTo      *uint64
	repairSeq   uint64
	snapshotID  *string
	snapshotErr *string
	humanReason string
}

// BarrierSeqs exposes what a replayed output_loss frame needs.
func (it *item) barrier() (lostFrom, lostTo *uint64, repairSeq uint64, snapID, snapErr *string) {
	return it.lostFrom, it.lostTo, it.repairSeq, it.snapshotID, it.snapshotErr
}

// LossInterval records one node-reported byte-loss range for resync
// boundary logic.
type LossInterval struct {
	From uint64
	To   uint64 // inclusive
}

// Barrier is the exported read-only view of one loss/checkpoint item —
// everything the output_loss wire frame needs, nothing mutable.
type Barrier struct {
	Seq         uint64
	RepairSeq   uint64
	LostFrom    *uint64
	LostTo      *uint64
	SnapshotID  *string
	SnapshotErr *string
	HasSnapshot bool
	Reason      string
}

func barrierOf(it item) Barrier {
	return Barrier{
		Seq: it.seq, RepairSeq: it.repairSeq,
		LostFrom: it.lostFrom, LostTo: it.lostTo,
		SnapshotID: it.snapshotID, SnapshotErr: it.snapshotErr,
		HasSnapshot: it.snapshotID != nil,
		Reason:      it.humanReason,
	}
}

// Client is one browser attachment's output feed. Output truth — byte
// frames and loss/checkpoint barriers alike — shares ONE ordered
// channel: the mirror's item sequence is a single ordered truth, and
// splitting it across channels would let a consumer's select deliver
// pre-frontier bytes after the barrier they precede — the exact
// arrangement §15 forbids ("never applies pre-frontier bytes after the
// checkpoint"). Advisories are input-side truth with no positional
// relationship to output, so they keep their own channel.
type Client struct {
	C chan OutItem  // output items in exact mirror order — bytes and barriers interleaved
	A chan Advisory // input-side uncertainty truth — never output ordering
}

// OutItem is one ordered output item for fanout — exactly one field is
// set. Frame is the existing browser wire shape (8-byte BE client-seq
// prefix + payload); Barrier is loss/checkpoint truth the ws layer
// renders as the output_loss control frame.
type OutItem struct {
	Frame   []byte
	Barrier *Barrier
}

// Advisory is input-side truth for attached browsers — the registered
// input_gap reason classes are the closed vocabulary.
type Advisory struct {
	Kind         string // "input_gap"
	Epoch        *uint64
	Seen         *uint64
	Applied      *uint64
	HighWater    *uint64
	MaxUncertain int
	ReasonClass  string // transport_finalization | central_state_loss | host_evidence_loss
}

// advise fans one advisory to every attached client — a client too slow
// for uncertainty truth is dropped rather than served a partial picture.
func (m *Mirror) advise(a Advisory) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for c := range m.clients {
		select {
		case c.A <- a:
		default:
			close(c.C)
			delete(m.clients, c)
		}
	}
}

// AdviseInputGap is the reconciliation-driven uncertainty notice —
// emitted only when the tail is genuinely nonzero; a fully applied final
// epoch produces no warning.
func (m *Mirror) AdviseInputGap(epoch, seen, applied, highWater *uint64, maxUncertain int, reasonClass string) {
	m.advise(Advisory{
		Kind: "input_gap", Epoch: epoch, Seen: seen, Applied: applied,
		HighWater: highWater, MaxUncertain: maxUncertain, ReasonClass: reasonClass,
	})
}

// Mirror is central's truth for one node-owned session.
type Mirror struct {
	SessionID string
	NodeID    string

	mu sync.Mutex

	// Client-facing ordered item sequence.
	items      []item
	nextClient uint64 // next unassigned client-facing position
	retain     int    // byte budget for item payload retention

	// Node-byte truth — the cursor central resumes from on reconnect.
	// nodeNext is the next unwritten node position in the contiguous
	// mirrored stream; continuity violations are protocol corruption.
	nodeBase uint64
	nodeNext uint64
	nodeHas  bool // whether any byte position has been anchored

	// streamInstance rotates only when the client-facing namespace resets
	// (central restart/mirror rebuild) — never on in-incarnation loss
	// checkpoints.
	streamInstance string

	// The current repair snapshot cache — memory-only, keyed by snapshot
	// ID, evicted on supersede/mirror eviction.
	snapshots map[string]cachedSnapshot

	// pendingSnap is a snapshot-bearing barrier whose frame the ordered
	// byte stream still owes: the identity was announced (stream_state
	// for a cold-start checkpoint, stream_loss for a loss barrier) and
	// the barrier is appended only when the binary frame lands — its
	// ordered position IS the exact frontier, and §15 requires the cache
	// populated before any client can be told the snapshot exists.
	pendingSnap *pendingBarrier

	// input truth — epoch/seq assignment and ack tracking
	inputEpoch    uint64
	inputSeen     uint64
	inputAcked    uint64
	inputInFlight int

	// inputFwdMu serializes one full forward operation — position
	// assignment, highwater persistence, and the frame write are a single
	// critical section. The node rejects holes/out-of-order positions
	// inside an epoch as protocol errors, so assignment order must equal
	// write order exactly; concurrent tabs forwarding to one session
	// otherwise invert write order and kill the channel.
	inputFwdMu sync.Mutex

	clients map[*Client]struct{}

	// terminal truth
	exited   bool
	exitCode *int
	closed   bool

	// desired dimensions — central in-memory control-plane state (§15):
	// re-asserted after every channel reconciliation because a partition
	// may have dropped the earlier frame; zero value = unknown (cold
	// central start falls back to durable row dimensions)
	desiredCols int
	desiredRows int

	// detection projection — central-side dedup/alert truth plus the
	// per-socket state feed
	det       *detProjection
	stateSubs map[chan StateUpdate]struct{}
}

func newMirror(sessionID, nodeID string, retainBytes int) *Mirror {
	return &Mirror{
		SessionID:      sessionID,
		NodeID:         nodeID,
		retain:         retainBytes,
		streamInstance: newID("si_"),
		snapshots:      map[string]cachedSnapshot{},
		clients:        map[*Client]struct{}{},
		nextClient:     1,
	}
}

// ErrMirrorClosed marks writes/attaches after the mirror shut down.
var ErrMirrorClosed = errors.New("mirror closed")

// acceptOutput appends node output bytes. Ordering contract: within one
// uninterrupted mirror incarnation node bytes are contiguous — a gap or
// regression is protocol corruption, never a rendering choice. Stale
// duplicates (already-mirrored positions) are discarded, never rendered.
func (m *Mirror) acceptOutput(nodeSeq uint64, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrMirrorClosed
	}
	if len(payload) == 0 {
		return nil
	}
	end := nodeSeq + uint64(len(payload))
	if m.nodeHas {
		if nodeSeq < m.nodeNext {
			// overlapping or fully stale positions — the positional byte
			// model makes overlapped bytes identical by construction, so
			// the already-consumed prefix is trimmed, never re-rendered.
			// Partial overlap is not corruption: on a loss resume whose
			// snapshot capture failed, the node's replay is not truncated
			// at the repair frontier (no pending snapshot enforces it),
			// so contiguous replay chunks legitimately straddle the
			// post-reset continuity point.
			overlap := m.nodeNext - nodeSeq
			if overlap >= uint64(len(payload)) {
				return nil
			}
			payload = payload[overlap:]
			nodeSeq = m.nodeNext
			end = nodeSeq + uint64(len(payload))
		}
		if nodeSeq != m.nodeNext {
			return fmt.Errorf("output gap/regression at node seq %d (mirror expects %d) — missing stream_loss is corruption", nodeSeq, m.nodeNext)
		}
	} else {
		m.nodeBase = nodeSeq
		m.nodeHas = true
	}

	it := item{
		seq:      m.nextClient,
		kind:     itemBytes,
		data:     append([]byte(nil), payload...),
		nodeFrom: nodeSeq,
		nodeTo:   end,
	}
	m.nextClient++
	m.items = append(m.items, it)
	m.nodeNext = end
	m.evictLocked()

	frame := make([]byte, 8+len(payload))
	putU64(frame[:8], it.seq)
	copy(frame[8:], payload)
	m.fanoutLocked(frame)
	return nil
}

// appendBarrier records a loss/checkpoint barrier in the ordered sequence
// and returns its client-facing position — the ws layer renders the
// output_loss control frame from it. The barrier consumes one position.
func (m *Mirror) appendBarrier(kind byte, lostFrom, lostTo *uint64, repairSeq uint64, snapID, snapErr *string, reason string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	it := item{
		seq:         m.nextClient,
		kind:        kind,
		lostFrom:    lostFrom,
		lostTo:      lostTo,
		repairSeq:   repairSeq,
		snapshotID:  snapID,
		snapshotErr: snapErr,
		humanReason: reason,
	}
	m.nextClient++
	m.items = append(m.items, it)
	m.evictLocked()
	bar := barrierOf(it)
	for c := range m.clients {
		select {
		case c.C <- OutItem{Barrier: &bar}:
		default:
			// a client too slow for barrier truth cannot be served
			// honestly — drop it rather than skip a frontier
			close(c.C)
			delete(m.clients, c)
		}
	}
	return it.seq
}

// resetContinuity re-anchors node-byte truth at a repair frontier: bytes
// before it are pre-checkpoint history, never live continuation.
func (m *Mirror) resetContinuity(repairSeq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeBase = repairSeq
	m.nodeNext = repairSeq
	m.nodeHas = true
}

// coldStart positions node-byte truth for a cold resume replaying
// retained ring bytes from the reported base.
func (m *Mirror) coldStart(base uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeBase = base
	m.nodeNext = base
	m.nodeHas = false
}

// evictLocked enforces the byte budget respecting causal structure:
// never silently evict the latest checkpoint while dependent post-
// frontier bytes survive — either the barrier metadata is retained or
// the dependent suffix goes with it as explicit truncation.
func (m *Mirror) evictLocked() {
	total := 0
	for _, it := range m.items {
		total += len(it.data)
	}
	for total > m.retain && len(m.items) > 1 {
		// never evict a barrier that is the newest checkpoint while
		// byte items after it remain — walk past it
		first := m.items[0]
		if first.kind != itemBytes {
			// find whether any later barrier exists; if the leading item
			// is the last causal barrier, compact it into a bare barrier
			// (metadata survives even when byte payloads age out)
			if len(m.items) > 1 && (m.items[1].kind == itemLoss || m.items[1].kind == itemCheckpoint) {
				m.items = m.items[1:]
				continue
			}
			// bare checkpoint/loss metadata is tiny — keep it, drop the
			// dependent suffix instead as explicit truncation
			if len(m.items) == 1 {
				break
			}
			m.items = m.items[:1]
			break
		}
		total -= len(first.data)
		m.items = m.items[1:]
	}
}

func (m *Mirror) fanoutLocked(frame []byte) {
	for c := range m.clients {
		select {
		case c.C <- OutItem{Frame: frame}:
		default:
			close(c.C)
			delete(m.clients, c)
		}
	}
}

func putU64(dst []byte, v uint64) {
	for i := 7; i >= 0; i-- {
		dst[i] = byte(v)
		v >>= 8
	}
}

// cachedSnapshot is the memory-only wire-form entry — gzip compression
// state preserved so the serve path decompresses exactly once per read.
type cachedSnapshot struct {
	wire     []byte
	gzipped  bool
	plainLen int // validated decompressed size — the exact serve-time cap
}

// pendingBarrier is one owed snapshot-resolved barrier: the append
// parameters are fixed at announcement time; the position and repair
// frontier are fixed by the snapshot frame's ordered arrival.
type pendingBarrier struct {
	id       string
	kind     byte
	lostFrom *uint64
	lostTo   *uint64
	reason   string
}

// setPendingCheckpoint records a snapshot-announced barrier awaiting its
// ordered snapshot frame.
func (m *Mirror) setPendingCheckpoint(id string, kind byte, lostFrom, lostTo *uint64, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pendingSnap = &pendingBarrier{id: id, kind: kind, lostFrom: lostFrom, lostTo: lostTo, reason: reason}
}

// consumePendingCheckpoint reports whether this snapshot frame resolves a
// pending barrier, clearing and returning it. A mismatch leaves the
// pending state untouched — the owed frame is still owed.
func (m *Mirror) consumePendingCheckpoint(id string) *pendingBarrier {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingSnap == nil || m.pendingSnap.id != id {
		return nil
	}
	pb := m.pendingSnap
	m.pendingSnap = nil
	return pb
}

// cacheSnapshotWire stores the current repair snapshot in wire form —
// memory-only, superseded entries evicted; reuse of an ID for different
// bytes is corruption the caller reports as a protocol error.
func (m *Mirror) cacheSnapshotWire(id string, wire []byte, gzipped bool, plainLen int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.snapshots[id]; ok {
		if string(existing.wire) != string(wire) {
			return fmt.Errorf("snapshot id %s reused for different bytes — corruption", id)
		}
		return nil
	}
	// only the current repair snapshot is retained per session
	m.snapshots = map[string]cachedSnapshot{id: {wire: append([]byte(nil), wire...), gzipped: gzipped, plainLen: plainLen}}
	return nil
}

// Snapshot serves the authenticated snapshot route — the uncompressed
// screen-grid.v1 document, decompressed on read from the wire form.
func (m *Mirror) Snapshot(id string) ([]byte, bool) {
	m.mu.Lock()
	entry, ok := m.snapshots[id]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	if !entry.gzipped {
		return entry.wire, true
	}
	plain, err := gridv1.Decompress(entry.wire, entry.plainLen)
	if err != nil {
		return nil, false
	}
	return plain, true
}

// SetDesiredDimensions records the latest operator resize intent.
func (m *Mirror) SetDesiredDimensions(cols, rows int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.desiredCols, m.desiredRows = cols, rows
}

// DesiredDimensions returns the in-memory resize intent — ok=false when
// none exists yet in this central incarnation.
func (m *Mirror) DesiredDimensions() (int, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.desiredCols, m.desiredRows, m.desiredCols > 0 && m.desiredRows > 0
}

// markExited records terminal truth — eof carries the honest code or
// null, never an invented zero.
func (m *Mirror) markExited(code *int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exited {
		return
	}
	m.exited = true
	m.exitCode = code
	for c := range m.clients {
		close(c.C)
	}
	m.clients = map[*Client]struct{}{}
}

// NextClientSeq is the current exclusive frontier of the client-facing
// namespace — the hello next_seq cursor.
func (m *Mirror) NextClientSeq() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextClient
}

// Exited reports terminal state plus the honest exit code (nil = none).
func (m *Mirror) Exited() (bool, *int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exited, m.exitCode
}

// AttachClient implements the node-session resync contract: replay the
// ordered item sequence after lastSeq — barriers and bytes alike —
// reporting overflow truth when the cursor is unsatisfiable. A full
// checkpoint resync (mismatched instance/cursor) is negotiated by the ws
// layer; this is the in-incarnation ordered path.
func (m *Mirror) AttachClient(c *Client, lastSeq uint64) (frames [][]byte, barriers []Barrier, next uint64, overflowed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exited || m.closed {
		close(c.C)
		return nil, nil, m.nextClient, false
	}
	m.clients[c] = struct{}{}

	// positions are ordinal — every item consumes exactly one, starting
	// at 1 — so items are atomic: the client either holds one whole or
	// not at all, and there is no straddle to trim. Retention evicts
	// strictly from the front, leaving a contiguous position suffix, so
	// the hole check on the first replayed item is the whole overflow
	// truth. lastSeq 0 is a fresh attach: everything retained replays.
	started := false
	for _, it := range m.items {
		if it.seq <= lastSeq {
			continue
		}
		if !started {
			started = true
			if it.seq > lastSeq+1 {
				// hole: positions between the cursor and the first
				// available item are gone — eviction truth
				overflowed = true
			}
		}
		if it.kind == itemBytes {
			frame := make([]byte, 8+len(it.data))
			putU64(frame[:8], it.seq)
			copy(frame[8:], it.data)
			frames = append(frames, frame)
		} else {
			barriers = append(barriers, barrierOf(it))
		}
	}
	if len(m.items) > 0 && !started {
		// cursor beyond everything retained — either already current or
		// hopelessly stale; the instance guard distinguishes
		if lastSeq >= m.nextClient {
			overflowed = true
		}
	}
	return frames, barriers, m.nextClient, overflowed
}

// Detach drops one browser client.
func (m *Mirror) Detach(c *Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.clients, c)
}

// nextInputSeq assigns the next input position in the open epoch.
func (m *Mirror) nextInputSeq() (epoch, seq uint64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, 0, ErrMirrorClosed
	}
	if m.inputEpoch == 0 {
		return 0, 0, errors.New("no open input epoch — channel not resumed")
	}
	m.inputSeen++
	return m.inputEpoch, m.inputSeen, nil
}

// inputWindowHas reports whether the window can absorb needed additional
// unacknowledged frames. One browser input can segment into several wire
// frames under the host chunk cap, and acceptance is all-or-nothing — so
// the check is batch arithmetic, not a single-slot probe. At needed=1 the
// semantics are exactly the pre-segmentation single-frame check.
func (m *Mirror) inputWindowHas(windowFrames, needed int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inputInFlight+needed <= windowFrames
}

// rewindInputSeq undoes one assignment when the frame could not be
// written — positions are send-truth, never intent-truth.
func (m *Mirror) rewindInputSeq() {
	m.mu.Lock()
	if m.inputSeen > 0 {
		m.inputSeen--
	}
	m.mu.Unlock()
}

func (m *Mirror) inputSent() {
	m.mu.Lock()
	m.inputInFlight++
	m.mu.Unlock()
}

// inputUnsent reverses the accounting for a frame that never left —
// valid exactly because the forwarding critical section excludes
// interleaving acks for positions that were never written.
func (m *Mirror) inputUnsent() {
	m.mu.Lock()
	if m.inputInFlight > 0 {
		m.inputInFlight--
	}
	m.mu.Unlock()
}

func (m *Mirror) applyInputAck(epoch, appliedSeq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if epoch != m.inputEpoch {
		return
	}
	if appliedSeq > m.inputAcked {
		delta := appliedSeq - m.inputAcked
		m.inputAcked = appliedSeq
		if uint64(m.inputInFlight) >= delta {
			m.inputInFlight -= int(delta)
		} else {
			m.inputInFlight = 0
		}
	}
}

func (m *Mirror) openEpoch(epoch uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inputEpoch = epoch
	m.inputSeen = 0
	m.inputAcked = 0
	m.inputInFlight = 0
}

// InputPositions reports epoch positions for stream_state truth.
func (m *Mirror) InputPositions() (epoch, seen, acked uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inputEpoch, m.inputSeen, m.inputAcked
}

// Positions reports the node-byte cursor truth for resume decisions.
func (m *Mirror) Positions() (base, next uint64, has bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodeBase, m.nodeNext, m.nodeHas
}

// NextClient is the current client-facing frontier.
func (m *Mirror) NextClient() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextClient
}

// PostFrontierBytes is the scrollback byte-projection rule: the mirror
// is an ordered item sequence with loss/checkpoint frontiers, so the
// byte projection serves only the contiguous newest post-frontier
// region — concatenation across a frontier would invent bytes that were
// never contiguous. truncated reports elided earlier content.
func (m *Mirror) PostFrontierBytes() (data []byte, truncated bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// walk backward: byte items concatenate until the first barrier
	var chunks [][]byte
	for i := len(m.items) - 1; i >= 0; i-- {
		it := m.items[i]
		if it.kind != itemBytes {
			truncated = true
			break
		}
		chunks = append([][]byte{it.data}, chunks...)
	}
	if len(m.items) > 0 && len(chunks) > 0 {
		// eviction may have trimmed the leading byte item — the region
		// boundary is still honest because eviction compacts causally
		if m.items[0].kind == itemBytes && len(chunks) < len(m.items) {
			truncated = true
		}
	}
	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	out := make([]byte, 0, total)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return out, truncated
}

// FlushPostFrontier writes the contiguous post-frontier byte region —
// the same honesty rule as the scrollback projection: bytes across a
// loss/checkpoint frontier are never concatenated into a pretend-
// continuous history, so what persists is exactly what was contiguously
// true at the end.
func (m *Mirror) FlushPostFrontier(path string) error {
	data, _ := m.PostFrontierBytes()
	if len(data) == 0 {
		return nil // nothing contiguous — absence is the honest artifact
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-node-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// StreamInstance is the output-mirror incarnation guard browsers check.
func (m *Mirror) StreamInstance() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streamInstance
}

// itemsSnapshot returns a copy of the retained ordered sequence — the
// finished-session replay persistence source.
func (m *Mirror) itemsSnapshot() []item {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]item, len(m.items))
	copy(out, m.items)
	return out
}

func (m *Mirror) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for c := range m.clients {
		close(c.C)
	}
	m.clients = map[*Client]struct{}{}
}
