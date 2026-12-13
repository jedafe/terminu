// Ref: .teos/conventions/api-routes-catalog.md (secrets routes),
// .teos/sections/09-security-execution-broker.md — secret lifecycle.
// The operator-facing collection surface: refs are opaque non-sensitive
// ids by design, so they are listable with their usage; material never
// is. Collection is explicit-only and refuses while referenced — the
// store accumulates nothing forever and bricks nothing silently.
package server

import (
	"database/sql"
	"fmt"
	"net/http"

	"github.com/jedafe/terminu/internal/broker"
)

type secretRefOut struct {
	Ref      string             `json:"ref"`
	Profiles []secretProfileUse `json:"profiles"`
}

type secretProfileUse struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// listSecrets answers GET /api/secrets: every ref in the store with the
// profiles referencing it. Orphaned entries — zero profiles — are the
// rotation/rebind residue this surface exists to make collectable.
func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request) {
	store := s.sshConn.Secrets()
	out := []secretRefOut{}
	for _, ref := range store.Refs() {
		rows, err := s.q.ListSSHProfilesBySecretRef(r.Context(), sql.NullString{String: ref, Valid: true})
		if err != nil {
			s.internalErr(w, err)
			return
		}
		entry := secretRefOut{Ref: ref, Profiles: []secretProfileUse{}}
		for _, row := range rows {
			entry.Profiles = append(entry.Profiles, secretProfileUse{ID: row.ID, Name: row.Name})
		}
		out = append(out, entry)
	}
	writeJSON(w, 200, map[string]any{"secrets": out})
}

// deleteSecret answers DELETE /api/secrets/{ref}: collect one secret.
// Two honest refusals: unknown refs are a 404 (the operator's reference
// is meaningless — say so), and referenced refs are a 409 naming the
// profiles — deleting those would brick their next connect silently,
// which is exactly what this surface may never do.
func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	store := s.sshConn.Secrets()
	if !store.Has(ref) {
		writeErr(w, 404, "secrets_unknown", "no secret with that ref")
		return
	}
	rows, err := s.q.ListSSHProfilesBySecretRef(r.Context(), sql.NullString{String: ref, Valid: true})
	if err != nil {
		s.internalErr(w, err)
		return
	}
	if len(rows) > 0 {
		names := []string{}
		for _, row := range rows {
			names = append(names, row.Name)
		}
		// The detail names the referencing profiles — the operator
		// cannot act on "in use" without knowing by whom.
		writeErrDetail(w, 409, "secret_in_use",
			fmt.Sprintf("secret is referenced by %d profile(s)", len(rows)),
			map[string]any{"profiles": names})
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "secrets.drop",
		Target: "secrets", Risk: broker.RiskControlled,
		// The ref is opaque and non-sensitive by design — it is the only
		// thing the audit row may carry, and carry it must: collection
		// is irreversible.
		Argv: []string{ref},
	}
	err = s.br.Execute(r.Context(), op, func() error {
		return store.Delete(ref)
	})
	if err != nil {
		s.writeSSHOpErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}
