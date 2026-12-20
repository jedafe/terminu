// Ref: .teos/conventions/websocket-message-catalog.md
// Session socket: attach{last_seq} → replayed data frames → hello{next_seq}
// → binary data frames (8-byte seq prefix + payload) / input / resize /
// detach / eof / error. Every control frame carries `type` per the catalog.
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/session"
)

// c→s control frames (JSON). Binary c→s frames = terminal input.
type ctl struct {
	Type    string `json:"type"`
	LastSeq uint64 `json:"last_seq,omitempty"`
	Cols    int    `json:"cols,omitempty"`
	Rows    int    `json:"rows,omitempty"`
	Kind    string `json:"kind,omitempty"`    // prompt_answer evidence
	Label   string `json:"label,omitempty"`   // prompt_answer evidence
	Mode    string `json:"mode,omitempty"`    // prompt_answer evidence
	Payload string `json:"payload,omitempty"` // insert_text invocation (ADR-015)
	OpID    string `json:"op_id,omitempty"`   // insert invocation correlation token — echoed, never interpreted
}

// s→c control frames. Binary s→c frames = seq-prefixed PTY output.
type helloMsg struct {
	Type           string `json:"type"`
	SessionID      string `json:"session_id"`
	Cols           int    `json:"cols"`
	Rows           int    `json:"rows"`
	State          string `json:"state"`
	NextSeq        uint64 `json:"next_seq"`
	StreamInstance string `json:"stream_instance,omitempty"`
}
type eofMsg struct {
	Type     string `json:"type"`
	ExitCode *int   `json:"exit_code"`
}
type errMsg struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Ref: .teos/conventions/websocket-message-catalog.md — insert-no-enter.
type insertResultMsg struct {
	Type    string `json:"type"`
	Outcome string `json:"outcome"` // applied | denied
	Context string `json:"context,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// OpID echoes the invocation's correlation token verbatim — the
	// ordering contract (at most one outstanding) is a client discipline,
	// not a wire guarantee: a client that abandoned an invocation while
	// its connection lives still owes the late answer an attribution
	// decision, and the token is the only honest one
	OpID string `json:"op_id,omitempty"`
}

// Ref: .teos/conventions/websocket-message-catalog.md — detection frames.
type stateMsg struct {
	Type       string `json:"type"`
	State      string `json:"state"`
	Kind       string `json:"kind,omitempty"`
	Confidence string `json:"confidence,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
}
type promptMsg struct {
	Type    string                 `json:"type"`
	Kind    string                 `json:"kind"`
	Title   string                 `json:"title"`
	Options []adapter.PromptOption `json:"options"`
}
type promptClearMsg struct {
	Type   string         `json:"type"`
	Region adapter.Region `json:"region"`
}

// wsAuthzCadence is how often a live session socket re-resolves its
// cookie — the catalog requires per-message authz; a short cadence
// bounds revoked-session writes without a DB read per keystroke.
const wsAuthzCadence = 10 * time.Second

// authzReresolveCadence is the socket's effective re-resolution interval —
// the catalogued constant in production, shortened in tests so
// downgrade/revocation propagation is observable without ten-second sleeps.
func (s *Server) authzReresolveCadence() time.Duration {
	if s.authzCadence > 0 {
		return s.authzCadence
	}
	return wsAuthzCadence
}

// terminalInputAllowed is the session-socket write gate. Attaching is
// read-tier and remains viewer-legal; every byte or control frame that
// mutates the terminal is operator-tier. Unknown/absent roles fail closed —
// the socket is not a place to reinterpret §09.
func terminalInputAllowed(p *auth.Principal) bool {
	return p != nil && (p.Role == "admin" || p.Role == "operator")
}

// denyTerminalInput makes an unauthorized write attempt explicit, then
// closes the attach. The catalog's error frame is fatal-for-attach: there
// is no honest softer answer because silently dropping input would make the
// terminal and the operator disagree about what was typed.
func denyTerminalInput(c *websocket.Conn) {
	_ = sendCtl(c, errMsg{Type: "error", Code: "action_restricted", Message: "viewer role is read-only"})
	_ = c.Close(websocket.StatusPolicyViolation, "viewer role is read-only")
}

// compressionMode maps TU_WS_COMPRESSION onto the library's negotiation
// modes. `message` (no context takeover) is the default: resync replay
// frames are large enough to compress well per-message, the flate writer
// comes from a sync.Pool instead of a fixed ~1.2 MB per connection
// (context takeover), and frames under the 512-byte threshold pass
// uncompressed — interactive echo never pays for compression. Unknown
// values disable: direct struct construction in tests bypasses Load's
// validation, and uncompressed is always correct.
func compressionMode(cfg string) websocket.CompressionMode {
	switch cfg {
	case "message":
		return websocket.CompressionNoContextTakeover
	case "context":
		return websocket.CompressionContextTakeover
	default:
		return websocket.CompressionDisabled
	}
}

// sendStateFrames maps one detection transition onto the catalog frames:
// always `state`; `prompt` when a prompt is present; `prompt_clear` when
// the previously shown prompt is gone. Returns the open-prompt region.
func sendStateFrames(c *websocket.Conn, u session.StateUpdate, pending *adapter.Region) (*adapter.Region, error) {
	sm := stateMsg{Type: "state", State: string(u.State)}
	if u.Match != nil {
		sm.Kind = string(u.Match.Kind)
		sm.Confidence = string(u.Match.Confidence)
		sm.Evidence = u.Match.Evidence
	}
	if err := sendCtl(c, sm); err != nil {
		return pending, err
	}
	if u.Match != nil && u.Match.Prompt != nil {
		pending = &u.Match.Region
		return pending, sendCtl(c, promptMsg{
			Type: "prompt", Kind: string(u.Match.Prompt.Kind),
			Title: u.Match.Prompt.Title, Options: u.Match.Prompt.Options,
		})
	}
	if pending != nil {
		err := sendCtl(c, promptClearMsg{Type: "prompt_clear", Region: *pending})
		return nil, err
	}
	return pending, nil
}

func (s *Server) wsSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Node-target live sessions are mirror-backed — no local PTY exists.
	// The branch precedes the PTY attach path entirely (§15).
	if s.nodes != nil {
		if rec, gerr := s.mgr.Get(r.Context(), id); gerr == nil &&
			rec.Target.Kind == "node" && !session.IsFinished(rec.State) {
			s.wsNodeSession(w, r, rec)
			return
		}
	}
	sess, err := s.mgr.Attach(id)
	if err != nil {
		rec, gerr := s.mgr.Get(r.Context(), id)
		if gerr != nil {
			writeErr(w, 404, "session_not_found", "no live session")
			return
		}
		// Finished rows still answer — persisted scrollback replay +
		// eof, read-only (catalog). Anything else dead-but-rowed is an
		// impossible request: invalid_transition (409), not not-found.
		if session.IsFinished(rec.State) {
			s.wsDead(w, r, rec)
			return
		}
		writeErr(w, 409, "invalid_transition", "session has ended")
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
	// A zero/negative cap must not become a zero-byte limit — the lib's
	// 32KB default is the sane fallback for an unset config.
	if kb := s.cfg.WSMaxFrameKB; kb > 0 {
		c.SetReadLimit(int64(kb) * 1024)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// The connection cookie is re-resolved on a cadence for the socket's
	// lifetime (per-message authz) — a revoked login stops authorizing
	// input instead of riding the upgrade forever.
	cookieToken := ""
	if ck, err := r.Cookie(auth.CookieName); err == nil {
		cookieToken = ck.Value
	}
	lastAuthz := time.Now()
	actor := principal(r)

	// First frame must be attach{last_seq} — the resync contract.
	_, first, err := c.Read(ctx)
	if err != nil {
		return
	}
	var att ctl
	if err := json.Unmarshal(first, &att); err != nil || att.Type != "attach" {
		_ = sendCtl(c, errMsg{Type: "error", Code: "protocol", Message: "first frame must be attach{last_seq}"})
		return
	}
	// Atomic snapshot+subscribe: last_seq beyond the retained window
	// falls back to a full snapshot — the resync_overflow advisory tells
	// the client it lost bytes, not just that its cursor was stale.
	client := &session.Client{C: make(chan []byte, 256)}
	chunks, next, overflowed := sess.AttachClient(client, att.LastSeq)
	defer sess.Detach(client)
	if overflowed {
		_ = sendCtl(c, errMsg{Type: "error", Code: "resync_overflow", Message: "scrollback window exceeded — snapshot follows"})
	}

	// Catalog resync order: replayed data frames first, then hello with
	// next_seq — the client's cursor is current before the ack arrives.
	for _, ch := range chunks {
		frame := make([]byte, 8+len(ch.Data()))
		putU64WS(frame[:8], ch.Seq())
		copy(frame[8:], ch.Data())
		if err := c.Write(ctx, websocket.MessageBinary, frame); err != nil {
			return
		}
	}
	if err := sendCtl(c, helloMsg{
		Type: "hello", SessionID: id,
		Cols: sess.Rec().Cols, Rows: sess.Rec().Rows,
		State: string(sess.Rec().State), NextSeq: next,
	}); err != nil {
		return
	}

	// Subscribe before the attach-time resync so a transition racing the
	// snapshot lands in this attach's own feed instead of being missed.
	ups, unsubscribe := sess.SubscribeState()
	defer unsubscribe()

	// Resync detection state for late attaches: emit the registry's last
	// transition (covers a prompt raised while no client was watching).
	var pending *adapter.Region
	if pending, err = sendStateFrames(c, sess.CurrentState(), pending); err != nil {
		return
	}

	go func() {
		for {
			select {
			case frame, ok := <-client.C:
				if !ok {
					if sess.Exited() {
						// PTY closed → eof. ExitCode is nil when the process
						// ended without one (transport death) — null is the
						// honest wire value, never a invented 0.
						_ = sendCtl(c, eofMsg{Type: "eof", ExitCode: sess.ExitCode()})
						return
					}
					// Session alive but this client was dropped as a slow
					// consumer — tell it so it reconnects + resyncs instead
					// of showing a dead "eof" state.
					_ = sendCtl(c, errMsg{Type: "error", Code: "dropped", Message: "slow consumer — reconnect to resync"})
					_ = c.Close(websocket.StatusTryAgainLater, "slow consumer")
					return
				}
				wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := c.Write(wctx, websocket.MessageBinary, frame)
				cancel()
				if err != nil {
					return
				}
			case u, ok := <-ups:
				if !ok {
					return
				}
				var err error
				if pending, err = sendStateFrames(c, u, pending); err != nil {
					return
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
		// Per-message authz on a cadence: re-resolve the cookie before
		// accepting more input — a revoked session dies mid-stream, not
		// at the next reconnect.
		if cookieToken != "" && time.Since(lastAuthz) > s.authzReresolveCadence() {
			p, err := s.auth.AuthenticateToken(ctx, cookieToken)
			if err != nil {
				_ = c.Close(websocket.StatusPolicyViolation, "session expired")
				return
			}
			// Re-resolution is authorization truth, not just liveness: role
			// revocation/downgrade must gate subsequent input on this same
			// attach rather than riding the upgrade-time snapshot forever.
			actor = p
			lastAuthz = time.Now()
		}
		if mt == websocket.MessageBinary {
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			if err := sess.Write(data); err != nil {
				return
			}
			continue
		}
		var m ctl
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		switch m.Type {
		case "input":
			// JSON input variant: {type:"input", data:"..."} — reserved.
		case "prompt_answer":
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			s.auditPromptAnswer(ctx, actor, id, m)
		case "insert_text":
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			s.handleInsertText(ctx, c, actor, sess, id, m)
		case "resize":
			if !terminalInputAllowed(actor) {
				denyTerminalInput(c)
				continue
			}
			// Same bounds as spawn — the screen model allocates
			// cols×rows cells on resize too.
			if m.Cols > 0 && m.Cols <= maxSpawnCols && m.Rows > 0 && m.Rows <= maxSpawnRows {
				sess.Resize(m.Cols, m.Rows)
			}
		case "detach":
			return
		}
	}
}

// wsDead replays a finished session's persisted scrollback then eof —
// read-only view; client input is discarded at CloseRead (no PTY left to
// feed, so no per-message authz cadence is needed). The attach contract
// still holds: first frame must be attach{last_seq}, replayed frames
// carry seqs so a reconnecting client dedups correctly.
func (s *Server) wsDead(w http.ResponseWriter, r *http.Request, rec *domain.Session) {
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
	// Not CloseRead — we must still read the attach frame ourselves, and
	// later client input is simply never consumed (writes fail fast if
	// the peer vanishes mid-replay).
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	_, first, err := c.Read(ctx)
	if err != nil {
		return
	}
	var att ctl
	if err := json.Unmarshal(first, &att); err != nil || att.Type != "attach" {
		_ = sendCtl(c, errMsg{Type: "error", Code: "protocol", Message: "first frame must be attach{last_seq}"})
		return
	}
	frames, exact, err := s.mgr.DeadReplay(rec.ID)
	if err != nil {
		_ = sendCtl(c, errMsg{Type: "error", Code: "internal", Message: "scrollback read failed"})
		return
	}
	// Exact metadata: send only frames the client hasn't rendered
	// (seq > last_seq) — the dedup boundary then holds across a
	// live-attach → death → reconnect path. Legacy files without a
	// sidecar can't dedup: chunk at 30KB (client read limits) numbered
	// above last_seq so the content at least renders; duplication is
	// the documented cost for pre-upgrade rows.
	type outFrame struct {
		seq  uint64
		data []byte
	}
	var out []outFrame
	if exact {
		// Frames are the atomic seq unit — a frame with seq <= last_seq
		// is one the client already has whole, so the filter is exact
		// and contiguous frames can coalesce back into 30KB blobs
		// labeled with their max seq. (Per-read PTY chunks are tiny;
		// sending them raw multiplies frame overhead and blows client
		// read budgets.)
		var acc []byte
		var maxSeq uint64
		flush := func() {
			if len(acc) > 0 {
				out = append(out, outFrame{maxSeq, acc})
				acc = nil
			}
		}
		for _, f := range frames {
			if f.Seq <= att.LastSeq {
				continue
			}
			if len(acc)+len(f.Data) > 30720 {
				flush()
			}
			acc = append(acc, f.Data...)
			maxSeq = f.Seq
		}
		flush()
	} else {
		seq := att.LastSeq
		for _, f := range frames {
			for i := 0; i < len(f.Data); i += 30720 {
				end := i + 30720
				if end > len(f.Data) {
					end = len(f.Data)
				}
				seq++
				out = append(out, outFrame{seq, f.Data[i:end]})
			}
		}
	}
	var last uint64 = att.LastSeq
	for _, f := range out {
		frame := make([]byte, 8+len(f.data))
		putU64WS(frame[:8], f.seq)
		copy(frame[8:], f.data)
		if err := c.Write(ctx, websocket.MessageBinary, frame); err != nil {
			return
		}
		last = f.seq
	}
	if err := sendCtl(c, helloMsg{
		Type: "hello", SessionID: rec.ID,
		Cols: rec.Cols, Rows: rec.Rows,
		State: string(rec.State), NextSeq: last + 1,
	}); err != nil {
		return
	}
	// eof carries null exit_code when the process ended without one
	// (server restart, killed row) — 0 would lie about a clean exit.
	_ = sendCtl(c, eofMsg{Type: "eof", ExitCode: rec.ExitCode})
}

// wsEvents is the read-only broadcast socket for session lifecycle.
func (s *Server) wsEvents(w http.ResponseWriter, r *http.Request) {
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
	ctx := c.CloseRead(r.Context())
	sub := s.bus.Sub()
	defer s.bus.Unsub(sub)
	for ev := range sub {
		b, _ := json.Marshal(ev)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			return
		}
	}
}

// originOK enforces TU_ALLOWED_ORIGINS. With no allowlist configured the
// default is same-origin — the origin's host must match the request's;
// an empty Origin is a non-browser client (cookie auth still applies).
func (s *Server) originOK(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser clients
	}
	allowed := s.cfg.AllowedOrigins
	if len(allowed) == 0 {
		u, err := url.Parse(origin)
		if err == nil && strings.EqualFold(u.Host, r.Host) {
			return true
		}
		slog.Warn("ws origin rejected (same-origin default)", "origin", origin, "host", r.Host)
		return false
	}
	for _, a := range allowed {
		if a == "*" || a == origin {
			return true
		}
	}
	slog.Warn("ws origin rejected", "origin", origin)
	return false
}

func sendCtl(c *websocket.Conn, v any) error {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

func putU64WS(b []byte, v uint64) {
	for i := 0; i < 8; i++ {
		b[i] = byte(v >> (8 * (7 - i)))
	}
}
