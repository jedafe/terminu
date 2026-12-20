// Ref: .teos/sections/10-networking-ws-protocol.md, .teos/conventions/api-routes-catalog.md
// HTTP router + middleware + error envelope (api-response-format).
package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/nodeboot"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/nodedist"
	"github.com/jedafe/terminu/internal/registry"
	"github.com/jedafe/terminu/internal/secrets"
	"github.com/jedafe/terminu/internal/session"
)

type Server struct {
	cfg  *config.Config
	dist *nodedist.Store
	q    *gen.Queries
	auth *auth.Service
	br   *broker.Broker
	mgr  *session.Manager
	bus  *session.EventBus
	reg  *registry.Registry
	mux  *http.ServeMux

	// sshConn is the SSH transport manager — wired by SetSSH from main
	// (tests construct Server as a struct literal, so injection is a
	// setter, matching the broker/manager pattern).
	sshConn *conn.Manager

	// nodes is the central node-control plane — wired by SetNodes.
	nodes *nodecentral.Manager
	// boot is the assisted-lifecycle orchestrator — assembled once the
	// node control plane, SSH transport, and distribution store coexist
	boot *nodeboot.Orchestrator
	// startedAt anchors the node boot-grace reachability window
	startedAt time.Time

	// files is the §07 surface — wired by SetFiles; nil disables the
	// feature and routes answer honest not-found.
	files *fileSurface

	// projects is the §16 surface — wired by SetProjects. It shares the
	// confined local provider rather than opening project roots directly.
	projects *projectSurface

	// authzCadence overrides the websocket re-resolution cadence in tests;
	// zero uses the catalogued wsAuthzCadence constant.
	authzCadence time.Duration

	// secretStore is the §09 store in its own right — wired by SetSecrets.
	// It is NOT reached through the SSH manager: secrets serve SSH today
	// but are infrastructure for S3 creds and API keys tomorrow, so the
	// secrets surface must not die when SSH transport wiring does.
	secretStore *secrets.Store

	// catalogProfileMu serializes gallery match-or-materialize so two
	// concurrent first launches of one entry cannot both insert a profile.
	catalogProfileMu sync.Mutex

	modelScanMu sync.Mutex
	lmScan      *lmScanResult

	throttle loginThrottle

	// probeMu/probeAt throttle gate-driven agent slash probes — one
	// list exec per app per slashProbeInterval.
	probeMu sync.Mutex
	probeAt map[string]time.Time

	// insert admission control — lazy for struct-literal test servers.
	insertOnce sync.Once
	insertMu   sync.Mutex
	insertGate *insertGateState

	// promptTruthHook is a test seam only; production leaves it nil and
	// corroborates against the live local/node projection.
	promptTruthHook func(sessionID string) (promptAuditTruth, bool)

	// trustOnce/trust lazily parse TU_TRUSTED_PROXY — tests construct
	// Server as a struct literal, so parsing can't live only in New.
	trustOnce sync.Once
	trust     *proxyTrust
}

func (s *Server) proxyTrust() *proxyTrust {
	s.trustOnce.Do(func() {
		s.trust = parseProxyTrust(s.cfg.TrustedProxy)
	})
	return s.trust
}

func New(cfg *config.Config, q *gen.Queries, a *auth.Service, b *broker.Broker, m *session.Manager, bus *session.EventBus, reg *registry.Registry) *Server {
	s := &Server{cfg: cfg, q: q, auth: a, br: b, mgr: m, bus: bus, reg: reg, mux: http.NewServeMux(),
		throttle: loginThrottle{fails: map[string][]time.Time{}}, probeAt: map[string]time.Time{},
		startedAt: time.Now()}
	// artifact distribution is best-effort at construction: a malformed
	// distribution base URL degrades assisted operations honestly rather
	// than refusing central boot — the endpoints report unavailability
	if dist, err := nodedist.New(cfg.NodeDistDir, cfg.NodeDistBaseURL, cfg.NodeDistMaxArtifacts); err == nil {
		s.dist = dist
	}
	// §04: slash detection rides gate events — a rendered /-menu lands
	// in the store without waiting for a context fetch.
	m.SetSlashDetect(s.slashDetect)
	m.SetBroker(b)
	s.routes()
	if s.galleryEnabled() {
		go s.watchCatalogInstallExits()
	}
	return s
}

// watchCatalogInstallExits refreshes the executable inventory when a
// gallery-install terminal exits. The scan is passive local truth — the
// install itself already ran visibly through the broker; this merely keeps
// the next catalog view from waiting for the periodic scanner.
func (s *Server) watchCatalogInstallExits() {
	ch := s.bus.Sub()
	for ev := range ch {
		if ev.Type == "session.exited" && ev.Session != nil && strings.HasPrefix(ev.Session.Name, catalogInstallPrefix) && (ev.Session.ExitCode == nil || *ev.Session.ExitCode == 0) {
			s.reg.RefreshApps()
			s.invalidateModelScan()
		}
	}
}

// assembleBoot constructs the assisted-lifecycle orchestrator once its
// dependencies all exist; either setter may be the completing one.
func (s *Server) assembleBoot() {
	if s.boot != nil || s.nodes == nil || s.sshConn == nil || s.dist == nil {
		return
	}
	s.boot = nodeboot.New(s.q, s.sshConn, s.dist, s.nodes, s.br, s.cfg)
	s.boot.SetEmitter(func(payload map[string]any) {
		ev := session.Event{Type: "node.operation"}
		if v, ok := payload["op_id"].(string); ok {
			ev.OpID = v
		}
		if v, ok := payload["kind"].(string); ok {
			ev.Kind = v
		}
		if v, ok := payload["state"].(string); ok {
			ev.State = v
		}
		if v, ok := payload["stage"].(string); ok {
			ev.OpStage = v
		}
		if v, ok := payload["error_class"].(string); ok {
			ev.ErrorClass = v
		}
		if v, ok := payload["node_id"].(string); ok {
			ev.NodeID = v
		}
		s.bus.Pub(ev)
	})
	// boot sweep: operations orphaned by a central crash become honestly
	// interrupted — control evidence died with the transport, and central
	// never reconstructs success from intent
	_ = s.boot.InterruptSweep(context.Background())
}

// SetNodes wires the central node-control plane and its event fanout.
func (s *Server) SetNodes(n *nodecentral.Manager) {
	n.SetBroker(s.br)
	s.nodes = n
	n.SetDetectionHandler(s.handleNodeDetection)
	n.SetEmitter(func(event string, payload map[string]any) {
		ev := session.Event{Type: event}
		if v, ok := payload["node_id"].(string); ok {
			ev.NodeID = v
		}
		if v, ok := payload["state"].(string); ok {
			ev.State = v
		}
		if v, ok := payload["reason"].(string); ok {
			ev.Reason = v
		}
		if v, ok := payload["op_id"].(string); ok {
			ev.OpID = v
		}
		if v, ok := payload["kind"].(string); ok {
			ev.Kind = v
		}
		if v, ok := payload["stage"].(string); ok {
			ev.OpStage = v
		}
		if v, ok := payload["error_class"].(string); ok {
			ev.ErrorClass = v
		}
		if v, ok := payload["session_id"].(string); ok {
			ev.SessionID = v
		}
		s.bus.Pub(ev)
	})
	s.assembleBoot()
}

// nodesEmitEvent fans operator-visible node facts into /ws/events.
func (s *Server) nodesEmitEvent(event, nodeID string) {
	s.bus.Pub(session.Event{Type: event, NodeID: nodeID})
}

func (s *Server) Handler() http.Handler {
	return s.corsMiddleware(s.rateLimitMiddleware(s.originMiddleware(s.mux)))
}

// corsMiddleware implements the §10 cross-origin browser embedding
// contract. TU_ALLOWED_ORIGINS is one allowlist driving three gates —
// WS upgrade origin check, mutating-request origin check, and this one:
// credentialed-CORS emission for first-party console embedding on a
// sibling origin. With no allowlist configured no CORS headers are ever
// emitted (same-origin-only default). Exact-match origins are echoed;
// a `*` entry echoes the request origin because credentialed CORS
// forbids a literal wildcard. Preflight OPTIONS are answered here —
// before rate limiting or auth — since they carry no credentials.
// Ref: .teos/sections/10-api-ws-contracts.md (Cross-origin browser embedding)
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" || len(s.cfg.AllowedOrigins) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		matched := false
		wildcard := false
		for _, a := range s.cfg.AllowedOrigins {
			if a == origin {
				matched = true
				break
			}
			if a == "*" {
				wildcard = true
			}
		}
		if !matched && !wildcard {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Credentials", "true")
		h.Add("Vary", "Origin")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			if rh := r.Header.Get("Access-Control-Request-Headers"); rh != "" && len(rh) <= 1024 {
				h.Set("Access-Control-Allow-Headers", rh)
				h.Add("Vary", "Access-Control-Request-Headers")
			} else {
				h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			}
			h.Add("Vary", "Access-Control-Request-Method")
			h.Set("Access-Control-Max-Age", "7200")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originMiddleware enforces the TU_ALLOWED_ORIGINS contract on mutating
// HTTP methods — the catalog scopes the allowlist to "WS/HTTP" but only
// state-changing requests carry CSRF risk. Requests with no Origin
// header (non-browser API clients, bearer-token automation) pass:
// browsers always send Origin on cross-site mutations, so its absence
// is not a browser bypass. Reads stay unblocked — they are CSRF-safe
// and the data itself is already behind requireAuth.
func (s *Server) originMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if r.Header.Get("Origin") != "" && !s.originOK(r) {
				writeErr(w, 403, "origin_not_allowed", "origin not allowed")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type ctxKey string

const ctxPrincipal ctxKey = "principal"

func principal(r *http.Request) *auth.Principal {
	p, _ := r.Context().Value(ctxPrincipal).(*auth.Principal)
	return p
}

// envelope per api-response-format.md: {data} | {error:{code,message,status}}.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": v})
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeErrDetail(w, status, code, msg, nil)
}

// writeErrDetail is the writeErr shape plus the envelope's optional
// structured detail — the format spec reserves it for machine-actionable
// context (the SSH trust errors carry the operator's decision material).
func writeErrDetail(w http.ResponseWriter, status int, code, msg string, detail map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	env := map[string]any{"code": code, "message": msg, "status": status}
	if detail != nil {
		env["detail"] = detail
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": env})
}

// writeAuditErr is deliberately distinct from a generic internal error:
// the broker writes an intent row before execution, so callers must check
// audit_log before retrying rather than assuming the mutation did not run.
func writeAuditErr(w http.ResponseWriter) {
	writeErr(w, 500, "audit_write_failed", "audit write failed — check audit log before retrying")
}

// internalErr logs the real error and returns the catalog `internal`
// shape — error detail is logged server-side, never leaked to clients.
func (s *Server) internalErr(w http.ResponseWriter, err error) {
	slog.Error("internal error", "err", err)
	writeErr(w, 500, "internal", "internal error")
}

// requireAuth wraps handlers behind cookie auth.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.auth.Authenticate(r.Context(), r)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxPrincipal, p)))
	}
}

// requireRole additionally gates on a catalog role — e.g. the audit log
// is admin-only (routes catalog annotates it "(admin)").
func (s *Server) requireRole(role string, next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if p := principal(r); p == nil || p.Role != role {
			writeErr(w, http.StatusForbidden, "forbidden", "insufficient role")
			return
		}
		next(w, r)
	})
}

func (s *Server) routes() {
	// public
	s.mux.HandleFunc("GET /api/system/health", s.health)
	s.mux.HandleFunc("GET /api/system/version", s.version) // catalog: public
	s.mux.HandleFunc("POST /api/auth/login", s.login)
	// public machine endpoints (catalog): enrollment carries its own
	// one-time credential; the control channel authenticates by Ed25519
	// proof — no cookie/browser-origin auth on either.
	s.mux.HandleFunc("POST /api/nodes/enroll", s.machineEnroll)
	s.mux.HandleFunc("/ws/node-control", s.wsNodeControl)

	// authed REST
	s.mux.HandleFunc("POST /api/auth/logout", s.requireAuth(s.logout))
	s.mux.HandleFunc("GET /api/auth/me", s.requireAuth(s.me))
	s.mux.HandleFunc("GET /api/sessions", s.requireAuth(s.listSessions))
	s.mux.HandleFunc("POST /api/sessions", s.requireAuth(s.spawnSession))
	s.mux.HandleFunc("GET /api/sessions/{id}", s.requireAuth(s.getSession))
	s.mux.HandleFunc("PATCH /api/sessions/{id}", s.requireAuth(s.patchSession))
	s.mux.HandleFunc("DELETE /api/sessions", s.requireAuth(s.clearFinished))
	s.mux.HandleFunc("DELETE /api/sessions/{id}", s.requireAuth(s.killSession))
	s.mux.HandleFunc("DELETE /api/sessions/{id}/log", s.requireAuth(s.purgeLog))
	s.mux.HandleFunc("GET /api/sessions/{id}/scrollback", s.requireAuth(s.scrollback))
	s.mux.HandleFunc("GET /api/agents", s.requireAuth(s.listAgents))
	s.mux.HandleFunc("GET /api/agent-catalog", s.requireAuth(s.agentCatalog))
	s.mux.HandleFunc("POST /api/agent-catalog/{id}/launch", s.requireAuth(s.launchCatalogEntry))
	s.mux.HandleFunc("POST /api/agent-catalog/{id}/install", s.requireAuth(s.installCatalogEntry))
	s.mux.HandleFunc("GET /api/agents/{id}/prompt", s.requireAuth(s.agentPrompt))
	s.mux.HandleFunc("GET /api/agents/profiles", s.requireAuth(s.listProfiles))
	s.mux.HandleFunc("POST /api/agents/profiles", s.requireAuth(s.createProfile))
	s.mux.HandleFunc("PATCH /api/agents/profiles/{id}", s.requireAuth(s.patchProfile))
	s.mux.HandleFunc("DELETE /api/agents/profiles/{id}", s.requireAuth(s.deleteProfile))
	s.mux.HandleFunc("POST /api/agents/launch", s.requireAuth(s.launchProfile))
	s.mux.HandleFunc("GET /api/adapters", s.requireAuth(s.listAdapters))
	s.mux.HandleFunc("GET /api/adapters/{tool}", s.requireAuth(s.getAdapter))
	s.mux.HandleFunc("GET /api/commands", s.requireAuth(s.listCommands))
	s.mux.HandleFunc("GET /api/commands/context/{session_id}", s.requireAuth(s.commandContext))
	s.mux.HandleFunc("GET /api/commands/{id}", s.requireAuth(s.getCommand))
	s.mux.HandleFunc("GET /api/discovered", s.requireAuth(s.discovered))
	s.mux.HandleFunc("GET /api/apps", s.requireAuth(s.appsInventory))
	s.mux.HandleFunc("GET /api/prompt-builder/schema", s.requireAuth(s.builderSchema))
	s.mux.HandleFunc("POST /api/prompt-builder/assemble", s.requireAuth(s.assembleBuilder))
	s.mux.HandleFunc("GET /api/prompt-builder/surface/{session_id}", s.requireAuth(s.builderSurface))
	s.mux.HandleFunc("GET /api/prompt-builder/fields", s.requireAuth(s.listBuilderFields))
	s.mux.HandleFunc("POST /api/prompt-builder/fields", s.requireAuth(s.createBuilderField))
	s.mux.HandleFunc("GET /api/prompt-builder/fields/{id}", s.requireAuth(s.getBuilderField))
	s.mux.HandleFunc("PATCH /api/prompt-builder/fields/{id}", s.requireAuth(s.patchBuilderField))
	s.mux.HandleFunc("DELETE /api/prompt-builder/fields/{id}", s.requireAuth(s.deleteBuilderField))
	s.mux.HandleFunc("GET /api/prompt-builder/templates", s.requireAuth(s.listBuilderTemplates))
	s.mux.HandleFunc("POST /api/prompt-builder/templates", s.requireAuth(s.createBuilderTemplate))
	s.mux.HandleFunc("GET /api/prompt-builder/templates/{id}", s.requireAuth(s.getBuilderTemplate))
	s.mux.HandleFunc("PATCH /api/prompt-builder/templates/{id}", s.requireAuth(s.patchBuilderTemplate))
	s.mux.HandleFunc("DELETE /api/prompt-builder/templates/{id}", s.requireAuth(s.deleteBuilderTemplate))
	s.mux.HandleFunc("GET /api/ssh/profiles", s.requireAuth(s.listSSHProfiles))
	s.mux.HandleFunc("POST /api/ssh/profiles", s.requireAuth(s.createSSHProfile))
	s.mux.HandleFunc("GET /api/ssh/profiles/{id}", s.requireAuth(s.getSSHProfile))
	s.mux.HandleFunc("PATCH /api/ssh/profiles/{id}", s.requireAuth(s.patchSSHProfile))
	s.mux.HandleFunc("DELETE /api/ssh/profiles/{id}", s.requireAuth(s.deleteSSHProfile))
	s.mux.HandleFunc("POST /api/ssh/profiles/{id}/connect", s.requireAuth(s.connectSSHProfile))
	s.mux.HandleFunc("POST /api/ssh/profiles/{id}/trust", s.requireAuth(s.trustSSHProfile))
	s.mux.HandleFunc("GET /api/ssh/trust", s.requireAuth(s.listSSHTrust))
	s.mux.HandleFunc("DELETE /api/ssh/trust/{hostPort}", s.requireAuth(s.revokeSSHTrust))
	// §07 file manager — the routes exist unconditionally but answer
	// honest not-found while the master switch is off.
	s.mux.HandleFunc("GET /api/projects", s.requireAuth(s.listProjects))
	s.mux.HandleFunc("POST /api/projects", s.requireAuth(s.createProject))
	s.mux.HandleFunc("GET /api/projects/profiles", s.requireAuth(s.listProjectProfiles))
	s.mux.HandleFunc("POST /api/projects/inspect", s.requireAuth(s.inspectProject))
	s.mux.HandleFunc("POST /api/projects/plan", s.requireAuth(s.planProject))
	s.mux.HandleFunc("POST /api/projects/copy-prompt", s.requireAuth(s.projectCopyPrompt))
	s.mux.HandleFunc("GET /api/projects/{id}", s.requireAuth(s.projectDetail))
	s.mux.HandleFunc("PATCH /api/projects/{id}", s.requireAuth(s.patchProject))
	s.mux.HandleFunc("DELETE /api/projects/{id}", s.requireAuth(s.deleteProject))
	s.mux.HandleFunc("POST /api/projects/{id}/corpus/plan", s.requireAuth(s.planProjectCorpus))
	s.mux.HandleFunc("POST /api/projects/{id}/corpus/write", s.requireAuth(s.writeProjectCorpus))
	s.mux.HandleFunc("GET /api/projects/{id}/health", s.requireAuth(s.projectHealth))
	s.mux.HandleFunc("POST /api/projects/{id}/scan", s.requireAuth(s.scanProject))
	s.mux.HandleFunc("GET /api/projects/{id}/scopes", s.requireAuth(s.listProjectScopes))
	s.mux.HandleFunc("POST /api/projects/{id}/scopes", s.requireAuth(s.createProjectScope))
	s.mux.HandleFunc("PATCH /api/projects/{id}/scopes/{scope_id}", s.requireAuth(s.patchProjectScope))
	s.mux.HandleFunc("DELETE /api/projects/{id}/scopes/{scope_id}", s.requireAuth(s.deleteProjectScope))

	s.mux.HandleFunc("GET /api/files/instances", s.requireAuth(s.listFileInstances))
	s.mux.HandleFunc("GET /api/files/bookmarks", s.requireAuth(s.listFileBookmarks))
	s.mux.HandleFunc("POST /api/files/bookmarks", s.requireAuth(s.createFileBookmark))
	s.mux.HandleFunc("DELETE /api/files/bookmarks/{id}", s.requireAuth(s.deleteFileBookmark))
	s.mux.HandleFunc("GET /api/files/transfers", s.requireAuth(s.listFileTransfers))
	s.mux.HandleFunc("POST /api/files/transfers", s.requireAuth(s.createFileTransfer))
	s.mux.HandleFunc("GET /api/files/transfers/{id}", s.requireAuth(s.getFileTransfer))
	s.mux.HandleFunc("PUT /api/files/transfers/{id}/chunk", s.requireAuth(s.admitFileChunk))
	s.mux.HandleFunc("GET /api/files/transfers/{id}/download", s.requireAuth(s.downloadFileTransfer))
	s.mux.HandleFunc("POST /api/files/transfers/{id}/cancel", s.requireAuth(s.cancelFileTransfer))
	s.mux.HandleFunc("POST /api/files/transfers/{id}/retry", s.requireAuth(s.retryFileTransfer))
	s.mux.HandleFunc("GET /api/files/instances/{instance}/list", s.requireAuth(s.listFiles))
	s.mux.HandleFunc("GET /api/files/instances/{instance}/stat", s.requireAuth(s.statFile))
	s.mux.HandleFunc("GET /api/files/instances/{instance}/read", s.requireAuth(s.readFile))
	s.mux.HandleFunc("PUT /api/files/instances/{instance}/write", s.requireAuth(s.writeFile))
	s.mux.HandleFunc("POST /api/files/instances/{instance}/mkdir", s.requireAuth(s.mkdirFile))
	s.mux.HandleFunc("POST /api/files/instances/{instance}/rename", s.requireAuth(s.renameFile))
	s.mux.HandleFunc("DELETE /api/files/instances/{instance}", s.requireAuth(s.deleteFile))

	s.mux.HandleFunc("GET /api/secrets", s.requireAuth(s.listSecrets))
	s.mux.HandleFunc("DELETE /api/secrets/{ref}", s.requireAuth(s.deleteSecret))
	s.mux.HandleFunc("GET /api/alerts", s.requireAuth(s.listAlerts))
	s.mux.HandleFunc("POST /api/alerts/{id}/ack", s.requireAuth(s.ackAlert))
	s.mux.HandleFunc("GET /api/workspaces", s.requireAuth(s.listWorkspaces))
	s.mux.HandleFunc("PUT /api/workspaces/{id}", s.requireAuth(s.putWorkspace))
	s.mux.HandleFunc("GET /api/audit", s.requireRole("admin", s.listAudit))

	// nodes — operator surface (catalog: static segments before {id})
	s.mux.HandleFunc("GET /api/nodes", s.requireAuth(s.listNodes))
	s.mux.HandleFunc("GET /api/nodes/artifacts", s.requireAuth(s.listNodeArtifacts))
	s.mux.HandleFunc("POST /api/nodes/enrollments", s.requireAuth(s.createEnrollment))
	s.mux.HandleFunc("GET /api/nodes/enrollments", s.requireAuth(s.listEnrollments))
	s.mux.HandleFunc("GET /api/nodes/enrollments/{id}", s.requireAuth(s.getEnrollment))
	s.mux.HandleFunc("DELETE /api/nodes/enrollments/{id}", s.requireAuth(s.revokeEnrollment))
	s.mux.HandleFunc("POST /api/nodes/bootstrap", s.requireAuth(s.sshBootstrap))
	s.mux.HandleFunc("GET /api/nodes/operations", s.requireAuth(s.listNodeOperations))
	s.mux.HandleFunc("GET /api/nodes/operations/{op_id}", s.requireAuth(s.getNodeOperation))
	s.mux.HandleFunc("GET /api/nodes/{id}", s.requireAuth(s.getNode))
	s.mux.HandleFunc("PATCH /api/nodes/{id}", s.requireAuth(s.patchNode))
	s.mux.HandleFunc("POST /api/nodes/{id}/rotate-key", s.requireAuth(s.rotateNodeKey))
	s.mux.HandleFunc("POST /api/nodes/{id}/upgrade", s.requireAuth(s.upgradeNode))
	s.mux.HandleFunc("POST /api/nodes/{id}/uninstall", s.requireAuth(s.uninstallNode))
	s.mux.HandleFunc("POST /api/nodes/{id}/revoke", s.requireAuth(s.revokeNode))
	s.mux.HandleFunc("DELETE /api/nodes/{id}", s.requireAuth(s.forgetNode))
	s.mux.HandleFunc("GET /api/sessions/{id}/snapshots/{snapshot_id}", s.requireAuth(s.sessionSnapshot))

	// websockets
	s.mux.HandleFunc("/ws/session/{id}", s.requireAuth(s.wsSession))
	s.mux.HandleFunc("/ws/events", s.requireAuth(s.wsEvents))

	// unknown /api paths are JSON 404s, never the SPA shell (catalog
	// discipline: an unregistered route failing open into HTML silently
	// breaks clients parsing error envelopes).
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 404, "not_found", "unknown api route")
	})

	// embedded SPA — last, catch-all
	s.mux.HandleFunc("/", s.staticHandler())
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true, "version": Version})
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"version": Version, "sessions_live": len(mustList(s.mgr)),
		// §02: the renderer's scrollback cap derives from the same knob
		// the server ring enforces — one limit, two representations.
		"session_buffer_kb": s.cfg.SessionBufferKB,
	})
}

func mustList(m *session.Manager) []domain.Session {
	l, err := m.List(context.Background())
	if err != nil {
		return nil
	}
	return l
}

// ---------- auth ----------

// loginThrottle buckets failed attempts — argon2 t=1 is ~50ms, so
// without it /api/auth/login is an unthrottled brute-force surface.
// Buckets are keyed, not global: the username key throttles credential
// attacks on an account, the IP key is a generous flood backstop.
// Keying on RemoteAddr alone would let one attacker behind the shared
// reverse proxy lock every user out (RemoteAddr is the proxy's IP).
type loginThrottle struct {
	mu    sync.Mutex
	fails map[string][]time.Time
	swept time.Time
}

const (
	throttleWindow = 10 * time.Minute
	throttleMax    = 5  // per username
	throttleIPMax  = 50 // per source IP — flood backstop, not the gate
)

// sweepLocked drops every entry aged out of the window and every key
// thereby emptied. The per-key pruning inside limited() only heals keys
// that are retried — an attacker spraying distinct usernames would
// otherwise leave dead residue forever, growing memory without bound on
// an unauthenticated endpoint. The sweep rides ordinary throttle traffic
// at most once per minute rather than a janitor goroutine the deployment
// has to run: memory stays bounded by one window's attack volume.
func (t *loginThrottle) sweepLocked(now time.Time) {
	if now.Sub(t.swept) < time.Minute {
		return
	}
	t.swept = now
	for k, f := range t.fails {
		keep := f[:0]
		for _, ts := range f {
			if now.Sub(ts) < throttleWindow {
				keep = append(keep, ts)
			}
		}
		if len(keep) == 0 {
			delete(t.fails, k)
		} else {
			t.fails[k] = keep
		}
	}
}

func (t *loginThrottle) limited(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.sweepLocked(now)
	f := t.fails[key]
	keep := f[:0]
	for _, ts := range f {
		if now.Sub(ts) < throttleWindow {
			keep = append(keep, ts)
		}
	}
	t.fails[key] = keep
	if len(keep) == 0 {
		delete(t.fails, key)
	}
	max := throttleMax
	if strings.HasPrefix(key, "i:") {
		max = throttleIPMax
	}
	return len(keep) >= max
}

func (t *loginThrottle) fail(key string) {
	t.mu.Lock()
	now := time.Now()
	t.sweepLocked(now)
	t.fails[key] = append(t.fails[key], now)
	t.mu.Unlock()
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	// Same trusted-proxy keying as the rate tiers — behind the shared
	// reverse proxy RemoteAddr is the proxy, so the flood backstop would
	// otherwise lock every user out over one attacker (or a few innocent
	// fat-fingered logins aggregating into one bucket).
	ip := clientIP(r, s.proxyTrust())
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	uKey := "u:" + strings.ToLower(strings.TrimSpace(body.Username))
	if s.throttle.limited(uKey) || s.throttle.limited("i:"+ip) {
		writeErr(w, 429, "rate_limited", "too many attempts — try again later")
		return
	}
	token, err := s.auth.Login(r.Context(), body.Username, body.Password)
	if err != nil {
		s.throttle.fail(uKey)
		s.throttle.fail("i:" + ip)
		writeErr(w, 401, "unauthorized", "invalid credentials")
		return
	}
	auth.SetCookie(w, token, r.TLS != nil || s.cfg.PublicURL != "" && strings.HasPrefix(s.cfg.PublicURL, "https"))
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(auth.CookieName); err == nil {
		s.auth.Logout(r.Context(), c.Value)
	}
	auth.ClearCookie(w)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	// agents_enabled rides the bootstrapping auth call so the client knows
	// whether to offer the §13 gallery without a full catalog scan-merge
	// per page load — the catalog itself stays the per-request truth.
	writeJSON(w, 200, map[string]any{
		"user_id": p.UserID, "username": p.Username, "role": p.Role,
		"agents_enabled":         s.galleryEnabled(),
		"prompt_builder_enabled": s.promptBuilderEnabled(),
		// ADR-014 — the operator opt-in is fixed at boot; the client uses
		// this to render the honest reason actuation is unavailable rather
		// than conflating it with adapter ignorance.
		"prompt_actions": s.cfg.PromptActionsOn(),
		// ADR-015 — same bootstrapping disclosure as prompt actions: the
		// opt-in is fixed at boot, and the client renders the honest
		// availability of the insert affordance rather than a button
		// whose every click denies.
		"insert_text":           s.cfg.InsertTextOn(),
		"insert_agent_composer": s.cfg.InsertAgentComposerOn(),
		// §07 — same bootstrapping disclosure: the file manager is
		// default-off and the client never renders the affordance blind.
		"files_enabled": s.files != nil && s.files.engine != nil,
		// §16 — Project OS is default-off and local-root dependent; the
		// shell uses this bootstrapping bit rather than probing mutations.
		"projects_enabled": s.projectsEnabled(),
		// The chunk cap is the upload protocol's client-visible half:
		// hardcoding it client-side would silently break uploads the
		// moment an operator tunes TU_FILE_TRANSFER_CHUNK_KB — the
		// server is the only authority, so it publishes the value.
		"files_chunk_bytes": s.filesChunkBytes(),
	})
}

// filesChunkBytes reports the engine's chunk ceiling for client
// discovery, or zero when the file manager is disabled — a disabled
// manager admits no chunks, so no honest value exists to publish.
func (s *Server) filesChunkBytes() int64 {
	if s.files == nil || s.files.engine == nil {
		return 0
	}
	return s.files.engine.ChunkBytes()
}

// ---------- sessions ----------

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	l, err := s.mgr.List(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, l)
}

// Spawn bounds: sessions allocate cols×rows cells + scrollback in
// memory — unvalidated dimensions are a memory-exhaustion vector that
// breaks the <15 MB/session budget (Rule 13).
const (
	maxSpawnCols  = 512
	maxSpawnRows  = 256
	maxSpawnField = 4096 // cwd
	maxSpawnShort = 512  // target / shell
	maxSpawnName  = 128
)

// writeSpawnError maps manager/broker spawn failures to the catalog's
// stable error codes. It is shared by manual spawn and profile launch.
func (s *Server) writeSpawnError(w http.ResponseWriter, err error) {
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not spawn sessions")
		return
	}
	if errors.Is(err, session.ErrLimit) {
		writeErr(w, 409, "session_limit", "session limit reached")
		return
	}
	if errors.Is(err, session.ErrExecutable) || errors.Is(err, session.ErrTargetUnsupported) || errors.Is(err, session.ErrTargetUnknown) || errors.Is(err, session.ErrTargetChanged) {
		writeErr(w, 400, "bad_request", err.Error())
		return
	}
	// SSH-target spawns surface the transport truth exactly as
	// connect-test does — the trust gate is one gate (§08).
	if writeConnErr(w, err) {
		return
	}
	s.internalErr(w, err)
}

func (s *Server) spawnSession(w http.ResponseWriter, r *http.Request) {
	var req domain.SpawnRequest
	if err := decodeControl(r, &req); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	// The catalog contract here is {target, cwd, shell} — Argv/Env on
	// SpawnRequest are Go-level surfaces for profile launch, which
	// reaches Spawn through its own brokered route. Honoring them here
	// would silently widen this route into arbitrary command execution;
	// refuse loudly rather than dropping client intent.
	if len(req.Argv) > 0 || len(req.Env) > 0 {
		writeErr(w, 400, "bad_request", "argv/env are not accepted on this route — use launch profiles")
		return
	}
	if req.Cols < 0 || req.Cols > maxSpawnCols || req.Rows < 0 || req.Rows > maxSpawnRows ||
		len(req.Name) > maxSpawnName || len(req.Cwd) > maxSpawnField ||
		len(req.Shell) > maxSpawnShort || len(req.Target) > maxSpawnShort {
		writeErr(w, 400, "bad_request", "field out of bounds")
		return
	}
	p := principal(r)
	op := broker.Op{
		Actor: p, Action: "terminal.spawn",
		Target: req.Target, Risk: broker.RiskControlled,
	}
	// Node targets take the asynchronous durable path — never a network
	// round trip pretended as local exec truth (catalog/§15).
	if strings.HasPrefix(req.Target, "node:") {
		s.spawnNodeSession(w, r, req, op)
		return
	}
	// Policy ordering comes before validation, as Execute has always
	// provided; planning then computes the literal placement wrapper argv
	// before the broker writes its intent row or starts any process.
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
	plan, err := s.mgr.PlanSpawn(req)
	if err != nil {
		s.writeSpawnError(w, err)
		return
	}
	op.Target = plan.Target()
	op.Argv = plan.AuditArgv()
	var rec *domain.Session
	err = s.br.Execute(r.Context(), op, func() error {
		var serr error
		rec, serr = s.mgr.SpawnPlanned(r.Context(), plan)
		return serr
	})
	if broker.IsAuditError(err) {
		// ADR-004: no silent privileged actions — a failed audit row is a
		// loud error, never a quiet success.
		writeAuditErr(w)
		return
	}
	if err != nil {
		s.writeSpawnError(w, err)
		return
	}
	writeJSON(w, 201, rec)
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	rec, err := s.mgr.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "session_not_found", "no such session")
		return
	}
	writeJSON(w, 200, rec)
}

// ---------- agents (§05 needs-you) ----------

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	views := s.mgr.Agents()
	if s.nodes != nil {
		views = s.mergeNodeAgents(views)
	}
	writeJSON(w, 200, views)
}

// mergeNodeAgents folds live node-agent sessions into the needs-you
// surface — §15: evaluated state and prompt metadata forwarded into the
// central registry means remote agents rank exactly as local ones. The
// terminal tail needs no merge: node tool binding persists to the row,
// and the durable-tail query already reads it.
func (s *Server) mergeNodeAgents(views []session.AgentView) []session.AgentView {
	for _, mir := range s.nodes.MirrorsSnapshot() {
		if !s.nodes.State(mir.NodeID).Online {
			// §15: disconnected-node detection is stale last-known truth
			// — it must not generate needs-you urgency as though live.
			// The session row still carries last-known state coupled to
			// reachability on the session surfaces; needs-you is live-only.
			continue
		}
		u, process, tool, pinStatus, ok := mir.DetectionView()
		if !ok || tool == "" {
			// same registry rule as local: only adapter-bound sessions
			// list — plain remote shells get state over the socket but
			// never enter needs-you
			continue
		}
		rec, err := s.mgr.Get(context.Background(), mir.SessionID)
		if err != nil || session.IsFinished(rec.State) {
			continue
		}
		v := session.AgentView{
			Session: rec, Process: process,
			Tool: tool, PinStatus: pinStatus,
			State: u.State, Since: u.At,
		}
		if u.Match != nil {
			v.Kind, v.Confidence, v.Prompt = u.Match.Kind, u.Match.Confidence, u.Match.Prompt
		}
		views = append(views, v)
	}
	session.SortAgentViews(views)
	return views
}

// agentPrompt is the catalog's fetch path for the current detection —
// session-socket attaches resync it too, but a list row shouldn't need
// a full PTY attach to render its prompt card.
func (s *Server) agentPrompt(w http.ResponseWriter, r *http.Request) {
	sess, err := s.mgr.Attach(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "session_not_found", "no live session")
		return
	}
	u := sess.CurrentState()
	resp := map[string]any{
		"state": u.State, "prompt": nil,
	}
	if u.Match != nil {
		resp["kind"] = u.Match.Kind
		resp["confidence"] = u.Match.Confidence
		resp["region"] = u.Match.Region
		resp["evidence"] = u.Match.Evidence
		resp["prompt"] = u.Match.Prompt
	}
	writeJSON(w, 200, resp)
}

func (s *Server) patchSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      *string         `json:"name"`
		ProjectID json.RawMessage `json:"project_id"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	id := r.PathValue("id")
	if _, err := s.mgr.Get(r.Context(), id); err != nil {
		writeErr(w, 404, "session_not_found", "no such session")
		return
	}
	projectTouched := len(body.ProjectID) > 0
	projectID := ""
	if projectTouched && string(body.ProjectID) != "null" {
		var raw string
		if err := json.Unmarshal(body.ProjectID, &raw); err != nil {
			writeErr(w, 400, "bad_request", "project_id must be a string or null")
			return
		}
		var err error
		projectID, err = s.validateProjectAssociation(r.Context(), raw)
		if writeProjectAssociationErr(w, err) {
			return
		}
		if err != nil {
			s.internalErr(w, err)
			return
		}
	}
	if projectTouched {
		// Association is §16 operational metadata. The broker row proves the
		// grouping mutation even though it carries no process authority.
		op := broker.Op{
			Actor: principal(r), Action: "project.update", Target: "session:" + id,
			Argv: []string{id, projectID}, Risk: broker.RiskControlled,
		}
		err := s.br.Execute(r.Context(), op, func() error {
			if body.Name != nil {
				if err := s.mgr.Rename(r.Context(), id, *body.Name); err != nil {
					return err
				}
			}
			return s.q.UpdateSessionProject(r.Context(), gen.UpdateSessionProjectParams{
				ProjectID: sql.NullString{String: projectID, Valid: projectID != ""}, ID: id,
			})
		})
		if broker.IsAuditError(err) {
			writeAuditErr(w)
			return
		}
		if errors.Is(err, broker.ErrRestricted) {
			writeErr(w, 403, "action_restricted", "role may not modify session project grouping")
			return
		}
		if err != nil {
			s.internalErr(w, err)
			return
		}
		s.bus.Pub(session.Event{Type: "session.changed", SessionID: id})
	} else if body.Name != nil {
		if err := s.mgr.Rename(r.Context(), id, *body.Name); err != nil {
			s.internalErr(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// auditPromptAnswer writes the ADR-014 invocation-evidence row for a
// prompt-action declaration. The frame is evidence only — never a control
// boundary: input bytes are ordinary terminal input and are never gated on
// this write, so an audit failure is logged loudly rather than killing the
// session (the operator's terminal must keep working). Fields are bounded,
// closed-vocabulary where structural, and corroborated against the server's
// own prompt projection; the tool is server-derived rather than client
// claimed. Rows are written only while the operator opt-in is on —
// the frame cannot legitimately exist otherwise (the client never saw machine
// input bytes), so an off deployment treats it as the protocol anomaly it is.
func (s *Server) auditPromptAnswer(ctx context.Context, actor *auth.Principal, sessionID string, m ctl) {
	if !s.cfg.PromptActionsOn() {
		return
	}
	kind, label, mode := strings.TrimSpace(m.Kind), strings.TrimSpace(m.Label), strings.TrimSpace(m.Mode)
	if !validPromptAnswerKind(kind) || label == "" || (mode != "send" && mode != "insert") {
		return // malformed evidence is not evidence — the row would lie
	}
	truth, ok := s.promptTruthFor(sessionID)
	if !ok || !corroboratedPromptAnswer(truth.match, kind, label) {
		return // uncorroborated client claims are protocol anomalies, never audit truth
	}
	if len(label) > 200 {
		label = label[:200]
	}
	op := broker.Op{
		Actor:  actor,
		Action: "session.prompt_answer",
		Target: sessionID,
		Argv:   []string{truth.tool, kind, label, mode},
		Risk:   broker.RiskControlled,
	}
	// Survive client disconnect — the declaration was received, and its
	// evidence must not depend on the socket living another millisecond.
	if err := s.br.Audit(context.WithoutCancel(ctx), op, "invoked"); err != nil {
		slog.Error("prompt_answer audit write failed", "session", sessionID, "err", err)
	}
}

// inputContextClassifier is the slice of the live session the insert
// path needs — the concrete type stays unexported in the session package.
type inputContextClassifier interface {
	InputContext(ctx context.Context) (inserttext.Class, inserttext.Denial)
}

// handleInsertText validates one insert-no-enter invocation end to end
// (ADR-015): the operator opt-in gate, the payload policy, and the
// positive-evidence context classification all run here, before any byte
// exists. The audit row is written before the grant response so the
// declaration strictly precedes the bytes that only then flow as ordinary
// input frames. Every denial is answered with its catalogued reason —
// the feature never fails silently. Audit writes are invocation evidence,
// never a control boundary: a failed row is logged loudly and the
// invocation proceeds exactly as ADR-014 prices prompt answers.
func (s *Server) handleInsertText(ctx context.Context, c *websocket.Conn, actor *auth.Principal, sess inputContextClassifier, sessionID string, m ctl) {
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
	// Evidence gathering is invocation-priced — microseconds for a local
	// master read, two remote round trips for SSH — and must never stall
	// the socket's read loop: the operator's keystrokes share it. Admission
	// is server-enforced because the client queue is not a trust boundary.
	release, ok := s.acquireInsert(sessionID)
	if !ok {
		deny(string(inserttext.DenyClassificationBusy))
		return
	}
	go func() {
		defer release()
		s.completeInsertText(ctx, c, actor, sessionID, len(m.Payload), m.OpID, deny, func() (inserttext.Class, inserttext.Denial) {
			return sess.InputContext(ctx)
		})
	}()
}

// insertClassPermitted applies the second, class-specific operator gate.
// Canonical input and shell line editing ride TU_INSERT_TEXT; the composer
// class has a different immediate-key-adjacent risk profile and therefore
// requires its own explicit opt-in even when general insertion is on.
func (s *Server) insertClassPermitted(class inserttext.Class) bool {
	return class != inserttext.ClassAgentComposer || s.cfg.InsertAgentComposerOn()
}

// completeInsertText is the async second half of one insert invocation:
// classify, write the invocation audit evidence, answer. The ordering
// inside the invocation is exact — classification before audit before
// grant — and a denial delivers nothing.
func (s *Server) completeInsertText(ctx context.Context, c *websocket.Conn, actor *auth.Principal, sessionID string, payloadBytes int, opID string, deny func(string), classify func() (inserttext.Class, inserttext.Denial)) {
	class, d := classify()
	if d != "" {
		if !inserttext.ValidDenial(d) {
			d = inserttext.DenyEvidenceUnavailable
		}
		deny(string(d))
		return
	}
	if !inserttext.ValidClass(class) {
		// A positive grant needs exactly one registered positive class. An
		// empty or unknown class is evidence failure even when produced by
		// an internal path — never an audit row with an invented shape.
		deny(string(inserttext.DenyEvidenceUnavailable))
		return
	}
	if !s.insertClassPermitted(class) {
		deny(string(inserttext.DenyComposerOptInOff))
		return
	}
	// Per-class capacity policy: a canonical-input payload beyond the
	// kernel line discipline's guaranteed capacity truncates even on an
	// empty line — silently-lossy input is exactly the dishonesty the
	// feature exists to avoid, so the invocation denies rather than
	// delivering corruption. Central enforcement covers every target
	// kind uniformly, node-classified sessions included.
	if d := inserttext.PayloadContextDenial(class, payloadBytes); d != "" {
		deny(string(d))
		return
	}
	op := broker.Op{
		Actor:  actor,
		Action: "session.insert_text",
		Target: sessionID,
		Argv:   []string{string(class), strconv.Itoa(payloadBytes)},
		Risk:   broker.RiskControlled,
	}
	// Survive client disconnect for the same reason as prompt answers:
	// the invocation was received, and its evidence must not depend on
	// the socket living another millisecond.
	if err := s.br.Audit(context.WithoutCancel(ctx), op, "invoked"); err != nil {
		slog.Error("insert_text audit write failed", "session", sessionID, "err", err)
	}
	_ = sendCtl(c, insertResultMsg{Type: "insert_result", Outcome: "applied", Context: string(class), OpID: opID})
}

// killSession is the catalog's DELETE /api/sessions/{id}: a live session
// is terminated → `ended` (row + log kept); a finished one is
// hard-deleted with its state log.
func (s *Server) killSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p := principal(r)
	rec, err := s.mgr.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 404, "session_not_found", "no such session")
		return
	}
	finished := session.IsFinished(rec.State)
	action := "session.kill"
	if finished {
		action = "session.delete"
	}
	op := broker.Op{Actor: p, Action: action, Target: id, Risk: broker.RiskControlled}
	// Node-target live sessions terminate through the machine channel —
	// durable intent, honest queued/immediate distinction, never a
	// pretend-local kill (§15/catalog).
	if !finished && rec.Target.Kind == "node" {
		s.killNodeSession(w, r, rec, op)
		return
	}
	err = s.br.Execute(r.Context(), op, func() error {
		if finished {
			return s.mgr.Delete(r.Context(), id)
		}
		return s.mgr.Kill(r.Context(), id)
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
	if finished {
		s.bus.Pub(session.Event{Type: "session.removed", SessionID: id})
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// clearFinished is DELETE /api/sessions — bulk hard-delete of all
// finished rows (done/error/ended) and their state logs.
func (s *Server) clearFinished(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	op := broker.Op{Actor: p, Action: "session.clear", Risk: broker.RiskControlled}
	var ids []string
	err := s.br.Execute(r.Context(), op, func() error {
		var cerr error
		ids, cerr = s.mgr.ClearFinished(r.Context())
		return cerr
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not clear sessions")
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	for _, id := range ids {
		s.bus.Pub(session.Event{Type: "session.removed", SessionID: id})
	}
	writeJSON(w, 200, map[string]any{"cleared": len(ids)})
}

// scrollback returns retained output bytes — live sessions read the
// ring, finished rows read the persisted file. Client-side buffer
// search/pages per section-03. ?offset=N pages: bytes before it are
// skipped; X-Total-Size reports the full retained size.
func (s *Server) scrollback(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Node sessions serve the mirror byte projection — never bytes
	// concatenated across a loss/checkpoint frontier (catalog/§15).
	if s.nodes != nil {
		if rec, gerr := s.mgr.Get(r.Context(), id); gerr == nil && rec.Target.Kind == "node" {
			s.nodeScrollback(w, r, id)
			return
		}
	}
	data, err := s.mgr.Scrollback(id)
	if err != nil {
		writeErr(w, 404, "session_not_found", "no such session")
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 || offset > len(data) {
		offset = 0
	}
	// ?tail=N returns the last N retained bytes — the panel preview's
	// bounded read (catalog: paged scrollback + tail).
	if tail, _ := strconv.Atoi(r.URL.Query().Get("tail")); tail > 0 && len(data) > tail {
		offset = tailStart(data, tail)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Total-Size", strconv.Itoa(len(data)))
	_, _ = w.Write(data[offset:])
}

// tailStart picks the ?tail=N cut — the naive cut can land mid-line
// (and mid-rune); snap forward to a line boundary so previews never
// render a garbled first line. No newline in the window → keep the cut
// (one huge line is still the true tail).
func tailStart(data []byte, tail int) int {
	off := len(data) - tail
	if off == 0 || data[off-1] == '\n' {
		return off
	}
	if nl := bytes.IndexByte(data[off:], '\n'); nl >= 0 {
		off += nl + 1
	}
	return off
}

// purgeLog is DELETE /api/sessions/{id}/log — drops only the transition
// history; the row + scrollback stay (the "keep output, drop noise" tier).
func (s *Server) purgeLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p := principal(r)
	op := broker.Op{Actor: p, Action: "session.clearlog", Target: id, Risk: broker.RiskControlled}
	if _, err := s.mgr.Get(r.Context(), id); err != nil {
		writeErr(w, 404, "session_not_found", "no such session")
		return
	}
	err := s.br.Execute(r.Context(), op, func() error {
		return s.mgr.PurgeLog(r.Context(), id)
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not clear session logs")
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// ---------- workspaces ----------

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListWorkspaces(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := []domain.Workspace{}
	for _, x := range rows {
		out = append(out, domain.Workspace{
			ID: x.ID, Name: x.Name, Layout: x.Layout,
			LastSession: x.LastOpenSession.String, UpdatedAt: parseT(x.UpdatedAt), ProjectID: x.ProjectID.String,
		})
	}
	writeJSON(w, 200, out)
}

func (s *Server) putWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string          `json:"name"`
		Layout      string          `json:"layout"`
		LastSession string          `json:"last_open_session"`
		ProjectID   json.RawMessage `json:"project_id"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, "bad_request", "workspace id must be numeric")
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeErr(w, 400, "bad_request", "workspace name required")
		return
	}
	if body.Layout != "" && !json.Valid([]byte(body.Layout)) {
		writeErr(w, 400, "bad_request", "layout must be JSON")
		return
	}
	var existing gen.Workspace
	exists := false
	if row, err := s.q.GetWorkspace(r.Context(), id); err == nil {
		existing, exists = row, true
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.internalErr(w, err)
		return
	}
	projectID := ""
	if exists {
		projectID = existing.ProjectID.String
	}
	projectTouched := len(body.ProjectID) > 0
	if projectTouched {
		if string(body.ProjectID) == "null" {
			projectID = ""
		} else {
			var raw string
			if err := json.Unmarshal(body.ProjectID, &raw); err != nil {
				writeErr(w, 400, "bad_request", "project_id must be a string or null")
				return
			}
			var verr error
			projectID, verr = s.validateProjectAssociation(r.Context(), raw)
			if writeProjectAssociationErr(w, verr) {
				return
			}
			if verr != nil {
				s.internalErr(w, verr)
				return
			}
		}
	}
	upsert := func() error {
		return s.q.UpsertWorkspace(r.Context(), gen.UpsertWorkspaceParams{
			ID: id, Name: body.Name, Layout: body.Layout,
			LastOpenSession: nullString(body.LastSession),
			ProjectID:       sql.NullString{String: projectID, Valid: projectID != ""},
		})
	}
	associationMutation := projectTouched && (!exists || existing.ProjectID.Valid != (projectID != "") || existing.ProjectID.String != projectID)
	if associationMutation {
		op := broker.Op{
			Actor: principal(r), Action: "project.update", Target: "workspace:" + strconv.FormatInt(id, 10),
			Argv: []string{strconv.FormatInt(id, 10), projectID}, Risk: broker.RiskControlled,
		}
		err = s.br.Execute(r.Context(), op, upsert)
	} else {
		err = upsert()
	}
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not modify workspace project grouping")
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeErr(w, 400, "bad_request", "workspace name already exists")
			return
		}
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// auditOut is the admin API shape of one audit row. `argv` remains the
// exact stored TEXT value so legacy rows and existing operators lose no
// evidence; canonical rows additionally decode into argv_structured.
// argv_format is the provenance discriminator — never guess structure by
// space-splitting legacy text, because argument boundaries are unrecoverable.
type auditOut struct {
	ID             int64    `json:"id"`
	Actor          string   `json:"actor"`
	ActorID        *int64   `json:"actor_id,omitempty"`
	Action         string   `json:"action"`
	Target         string   `json:"target"`
	Argv           string   `json:"argv"`
	ArgvStructured []string `json:"argv_structured"`
	ArgvFormat     string   `json:"argv_format"`
	Result         string   `json:"result"`
	At             string   `json:"at"`
}

func auditRowOut(row gen.AuditLog) auditOut {
	out := auditOut{
		ID: row.ID, Actor: row.Actor, Action: row.Action, Target: row.Target,
		Argv: row.Argv, ArgvFormat: "legacy_text", Result: row.Result, At: row.At,
	}
	if row.ActorID.Valid {
		id := row.ActorID.Int64
		out.ActorID = &id
	}
	if strings.HasPrefix(strings.TrimSpace(row.Argv), "[") {
		var argv []string
		if err := json.Unmarshal([]byte(row.Argv), &argv); err == nil {
			out.ArgvStructured = argv
			out.ArgvFormat = "json_array"
		}
	}
	return out
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListAudit(r.Context(), 200)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]auditOut, 0, len(rows))
	for _, row := range rows {
		out = append(out, auditRowOut(row))
	}
	writeJSON(w, 200, out)
}

// ---------- alerts ----------

// alertOut is the API shape of one alerts row — sql.Null* fields
// flattened to strings/omitted for the client.
type alertOut struct {
	ID         int64  `json:"id"`
	SessionID  string `json:"session_id"`
	Level      string `json:"level"`
	Transition string `json:"transition"`
	Process    string `json:"process,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Confidence string `json:"confidence,omitempty"`
	AckedAt    string `json:"acked_at,omitempty"`
	At         string `json:"at"`
}

// listAlerts is GET /api/alerts — unacknowledged first, newest first.
func (s *Server) listAlerts(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListAlerts(r.Context(), 200)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]alertOut, 0, len(rows))
	for _, a := range rows {
		out = append(out, alertOut{
			ID: a.ID, SessionID: a.SessionID, Level: a.Level,
			Transition: a.Transition, Process: a.Process,
			Kind: a.Kind.String, Confidence: a.Confidence.String,
			AckedAt: a.AckedAt.String, At: a.At,
		})
	}
	writeJSON(w, 200, out)
}

// ackAlert is POST /api/alerts/{id}/ack — idempotent UI state, not a
// broker action (no privileged execution happens).
func (s *Server) ackAlert(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, "bad_request", "alert id must be numeric")
		return
	}
	if err := s.q.AckAlert(r.Context(), id); err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func nullString(v string) sql.NullString {
	if v == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}
