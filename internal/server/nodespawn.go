// Ref: .teos/sections/15-remote-node-daemon.md — node-target sessions.
// The asynchronous durable path: operator spawn on node:<id> validates
// trust and channel truth, writes the op/session rows, dispatches the
// machine frame, and answers with the honest starting row — never a
// network round trip dressed up as local exec truth.
package server

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/session"
)

// spawnNodeSession is the brokered node-target spawn path. Spawn is
// point-in-time intent: it never queues for offline nodes — the durable
// rows exist only when dispatch can actually begin, and admission truth
// (not-found/revoked/unreachable) answers before any row.
func (s *Server) spawnNodeSession(w http.ResponseWriter, r *http.Request, req domain.SpawnRequest, op broker.Op) {
	nodeID := strings.TrimPrefix(req.Target, "node:")
	if nodeID == "" || s.nodes == nil {
		writeErr(w, 400, "bad_request", "node target malformed")
		return
	}
	node, err := s.q.GetNode(r.Context(), nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_not_found", "no such node")
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	if node.RevokedAt.Valid {
		writeErr(w, 409, "node_revoked", "node trust is revoked — re-enrollment required")
		return
	}
	// admission truth: spawn requires a live reconciled channel — unknown
	// and offline both reject, with the honest state in the message
	st := s.nodes.State(nodeID)
	if !st.Online {
		writeErr(w, 502, "node_unreachable", "node channel is not online — spawn is point-in-time, never silently queued")
		return
	}
	if err := s.br.Check(op); err != nil {
		s.writeSpawnError(w, err)
		return
	}
	projectID, err := s.validateProjectAssociation(r.Context(), req.ProjectID)
	if writeProjectAssociationErr(w, err) {
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	req.ProjectID = projectID

	// Node-side meanings rule (§15): empty shell/cwd stay empty — the
	// node resolves its own defaults; central never substitutes local
	// paths that mean nothing there.
	shell := req.Shell
	argv := append([]string(nil), req.Argv...)
	if len(argv) == 0 {
		// interactive login shell: shell defaults node-side when empty,
		// argv is the explicit empty-interactive signal
		argv = nil
	}
	cols, rows := req.Cols, req.Rows
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	if cols > 512 {
		cols = 512
	}
	if rows > 256 {
		rows = 256
	}

	rec := &domain.Session{
		ID:     newNodeSessionID(),
		Name:   req.Name,
		Target: domain.Target{Kind: "node", ID: nodeID},
		Cwd:    req.Cwd,
		Shell:  shell,
		State:  domain.StateStarting,
		Cols:   cols, Rows: rows,
		Tool:      req.Tool,
		Argv:      argv,
		ProjectID: req.ProjectID,
		CreatedAt: time.Now().UTC(),
	}

	// intent argv evidence: the requested shell+argv exactly as asked —
	// central paths mean nothing node-side, but the operator's request is
	// audit truth wherever it executes
	if shell != "" {
		op.Argv = append([]string{shell}, argv...)
	} else {
		op.Argv = argv
	}
	var opID string
	err = s.br.Execute(r.Context(), op, func() error {
		// write-first discipline: the session row (durable intent) and
		// the op row both precede any dispatch — the op references the
		// session by FK, so the session lands first
		if err := s.mgr.InsertNodeSession(r.Context(), rec); err != nil {
			return err
		}
		opID, err = s.nodes.CreateOp(r.Context(), "spawn", nodeID, rec.ID, map[string]any{
			"shell": shell, "argv": argv, "cwd": req.Cwd,
			"cols": cols, "rows": rows, "tool": req.Tool,
		})
		if err != nil {
			return err
		}
		env := map[string]string{}
		for k, v := range req.Env {
			env[k] = v
		}
		if err := s.nodes.DispatchSpawn(r.Context(), nodecentral.SpawnParams{
			OpID:      opID,
			SessionID: rec.ID,
			NodeID:    nodeID,
			Shell:     shell,
			Argv:      argv,
			Env:       env,
			Cwd:       req.Cwd,
			Cols:      cols,
			Rows:      rows,
			BoundTool: req.Tool,
		}); err != nil {
			// channel death racing dispatch: rows survive as durable
			// evidence — op timeout/channel-death reconciliation closes
			// them honestly rather than pretending success
			return err
		}
		return nil
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		if errors.Is(err, nodecentral.ErrChannelOffline) {
			writeErr(w, 502, "node_unreachable", "node channel dropped during dispatch — operation evidence is durable")
			return
		}
		if errors.Is(err, session.ErrLimit) {
			writeErr(w, 409, "session_limit", "session limit reached")
			return
		}
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 201, nodeSpawnResponse(rec, opID))
}

func newNodeSessionID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return "s_" + hex.EncodeToString(buf)
}

// nodeSpawnResponse is the honest async spawn answer: the starting row
// plus the operation identity — process truth arrives over the machine
// channel, never in this response.
func nodeSpawnResponse(rec *domain.Session, opID string) map[string]any {
	return map[string]any{
		"session": rec,
		"op_id":   opID,
		"state":   string(rec.State),
	}
}

// killNodeSession is the node-target termination path. Three honest
// shapes: immediate dispatch while online (status ok — acceptance async,
// never exit proof), durable queue while unknown/offline (status queued
// + op_id), and the explicitly confirmed ?force=true central-record-
// forget — valid only while the node is not online, never reported as
// ended, never proof about the remote process.
func (s *Server) killNodeSession(w http.ResponseWriter, r *http.Request, rec *domain.Session, op broker.Op) {
	nodeID := rec.Target.ID
	st := s.nodes.State(nodeID)
	force := r.URL.Query().Get("force") == "true"

	if force {
		if st.Online {
			writeErr(w, 409, "invalid_transition", "force-forget requires the node to be not online — the remote process may still be manageable")
			return
		}
		// the registered action is exactly session.force_forget — never
		// the kill spelling: this forgets central's record and neither
		// terminates nor proves the remote process; confirmed risk because
		// central truth is destroyed while the process fate stays unknown
		op.Action, op.Risk = "session.force_forget", broker.RiskConfirmed
		err := s.br.Execute(r.Context(), op, func() error {
			// close open operations as interrupted/effect-unknown, then
			// hard-delete the central record — never reported as ended
			_ = s.q.CloseOpenNodeOpsForSession(r.Context(), sql.NullString{String: rec.ID, Valid: true})
			return s.mgr.Delete(r.Context(), rec.ID)
		})
		if broker.IsAuditError(err) {
			writeAuditErr(w)
			return
		}
		if err != nil {
			s.internalErr(w, err)
			return
		}
		s.nodes.DropMirror(rec.ID)
		s.bus.Pub(session.Event{Type: "session.removed", SessionID: rec.ID})
		writeJSON(w, 200, map[string]any{
			"status": "forgotten",
			"detail": "central record removed — the remote process state is unknown and unmanageable",
		})
		return
	}

	var opID string
	queued := false
	err := s.br.ExecuteResult(r.Context(), op, func() (string, error) {
		var err error
		opID, err = s.nodes.CreateOp(r.Context(), "terminate", nodeID, rec.ID, nil)
		if err != nil {
			return "", err
		}
		if st.Online {
			if err := s.nodes.DispatchTerminate(r.Context(), nodeID, opID, rec.ID); err != nil {
				if errors.Is(err, nodecentral.ErrChannelOffline) {
					queued = true // raced offline — the row is durable intent
					return "queued:" + opID, nil
				}
				return "", err
			}
			return "", nil
		}
		queued = true
		// the outcome row spells queued-with-correlation, never "ok" —
		// neither the response nor the audit may read as termination (§15)
		return "queued:" + opID, nil
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not modify sessions")
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	if queued {
		writeJSON(w, 200, map[string]string{
			"status": "queued", "op_id": opID,
		})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}
