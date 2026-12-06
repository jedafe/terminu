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

	"github.com/jedafe/terminu/internal/agentcatalog"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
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
---
id: missing-agent
kind: agent
name: Missing Agent
tool: missingagent
executables: [definitely-missing-terminu-test]
launch:
  argv: [definitely-missing-terminu-test]
---
id: test-runtime
kind: runtime
name: Test Runtime
executables: [sleep]
launch:
  argv: [/bin/sleep, 30]
---
id: test-model
kind: model
name: Test Model
runtime: test-runtime
model: test-model
launch:
  argv: [/bin/sleep, 30]
install:
  - {id: pull, label: pull test, argv: [/bin/sleep, 30]}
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

func TestCatalogTildeExecutableUsesSessionHome(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".lmstudio", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	lms := filepath.Join(bin, "lms")
	if err := os.WriteFile(lms, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{LocalTargetMode: "host", HostUser: "operator", HostHome: home}}
	if !catalogExecutableAvailable(s, "~/.lmstudio/bin/lms", nil) {
		t.Fatal("tilde executable not available")
	}
	got := resolveCatalogExecutable(s, []string{"~/.lmstudio/bin/lms", "bootstrap"})
	if got[0] != lms {
		t.Fatalf("resolved argv[0] = %q, want %q", got[0], lms)
	}
}

func TestCatalogModelLaunchRequiresDetectionOrForce(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-model/launch", `{"cols":80,"rows":24}`)
	req.SetPathValue("id", "test-model")
	rr := httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "model_not_installed") {
		t.Fatalf("unforced status/body = %d %s", rr.Code, rr.Body.String())
	}
	profiles, _ := f.s.q.ListProfiles(context.Background())
	if len(profiles) != 0 {
		t.Fatalf("rejected model launch created profiles: %#v", profiles)
	}

	req = authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-model/launch", `{"force":true,"cols":80,"rows":24}`)
	req.SetPathValue("id", "test-model")
	rr = httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("forced status/body = %d %s", rr.Code, rr.Body.String())
	}
}

func TestCatalogLaunchDoesNotCreateProfileForMissingExecutable(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/missing-agent/launch", `{"cols":80,"rows":24}`)
	req.SetPathValue("id", "missing-agent")
	rr := httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status/body = %d %s", rr.Code, rr.Body.String())
	}
	profiles, _ := f.s.q.ListProfiles(context.Background())
	if len(profiles) != 0 {
		t.Fatalf("missing executable created profiles: %#v", profiles)
	}
}

func TestCatalogModelScanCacheInvalidation(t *testing.T) {
	home := t.TempDir()
	s := &Server{cfg: &config.Config{LocalTargetMode: "host", HostUser: "operator", HostHome: home}}
	e := &agentcatalog.Entry{Kind: "model", Runtime: "lmstudio", Model: "cachetest-7b"}
	if modelInstalledOnDisk(s, e) {
		t.Fatal("model unexpectedly installed")
	}
	// The shared LM Studio scan is cached: a model directory appearing
	// after the first scan stays undetected until invalidation.
	modelDir := filepath.Join(home, ".lmstudio", "models", "cachetest", "Cachetest-7B-GGUF")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if modelInstalledOnDisk(s, e) {
		t.Fatal("negative scan was not cached")
	}
	s.invalidateModelScan()
	if !modelInstalledOnDisk(s, e) {
		t.Fatal("model not detected after cache invalidation")
	}
}

func TestCatalogModelDetectionUnknownUnderNsenter(t *testing.T) {
	home := t.TempDir()
	// Even with a perfectly matching container-local manifest, nsenter
	// placement must report not-detected: the scan would read container
	// filesystem truth, not host truth.
	manifest := filepath.Join(home, ".ollama", "models", "manifests", "registry.ollama.ai", "library", "cachetest", "7b")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{LocalTargetMode: "nsenter", HostUser: "operator", HostHome: home}}
	e := &agentcatalog.Entry{Kind: "model", Runtime: "ollama", Model: "cachetest:7b"}
	if modelInstalledOnDisk(s, e) {
		t.Fatal("nsenter detection must stay not-detected")
	}
}

func TestDiskFreeGBResolvesNearestExistingAncestor(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "no", "such", "path")
	free, ok := diskFreeGB(missing)
	if !ok {
		t.Fatal("statfs of not-yet-created path must fall back to nearest existing ancestor")
	}
	if free <= 0 {
		t.Fatalf("free = %v, want positive", free)
	}
	if _, ok := diskFreeGB(""); ok {
		t.Fatal("empty path must stay unknown")
	}
}

func TestEntryRunningIgnoresInstallSessions(t *testing.T) {
	e := &agentcatalog.Entry{
		Kind: "model", Runtime: "ollama", Model: "qwen2.5-coder:7b",
		Launch: agentcatalog.Launch{Argv: []string{"ollama", "run", "qwen2.5-coder:7b"}},
	}
	pull := domain.Session{
		Name:  "install Qwen2.5 Coder 7B",
		State: domain.StateWorking,
		Argv:  []string{"/usr/bin/ollama", "pull", "qwen2.5-coder:7b"},
	}
	if entryRunning(e, []domain.Session{pull}, nil) {
		t.Fatal("install pull session must not count as the model running")
	}
	run := domain.Session{
		Name:  "Qwen2.5 Coder 7B",
		State: domain.StateWorking,
		Argv:  []string{"/usr/bin/ollama", "run", "qwen2.5-coder:7b"},
	}
	if !entryRunning(e, []domain.Session{run}, nil) {
		t.Fatal("genuine run session must count as running")
	}
}

func TestCatalogLaunchViewerDeniedBeforeProfileCreation(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := httptest.NewRequest(http.MethodPost, "/api/agent-catalog/test-agent/launch", bytes.NewBufferString(`{"cols":80,"rows":24}`))
	req = req.WithContext(context.WithValue(req.Context(), ctxPrincipal, &auth.Principal{Username: "viewer", Role: "viewer", UserID: 2}))
	req.SetPathValue("id", "test-agent")
	rr := httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("viewer status/body = %d %s", rr.Code, rr.Body.String())
	}
	profiles, _ := f.s.q.ListProfiles(context.Background())
	if len(profiles) != 0 {
		t.Fatalf("denied launch materialized profiles: %#v", profiles)
	}
}

func TestCatalogConcurrentFirstLaunchCreatesOneProfile(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	const n = 4
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() {
			req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-agent/launch", `{"cols":80,"rows":24}`)
			req.SetPathValue("id", "test-agent")
			rr := httptest.NewRecorder()
			f.s.launchCatalogEntry(rr, req)
			codes <- rr.Code
		}()
	}
	for i := 0; i < n; i++ {
		if c := <-codes; c != http.StatusCreated {
			t.Fatalf("launch status = %d", c)
		}
	}
	profiles, _ := f.s.q.ListProfiles(context.Background())
	if len(profiles) != 1 {
		t.Fatalf("concurrent first launches created %d profiles, want 1", len(profiles))
	}
}

func TestCatalogLaunchToleratesEmptyBody(t *testing.T) {
	f := newGalleryFixture(t)
	defer f.db()
	defer f.mgr.CloseAll()
	req := authedCatalogReq(http.MethodPost, "/api/agent-catalog/test-agent/launch", ``)
	req.SetPathValue("id", "test-agent")
	rr := httptest.NewRecorder()
	f.s.launchCatalogEntry(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("empty-body status/body = %d %s", rr.Code, rr.Body.String())
	}
}
