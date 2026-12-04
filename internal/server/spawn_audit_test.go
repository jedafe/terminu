package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/session"
)

// The broker row must describe the child Terminu actually execs, including
// shell invocation arguments — not the HTTP route's lossy logical fields.
func TestSpawnAuditRecordsLiteralArgvPair(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	mgr := session.NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, q, session.NewEventBus())
	defer mgr.CloseAll()
	s := &Server{br: broker.New(q), mgr: mgr}

	body, _ := json.Marshal(domain.SpawnRequest{Target: "local", Shell: "/bin/ls", Cwd: dir})
	req := httptest.NewRequest(http.MethodPost, "/api/sessions", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), ctxPrincipal, &auth.Principal{Username: "operator", Role: "operator", UserID: 1}))
	rr := httptest.NewRecorder()
	s.spawnSession(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}

	rows, err := d.QueryContext(ctx, `SELECT argv, result FROM audit_log WHERE action = 'terminal.spawn' ORDER BY id`)
	if err != nil {
		t.Fatalf("audit query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var got [][2]string
	for rows.Next() {
		var argv, result string
		if err := rows.Scan(&argv, &result); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		got = append(got, [2]string{argv, result})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit: %v", err)
	}
	want := [][2]string{{"[\"/bin/ls\",\"-l\"]", "started"}, {"[\"/bin/ls\",\"-l\"]", "ok"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("audit rows = %#v, want %#v", got, want)
	}
}
