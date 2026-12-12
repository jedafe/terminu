// Ref: .teos/sections/08-infrastructure-view.md (host verification,
// connect/test), .teos/conventions/api-routes-catalog.md.
// The two operator actions on SSH profiles: connect-test and explicit
// host-key trust. Both are brokered controlled ops; the trust decision
// is the only path a host key ever enters the store.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/crypto/ssh"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/conn"
)

// connProfileOf maps the stored row into the transport profile — the
// secret stays a reference end-to-end; only dial resolves it.
func connProfileOf(row sshProfileOut) conn.Profile {
	return conn.Profile{
		ID:        fmt.Sprintf("%d", row.ID),
		Host:      row.Host,
		Port:      int(row.Port),
		User:      row.User,
		AuthKind:  row.AuthKind,
		SecretRef: row.SecretRef,
	}
}

func (s *Server) connectSSHProfile(w http.ResponseWriter, r *http.Request) {
	row, err := s.sshProfileRow(r)
	if err != nil {
		s.writeSSHLookupErr(w, err)
		return
	}
	if s.sshUnwired(w) {
		return
	}
	out := rowToSSHProfile(row)
	op := broker.Op{
		Actor: principal(r), Action: "ssh.connect",
		Target: fmt.Sprintf("ssh:%d", row.ID), Risk: broker.RiskControlled,
		Argv: []string{fmt.Sprintf("%s@%s:%d", row.User, row.Host, row.Port)},
	}
	p := connProfileOf(out)
	err = s.br.Execute(r.Context(), op, func() error {
		// The dial is bounded by TU_SSH_CONNECT_TIMEOUT_S inside conn;
		// the request context carries client cancellation and nothing else.
		_, err := s.sshConn.Connect(r.Context(), p)
		return err
	})
	if err != nil {
		s.writeSSHConnectErr(w, err)
		return
	}
	state, reason := s.sshConn.State(p.ID)
	writeJSON(w, 200, map[string]any{
		"profile_id": row.ID, "state": string(state), "reason": reason,
	})
}

// writeConnErr is the shared typed-transport-error mapper — spawn and
// connect-test surface identical trust/auth/unreachable answers because
// the trust gate is one gate (§08). Returns false when the error is not
// a transport-classification error and the caller should map it itself.
func writeConnErr(w http.ResponseWriter, err error) bool {
	var unknown *conn.HostKeyUnknownError
	var changed *conn.HostKeyChangedError
	switch {
	case errors.As(err, &unknown):
		writeErrDetail(w, 409, "host_key_unknown", unknown.Error(), map[string]any{
			"key_type": unknown.KeyType, "fingerprint": unknown.Fingerprint,
			"key": unknown.Key, "host_port": unknown.HostPort,
		})
	case errors.As(err, &changed):
		writeErrDetail(w, 409, "host_key_changed", changed.Error(), map[string]any{
			"key_type": changed.KeyType, "fingerprint": changed.Fingerprint,
			"stored_fingerprint": changed.StoredFingerprint,
			"key":                changed.Key, "host_port": changed.HostPort,
		})
	case errors.Is(err, conn.ErrAuthFailed):
		writeErr(w, 502, "ssh_auth_failed", err.Error())
	case errors.Is(err, conn.ErrUnreachable):
		writeErr(w, 502, "target_unreachable", err.Error())
	default:
		return false
	}
	return true
}

// writeSSHConnectErr maps the typed transport errors onto the catalog
// codes — trust errors are 409s carrying the decision material, auth is
// 502 without explanation, unreachable is 502, restriction 403.
func (s *Server) writeSSHConnectErr(w http.ResponseWriter, err error) {
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not connect ssh profiles")
		return
	}
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if !writeConnErr(w, err) {
		s.internalErr(w, err)
	}
}

// sshTrustIn is the trust-decision payload. key is the presented public
// key exactly as the connect failure carried it — the fingerprint claim
// is verified against the key material itself, so a mismatched or decoy
// acceptance can never enter the store.
type sshTrustIn struct {
	KeyType     string `json:"key_type"`
	Fingerprint string `json:"fingerprint"`
	Key         string `json:"key"`
}

func (s *Server) trustSSHProfile(w http.ResponseWriter, r *http.Request) {
	row, err := s.sshProfileRow(r)
	if err != nil {
		s.writeSSHLookupErr(w, err)
		return
	}
	if s.sshUnwired(w) {
		return
	}
	var in sshTrustIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "bad_request", "malformed json")
		return
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(in.Key))
	if err != nil {
		writeErr(w, 400, "bad_request", "key is not a parseable authorized-key entry")
		return
	}
	// The fingerprint claim must be proven by the key material — never
	// trusted as a bare assertion. This is what keeps the trust store a
	// record of what the operator actually verified.
	actualFP := ssh.FingerprintSHA256(parsed)
	if actualFP != in.Fingerprint || parsed.Type() != in.KeyType {
		writeErr(w, 400, "bad_request", "key material does not match the claimed fingerprint/key_type")
		return
	}
	hostPort := conn.NormalizeHostPort(row.Host, int(row.Port))
	// First-trust vs re-trust is resolved before the write and carried in
	// the audit argv — §08 requires a re-trust after a changed-key failure
	// to be prominent in the trail, not merely present.
	trustKind := "first-trust"
	if s.sshConn.TrustStore().HasDifferentKey(hostPort, parsed) {
		trustKind = "re-trust"
	}
	op := broker.Op{
		Actor: principal(r), Action: "ssh.trust",
		Target: fmt.Sprintf("ssh:%d", row.ID), Risk: broker.RiskControlled,
		Argv: []string{hostPort, in.KeyType, in.Fingerprint, trustKind},
	}
	err = s.br.Execute(r.Context(), op, func() error {
		// One trusted key per host+keytype: a second trust IS a re-trust,
		// and replace semantics are the trust store's own contract.
		return s.sshConn.TrustStore().Trust(hostPort, parsed, true)
	})
	if err != nil {
		if errors.Is(err, broker.ErrRestricted) {
			writeErr(w, 403, "action_restricted", "role may not trust ssh host keys")
			return
		}
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"trusted": true, "host_port": hostPort,
		"key_type": in.KeyType, "fingerprint": actualFP,
	})
}
