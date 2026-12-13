// Ref: .teos/conventions/api-routes-catalog.md (secrets routes),
// .teos/sections/09-security-execution-broker.md — secret lifecycle.
// The operator-facing collection surface: refs are opaque non-sensitive
// ids by design, so they are listable with their usage; material never
// is. Collection is explicit-only and refuses while referenced — the
// store accumulates nothing forever and bricks nothing silently.
package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/secrets"
)

// errSecretInUse marks the closure-level binding discovery — a profile
// bound the ref in the race window. It maps to the same honest 409 the
// pre-check produces; the operator cannot and need not distinguish
// "was bound" from "became bound mid-request".
var errSecretInUse = fmt.Errorf("secret in use")

// SetSecrets wires the store — the setter pattern matching SetSSH,
// since tests construct Server as a struct literal.
func (s *Server) SetSecrets(store *secrets.Store) { s.secretStore = store }

// secretsUnwired is the guard for the surface's own dependency — never
// the SSH manager's, which is a separate wiring concern entirely.
func (s *Server) secretsUnwired(w http.ResponseWriter) bool {
	if s.secretStore == nil {
		writeErr(w, 500, "internal", "secrets store not wired")
		return true
	}
	return false
}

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
	if s.secretsUnwired(w) {
		return
	}
	store := s.secretStore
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
	if s.secretsUnwired(w) {
		return
	}
	ref := r.PathValue("ref")
	store := s.secretStore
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
		// Re-check binding inside the audited mutation: a concurrent
		// profile write in the window since the first check must never
		// collect a secret out from under a fresh reference. Single-admin
		// makes the race near-impossible — the re-check shrinks it to
		// the deletion itself rather than the request's lifetime.
		rows, err := s.q.ListSSHProfilesBySecretRef(r.Context(), sql.NullString{String: ref, Valid: true})
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return fmt.Errorf("%w: bound by %d profile(s) since the request began", errSecretInUse, len(rows))
		}
		return store.Delete(ref)
	})
	if err != nil {
		if errors.Is(err, errSecretInUse) {
			// The race-edge refusal carries the same actionable shape
			// as the pre-check: the binding is now stable, so naming
			// the profiles is one cheap read in a vanishingly rare path.
			names := []string{}
			if rows, rerr := s.q.ListSSHProfilesBySecretRef(r.Context(), sql.NullString{String: ref, Valid: true}); rerr == nil {
				for _, row := range rows {
					names = append(names, row.Name)
				}
			}
			writeErrDetail(w, 409, "secret_in_use",
				"secret became referenced during the request — collection refused",
				map[string]any{"profiles": names})
			return
		}
		s.writeSSHOpErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}
