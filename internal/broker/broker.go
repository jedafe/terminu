// Ref: .teos/sections/09-security-execution-broker.md, .teos/adr/ADR-004-execution-broker-only-path.md
// The ONLY path for privileged work. Every op: identity → policy → audit.
// Confirmation is two shapes per §09: token-bound (the HMAC machinery —
// currently unexercised, because no live op decouples confirmation from
// execution) and same-request browser-rendered (file-manager delete,
// node revocation — the audit row carrying the exact target is the
// confirmed intent record). The token machinery returns when an op whose
// confirmation decouples in time or party needs it.
package broker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/db/gen"
)

type Risk string

const (
	RiskInformational Risk = "informational"
	RiskControlled    Risk = "controlled"
	RiskConfirmed     Risk = "confirmed"
	RiskRestricted    Risk = "restricted"
)

// Op is one privileged request.
type Op struct {
	Actor  *auth.Principal
	Action string   // terminal.spawn, session.kill, ...
	Target string   // local | ssh:<id> | docker:<id> | sftp
	Argv   []string // structured — never interpolated into shell strings
	Risk   Risk
}

// ErrRestricted maps to the action_restricted error code.
var ErrRestricted = errors.New("action_restricted")

// Broker gates + audits every privileged action.
type Broker struct {
	q *gen.Queries
}

func New(q *gen.Queries) *Broker { return &Broker{q: q} }

// builderSchemaAction marks configuration mutations §14 reserves for
// admins even though their risk class is controlled. The decision lives here
// because the broker is the authorization chokepoint, not a route annotation.
func builderSchemaAction(action string) bool {
	switch action {
	case "builder.field.save", "builder.field.delete", "builder.template.save", "builder.template.delete":
		return true
	default:
		return false
	}
}

// Check applies identity → policy. Execute pairs it with the op mechanics
// and audit write. Phase 1 policy: viewers get no mutations; operators/admin
// spawn per TU_MAX_SESSIONS (enforced by the session manager). Builder schema
// mutations are an action-local admin exception within controlled risk.
func (b *Broker) Check(op Op) error {
	if op.Actor == nil {
		return ErrRestricted
	}
	if builderSchemaAction(op.Action) && op.Actor.Role != "admin" {
		return ErrRestricted
	}
	switch op.Risk {
	case RiskInformational:
		return nil
	case RiskControlled, RiskConfirmed:
		if op.Actor.Role == "viewer" {
			return ErrRestricted
		}
		return nil
	case RiskRestricted:
		if op.Actor.Role != "admin" {
			return ErrRestricted
		}
		return nil
	}
	// Fail closed: an unknown/empty risk class is never implicitly
	// allowed — it must be registered as a known class first.
	return ErrRestricted
}

// AuditError marks the audit-write half of Execute. The op mechanics may
// also have failed, so the error is joined rather than replacing runErr;
// callers must check IsAuditError before mapping operational errors.
type AuditError struct{ Err error }

func (e *AuditError) Error() string { return "audit write failed: " + e.Err.Error() }
func (e *AuditError) Unwrap() error { return e.Err }

// IsAuditError reports whether err contains Execute's audit-write failure.
func IsAuditError(err error) bool {
	var ae *AuditError
	return errors.As(err, &ae)
}

// Execute is the ADR-004 chokepoint: policy check → audit intent → run →
// audit outcome, one call, impossible to skip a stage. The two-row shape is
// deliberate: if the intent row cannot be written, mechanics never run, so
// no privileged mutation can exist without audit evidence. If the outcome
// write later fails, the started row still proves the op entered execution
// and IsAuditError remains the loud caller-visible failure.
func (b *Broker) Execute(ctx context.Context, op Op, fn func() error) error {
	return b.ExecuteResult(ctx, op, func() (string, error) {
		return "", fn()
	})
}

// ExecuteResult is Execute with mechanics reporting the honest outcome
// string: an empty success outcome stays "ok", but asynchronous dispatches
// must not flatten queued intent into the same spelling as completed
// dispatch — the node terminate path reports `queued:<op_id>` so the audit
// outcome row can never be read as process termination (§15). Failure
// outcomes remain "error" regardless; the custom string is success-only.
func (b *Broker) ExecuteResult(ctx context.Context, op Op, fn func() (string, error)) error {
	if err := b.Check(op); err != nil {
		return err
	}
	// The audit writes must survive client disconnect/request cancellation:
	// otherwise a canceled --help scrape or spawn could execute with no row.
	// SQLite itself carries a busy timeout, so detaching only cancellation —
	// not values — preserves the integrity rule without inventing another
	// deployment knob.
	auditCtx := context.WithoutCancel(ctx)
	if aerr := b.Audit(auditCtx, op, "started"); aerr != nil {
		return &AuditError{Err: aerr}
	}

	// A panic in mechanics is still an executed privileged op: write its
	// outcome before re-panicking rather than leaving only the intent row.
	var runErr error
	var outcome string
	var panicValue any
	panicked := true
	func() {
		defer func() {
			if panicValue = recover(); panicValue == nil {
				panicked = false
			}
		}()
		outcome, runErr = fn()
	}()
	res := outcome
	if res == "" {
		res = "ok"
	}
	if runErr != nil || panicked {
		res = "error"
	}
	if aerr := b.Audit(auditCtx, op, res); aerr != nil {
		runErr = errors.Join(runErr, &AuditError{Err: aerr})
	}
	if panicked {
		panic(panicValue)
	}
	return runErr
}

// AuditTx is the Audit row write inside a caller-owned transaction — for
// mutations whose security evidence must commit atomically with the state
// change itself (the enrollment consumption: the evidence of identity
// creation must not exist without the identity nor vice versa). Same row
// shape, same redaction — never a forked audit format.
func (b *Broker) AuditTx(ctx context.Context, tx *sql.Tx, op Op, result string) error {
	return b.auditWith(b.q.WithTx(tx), ctx, op, result)
}

// Audit appends the op + result — write failure fails the op (no silent
// privileged actions, ADR-004). The TEXT column carries a canonical JSON
// array — space-joining would destroy the very argument boundaries literal
// audit is meant to prove; clients/tests parse the JSON while older rows
// remain plain text.
func (b *Broker) Audit(ctx context.Context, op Op, result string) error {
	return b.auditWith(b.q, ctx, op, result)
}

// auditWith is the single row-shape writer — every audit row in the
// system lands here whether standalone or tx-scoped.
func (b *Broker) auditWith(q *gen.Queries, ctx context.Context, op Op, result string) error {
	argvBytes, _ := json.Marshal(redactArgv(op.Argv))
	argv := string(argvBytes)
	var uid sql.NullInt64
	actor := "anonymous"
	if op.Actor != nil {
		actor = op.Actor.Username
		// The system principal (UserID 0) is no user row — NULL, not a
		// dangling FK-ish zero.
		if op.Actor.UserID != 0 {
			uid = sql.NullInt64{Int64: op.Actor.UserID, Valid: true}
		}
	}
	return q.WriteAudit(ctx, gen.WriteAuditParams{
		Actor: actor, ActorID: uid,
		Action: op.Action, Target: op.Target, Argv: argv, Result: result,
	})
}

// secretKeyRe matches argv tokens that conventionally carry credentials —
// audit is forever; the secret itself never belongs in it.
var secretKeyRe = regexp.MustCompile(`(?i)(token|secret|passwd|password|api[-_]?key|credential|auth)`)
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// redactArgv scrubs credential values before the audit row: --token X
// keeps the flag but drops X; KEY=value assignments whose key matches
// redact to KEY=[redacted]. Structured argv stays structured — only the
// secret value is masked.
func redactArgv(argv []string) []string {
	out := make([]string, len(argv))
	copy(out, argv)
	for i, a := range out {
		if k, v, ok := strings.Cut(a, "="); ok && v != "" && (secretKeyRe.MatchString(k) || envKeyRe.MatchString(k)) {
			// Environment assignments become literal argv because the spawn
			// path uses env(1) to survive sudo. Any value may be sensitive;
			// audit keeps structure/key identity but never trusts a heuristic
			// to decide which values are secrets.
			out[i] = k + "=[redacted]"
			continue
		}
		if strings.HasPrefix(a, "-") && secretKeyRe.MatchString(strings.TrimLeft(a, "-")) && i+1 < len(out) {
			out[i+1] = "[redacted]"
		}
	}
	return out
}
