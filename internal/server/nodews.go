// The machine WebSocket endpoint — deliberately public, authenticated by
// the Ed25519 challenge handshake, never browser cookies. Origin checks
// do not apply: browsers are never the client.
package server

import (
	"net/http"

	"github.com/coder/websocket"
)

// wsNodeControl upgrades machine channel connections — admission bounds
// apply before the handshake consumes resources.
func (s *Server) wsNodeControl(w http.ResponseWriter, r *http.Request) {
	if s.nodes == nil {
		writeErr(w, 503, "unavailable", "node plane not wired")
		return
	}
	source := clientIP(r, s.proxyTrust())
	if err := s.nodes.AdmitUpgrade(source); err != nil {
		writeErr(w, 429, "rate_limited", err.Error())
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled, // snapshots are already gzip-compressed at the application layer; interactive output gains little
		InsecureSkipVerify: true,                          // origin is meaningless for machine clients
	})
	if err != nil {
		return
	}
	c.SetReadLimit(int64(s.cfg.NodeControlMaxFrameKB) * 1024)
	s.nodes.ServeChannel(r.Context(), c, source)
}

// sessionSnapshot serves one cached repair snapshot — memory-only,
// session-authorization checked, never a disk artifact.
func (s *Server) sessionSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.nodes == nil {
		writeErr(w, 404, "not_found", "unknown snapshot")
		return
	}
	sessionID := r.PathValue("id")
	snapshotID := r.PathValue("snapshot_id")
	// session existence/authorization check — the snapshot is session
	// content and inherits its access rules
	if _, err := s.mgr.Get(r.Context(), sessionID); err != nil {
		writeErr(w, 404, "session_not_found", "unknown session")
		return
	}
	mir := s.nodes.MirrorFor(sessionID)
	if mir == nil {
		writeErr(w, 404, "not_found", "unknown snapshot")
		return
	}
	grid, ok := mir.Snapshot(snapshotID)
	if !ok {
		writeErr(w, 404, "snapshot_not_found", "snapshot evicted or unknown — resync triggers a fresh checkpoint")
		return
	}
	w.Header().Set("Content-Type", "application/vnd.terminu.screen-grid.v1")
	w.WriteHeader(200)
	_, _ = w.Write(grid)
}
