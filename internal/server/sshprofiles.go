// Ref: .teos/sections/08-infrastructure-view.md (SSH target model),
// .teos/conventions/api-routes-catalog.md (ssh profile routes).
// SSH target-profile CRUD plus the two operator actions — connect-test
// and host-key trust. Every mutation is a brokered controlled op with
// the audit pair; secrets are write-only in, presence booleans out.
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/secrets"
)

// sshProfileOut is the API shape — the only secret-shaped facts are the
// presence booleans. secret_ref itself is opaque and non-sensitive; it
// rides responses so operators can deliberately share one stored secret
// across profiles (the drop-semantics' "unshared" check exists for this).
type sshProfileOut struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        int64  `json:"port"`
	User        string `json:"user"`
	AuthKind    string `json:"auth_kind"`
	SecretRef   string `json:"secret_ref,omitempty"`
	HasKey      bool   `json:"has_key"`
	HasPassword bool   `json:"has_password"`
	Shell       string `json:"shell"`
	ConnState   string `json:"conn_state"`
	ConnReason  string `json:"conn_reason,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

func rowToSSHProfile(row gen.SshProfile) sshProfileOut {
	out := sshProfileOut{
		ID: row.ID, Name: row.Name, Host: row.Host, Port: row.Port,
		User: row.User, AuthKind: row.AuthKind, Shell: row.Shell,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if row.SecretRef.Valid {
		out.SecretRef = row.SecretRef.String
		switch row.AuthKind {
		case "key":
			out.HasKey = true
		case "password":
			out.HasPassword = true
		}
	}
	return out
}

// sshProfileProjection adds the transport state to the redacted profile
// row. Events are only deltas — without this REST snapshot a client that
// opened after connect, or missed frames across an events-socket gap,
// could never render connectivity truthfully without polling.
func (s *Server) sshProfileProjection(row gen.SshProfile) sshProfileOut {
	out := rowToSSHProfile(row)
	state, reason := conn.StateDisconnected, ""
	if s.sshConn != nil {
		state, reason = s.sshConn.State(fmt.Sprintf("%d", row.ID))
	}
	out.ConnState = string(state)
	out.ConnReason = reason
	return out
}

// sshProfileIn is POST/PATCH input. Key/Password are write-only secret
// material — present means store-and-use, absent means untouched (PATCH)
// or required-by-kind missing (POST). SecretRef references an already
// stored secret — the deliberate-sharing path; it is validated against
// the store at save, per §08, never at connect time.
type sshProfileIn struct {
	Name      *string `json:"name"`
	Host      *string `json:"host"`
	Port      *int64  `json:"port"`
	User      *string `json:"user"`
	AuthKind  *string `json:"auth_kind"`
	Key       *string `json:"key"`
	Password  *string `json:"password"`
	SecretRef *string `json:"secret_ref"`
	Shell     *string `json:"shell"`
}

var (
	// Conservative validation per §08: host is a DNS name or IP — the
	// character class is the metacharacter surface control, not a full
	// DNS grammar. User is a POSIX account name.
	sshHostRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,253}$`)
	sshUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	sshNameRe = regexp.MustCompile(`^[^\x00-\x1f]{1,64}$`)
)

func validateSSHHost(host string) bool {
	if !sshHostRe.MatchString(host) {
		return false
	}
	// Colons only legitimate inside an IPv6 literal.
	if strings.Count(host, ":") > 0 && net.ParseIP(host) == nil {
		return false
	}
	return true
}

func validateSSHShell(shell string) bool {
	if shell == "" {
		return true
	}
	// The remote shell override is a binary path — absolute, no whitespace
	// or shell punctuation; it is exec'd remotely, never interpreted.
	return strings.HasPrefix(shell, "/") && !strings.ContainsAny(shell, " \t\n;&|`$\"'")
}

// sshDeps wires the transport layer into the server. Tests construct the
// server as a struct literal, so — like the broker/manager wiring — the
// injection is a setter rather than constructor churn.
func (s *Server) SetSSH(mgr *conn.Manager) {
	s.sshConn = mgr
	s.assembleBoot()
}

func (s *Server) listSSHProfiles(w http.ResponseWriter, r *http.Request) {
	rows, err := s.q.ListSSHProfiles(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]sshProfileOut, 0, len(rows))
	for _, row := range rows {
		out = append(out, s.sshProfileProjection(row))
	}
	writeJSON(w, 200, map[string]any{"profiles": out})
}

func (s *Server) getSSHProfile(w http.ResponseWriter, r *http.Request) {
	row, err := s.sshProfileRow(r)
	if err != nil {
		s.writeSSHLookupErr(w, err)
		return
	}
	writeJSON(w, 200, s.sshProfileProjection(row))
}

var errSSHBadID = errors.New("invalid ssh profile id")

func (s *Server) sshProfileRow(r *http.Request) (gen.SshProfile, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return gen.SshProfile{}, errSSHBadID
	}
	return s.q.GetSSHProfile(r.Context(), id)
}

func (s *Server) writeSSHLookupErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeErr(w, 404, "ssh_profile_not_found", "unknown ssh profile id")
	case errors.Is(err, errSSHBadID):
		writeErr(w, 400, "bad_request", "invalid ssh profile id")
	default:
		s.internalErr(w, err) // a database failure is never a client error
	}
}

// sshSecretsMissing reports honest degradation when the transport layer
// is not wired — a server-boot invariant, never a runtime state.
func (s *Server) sshUnwired(w http.ResponseWriter) bool {
	if s.sshConn == nil {
		writeErr(w, 500, "internal", "ssh transport not wired")
		return true
	}
	return false
}

func (s *Server) createSSHProfile(w http.ResponseWriter, r *http.Request) {
	var in sshProfileIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "bad_request", "malformed json")
		return
	}
	if s.sshUnwired(w) {
		return
	}
	row, errMsg, code := s.buildSSHProfileRow(in, nil)
	if errMsg != "" {
		writeErr(w, code, "bad_request", errMsg)
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "ssh.profile.create",
		Target: "ssh:new", Risk: broker.RiskControlled,
		Argv: []string{row.Name, row.Host},
	}
	var created gen.SshProfile
	err := s.br.Execute(r.Context(), op, func() error {
		ref, err := s.storeSSHSecret(in)
		if err != nil {
			return err
		}
		// A freshly minted ref belongs to this create alone — if the row
		// insert fails, rolling it back is cleanup of something that never
		// became a stored secret, never collection of operator data. A
		// shared pre-existing ref is of course never touched.
		freshMint := ref != "" && (in.Key != nil || in.Password != nil)
		if ref != "" {
			row.SecretRef = sql.NullString{String: ref, Valid: true}
		}
		var cerr error
		created, cerr = s.q.CreateSSHProfile(r.Context(), gen.CreateSSHProfileParams{
			Name: row.Name, Host: row.Host, Port: row.Port, User: row.User,
			AuthKind: row.AuthKind, SecretRef: row.SecretRef, Shell: row.Shell,
		})
		if cerr != nil && freshMint {
			_ = s.sshConn.Secrets().Delete(ref)
		}
		return cerr
	})
	if err != nil {
		s.writeSSHOpErr(w, err)
		return
	}
	writeJSON(w, 201, s.sshProfileProjection(created))
}

func (s *Server) patchSSHProfile(w http.ResponseWriter, r *http.Request) {
	existing, err := s.sshProfileRow(r)
	if err != nil {
		s.writeSSHLookupErr(w, err)
		return
	}
	var in sshProfileIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "bad_request", "malformed json")
		return
	}
	if s.sshUnwired(w) {
		return
	}
	row, errMsg, code := s.buildSSHProfileRow(in, &existing)
	if errMsg != "" {
		writeErr(w, code, "bad_request", errMsg)
		return
	}
	endpointChanged := sshEndpointIdentityChanged(existing, row)
	endpoint := fmt.Sprintf("%s@%s:%d", row.User, row.Host, row.Port)
	op := broker.Op{
		Actor: principal(r), Action: "ssh.profile.update",
		Target: fmt.Sprintf("ssh:%d", existing.ID), Risk: broker.RiskControlled,
		// Credential binding and endpoint identity are the security-relevant
		// halves of an update: fresh material is a rotation, a secret_ref
		// set/clear is a rebind, and host/port/user mutation invalidates the
		// live transport. metadata-only must mean exactly that. Bare tokens
		// (the key=value shape is redactor-redacted by deliberate design),
		// never the material.
		Argv: []string{row.Name, endpoint, rotationToken(in), endpointToken(endpointChanged)},
	}
	mutationCommitted := false
	err = s.br.Execute(r.Context(), op, func() error {
		ref, err := s.storeSSHSecret(in)
		if err != nil {
			return err
		}
		freshMint := ref != "" && (in.Key != nil || in.Password != nil)
		switch {
		case ref != "":
			row.SecretRef = sql.NullString{String: ref, Valid: true}
		case in.SecretRef != nil && *in.SecretRef == "":
			row.SecretRef = sql.NullString{} // explicit clear — auth-kind transitions need it
		}
		uerr := s.q.UpdateSSHProfile(r.Context(), gen.UpdateSSHProfileParams{
			ID: existing.ID, Name: row.Name, Host: row.Host, Port: row.Port,
			User: row.User, AuthKind: row.AuthKind, SecretRef: row.SecretRef,
			Shell: row.Shell,
		})
		if uerr != nil && freshMint {
			// Same rollback rule as create: a never-referenced mint is
			// cleanup, not collection.
			_ = s.sshConn.Secrets().Delete(ref)
		}
		if uerr == nil {
			mutationCommitted = true
		}
		return uerr
	})
	if endpointChanged && mutationCommitted {
		// Transport invalidation is tied to the committed endpoint mutation,
		// not merely to a successful HTTP response. If the post-execution
		// audit write fails, the operator must consult the audit trail before
		// retrying — but the stale pipe still must never survive the endpoint
		// change that did commit.
		s.sshConn.Drop(fmt.Sprintf("%d", existing.ID))
	}
	if err != nil {
		s.writeSSHOpErr(w, err)
		return
	}
	updated, err := s.q.GetSSHProfile(r.Context(), existing.ID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, s.sshProfileProjection(updated))
}

func (s *Server) deleteSSHProfile(w http.ResponseWriter, r *http.Request) {
	existing, err := s.sshProfileRow(r)
	if err != nil {
		s.writeSSHLookupErr(w, err)
		return
	}
	drop := r.URL.Query().Get("drop_secrets") == "true"
	op := broker.Op{
		Actor: principal(r), Action: "ssh.profile.delete",
		Target: fmt.Sprintf("ssh:%d", existing.ID), Risk: broker.RiskControlled,
		// The drop request is the irreversible half of this mutation —
		// an audit row that cannot distinguish drop from keep is not
		// forensic evidence of what the operator actually did. Bare
		// tokens, never key=value: the broker redactor deliberately
		// redacts every KEY=value shape (env assignments ride argv in
		// the spawn path), and a boolean is not worth weakening that.
		Argv: []string{existing.Name, existing.Host, dropToken(drop)},
	}
	dropped := false
	profileDeleted := false
	err = s.br.Execute(r.Context(), op, func() error {
		if err := s.q.DeleteSSHProfile(r.Context(), existing.ID); err != nil {
			return err
		}
		profileDeleted = true
		// drop_secrets is the ONLY collection path, and only when unshared:
		// secrets are never silently collected, but an explicit operator
		// drop of a secret nothing else references is honored exactly.
		if drop && existing.SecretRef.Valid {
			n, err := s.q.CountSSHProfilesBySecretRef(r.Context(), existing.SecretRef)
			if err != nil {
				return err
			}
			if n == 0 {
				if err := s.sshConn.Secrets().Delete(existing.SecretRef.String); err != nil {
					return err
				}
				dropped = true
			}
		}
		return nil
	})
	if profileDeleted {
		// Deleting the profile impugns every transport authenticated as that
		// endpoint binding, independent of whether a later secret-cleanup or
		// audit-outcome step fails. Never let a live pipe survive a deletion
		// that did commit.
		s.sshConn.Drop(fmt.Sprintf("%d", existing.ID))
	}
	if err != nil {
		s.writeSSHOpErr(w, err)
		return
	}
	// The operator asked for a drop — the response must say whether it
	// was honored. A shared secret survives by design, and believing
	// otherwise is exactly the kind of false confidence this surface
	// exists to prevent.
	writeJSON(w, 200, map[string]any{"deleted": true, "secrets_dropped": dropped})
}

// dropToken/rotationToken render mutation semantics as positional audit
// tokens — presence-shaped forensics the blunt argv redactor cannot eat.
func dropToken(drop bool) string {
	if drop {
		return "drop-secrets"
	}
	return "keep-secrets"
}

func rotationToken(in sshProfileIn) string {
	switch {
	case in.Key != nil || in.Password != nil:
		return "rotation"
	case in.SecretRef != nil:
		return "rebind" // set, change, or clear — the binding moved
	default:
		return "metadata-only"
	}
}

func endpointToken(changed bool) string {
	if changed {
		return "endpoint-mutation"
	}
	return "endpoint-unchanged"
}

// sshEndpointIdentityChanged compares through the conn layer's normalized
// endpoint identity rather than raw spelling. DNS case is not a machine
// mutation; host/port/user semantic movement is.
func sshEndpointIdentityChanged(existing gen.SshProfile, row gen.CreateSSHProfileParams) bool {
	old := conn.Profile{Host: existing.Host, Port: int(existing.Port), User: existing.User}
	return !old.EndpointEquals(row.Host, int(row.Port), row.User)
}

func (s *Server) writeSSHOpErr(w http.ResponseWriter, err error) {
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not manage ssh profiles")
		return
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed") {
		writeErr(w, 400, "bad_request", "an ssh profile with that name already exists")
		return
	}
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, secrets.ErrNoKey) {
		writeErr(w, 409, "ssh_auth_unavailable", "secret store is not configured — set TU_SECRETS_KEY and restart before saving SSH key or password material")
		return
	}
	var vErr *sshValidationError
	if errors.As(err, &vErr) {
		writeErr(w, 400, "bad_request", vErr.Error())
		return
	}
	s.internalErr(w, err)
}

// sshValidationError classifies secret-material and reference failures
// discovered inside the brokered mechanics — they are client input
// problems (400), never internal errors.
type sshValidationError struct{ msg string }

func (e *sshValidationError) Error() string { return e.msg }

// storeSSHSecret seals any new secret material from the request and
// returns the ref to use. Empty means: nothing new supplied — the
// caller decides between keep/clear/use-referenced. Key material is
// validated as an unencrypted PEM private key at save — a connect-time
// surprise is exactly what §08's validate-at-save rule exists to prevent.
func (s *Server) storeSSHSecret(in sshProfileIn) (string, error) {
	store := s.sshConn.Secrets()
	switch {
	case in.Key != nil:
		if _, err := ssh.ParsePrivateKey([]byte(*in.Key)); err != nil {
			return "", &sshValidationError{"key is not a valid unencrypted PEM private key (passphrase-protected keys are unsupported — use agent auth)"}
		}
		ref, err := store.Put([]byte(*in.Key))
		if err != nil {
			return "", err
		}
		return ref, nil
	case in.Password != nil:
		if *in.Password == "" {
			return "", &sshValidationError{"password must be non-empty"}
		}
		ref, err := store.Put([]byte(*in.Password))
		if err != nil {
			return "", err
		}
		return ref, nil
	case in.SecretRef != nil && *in.SecretRef != "":
		// Sharing an existing secret is deliberate, and the reference is
		// validated against the store at save — never at connect time.
		if !store.Has(*in.SecretRef) {
			return "", &sshValidationError{"secret_ref does not reference a stored secret"}
		}
		return *in.SecretRef, nil
	}
	return "", nil
}

// buildSSHProfileRow merges input over existing (nil for create) and
// validates the result against §08's conservative rules. It does NOT
// resolve secrets — ref finality happens inside the brokered mechanics
// so a failed validation never writes a store entry.
func (s *Server) buildSSHProfileRow(in sshProfileIn, existing *gen.SshProfile) (gen.CreateSSHProfileParams, string, int) {
	row := gen.CreateSSHProfileParams{Port: 22}
	if existing != nil {
		row = gen.CreateSSHProfileParams{
			Name: existing.Name, Host: existing.Host, Port: existing.Port,
			User: existing.User, AuthKind: existing.AuthKind,
			SecretRef: existing.SecretRef, Shell: existing.Shell,
		}
	}
	if in.Name != nil {
		row.Name = strings.TrimSpace(*in.Name)
	}
	if in.Host != nil {
		row.Host = strings.TrimSpace(*in.Host)
	}
	if in.Port != nil {
		row.Port = *in.Port
	}
	if in.User != nil {
		row.User = strings.TrimSpace(*in.User)
	}
	if in.AuthKind != nil {
		row.AuthKind = *in.AuthKind
		if existing != nil && *in.AuthKind != existing.AuthKind {
			// A kind change invalidates the stored reference: key material
			// is not a password, and agent carries nothing. The secret
			// itself stays in the store untouched — only the row's
			// reference drops. New material is validated below.
			row.SecretRef = sql.NullString{}
		}
	}
	if row.AuthKind == "agent" {
		row.SecretRef = sql.NullString{} // agent never carries a reference
	}
	if in.Shell != nil {
		row.Shell = strings.TrimSpace(*in.Shell)
	}
	if row.Name == "" || !sshNameRe.MatchString(row.Name) {
		return row, "name must be 1–64 characters without control characters", 400
	}
	if !validateSSHHost(row.Host) {
		return row, "host must be a DNS name or IP address", 400
	}
	if row.Port < 1 || row.Port > 65535 {
		return row, "port must be 1–65535", 400
	}
	if !sshUserRe.MatchString(row.User) {
		return row, "user must be a POSIX account name", 400
	}
	switch row.AuthKind {
	case "key", "password":
		hasMaterial := in.Key != nil || in.Password != nil || (in.SecretRef != nil && *in.SecretRef != "")
		hasExisting := row.SecretRef.Valid && row.SecretRef.String != "" && existing != nil
		if in.AuthKind != nil && existing != nil && *in.AuthKind != existing.AuthKind {
			hasExisting = false // kind change invalidates the old ref's usability
		}
		if !hasMaterial && !hasExisting {
			return row, fmt.Sprintf("auth kind %q needs secret material — key/password in the request or a shared secret_ref", row.AuthKind), 400
		}
		if row.AuthKind == "key" && in.Password != nil {
			return row, "password material supplied for key auth", 400
		}
		if row.AuthKind == "password" && in.Key != nil {
			return row, "key material supplied for password auth", 400
		}
	case "agent":
		if in.Key != nil || in.Password != nil || (in.SecretRef != nil && *in.SecretRef != "") {
			return row, "agent auth takes no secret material — the agent is the secret", 400
		}
	default:
		return row, "auth_kind must be key, agent, or password", 400
	}
	if !validateSSHShell(row.Shell) {
		return row, "shell must be an absolute binary path without shell punctuation", 400
	}
	return row, "", 0
}
