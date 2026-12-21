package broker

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// redactArgv: credential values never reach the audit row — not in
// --flag value form, not in KEY=value form; the structure survives.
func TestRedactArgv(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{[]string{"claude", "--continue"}, []string{"claude", "--continue"}},
		{[]string{"tool", "--token", "sk-abc123"}, []string{"tool", "--token", "[redacted]"}},
		{[]string{"env", "ANTHROPIC_API_KEY=sk-x", "claude"}, []string{"env", "ANTHROPIC_API_KEY=[redacted]", "claude"}},
		{[]string{"tool", "--password=hunter2"}, []string{"tool", "--password=[redacted]"}},
		{[]string{"git", "commit", "-m", "token refresh"}, []string{"git", "commit", "-m", "token refresh"}}, // positional prose is not a flag value
		// Server-generated forensic metadata never wears the env-assignment
		// shape — the colon-labeled form is what corpus-write audit carries,
		// and it must survive redaction intact (§16 count/bytes evidence).
		{[]string{"prj_x", "/proj/repo", "abc123", "files:2", "bytes:4096"}, []string{"prj_x", "/proj/repo", "abc123", "files:2", "bytes:4096"}},
		// ...while genuinely env-shaped assignments redact even when the key
		// is not secret-named, because env(1) argv can embed credentials
		// under any key (DATABASE_URL and friends).
		{[]string{"env", "DATABASE_URL=postgres://u:p@h/db", "psql"}, []string{"env", "DATABASE_URL=[redacted]", "psql"}},
	} {
		if got := redactArgv(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("in %v: got %v want %v", tc.in, got, tc.want)
		}
	}
}

// Execute must make audit failure distinguishable from the op mechanics:
// routes surface that as the ADR-004 loud 500 even when the underlying
// privileged work also returned an error.
func TestExecuteAuditErrorIsIdentifiable(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	br := New(gen.New(d))
	runErr := errors.New("mechanics failed")
	err = br.Execute(ctx, Op{
		Actor: auth.SystemPrincipal, Action: "test.exec", Target: "local", Risk: RiskInformational,
	}, func() error {
		// Let the intent row succeed, then make the outcome append fail:
		// audit failure must remain distinguishable even when mechanics
		// also failed.
		_ = d.Close()
		return runErr
	})
	if !IsAuditError(err) {
		t.Fatalf("audit failure not identifiable: %v", err)
	}
	if !errors.Is(err, runErr) {
		t.Fatalf("mechanics error lost from joined error: %v", err)
	}
}

// A canceled request context must not cancel the audit append itself:
// the execution already happened (or was attempted), and ADR-004 rows are
// integrity evidence, not response-dependent work.
func TestExecuteAuditSurvivesRequestCancellation(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	br := New(gen.New(d))
	opCtx, cancel := context.WithCancel(ctx)
	cancel()
	runErr := errors.New("target saw cancellation")
	err = br.Execute(opCtx, Op{
		Actor: auth.SystemPrincipal, Action: "test.canceled", Target: "local", Risk: RiskInformational,
	}, func() error { return runErr })
	if !errors.Is(err, runErr) {
		t.Fatalf("run error = %v, want %v", err, runErr)
	}
	if IsAuditError(err) {
		t.Fatalf("audit should survive cancellation: %v", err)
	}
	rows, err := d.QueryContext(ctx, `SELECT result FROM audit_log WHERE action = 'test.canceled' ORDER BY id`)
	if err != nil {
		t.Fatalf("audit rows missing after canceled op context: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var results []string
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			t.Fatalf("scan audit result: %v", err)
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit rows: %v", err)
	}
	if !reflect.DeepEqual(results, []string{"started", "error"}) {
		t.Fatalf("audit results = %v, want [started error]", results)
	}
}

// If even the intent row cannot be written, mechanics must never run.
// That is the no-silent-mutation guarantee: audit failure happens before
// the privileged side effect, not after it.
func TestExecuteIntentAuditFailurePreventsExecution(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	br := New(gen.New(d))
	if err := d.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	called := false
	err = br.Execute(ctx, Op{
		Actor: auth.SystemPrincipal, Action: "test.noexec", Target: "local", Risk: RiskInformational,
	}, func() error {
		called = true
		return nil
	})
	if !IsAuditError(err) {
		t.Fatalf("intent audit failure not identifiable: %v", err)
	}
	if called {
		t.Fatal("mechanics ran despite intent audit failure")
	}
}

func TestBuilderSchemaActionsRequireAdminAtBroker(t *testing.T) {
	br := New(nil)
	for _, action := range []string{"builder.field.save", "builder.field.delete", "builder.template.save", "builder.template.delete"} {
		for _, role := range []string{"viewer", "operator"} {
			err := br.Check(Op{Actor: &auth.Principal{Username: role, Role: role}, Action: action, Risk: RiskControlled})
			if !errors.Is(err, ErrRestricted) {
				t.Errorf("%s as %s: err=%v, want restricted", action, role, err)
			}
		}
		if err := br.Check(Op{Actor: &auth.Principal{Username: "admin", Role: "admin"}, Action: action, Risk: RiskControlled}); err != nil {
			t.Errorf("%s as admin: %v", action, err)
		}
	}
}
