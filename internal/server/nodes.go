// Ref: .teos/sections/15-remote-node-daemon.md — operator node surface.
// Manual enrollment lifecycle, node list/detail/patch/revoke/forget, and
// the public machine enrollment exchange. Assisted lifecycle machinery
// (bootstrap/upgrade/uninstall) is the later management surface.
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/nodeboot"
	"github.com/jedafe/terminu/internal/nodecentral"
)

// reachabilityOf derives the projection enum — never stored node truth.
// The boot-grace rule (§15): central restart marks previously-connected
// nodes `unknown` for the catalogued grace — reconnect delay is ordinary,
// never process-life inference — after which projection degrades to
// offline. Never-connected nodes are unknown permanently: nothing
// dishonest is knowable about them either way.
func (s *Server) reachabilityOf(n gen.Node) string {
	if n.RevokedAt.Valid {
		return "revoked"
	}
	if s.nodes != nil {
		if st := s.nodes.State(n.ID); st.Online {
			return "online"
		}
	}
	if !n.LastSeenAt.Valid {
		return "unknown" // never connected — no evidence either way
	}
	grace := time.Duration(s.cfg.NodeUnknownGraceSec) * time.Second
	if grace > 0 && time.Since(s.startedAt) < grace {
		return "unknown"
	}
	return "offline"
}

func nodeListProjection(s *Server, n gen.Node) map[string]any {
	name := n.DisplayName
	if name == "" {
		name = n.Hostname
	}
	out := map[string]any{
		"id":               n.ID,
		"display_name":     name,
		"hostname":         n.Hostname,
		"os_user":          n.OsUser,
		"key_fingerprint":  n.KeyFingerprint,
		"key_version":      n.KeyVersion,
		"reachability":     s.reachabilityOf(n),
		"enrolled_at":      n.EnrolledAt,
		"build_version":    n.BuildVersion,
		"goos":             n.Goos,
		"goarch":           n.Goarch,
		"install_mode":     n.InstallMode,
		"control_protocol": map[string]any{"min": n.ControlProtoMin, "max": n.ControlProtoMax},
		"host_protocol":    map[string]any{"min": n.HostProtoMin, "max": n.HostProtoMax},
	}
	if n.PendingKeyVersion.Valid {
		// rotation truth is list-visible: an in-flight rotation is
		// security-relevant operator state, not detail-endpoint trivia
		out["pending_key"] = map[string]any{
			"version":     n.PendingKeyVersion.Int64,
			"fingerprint": n.PendingKeyFingerprint.String,
		}
	}
	if n.LastSeenAt.Valid {
		out["last_seen_at"] = n.LastSeenAt.String
	}
	return out
}

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListNodes(r.Context())
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	out := []map[string]any{}
	for _, n := range rows {
		out = append(out, nodeListProjection(s, n))
	}
	writeJSON(w, 200, map[string]any{"nodes": out})
}

func (s *Server) getNode(w http.ResponseWriter, r *http.Request) {
	n, err := s.q.GetNode(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_not_found", "unknown node id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	proj := nodeListProjection(s, n)
	proj["boot_id"] = n.BootID
	proj["build_version"] = n.BuildVersion
	proj["goos"] = n.Goos
	proj["goarch"] = n.Goarch
	proj["install_mode"] = n.InstallMode
	proj["tls_mode"] = n.TlsMode
	proj["central_url"] = n.CentralUrl
	proj["control_protocol"] = map[string]any{"min": n.ControlProtoMin, "max": n.ControlProtoMax}
	proj["host_protocol"] = map[string]any{"min": n.HostProtoMin, "max": n.HostProtoMax}
	if n.RevokedAt.Valid {
		proj["revoked_at"] = n.RevokedAt.String
		proj["revoke_reason"] = n.RevokeReason
	}
	if n.PendingKeyVersion.Valid {
		proj["pending_key"] = map[string]any{
			"version":     n.PendingKeyVersion.Int64,
			"fingerprint": n.PendingKeyFingerprint.String,
		}
	}
	writeJSON(w, 200, proj)
}

func (s *Server) patchNode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisplayName *string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, 400, "validation_failed", "malformed JSON")
		return
	}
	n, err := s.q.GetNode(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_not_found", "unknown node id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	if n.RevokedAt.Valid {
		writeErr(w, 409, "node_revoked", "revoked node identity accepts no metadata mutations")
		return
	}
	if body.DisplayName != nil {
		name := strings.TrimSpace(*body.DisplayName)
		if len(name) > 128 {
			writeErr(w, 400, "validation_failed", "display_name too long")
			return
		}
		if err := s.q.UpdateNodeDisplayName(r.Context(), gen.UpdateNodeDisplayNameParams{
			DisplayName: name, ID: n.ID,
		}); err != nil {
			writeErr(w, 500, "internal", err.Error())
			return
		}
		s.nodesEmitEvent("node.changed", n.ID)
	}
	s.getNode(w, r)
}

func (s *Server) revokeNode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	n, err := s.q.GetNode(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_not_found", "unknown node id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	if n.RevokedAt.Valid {
		writeErr(w, 409, "node_revoked", "node already revoked — revocation is irreversible")
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "node.revoke",
		Target: n.ID, Risk: broker.RiskConfirmed,
	}
	err = s.br.Execute(r.Context(), op, func() error {
		if _, err := s.q.RevokeNode(r.Context(), gen.RevokeNodeParams{
			RevokeReason: body.Reason, ID: n.ID,
		}); err != nil {
			return err
		}
		// revocation cancels rotation state as part of ending trust —
		// pending key material must not survive the trust boundary
		if err := s.q.AbortNodeRotation(r.Context(), n.ID); err != nil {
			return err
		}
		if s.nodes != nil {
			s.nodes.RevokeChannel(n.ID)
		}
		return nil
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	s.nodesEmitEvent("node.changed", n.ID)
	writeJSON(w, 200, map[string]any{"status": "revoked"})
}

func (s *Server) forgetNode(w http.ResponseWriter, r *http.Request) {
	n, err := s.q.GetNode(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_not_found", "unknown node id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	if !n.RevokedAt.Valid {
		writeErr(w, 409, "node_forget_unsafe", "node must be revoked before its central record is forgotten")
		return
	}
	live, err := s.q.CountLiveNodeSessionsForNode(r.Context(), n.ID)
	if err == nil && live > 0 {
		writeErr(w, 409, "node_forget_unsafe", "non-terminal session rows still reference this node — force-forget them first")
		return
	}
	open, err := s.q.CountOpenNodeOpsForNode(r.Context(), sql.NullString{String: n.ID, Valid: true})
	if err == nil && open > 0 {
		writeErr(w, 409, "node_forget_unsafe", "open operations still reference this node")
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "node.forget",
		Target: n.ID, Risk: broker.RiskControlled,
	}
	err = s.br.Execute(r.Context(), op, func() error {
		return s.q.DeleteNode(r.Context(), n.ID)
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "forgotten"})
}

// --- enrollments: operator manual-delivery lifecycle ---

func (s *Server) createEnrollment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Delivery string `json:"delivery"`
		TTLSec   int    `json:"ttl_s"`
		TLS      struct {
			Mode       string `json:"mode"`
			CAPEM      string `json:"ca_pem"`
			SPKISHA256 string `json:"spki_sha256"`
		} `json:"tls"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeErr(w, 400, "validation_failed", "malformed JSON")
		return
	}
	if body.Delivery != "manual" {
		writeErr(w, 400, "validation_failed", "delivery is exactly manual in initial phase 07")
		return
	}
	if body.TLS.Mode == "" {
		body.TLS.Mode = "webpki"
	}
	if s.cfg.PublicURL == "" || !strings.HasPrefix(s.cfg.PublicURL, "https://") {
		writeErr(w, 409, "node_public_url_unconfigured", "enrollment requires an HTTPS TU_PUBLIC_URL")
		return
	}
	p := principal(r)
	actor := ""
	if p != nil {
		actor = p.Username
	}
	var bundleText string
	var bundle *enroll.Bundle
	op := broker.Op{
		Actor: principal(r), Action: "node.enrollment_create",
		Target: "node-enroll", Risk: broker.RiskControlled,
	}
	err := s.br.Execute(r.Context(), op, func() error {
		var merr error
		bundleText, bundle, merr = s.nodes.MintEnrollment(r.Context(), body.TTLSec, enroll.TLSTrust{
			Mode:       body.TLS.Mode,
			CAPEM:      body.TLS.CAPEM,
			SPKISHA256: body.TLS.SPKISHA256,
		}, actor)
		return merr
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		writeErr(w, 400, "validation_failed", err.Error())
		return
	}
	// the plaintext bundle is returned once here — never persisted,
	// never audited, never logged
	writeJSON(w, 201, map[string]any{
		"enrollment_id": bundle.EnrollmentID,
		"node_id":       bundle.NodeID,
		"bundle":        bundleText,
		"expires_at":    bundle.ExpiresAt,
	})
}

func enrollmentProjection(e gen.NodeEnrollment) map[string]any {
	out := map[string]any{
		"id":                e.ID,
		"candidate_node_id": e.CandidateNodeID,
		"central_url":       e.CentralUrl,
		"tls_mode":          e.TlsMode,
		"delivery":          e.Delivery,
		"created_by":        e.CreatedBy,
		"created_at":        e.CreatedAt,
		"expires_at":        e.ExpiresAt,
	}
	if e.ConsumedAt.Valid {
		out["consumed_at"] = e.ConsumedAt.String
		out["consumed_key_fingerprint"] = e.ConsumedKeyFingerprint.String
	}
	if e.RevokedAt.Valid {
		out["revoked_at"] = e.RevokedAt.String
	}
	return out
}

func (s *Server) listEnrollments(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListNodeEnrollments(r.Context())
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	out := []map[string]any{}
	for _, e := range rows {
		out = append(out, enrollmentProjection(e))
	}
	writeJSON(w, 200, map[string]any{"enrollments": out})
}

func (s *Server) getEnrollment(w http.ResponseWriter, r *http.Request) {
	e, err := s.q.GetNodeEnrollment(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_enrollment_not_found", "unknown enrollment id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, enrollmentProjection(e))
}

func (s *Server) revokeEnrollment(w http.ResponseWriter, r *http.Request) {
	e, err := s.q.GetNodeEnrollment(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_enrollment_not_found", "unknown enrollment id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	if e.ConsumedAt.Valid {
		writeErr(w, 409, "node_enrollment_conflict", "a consumed enrollment is never revoked-as-delete")
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "node.enrollment_revoke",
		Target: e.ID, Risk: broker.RiskControlled,
	}
	err = s.br.Execute(r.Context(), op, func() error {
		_, err := s.q.RevokeNodeEnrollment(r.Context(), e.ID)
		return err
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "revoked"})
}

// rotateNodeKey initiates the rotation state machine — brokered intent,
// and the response is exactly initiation truth: the durable allocation
// committed and rotate_key dispatched. Rotation completion is never
// reported here — it is the channel reauthentication's own proof.
func (s *Server) rotateNodeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := s.q.GetNode(r.Context(), id)
	if err != nil {
		writeErr(w, 404, "node_not_found", "no such node")
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "node.key_rotate",
		Target: n.ID, Risk: broker.RiskControlled,
	}
	err = s.br.Execute(r.Context(), op, func() error {
		return s.nodes.InitiateRotation(r.Context(), id)
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		if errors.Is(err, nodecentral.ErrRotationPending) || errors.Is(err, nodecentral.ErrRotationOffline) {
			// one catalogued code for every rotation precondition failure —
			// pending conflict, no online channel, incompatible state
			writeErr(w, 409, "node_key_rotation_unavailable", err.Error())
			return
		}
		writeErr(w, 400, "validation_failed", err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"rotation": "initiated"})
}

// sshBootstrap commits the durable assisted-bootstrap operation after
// brokered confirmed intent. The confirmation surface is rendered by the
// browser before posting — exact endpoint, host-key fingerprint, artifact
// digest, and persistence meaning come from the artifacts/trust/profile
// projections; this endpoint's audit row is the confirmed intent record.
// The response is an op id, never a claim of remote application (§15).
func (s *Server) sshBootstrap(w http.ResponseWriter, r *http.Request) {
	if s.boot == nil {
		writeErr(w, 409, "node_distribution_unavailable", "assisted bootstrap requires artifact distribution and SSH transport")
		return
	}
	var body struct {
		SSHProfileID      int64  `json:"ssh_profile_id"`
		ArtifactVersion   string `json:"artifact_version"`
		AllowSessionBound bool   `json:"allow_session_bound"`
		TLSMode           string `json:"tls_mode"`
		TLSCAPEM          string `json:"tls_ca_pem"`
		TLSSPKI           string `json:"tls_spki_sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeErr(w, 400, "validation_failed", "malformed JSON")
		return
	}
	if body.SSHProfileID == 0 {
		writeErr(w, 400, "validation_failed", "ssh_profile_id is required")
		return
	}
	p := principal(r)
	actor := ""
	if p != nil {
		actor = p.Username
	}
	var opID string
	op := broker.Op{
		Actor: p, Action: "node.bootstrap",
		Target: fmt.Sprintf("ssh:%d", body.SSHProfileID),
		Argv:   []string{"bootstrap", body.ArtifactVersion},
		Risk:   broker.RiskConfirmed,
	}
	// dispatch honesty: ok would read as remote application; the outcome
	// is exactly queued:<op_id> — stage truth lives in the durable op row
	err := s.br.ExecuteResult(r.Context(), op, func() (string, error) {
		var berr error
		opID, berr = s.boot.Bootstrap(r.Context(), nodeboot.BootstrapRequest{
			SSHProfileID:      body.SSHProfileID,
			ArtifactVersion:   body.ArtifactVersion,
			AllowSessionBound: body.AllowSessionBound,
			TLSMode:           body.TLSMode,
			TLSCAPEM:          body.TLSCAPEM,
			TLSSPKI:           body.TLSSPKI,
			Actor:             actor,
		})
		if berr != nil {
			return "", berr
		}
		return "queued:" + opID, nil
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		if errors.Is(err, nodeboot.ErrEndpointBusy) {
			writeErr(w, 409, "node_operation_conflict", err.Error())
			return
		}
		writeErr(w, 400, "validation_failed", err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"op_id": opID})
}

// upgradeNode is the SSH-assisted upgrade endpoint — brokered confirmed
// intent whose confirmation surface renders the endpoint, artifact digest,
// and any breaking host-protocol consequence. The response is the op id;
// upgrade health is the restarted control's own channel proof, never this
// dispatch.
func (s *Server) upgradeNode(w http.ResponseWriter, r *http.Request) {
	if s.boot == nil {
		writeErr(w, 409, "node_distribution_unavailable", "assisted upgrade requires artifact distribution and SSH transport")
		return
	}
	id := r.PathValue("id")
	if _, err := s.q.GetNode(r.Context(), id); err != nil {
		writeErr(w, 404, "node_not_found", "no such node")
		return
	}
	var body struct {
		SSHProfileID               int64  `json:"ssh_profile_id"`
		ArtifactVersion            string `json:"artifact_version"`
		AllowUnmanagedIncompatible bool   `json:"allow_unmanaged_incompatible"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeErr(w, 400, "validation_failed", "malformed JSON")
		return
	}
	if body.SSHProfileID == 0 {
		writeErr(w, 400, "validation_failed", "ssh_profile_id is required")
		return
	}
	var opID string
	op := broker.Op{
		Actor: principal(r), Action: "node.upgrade",
		Target: id,
		Argv:   []string{"upgrade", body.ArtifactVersion},
		Risk:   broker.RiskConfirmed,
	}
	err := s.br.ExecuteResult(r.Context(), op, func() (string, error) {
		var berr error
		opID, berr = s.boot.Upgrade(r.Context(), nodeboot.UpgradeRequest{
			NodeID:                     id,
			SSHProfileID:               body.SSHProfileID,
			ArtifactVersion:            body.ArtifactVersion,
			AllowUnmanagedIncompatible: body.AllowUnmanagedIncompatible,
		})
		if berr != nil {
			return "", berr
		}
		return "queued:" + opID, nil
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		if errors.Is(err, nodeboot.ErrEndpointBusy) {
			writeErr(w, 409, "node_operation_conflict", err.Error())
			return
		}
		var incomp nodeboot.IncompatibleRefusal
		if errors.As(err, &incomp) {
			writeErr(w, 409, "node_protocol_incompatible", err.Error())
			return
		}
		writeErr(w, 400, "validation_failed", err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"op_id": opID})
}

// uninstallNode is the SSH-assisted disable/purge endpoint — brokered
// confirmed intent. Purge without explicit terminate_sessions refuses
// synchronously while live generations remain; the response is otherwise
// the op id, never a claim of remote removal.
func (s *Server) uninstallNode(w http.ResponseWriter, r *http.Request) {
	if s.boot == nil {
		writeErr(w, 409, "node_distribution_unavailable", "assisted uninstall requires SSH transport")
		return
	}
	id := r.PathValue("id")
	if _, err := s.q.GetNode(r.Context(), id); err != nil {
		writeErr(w, 404, "node_not_found", "no such node")
		return
	}
	var body struct {
		SSHProfileID      int64  `json:"ssh_profile_id"`
		Mode              string `json:"mode"`
		TerminateSessions bool   `json:"terminate_sessions"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeErr(w, 400, "validation_failed", "malformed JSON")
		return
	}
	if body.SSHProfileID == 0 {
		writeErr(w, 400, "validation_failed", "ssh_profile_id is required")
		return
	}
	p := principal(r)
	var opID string
	op := broker.Op{
		Actor: p, Action: "node.uninstall",
		Target: id,
		Argv:   []string{"uninstall", body.Mode},
		Risk:   broker.RiskConfirmed,
	}
	err := s.br.ExecuteResult(r.Context(), op, func() (string, error) {
		var berr error
		opID, berr = s.boot.Uninstall(r.Context(), nodeboot.UninstallRequest{
			NodeID:            id,
			SSHProfileID:      body.SSHProfileID,
			Mode:              body.Mode,
			TerminateSessions: body.TerminateSessions,
			Actor:             p,
		})
		if berr != nil {
			return "", berr
		}
		return "queued:" + opID, nil
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if err != nil {
		if errors.Is(err, nodeboot.ErrEndpointBusy) {
			writeErr(w, 409, "node_operation_conflict", err.Error())
			return
		}
		var unsafe nodeboot.UnsafePurgeRefusal
		if errors.As(err, &unsafe) {
			writeErr(w, 409, "node_uninstall_unsafe", err.Error())
			return
		}
		writeErr(w, 400, "validation_failed", err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"op_id": opID})
}

// --- operations projection (durable truth for assisted lifecycle; the
// dispatch machinery itself is the later management surface) ---

func (s *Server) listNodeOperations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListAssistedNodeOps(r.Context())
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	out := []map[string]any{}
	for _, op := range rows {
		out = append(out, opProjection(op))
	}
	writeJSON(w, 200, map[string]any{"operations": out})
}

func opProjection(op gen.NodeOp) map[string]any {
	out := map[string]any{
		"op_id":      op.ID,
		"kind":       op.Kind,
		"state":      op.State,
		"stage":      op.Stage,
		"created_at": op.CreatedAt,
		"updated_at": op.UpdatedAt,
	}
	if op.NodeID.Valid {
		out["node_id"] = op.NodeID.String
	}
	if op.SessionID.Valid {
		out["session_id"] = op.SessionID.String
	}
	if op.FailureClass != "" {
		out["failure_class"] = op.FailureClass
	}
	if op.EndpointHost != "" {
		out["endpoint"] = map[string]any{
			"host": op.EndpointHost, "user": op.EndpointUser,
			"host_key_fingerprint": op.HostKeyFp,
		}
		if op.EndpointPort.Valid {
			out["endpoint"].(map[string]any)["port"] = op.EndpointPort.Int64
		}
	}
	return out
}

func (s *Server) getNodeOperation(w http.ResponseWriter, r *http.Request) {
	op, err := s.q.GetNodeOp(r.Context(), r.PathValue("op_id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "node_operation_not_found", "unknown node operation id")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, opProjection(op))
}

// --- public machine enrollment exchange ---

func (s *Server) machineEnroll(w http.ResponseWriter, r *http.Request) {
	if s.nodes == nil {
		writeErr(w, 503, "unavailable", "node plane not wired")
		return
	}
	if !s.nodes.EnrollAdmission(clientIP(r, s.proxyTrust())) {
		writeErr(w, 429, "rate_limited", "enrollment attempts exceeded")
		return
	}
	cap64 := int64(s.cfg.NodeEnrollExchangeMaxKB) * 1024
	buf, err := io.ReadAll(io.LimitReader(r.Body, cap64+1))
	if err != nil || int64(len(buf)) > cap64 {
		writeErr(w, 400, "validation_failed", "enrollment body missing or oversize")
		return
	}
	var req enroll.Request
	if err := json.Unmarshal(buf, &req); err != nil {
		writeErr(w, 400, "validation_failed", "enrollment JSON malformed")
		return
	}
	resp, err := s.nodes.ConsumeEnrollment(r.Context(), &req)
	if err != nil {
		status, code := enrollmentErrorMapping(err)
		msg := err.Error()
		if status == 401 {
			// Ref: §15 — the exchange must never reveal which part
			// failed: secret mismatch and signature failure are the
			// same generic unauthorized, or a correct-secret/wrong-key
			// distinction becomes a secret-verification oracle for
			// whoever holds an enrollment id.
			msg = "unauthorized"
		}
		writeErr(w, status, code, msg)
		return
	}
	// the security-evidence audit row committed atomically inside the
	// consumption transaction — nothing further is written here
	// the enrollment exchange is a machine endpoint with its own wire
	// contract — the exact flat response shape, never the operator
	// envelope (§15)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_ = json.NewEncoder(w).Encode(resp)
}

func enrollmentErrorMapping(err error) (int, string) {
	switch {
	case errors.Is(err, nodecentral.ErrEnrollmentUnknown):
		return 404, "node_enrollment_not_found"
	case errors.Is(err, nodecentral.ErrEnrollmentExpired),
		errors.Is(err, nodecentral.ErrEnrollmentRevoked),
		errors.Is(err, nodecentral.ErrEnrollmentConsumed),
		errors.Is(err, nodecentral.ErrNodeIDConflict):
		return 409, "node_enrollment_conflict"
	case errors.Is(err, nodecentral.ErrBadSecret),
		errors.Is(err, nodecentral.ErrBadSignature):
		return 401, "unauthorized"
	case errors.Is(err, nodecentral.ErrProtocolIncompat):
		return 409, "node_protocol_incompatible"
	default:
		return 400, "validation_failed"
	}
}

// listNodeArtifacts projects trusted artifact metadata for manual/
// assisted install UX — digests and protocol ranges, never bytes; the
// unavailability of distribution is honest degradation, not a fake list.
func (s *Server) listNodeArtifacts(w http.ResponseWriter, r *http.Request) {
	if s.dist == nil {
		writeJSON(w, 200, map[string]any{
			"artifacts": []any{}, "available": false,
			"degraded": []string{"artifact distribution unavailable: distribution base URL misconfigured"},
		})
		return
	}
	artifacts, degraded, err := s.dist.ListArtifacts()
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"artifacts": artifacts, "available": len(artifacts) > 0,
		"degraded": degraded,
	})
}
