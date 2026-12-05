package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/hostctx"
	"github.com/jedafe/terminu/internal/registry"
)

// Manual --help discovery is privileged execution: the route must run the
// scrape inside broker.Execute and leave an exact audit row for the argv.
func TestDiscoveredRouteExecutesThroughBroker(t *testing.T) {
	ctx := context.Background()
	bin := t.TempDir()
	exe := filepath.Join(bin, "fakecli")
	body := "#!/bin/sh\nprintf 'Usage: fakecli <command>\\n\\nCommands:\\n  run   do it\\n'\n"
	if err := os.WriteFile(exe, []byte(body), 0o755); err != nil {
		t.Fatalf("write fakecli: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	s := &Server{
		br:  broker.New(q),
		reg: registry.New(q, t.TempDir(), hostctx.Placement{}),
	}
	req := httptest.NewRequest(http.MethodGet, "/api/discovered?exe=fakecli", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxPrincipal, &auth.Principal{Username: "operator", Role: "operator", UserID: 1}))
	rr := httptest.NewRecorder()
	s.discovered(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	var argv, result string
	err = d.QueryRowContext(ctx,
		`SELECT argv, result FROM audit_log WHERE action = 'command.discover' AND result = 'ok'`).Scan(&argv, &result)
	if err != nil {
		t.Fatalf("discovery audit row: %v", err)
	}
	if argv != "["+"\""+exe+"\",\"--help\"]" || result != "ok" {
		t.Fatalf("audit argv/result = %q/%q", argv, result)
	}
}

// The §04 fallback chain must not hide multiple child processes inside one
// broker operation. When --help and -h fail, the route brokers those exact
// argvs as failed probes, then brokers `help` as its own successful probe.
func TestDiscoveredRouteBrokersEachHelpFallbackIndependently(t *testing.T) {
	ctx := context.Background()
	bin := t.TempDir()
	exe := filepath.Join(bin, "subcli")
	body := `#!/bin/sh
if [ "$1" = "help" ]; then
  printf 'Commands:\n  run   go\n'
  exit 0
fi
echo "unknown flag" >&2
exit 2
`
	if err := os.WriteFile(exe, []byte(body), 0o755); err != nil {
		t.Fatalf("write subcli: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	s := &Server{
		br:  broker.New(q),
		reg: registry.New(q, t.TempDir(), hostctx.Placement{}),
	}
	req := httptest.NewRequest(http.MethodGet, "/api/discovered?exe=subcli", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxPrincipal, &auth.Principal{Username: "operator", Role: "operator", UserID: 1}))
	rr := httptest.NewRecorder()
	s.discovered(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}

	rows, err := d.QueryContext(ctx, `SELECT argv, result FROM audit_log WHERE action = 'command.discover' ORDER BY id`)
	if err != nil {
		t.Fatalf("audit query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	type auditRow struct{ argv, result string }
	var got []auditRow
	for rows.Next() {
		var row auditRow
		if err := rows.Scan(&row.argv, &row.result); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit rows: %v", err)
	}
	canon := func(parts ...string) string {
		b, err := json.Marshal(parts)
		if err != nil {
			t.Fatalf("marshal argv: %v", err)
		}
		return string(b)
	}
	want := []auditRow{
		{canon(exe, "--help"), "started"}, {canon(exe, "--help"), "error"},
		{canon(exe, "-h"), "started"}, {canon(exe, "-h"), "error"},
		{canon(exe, "help"), "started"}, {canon(exe, "help"), "ok"},
	}
	if len(got) != len(want) {
		t.Fatalf("audit rows = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("audit row %d = %#v, want %#v (all rows %#v)", i, got[i], want[i], got)
		}
	}
}

func TestSlashProbeDueThrottlesAndInitializesLiteralServers(t *testing.T) {
	s := &Server{} // deliberately no probeAt map — regression for struct-literal tests
	if !s.probeDue("devin") {
		t.Fatal("first probe should be due")
	}
	if s.probeDue("devin") {
		t.Fatal("immediate second probe should be throttled")
	}
	if !s.probeDue("other") {
		t.Fatal("throttle is per app")
	}
}
