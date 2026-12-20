// Ref: .teos/conventions/websocket-message-catalog.md — node-session
// extensions. The mirror-backed attach surface: ordered item replay
// (bytes and barriers in their original positions), stream_instance
// incarnation guard, input forwarding with exact backpressure truth,
// and input_gap uncertainty notices. Byte positions and client-facing
// sequence positions are never conflated.
package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/session"
)

// outputLossMsg is the registered s→c loss/checkpoint barrier frame.
type outputLossMsg struct {
	Type        string  `json:"type"`
	Seq         uint64  `json:"seq"`
	RepairSeq   uint64  `json:"repair_seq"`
	LostFrom    *uint64 `json:"lost_from"`
	LostTo      *uint64 `json:"lost_to"`
	SnapshotID  *string `json:"snapshot_id"`
	SnapshotErr *string `json:"snapshot_error"`
	Format      string  `json:"format,omitempty"`
	Reason      string  `json:"reason"`
}

// inputGapMsg is the registered bounded input-uncertainty warning.
type inputGapMsg struct {
	Type         string  `json:"type"`
	SessionID    string  `json:"session_id"`
	Epoch        *uint64 `json:"epoch,omitempty"`
	Seen         *uint64 `json:"seen,omitempty"`
	Applied      *uint64 `json:"applied,omitempty"`
	HighWater    *uint64 `json:"high_water,omitempty"`
	MaxUncertain int     `json:"max_uncertain"`
	ReasonClass  string  `json:"reason_class"`
}

// barrierMsg renders one mirror barrier as the registered output_loss
// frame — independently nullable snapshot fields, format present only
// when a snapshot exists.
func barrierMsg(b nodecentral.Barrier) outputLossMsg {
	m := outputLossMsg{
		Type: "output_loss", Seq: b.Seq, RepairSeq: b.RepairSeq,
		LostFrom: b.LostFrom, LostTo: b.LostTo,
		SnapshotID: b.SnapshotID, SnapshotErr: b.SnapshotErr,
		Reason: b.Reason,
	}
	if b.HasSnapshot {
		m.Format = "screen-grid.v1"
	}
	return m
}

// wsNodeSession is the mirror-backed session socket for node targets —
// same outer contract as wsSession, different truth substrate.
func (s *Server) wsNodeSession(w http.ResponseWriter, r *http.Request, rec *domain.Session) {
	mir := s.nodes.MirrorFor(rec.ID)
	if mir == nil {
		writeErr(w, 409, "invalid_transition", "session mirror is not established — node channel not reconciled")
		return
	}
	if !s.originOK(r) {
		writeErr(w, 403, "ws_upgrade_failed", "origin not allowed")
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: compressionMode(s.cfg.WSCompression),
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	if kb := s.cfg.WSMaxFrameKB; kb > 0 {
		c.SetReadLimit(int64(kb) * 1024)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	cookieToken := ""
	if ck, err := r.Cookie(auth.CookieName); err == nil {
		cookieToken = ck.Value
	}
	actor := principal(r)
	lastAuthz := time.Now()

	// attach{last_seq, stream_instance?} first — the resync contract
	_, first, err := c.Read(ctx)
	if err != nil {
		return
	}
	var att struct {
		Type           string `json:"type"`
		LastSeq        uint64 `json:"last_seq"`
		StreamInstance string `json:"stream_instance"`
	}
	if err := json.Unmarshal(first, &att); err != nil || att.Type != "attach" {
		_ = sendCtl(c, errMsg{Type: "error", Code: "protocol", Message: "first frame must be attach{last_seq}"})
		return
	}

	client := &nodecentral.Client{
		C: make(chan nodecentral.OutItem, 256),
		A: make(chan nodecentral.Advisory, 16),
	}
	// instance guard: a mismatched/unknown incarnation is a full
	// checkpoint resync — replay from the mirror start, where the
	// ordered items already embody checkpoint semantics
	lastSeq := att.LastSeq
	fullResync := att.StreamInstance != mir.StreamInstance()
	if fullResync {
		lastSeq = 0
	}
	frames, barriers, next, overflowed := mir.AttachClient(client, lastSeq)
	defer mir.Detach(client)

	// a view opening is an authorized on-demand scan (same trigger as
	// local sessions) — the node's initial-scan reason is view_open
	s.nodes.DispatchScan(rec.ID, "view_open")

	// replay order: bytes and barriers interleaved strictly by position —
	// AttachClient returns them split, so merge by seq before writing
	type replayEntry struct {
		seq     uint64
		bin     []byte
		barrier *nodecentral.Barrier
	}
	var replay []replayEntry
	for _, f := range frames {
		if len(f) >= 8 {
			replay = append(replay, replayEntry{seq: binary.BigEndian.Uint64(f[:8]), bin: f})
		}
	}
	for i := range barriers {
		b := barriers[i]
		replay = append(replay, replayEntry{seq: b.Seq, barrier: &b})
	}
	sort.Slice(replay, func(i, j int) bool { return replay[i].seq < replay[j].seq })
	for _, e := range replay {
		if e.bin != nil {
			if err := c.Write(ctx, websocket.MessageBinary, e.bin); err != nil {
				return
			}
		} else {
			if err := sendCtl(c, barrierMsg(*e.barrier)); err != nil {
				return
			}
		}
	}
	if overflowed && !fullResync {
		_ = sendCtl(c, errMsg{Type: "error", Code: "resync_overflow", Message: "retained window exceeded — checkpoint truth follows"})
	}
	if err := sendCtl(c, helloMsg{
		Type: "hello", SessionID: rec.ID,
		Cols: rec.Cols, Rows: rec.Rows,
		State: string(rec.State), NextSeq: next,
		StreamInstance: mir.StreamInstance(),
	}); err != nil {
		return
	}

	// detection state feed — the same current-value surface local
	// sessions carry; late attaches resync to the last projection
	ups, unsubscribe := mir.SubscribeState()
	defer unsubscribe()
	var pending *adapter.Region
	if pending, err = sendStateFrames(c, toSessionUpdate(mir.CurrentState()), pending); err != nil {
		return
	}

	// live fanout: bytes, barriers, advisories, exit truth
	go func() {
		for {
			select {
			case u, ok := <-ups:
				if !ok {
					return
				}
				var err error
				if pending, err = sendStateFrames(c, toSessionUpdate(u), pending); err != nil {
					return
				}
			case item, ok := <-client.C:
				if !ok {
					exited, code := mir.Exited()
					if exited {
						_ = sendCtl(c, eofMsg{Type: "eof", ExitCode: code})
					} else {
						_ = sendCtl(c, errMsg{Type: "error", Code: "dropped", Message: "slow consumer — reconnect to resync"})
						_ = c.Close(websocket.StatusTryAgainLater, "slow consumer")
					}
					return
				}
				// one channel, one order: the mirror's item sequence is
				// delivered exactly as appended — pre-frontier bytes can
				// never overtake the checkpoint barrier they precede (§15)
				if item.Barrier != nil {
					if err := sendCtl(c, barrierMsg(*item.Barrier)); err != nil {
						return
					}
					continue
				}
				wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := c.Write(wctx, websocket.MessageBinary, item.Frame)
				cancel()
				if err != nil {
					return
				}
			case a, ok := <-client.A:
				if !ok {
					return
				}
				if a.Kind == "input_gap" {
					_ = sendCtl(c, inputGapMsg{
						Type: "input_gap", SessionID: mir.SessionID,
						Epoch: a.Epoch, Seen: a.Seen, Applied: a.Applied,
						HighWater: a.HighWater, MaxUncertain: a.MaxUncertain,
						ReasonClass: a.ReasonClass,
					})
				}
			}
		}
	}()

	for {
		mt, data, err := c.Read(ctx)
		if err != nil {
			cancel()
			return
		}
		if cookieToken != "" && time.Since(lastAuthz) > s.authzReresolveCadence() {
			p, err := s.auth.AuthenticateToken(ctx, cookieToken)
			if err != nil {
				_ = c.Close(websocket.StatusPolicyViolation, "session expired")
				return
			}
			actor = p
			lastAuthz = time.Now()
		}
		if mt == websocket.MessageBinary {
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			// input forwarding: the outcome is exact per-frame truth —
			// backpressure is a registered control notice, never silence
			if out := s.nodes.ForwardInput(mir.SessionID, data); out != nodecentral.InputSent {
				reason := string(out)
				if out == nodecentral.InputNoEpoch {
					reason = "node_offline"
				}
				_ = sendCtl(c, map[string]string{"type": "input_backpressured", "reason_class": reason})
			}
			continue
		}
		var m ctl
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		switch m.Type {
		case "prompt_answer":
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			s.auditPromptAnswer(ctx, actor, mir.SessionID, m)
		case "insert_text":
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			// ADR-015 amendment A8: node sessions classify node-local
			// through the registered machine-channel round trip — the
			// privacy architecture is preserved exactly because only the
			// class label crosses. The cheap gates answer synchronously;
			// the round trip completes asynchronously off the read loop.
			s.handleNodeInsertText(ctx, c, actor, mir.SessionID, m)
		case "resize":
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			if m.Cols > 0 && m.Cols <= maxSpawnCols && m.Rows > 0 && m.Rows <= maxSpawnRows {
				_ = s.nodes.DispatchResize(mir.SessionID, m.Cols, m.Rows)
			}
		case "detach":
			return
		}
	}
}

// handleNodeInsertText validates the cheap gates synchronously — opt-in,
// payload sanitation — and completes the node-local classification round
// trip asynchronously: two ordered hops inside the catalogued timeout,
// class labels only ever crossing the wire (ADR-015 amendment A8).
func (s *Server) handleNodeInsertText(ctx context.Context, c *websocket.Conn, actor *auth.Principal, sessionID string, m ctl) {
	deny := func(reason string) {
		_ = sendCtl(c, insertResultMsg{Type: "insert_result", Outcome: "denied", Reason: reason, OpID: m.OpID})
	}
	if !s.cfg.InsertTextOn() {
		deny("opt_in_off")
		return
	}
	if d := inserttext.Sanitize(m.Payload); d != "" {
		deny(string(d))
		return
	}
	release, ok := s.acquireInsert(sessionID)
	if !ok {
		deny(string(inserttext.DenyClassificationBusy))
		return
	}
	go func() {
		defer release()
		s.completeInsertText(ctx, c, actor, sessionID, len(m.Payload), m.OpID, deny, func() (inserttext.Class, inserttext.Denial) {
			class, denial := s.nodes.ClassifySessionInput(ctx, sessionID)
			return inserttext.Class(class), inserttext.Denial(denial)
		})
	}()
}

// nodeScrollback serves the post-frontier contiguous byte projection —
// the X-Scrollback-Truncated loss-frontier header marks elided history;
// an empty body with that header is honest, never an error.
func (s *Server) nodeScrollback(w http.ResponseWriter, r *http.Request, id string) {
	mir := s.nodes.MirrorFor(id)
	if mir == nil {
		// no live mirror: the honest answer is the empty post-frontier
		// region — never invented flat bytes
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Scrollback-Truncated", "loss-frontier")
		w.Header().Set("X-Total-Size", "0")
		w.WriteHeader(200)
		return
	}
	data, truncated := mir.PostFrontierBytes()
	offset := 0
	if o := r.URL.Query().Get("offset"); o != "" {
		if n, err := strconv.Atoi(o); err == nil && n >= 0 && n <= len(data) {
			offset = n
		}
	}
	if tail, _ := strconv.Atoi(r.URL.Query().Get("tail")); tail > 0 && len(data) > tail {
		offset = len(data) - tail
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Total-Size", strconv.Itoa(len(data)))
	if truncated {
		w.Header().Set("X-Scrollback-Truncated", "loss-frontier")
	}
	w.WriteHeader(200)
	_, _ = w.Write(data[offset:])
}

// toSessionUpdate converts the mirror's detection feed shape into the
// session package's structurally identical type — one render path for
// node and local sessions.
func toSessionUpdate(u nodecentral.StateUpdate) session.StateUpdate {
	return session.StateUpdate{State: u.State, Match: u.Match, At: u.At}
}
