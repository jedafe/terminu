//go:build linux

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/registry"
	"github.com/jedafe/terminu/internal/session"
)

type galleryFixture struct {
	s   *Server
	db  func()
	mgr *session.Manager
}

func newGalleryFixture(t *testing.T) galleryFixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	catalog := `id: test-agent
kind: agent
name: Test Agent
tool: testagent
publisher: Test
executables: [sleep]
logo: {src: /agent-logos/test.svg, alt: Test logo, fallback: T, color: "#37c8ab"}
links: {homepage: "https://example.com"}
launch:
  argv: [/bin/sleep, 30]
install:
  - {id: echo, label: echo test, argv: [/bin/sleep, 30]}
  - {id: script, label: copy test, copy: "curl -fsSL https://example.com/install.sh | bash"}
`
	cpath := filepath.Join(dir, "agents.yaml")
	if err := os.WriteFile(cpath, []byte(catalog), 0600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	q := gen.New(d)
	cfg := &config.Config{
		DataDir: dir, LocalTargetMode: "container", AgentsEnabled: true, AgentsCatalog: cpath,
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 8,
	}
	mgr := session.NewManager(cfg, q, session.NewEventBus())
	reg := registry.New(q, dir, cfg.HostPlacement())
	s := &Server{cfg: cfg, q: q, br: broker.New(q), mgr: mgr, reg: reg}
	return galleryFixture{s: s, mgr: mgr, db: func() { _ = d.Close() }}
}

func authedCatalogReq(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
	return req.WithContext(context.WithValue(req.Context(), ctxPrincipal, &auth.Principal{Username: "operator", Role: "operator", UserID: 1}))
}

func TestAgentCatalogDisabledReturnsEmptyEnvelope(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	f.s.cfg.AgentsEnabled = false
	rr := httptest.NewRecorder()
	f.s.agentCatalog(rr, authedCatalogReq(http.MethodGet, "/api/agent-catalog", ""))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"enabled":false`) {
		t.Fatalf("status/body = %d %s", rr.Code, rr.Body.String())
	}
}

func TestAgentCatalogIncludesCustomEntryAndCopyOnlyMethod(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	rr := httptest.NewRecorder()
	f.s.agentCatalog(rr, authedCatalogReq(http.MethodGet, "/api/agent-catalog", ""))
	if rr.Code != 200 {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	var env struct {
		Data struct {
			Enabled bool `json:"enabled"`
			Entries []struct {
				ID   string `json:"id"`
				Logo struct {
					Src string `json:"src"`
				} `json:"logo"`
				Install []struct {
					ID        string `json:"id"`
					Available bool   `json:"available"`
					Reason    string `json:"reason"`
				} `json:"install"`
			} `json:"entries"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("json: %v", err)
	}
	if !env.Data.Enabled {
		t.Fatal("gallery not enabled")
	}
	var found bool
	for _, e := range env.Data.Entries {
		if e.ID != "test-agent" {
			continue
		}
		found = true
		if e.Logo.Src != "/agent-logos/test.svg" {
			t.Fatalf("logo = %#v", e.Logo)
		}
		var echoOK, copyOK bool
		for _, m := range e.Install {
			if m.ID == "echo" && m.Available {
				echoOK = true
			}
			if m.ID == "script" && m.Available && m.Reason == "copy-only" {
				copyOK = true
			}
		}
		if !echoOK || !copyOK {
			t.Fatalf("methods = %#v", e.Install)
		}
	}
	if !found {
		t.Fatal("custom test-agent missing")
	}
}

func TestCatalogLaunchCreatesProfileAndAuditsExactArgv(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-agent/launch", `{"cols":80,"rows":24}`)
	req.SetPathValue("id", "test-agent")
	rr := httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"created_profile":true`) {
		t.Fatalf("body = %s", rr.Body.String())
	}
	profiles, err := f.s.q.ListProfiles(context.Background())
	if err != nil || len(profiles) != 1 || profiles[0].Tool != "testagent" {
		t.Fatalf("profiles = %#v err=%v", profiles, err)
	}
	rows, err := f.s.q.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	var launchRows int
	for _, a := range rows {
		if a.Action == "agent.launch" && strings.Contains(a.Argv, "30") {
			launchRows++
		}
	}
	if launchRows != 2 {
		t.Fatalf("launch audit rows = %d, want started+ok", launchRows)
	}
}

func TestCatalogInstallAuditsAndCopyOnlyIsNotExecutable(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-agent/install", `{"method":"echo","cols":80,"rows":24}`)
	req.SetPathValue("id", "test-agent")
	rr := httptest.NewRecorder()
	f.s.installCatalogEntry(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	rows, err := f.s.q.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	var installRows int
	for _, a := range rows {
		if a.Action == "agent.install" && strings.Contains(a.Argv, "sleep") {
			installRows++
		}
	}
	if installRows != 2 {
		t.Fatalf("install audit rows = %d, want started+ok", installRows)
	}

	req = authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-agent/install", `{"method":"script"}`)
	req.SetPathValue("id", "test-agent")
	rr = httptest.NewRecorder()
	f.s.installCatalogEntry(rr, req)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "install_method_unavailable") {
		t.Fatalf("copy-only status/body = %d %s", rr.Code, rr.Body.String())
	}
}

func TestCatalogLaunchRejectsMalformedJSON(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-agent/launch", `{"cols":`)
	req.SetPathValue("id", "test-agent")
	rr := httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestModelDiskDetectionAndRuntimeValidation(t *testing.T) {
	home := t.TempDir()
	manifest := filepath.Join(home, ".ollama", "models", "manifests", "registry.ollama.ai", "library", "qwen2.5-coder", "7b")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !ollamaModelInstalled(home, "qwen2.5-coder:7b") || ollamaModelInstalled(home, "llama3.1:8b") {
		t.Fatal("ollama disk detection mismatch")
	}
	modelRoot := filepath.Join(home, ".lmstudio", "models", "lmstudio-community", "Qwen2.5-Coder-7B-Instruct-GGUF")
	if err := os.MkdirAll(modelRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if !lmStudioModelInstalled(home, "qwen2.5-coder-7b-instruct") {
		t.Fatal("lmstudio disk detection mismatch")
	}
}

func TestAgentCatalogInvalidCustomFileIsVisibleWithoutDetails(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	f.s.cfg.AgentsCatalog = filepath.Join(t.TempDir(), "missing.yaml")
	rr := httptest.NewRecorder()
	f.s.agentCatalog(rr, authedCatalogReq(http.MethodGet, "/api/agent-catalog", ""))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"catalog_error":true`) || strings.Contains(rr.Body.String(), "missing.yaml") {
		t.Fatalf("status/body = %d %s", rr.Code, rr.Body.String())
	}
}
