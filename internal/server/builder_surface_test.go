package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

func TestParseMCPConfigDocumentRedactsAndSelectsServers(t *testing.T) {
	body, err := os.ReadFile("testdata/mcp/project.mcp.json")
	if err != nil {
		t.Fatalf("read project fixture: %v", err)
	}
	entries, partial, err := parseMCPConfigDocument(body, "project", ".mcp.json", "")
	if err != nil {
		t.Fatalf("parse project fixture: %v", err)
	}
	if !partial {
		t.Fatal("broken server entry did not mark partial truth")
	}
	if len(entries) != 2 || entries[0].Name != "filesystem" || entries[1].Name != "japa" {
		b, _ := json.Marshal(entries)
		t.Fatalf("project entries = %s", b)
	}
	b, _ := json.Marshal(entries)
	if strings.Contains(string(b), "credential-shaped-secret") || strings.Contains(string(b), "secret-value") || strings.Contains(string(b), "server.js") {
		t.Fatalf("redaction boundary leaked config content: %s", b)
	}

	body, err = os.ReadFile("testdata/mcp/user.claude.json")
	if err != nil {
		t.Fatalf("read user fixture: %v", err)
	}
	entries, partial, err = parseMCPConfigDocument(body, "user", "~/.claude.json", "/work/project")
	if err != nil || partial {
		t.Fatalf("parse user fixture partial=%v err=%v", partial, err)
	}
	names := []string{entries[0].Name, entries[1].Name}
	if len(entries) != 2 || names[0] != "project-tools" || names[1] != "global-tools" {
		b, _ := json.Marshal(entries)
		t.Fatalf("user entries = %s", b)
	}
	for _, entry := range entries {
		if entry.Name == "other-tools" {
			t.Fatalf("wrong project scope leaked: %+v", entry)
		}
	}
}

func TestParseMCPConfigDocumentInvalidIsPartial(t *testing.T) {
	body, err := os.ReadFile("testdata/mcp/invalid.claude.json")
	if err != nil {
		t.Fatalf("read invalid fixture: %v", err)
	}
	entries, partial, err := parseMCPConfigDocument(body, "user", "~/.claude.json", "")
	if err == nil || !partial || len(entries) != 0 {
		t.Fatalf("invalid fixture entries=%v partial=%v err=%v", entries, partial, err)
	}
}

func TestBuilderSurfaceEndpointRedactedAndSessionScoped(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	q := gen.New(f.db)

	cwd := t.TempDir()
	projectFixture, err := os.ReadFile("testdata/mcp/project.mcp.json")
	if err != nil {
		t.Fatalf("read project fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".mcp.json"), projectFixture, 0o600); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	home := filepath.Join(t.TempDir(), "home")
	// The fixture server owns HostHome internally but does not expose it; host
	// placement uses the explicit path only when the directory exists. Create
	// the conventional config in every possible temp home by setting the
	// fixture-independent path through a second server below.
	_ = home

	// User config is intentionally scoped to this exact cwd; another project
	// must not leak into the surface.
	userConfig := strings.ReplaceAll(string(mustReadFile(t, "testdata/mcp/user.claude.json")), "/work/project", cwd)
	if err := os.MkdirAll(f.home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.home, ".claude.json"), []byte(userConfig), 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}
	// Claude's static command surface is part of awareness even before a
	// screen-rendered menu exists.
	if err := os.MkdirAll(filepath.Join(f.home, ".claude", "commands"), 0o700); err != nil {
		t.Fatalf("mkdir commands: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.home, ".claude", "commands", "review.md"), []byte("# review\n"), 0o600); err != nil {
		t.Fatalf("write command: %v", err)
	}

	if err := q.CreateSession(ctx, gen.CreateSessionParams{
		ID: "s_surface", Name: "surface", TargetKind: "local", TargetID: "local", Cwd: cwd,
		Shell: "/bin/sh", State: "working", Cols: 80, Rows: 24, Tool: "claude", Argv: "[]",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	operator := f.login("operator", "operator-pass")
	res := builderRequest(t, f, http.MethodGet, "/api/prompt-builder/surface/s_surface", operator, "")
	if res.status != http.StatusOK {
		t.Fatalf("surface = %d %s", res.status, res.body)
	}
	var out builderSurfaceOut
	if err := json.Unmarshal(res.data, &out); err != nil {
		t.Fatalf("decode surface: %v", err)
	}
	if !out.Enabled || out.SessionID != "s_surface" || !out.Partial {
		t.Fatalf("surface envelope = %+v", out)
	}
	names := map[string]bool{}
	scopes := map[string]string{}
	for _, entry := range out.Entries {
		if entry.Kind == "mcp_server" {
			names[entry.Name] = true
			scopes[entry.Name] = entry.Scope
			if entry.Source == "project" && entry.Detail != ".mcp.json" {
				t.Fatalf("bad project mcp provenance: %+v", entry)
			}
			if entry.Source == "user" && entry.Detail != "~/.claude.json" {
				t.Fatalf("bad user mcp provenance: %+v", entry)
			}
		}
	}
	if scopes["japa"] != "project" || scopes["project-tools"] != "local" || scopes["global-tools"] != "user" {
		t.Fatalf("bad mcp scopes: %+v", scopes)
	}
	slash := false
	for _, entry := range out.Entries {
		if entry.Kind == "slash_command" && entry.Name == "/review" && entry.Source == "skills" {
			slash = true
			if entry.Detail != "" {
				t.Fatalf("slash entry leaked implementation detail: %+v", entry)
			}
		}
	}
	if !slash {
		b, _ := json.Marshal(out.Entries)
		t.Fatalf("slash surface missing in entries = %s", b)
	}
	if !names["japa"] || !names["filesystem"] || !names["global-tools"] || !names["project-tools"] || names["other-tools"] || names["broken"] {
		b, _ := json.Marshal(out.Entries)
		t.Fatalf("surface entries = %s", b)
	}
	if strings.Contains(res.body, "credential-shaped-secret") || strings.Contains(res.body, "secret-value") || strings.Contains(res.body, "server.js") {
		t.Fatalf("surface leaked config content: %s", res.body)
	}
	if strings.Contains(res.body, cwd) || strings.Contains(res.body, f.home) {
		t.Fatalf("surface leaked local filesystem paths: %s", res.body)
	}

	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/surface/missing", operator, "")
	if res.status != http.StatusNotFound || res.code != "session_not_found" {
		t.Fatalf("missing session = %d %s", res.status, res.body)
	}

	disabled := newBuilderAPIFixture(t, false)
	defer disabled.close()
	admin := disabled.login("admin", "admin-pass")
	res = builderRequest(t, disabled, http.MethodGet, "/api/prompt-builder/surface/s_surface", admin, "")
	if res.status != http.StatusNotFound || res.code != "not_found" {
		t.Fatalf("disabled surface = %d %s", res.status, res.body)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func TestBuilderSurfaceUnsupportedTargetReadsNothing(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	q := gen.New(f.db)

	// Poison-pill fixtures: the session's cwd carries a project MCP config and
	// the user home carries a Claude config with slash commands. If the daemon
	// read its own filesystem at the remote session's paths, entries would
	// appear — for a non-local target the surface must stay empty/partial no
	// matter what those paths contain.
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, ".mcp.json"), mustReadFile(t, "testdata/mcp/project.mcp.json"), 0o600); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	userConfig := strings.ReplaceAll(string(mustReadFile(t, "testdata/mcp/user.claude.json")), "/work/project", cwd)
	if err := os.MkdirAll(f.home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.home, ".claude.json"), []byte(userConfig), 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(f.home, ".claude", "commands"), 0o700); err != nil {
		t.Fatalf("mkdir commands: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.home, ".claude", "commands", "review.md"), []byte("# review\n"), 0o600); err != nil {
		t.Fatalf("write command: %v", err)
	}

	// The guard is kind-generic: ssh is the Phase-06 kind, docker stands in
	// for any future non-local target. Neither may inherit local truth.
	for _, kind := range []string{"ssh", "docker"} {
		id := "s_remote_" + kind
		if err := q.CreateSession(ctx, gen.CreateSessionParams{
			ID: id, Name: "remote", TargetKind: kind, TargetID: "some-host", Cwd: cwd,
			Shell: "/bin/sh", State: "working", Cols: 80, Rows: 24, Tool: "claude", Argv: "[]",
		}); err != nil {
			t.Fatalf("create %s session: %v", kind, err)
		}
	}
	operator := f.login("operator", "operator-pass")
	for _, kind := range []string{"ssh", "docker"} {
		id := "s_remote_" + kind
		res := builderRequest(t, f, http.MethodGet, "/api/prompt-builder/surface/"+id, operator, "")
		if res.status != http.StatusOK {
			t.Fatalf("%s surface = %d %s", kind, res.status, res.body)
		}
		var out builderSurfaceOut
		if err := json.Unmarshal(res.data, &out); err != nil {
			t.Fatalf("decode %s surface: %v", kind, err)
		}
		if !out.Enabled || !out.Partial || len(out.Entries) != 0 || out.Tool != "" {
			t.Fatalf("%s surface must be empty/partial with no tool claim: %+v", kind, out)
		}
		for _, poison := range []string{"japa", "filesystem", "global-tools", "review", "credential-shaped-secret"} {
			if strings.Contains(res.body, poison) {
				t.Fatalf("%s surface read local filesystem truth for a remote target: %s", kind, res.body)
			}
		}
	}
}

func TestBuilderSurfaceAwarenessAgentConventions(t *testing.T) {
	home := t.TempDir()
	cases := []struct {
		tool string
		rel  string
		body string
		want string
	}{
		{"claude", ".claude/commands/review.md", "# review\n", "review"},
		{"gemini", ".gemini/commands/review.md", "# review\n", "review"},
		{"codex", ".codex/prompts/review.md", "review the diff\n", "review"},
		{"opencode", ".opencode/command/review.md", "review the diff\n", "review"},
		{"devin", ".devin/skills/review/SKILL.md", "---\nname: review\ndescription: Review carefully\n---\n", "review"},
	}
	for _, tc := range cases {
		cwd := t.TempDir()
		path := filepath.Join(cwd, tc.rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("%s mkdir: %v", tc.tool, err)
		}
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatalf("%s write: %v", tc.tool, err)
		}
		got := slashEvidence(tc.tool, cwd, home, nil)
		// Commands without frontmatter may carry an empty description;
		// presence is the per-agent accuracy assertion.
		if _, ok := got[tc.want]; !ok {
			t.Fatalf("%s missing %q: %+v", tc.tool, tc.want, got)
		}
	}
	// Unsupported/unknown tools honestly produce an empty surface rather than
	// guessing commands from incidental text.
	cwd := t.TempDir()
	if got := slashEvidence("unknown-agent", cwd, home, []string{"not a command menu"}); len(got) != 0 {
		t.Fatalf("unknown agent invented surface entries: %+v", got)
	}
}

func TestBuilderSurfaceClaudeConfigIsToolScopedAndEmptyIsNotPartial(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	q := gen.New(f.db)
	cwd := t.TempDir()
	userConfig := strings.ReplaceAll(string(mustReadFile(t, "testdata/mcp/user.claude.json")), "/work/project", cwd)
	if err := os.MkdirAll(f.home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, ".claude.json"), []byte(userConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, tool string }{{"s_codex", "codex"}, {"s_shell", "sh"}} {
		if err := q.CreateSession(ctx, gen.CreateSessionParams{
			ID: tc.id, Name: tc.id, TargetKind: "local", TargetID: "local", Cwd: cwd,
			Shell: "/bin/sh", State: "working", Cols: 80, Rows: 24, Tool: tc.tool, Argv: "[]",
		}); err != nil {
			t.Fatalf("create %s: %v", tc.id, err)
		}
	}
	operator := f.login("operator", "operator-pass")
	res := builderRequest(t, f, http.MethodGet, "/api/prompt-builder/surface/s_codex", operator, "")
	if res.status != http.StatusOK {
		t.Fatalf("codex surface status %d %s", res.status, res.body)
	}
	var out builderSurfaceOut
	if err := json.Unmarshal(res.data, &out); err != nil {
		t.Fatal(err)
	}
	for _, entry := range out.Entries {
		if entry.Kind == "mcp_server" && entry.Source == "user" {
			t.Fatalf("codex inherited Claude user config: %+v", entry)
		}
	}
	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/surface/s_shell", operator, "")
	if err := json.Unmarshal(res.data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Partial {
		t.Fatalf("empty shell surface marked partial: %+v", out)
	}
}

func TestParseMCPConfigDocumentExtractsRedactedTransportShape(t *testing.T) {
	entries, partial, err := parseMCPConfigDocument(mustReadFile(t, "testdata/mcp/project.mcp.json"), "project", ".mcp.json", t.TempDir())
	if err != nil || !partial {
		t.Fatalf("parse partial/err = %v/%v", partial, err)
	}
	byName := map[string]builderSurfaceEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if byName["japa"].Transport != "stdio" || byName["japa"].Executable != "node" {
		t.Fatalf("japa shape redaction/extraction: %+v", byName["japa"])
	}
	b, _ := json.Marshal(entries)
	if strings.Contains(string(b), "server.js") || strings.Contains(string(b), "secret") || strings.Contains(string(b), "credential") {
		t.Fatalf("shape leaked argv/env: %s", b)
	}
}

func TestMCPShapeMetadataDoesNotBecomeCovertConfigChannel(t *testing.T) {
	body := []byte(`{"mcpServers":{"bad":{"type":"credential-shaped-secret","command":"TOKEN=secret-value","env":{"TOKEN":"secret-value"}}}}`)
	entries, partial, err := parseMCPConfigDocument(body, "project", ".mcp.json", "")
	if err != nil {
		t.Fatalf("parse malicious metadata shape: %v", err)
	}
	if !partial || len(entries) != 1 {
		t.Fatalf("malicious metadata entries=%+v partial=%v", entries, partial)
	}
	if entries[0].Executable != "" {
		t.Fatalf("argument-shaped command leaked executable metadata: %+v", entries[0])
	}
	encoded, _ := json.Marshal(entries)
	for _, forbidden := range []string{"credential-shaped-secret", "secret-value", "--token", "TOKEN"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("surface metadata leaked %q: %s", forbidden, encoded)
		}
	}
}

func TestReadMCPSurfaceConfigDistinguishesMissingFromUnreadable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	entries, partial := readMCPSurfaceConfig(missing, "project", ".mcp.json", "", 1024)
	if partial || len(entries) != 0 {
		t.Fatalf("missing config entries=%v partial=%v", entries, partial)
	}
	tooLong := filepath.Join(t.TempDir(), strings.Repeat("x", 300))
	entries, partial = readMCPSurfaceConfig(tooLong, "project", ".mcp.json", "", 1024)
	if !partial || len(entries) != 0 {
		t.Fatalf("unreadable config entries=%v partial=%v", entries, partial)
	}
}

func TestParseMCPConfigDocumentOmitsURLWithoutExplicitTransport(t *testing.T) {
	body := []byte(`{"mcpServers":{
		"invalid-no-type":{"url":"https://skipped.example"},
		"valid-http":{"type":"http","url":"https://valid.example"},
		"valid-stdio":{"command":"node"}
	}}`)
	entries, partial, err := parseMCPConfigDocument(body, "project", ".mcp.json", "")
	if err != nil {
		t.Fatalf("parse mixed transport shapes: %v", err)
	}
	if !partial {
		t.Fatal("url-without-type did not mark partial truth")
	}
	byName := map[string]builderSurfaceEntry{}
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	if _, ok := byName["invalid-no-type"]; ok {
		t.Fatalf("invalid url-without-type entry surfaced as available: %+v", byName["invalid-no-type"])
	}
	if byName["valid-http"].Transport != "http" {
		t.Fatalf("explicit http entry not preserved: %+v", byName["valid-http"])
	}
	if byName["valid-stdio"].Transport != "stdio" || byName["valid-stdio"].Executable != "node" {
		t.Fatalf("command entry not preserved as stdio: %+v", byName["valid-stdio"])
	}
}

func TestResolveEffectiveSurfaceEntriesAppliesMCPScopePrecedence(t *testing.T) {
	cwd := "/work/project"
	userBody := []byte(`{
		"mcpServers":{
			"dup":{"command":"userbin"},
			"user-only":{"command":"useronly"}
		},
		"projects":{"/work/project":{"mcpServers":{
			"dup":{"command":"localbin"},
			"local-only":{"command":"localonly"}
		}}}
	}`)
	projectBody := []byte(`{"mcpServers":{
		"dup":{"command":"projectbin"},
		"project-only":{"command":"projectonly"}
	}}`)
	userEntries, userPartial, err := parseMCPConfigDocument(userBody, "user", "~/.claude.json", cwd)
	if err != nil || userPartial {
		t.Fatalf("user parse partial=%v err=%v", userPartial, err)
	}
	projectEntries, projectPartial, err := parseMCPConfigDocument(projectBody, "project", ".mcp.json", cwd)
	if err != nil || projectPartial {
		t.Fatalf("project parse partial=%v err=%v", projectPartial, err)
	}
	resolved := resolveEffectiveSurfaceEntries(append(projectEntries, userEntries...))
	dups := []builderSurfaceEntry{}
	byName := map[string]builderSurfaceEntry{}
	for _, entry := range resolved {
		byName[entry.Name] = entry
		if entry.Name == "dup" {
			dups = append(dups, entry)
		}
	}
	if len(dups) != 1 {
		t.Fatalf("duplicate effective entries = %+v", dups)
	}
	if dups[0].Scope != "local" || dups[0].Executable != "localbin" || dups[0].Transport != "stdio" {
		t.Fatalf("local scope did not win without merging: %+v", dups[0])
	}
	for _, name := range []string{"user-only", "local-only", "project-only"} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("unique server %s lost during scope resolution: %+v", name, resolved)
		}
	}

	userWithoutLocal := []byte(`{"mcpServers":{"dup":{"command":"userbin"}}}`)
	userEntries, userPartial, err = parseMCPConfigDocument(userWithoutLocal, "user", "~/.claude.json", cwd)
	if err != nil || userPartial {
		t.Fatalf("user-only parse partial=%v err=%v", userPartial, err)
	}
	resolved = resolveEffectiveSurfaceEntries(append(projectEntries, userEntries...))
	for _, entry := range resolved {
		if entry.Name == "dup" && (entry.Scope != "project" || entry.Executable != "projectbin") {
			t.Fatalf("project scope did not beat user scope: %+v", entry)
		}
	}
}

func TestRedactedSlashSurfaceDetailDropsPathsAndBoundsText(t *testing.T) {
	if got := redactedSlashSurfaceDetail("user command — /home/private/project/commands/review.md"); got != "" {
		t.Fatalf("absolute command path leaked in detail %q", got)
	}
	long := strings.Repeat("x", builderMaxSurfaceDetailRunes+20) + "\n\x00"
	got := redactedSlashSurfaceDetail(long)
	if len([]rune(got)) > builderMaxSurfaceDetailRunes+1 || strings.ContainsAny(got, "\n\x00") {
		t.Fatalf("detail not bounded/sanitized: %q (%d runes)", got, len([]rune(got)))
	}
}
