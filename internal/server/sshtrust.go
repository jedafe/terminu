// Ref: .teos/conventions/api-routes-catalog.md (trust surface),
// .teos/sections/08-infrastructure-view.md — host verification.
// The trust lifecycle surface: entries are inspectable and revocable.
// Revocation impugns the peer's identity — unlike credential rotation,
// which says nothing about identity — so live transports to the host
// drop with it: keeping a pipe to a host the operator no longer
// vouches for would be the lie. The loss of running channels on that
// host is the honest cost of what revocation means.
package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/conn"
)

// errHostNotTrusted marks revocation of a host the store never knew —
// mapped to the honest 404 rather than a lying success.
var errHostNotTrusted = errors.New("host not trusted")

// listSSHTrust answers GET /api/ssh/trust: every plain trusted entry
// with the fingerprint the operator verified. The nonstandard count
// rides along so the listing never silently underrepresents the file.
func (s *Server) listSSHTrust(w http.ResponseWriter, r *http.Request) {
	if s.sshUnwired(w) {
		return
	}
	entries, nonstandard, err := s.sshConn.TrustStore().List()
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"entries": entries, "nonstandard_entries": nonstandard,
	})
}

// revokeSSHTrust answers DELETE /api/ssh/trust/{hostPort}: remove every
// plain entry for the host and drop the live transports of every
// profile pointing at it. Unknown hosts are an honest 404 — a silent
// success would let the operator believe a host forgotten that the
// store never knew, which is a different machine state entirely.
func (s *Server) revokeSSHTrust(w http.ResponseWriter, r *http.Request) {
	if s.sshUnwired(w) {
		return
	}
	hostPort := conn.NormalizeHostPortString(r.PathValue("hostPort"))
	if hostPort == "" {
		writeErr(w, 400, "bad_request", "host_port required")
		return
	}
	// Honesty about what this surface does not model, read upfront:
	// revocation never touches nonstandard lines, so the pre-revocation
	// count IS the post-revocation count — no failure-mode question of
	// reading it after the mutation. A wildcard among them could still
	// verify this host even with every plain entry gone, and the
	// response must not let "revoked" overclaim that machine state.
	_, nonstandard, err := s.sshConn.TrustStore().List()
	if err != nil {
		s.internalErr(w, err)
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "ssh.trust_revoke",
		Target: "ssh_trust", Risk: broker.RiskControlled,
		Argv: []string{hostPort},
	}
	removed := 0
	dropped := []string{}
	err = s.br.Execute(r.Context(), op, func() error {
		// Fallible reads BEFORE the irreversible write: an enumeration
		// failure must leave the trust store untouched, never a
		// half-executed revocation the audit row calls an error.
		rows, err := s.q.ListSSHProfiles(r.Context())
		if err != nil {
			return err
		}
		n, err := s.sshConn.TrustStore().Revoke(hostPort)
		if err != nil {
			return err
		}
		if n == 0 {
			return errHostNotTrusted
		}
		removed = n
		// Every profile resolving to this host loses its live transport
		// with the trust that vouched for it. Profiles are few and the
		// mapping is derivable only here — host-keyed trust meets
		// profile-keyed transports. Drop is infallible by signature —
		// the ordering leaves no partial-failure window.
		for _, row := range rows {
			if conn.NormalizeHostPort(row.Host, int(row.Port)) != hostPort {
				continue
			}
			state, _ := s.sshConn.State(fmt.Sprintf("%d", row.ID))
			if state == conn.StateConnected || state == conn.StateConnecting {
				s.sshConn.Drop(fmt.Sprintf("%d", row.ID))
				dropped = append(dropped, row.Name)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errHostNotTrusted) {
			writeErr(w, 404, "host_not_trusted", "no trust entries for that host")
			return
		}
		s.writeSSHOpErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"revoked": true, "entries_removed": removed, "transports_dropped": dropped,
		"nonstandard_entries": nonstandard,
	})
}
