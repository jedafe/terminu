// Ref: .teos/sections/08-infrastructure-view.md (host verification,
// connect/test), .teos/conventions/api-routes-catalog.md.
// The two operator actions on SSH profiles: connect-test and explicit
// host-key trust. Both are brokered controlled ops; the trust decision
// is the only path a host key ever enters the store.
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/crypto/ssh"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/conn"
)

// errSSHEndpointChanged marks a connect-test whose configured endpoint
// moved while the handshake was in flight. It is caller-fixable input,
// not a transport failure: retrying deliberately targets the new endpoint.
var errSSHEndpointChanged = errors.New("ssh endpoint changed during connect")

// errSSHTrustEndpointStale marks a trust write whose profile moved after
// the prompt/input was validated. Trust acceptance is endpoint-exact at
// the write itself, not merely at the earlier request read.
var errSSHTrustEndpointStale = errors.New("ssh endpoint changed before trust write")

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
		if _, err := s.sshConn.Connect(r.Context(), p); err != nil {
			return err
		}
		// The pre-dial row read authorizes the attempt, not success across
		// a mutation/deletion boundary. Prove the endpoint is still the one
		// this connect operation dialed; otherwise drop the pipe rather than
		// leaving a transport to the pre-mutation machine registered under
		// the edited profile.
		current, err := s.q.GetSSHProfile(r.Context(), row.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				s.sshConn.Drop(p.ID)
			}
			return err
		}
		if !p.EndpointEquals(current.Host, int(current.Port), current.User) {
			s.sshConn.Drop(p.ID)
			return errSSHEndpointChanged
		}
		return nil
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
	case errors.Is(err, conn.ErrAuthUnavailable):
		writeErr(w, 409, "ssh_auth_unavailable", err.Error())
	case errors.Is(err, conn.ErrUnreachable):
		writeErr(w, 502, "target_unreachable", err.Error())
	default:
		return false
	}
	return true
}

// writeSSHConnectErr maps the typed transport errors onto the catalog
// codes — trust and locally unavailable auth are actionable 409s, remote
// auth rejection is 502 without explanation, unreachable is 502,
// restriction 403.
func (s *Server) writeSSHConnectErr(w http.ResponseWriter, err error) {
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not connect ssh profiles")
		return
	}
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "ssh_profile_not_found", "unknown ssh profile id")
		return
	}
	if errors.Is(err, errSSHEndpointChanged) || errors.Is(err, conn.ErrConnectInvalidated) {
		writeErr(w, 400, "bad_request", "ssh profile endpoint changed during connect — retry against the current endpoint")
		return
	}
	if !writeConnErr(w, err) {
		s.internalErr(w, err)
	}
}

// sshTrustIn is the trust-decision payload. key is the presented public
// key exactly as the connect failure carried it — the fingerprint claim
// is verified against the key material itself, and host_port binds the
// decision to the endpoint that presented it, so a mismatched, decoy, or
// profile-mutation-crossed acceptance can never enter the store.
type sshTrustIn struct {
	KeyType     string `json:"key_type"`
	Fingerprint string `json:"fingerprint"`
	Key         string `json:"key"`
	HostPort    string `json:"host_port"`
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
	hostPort := conn.NormalizeHostPort(row.Host, int(row.Port))
	if in.HostPort == "" {
		writeErr(w, 400, "bad_request", "host_port is required — trust decisions bind to the endpoint that presented the key")
		return
	}
	if conn.NormalizeHostPortString(in.HostPort) != hostPort {
		writeErr(w, 400, "bad_request", "host_port does not match the profile endpoint — refresh the trust decision instead of trusting a stale prompt")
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
		// Re-read at the write itself: the outer row read validated the
		// request shape, but a PATCH can commit while validation/broker
		// queuing is in progress. TOFU acceptance must name the endpoint
		// that is current at the moment the key enters the store.
		current, err := s.q.GetSSHProfile(r.Context(), row.ID)
		if err != nil {
			return err
		}
		currentHostPort := conn.NormalizeHostPort(current.Host, int(current.Port))
		if currentHostPort != hostPort {
			return errSSHTrustEndpointStale
		}
		// One trusted key per host+keytype: a second trust IS a re-trust,
		// and replace semantics are the trust store's own contract.
		return s.sshConn.TrustStore().Trust(currentHostPort, parsed, true)
	})
	if err != nil {
		if errors.Is(err, broker.ErrRestricted) {
			writeErr(w, 403, "action_restricted", "role may not trust ssh host keys")
			return
		}
		if errors.Is(err, errSSHTrustEndpointStale) {
			writeErr(w, 400, "bad_request", "profile endpoint changed before the trust decision committed — refresh and verify the new fingerprint")
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "ssh_profile_not_found", "unknown ssh profile id")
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
