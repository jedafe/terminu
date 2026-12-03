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
	if err := d.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	runErr := errors.New("mechanics failed")
	err = br.Execute(ctx, Op{
		Actor: auth.SystemPrincipal, Action: "test.exec", Target: "local", Risk: RiskInformational,
	}, func() error { return runErr })
	if !IsAuditError(err) {
		t.Fatalf("audit failure not identifiable: %v", err)
	}
	if !errors.Is(err, runErr) {
		t.Fatalf("mechanics error lost from joined error: %v", err)
	}
}
