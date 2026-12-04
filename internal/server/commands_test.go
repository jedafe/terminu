package server

import (
	"context"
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
