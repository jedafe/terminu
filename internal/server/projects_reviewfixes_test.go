//go:build linux

package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

// §16 copy-mode is a Project OS baseline path: available whenever Project OS
// is enabled, independent of the prompt-builder feature gate.
func TestProjectCopyPromptIndependentOfBuilderGate(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	// The rig never enables TU_PROMPT_BUILDER_ENABLED — assembly must still work.
	code, body := rig.postJSON(t, "/api/projects/copy-prompt", projectMetaPayload("/proj/x"))
	if code != 200 {
		t.Fatalf("copy-prompt: %d %v", code, body)
	}
	text, _ := body["text"].(string)
	source, _ := body["source"].(string)
	if len(text) < 200 || !strings.Contains(text, "alpha") {
		t.Fatalf("copy prompt missing metadata truth: %q", text[:min(len(text), 200)])
	}
	if source != "project-os-bootstrap/bootstrap-project-os" {
		t.Fatalf("copy prompt provenance: %q", source)
	}
	// Damaged repositories route to the repair template.
	payload := projectMetaPayload("/proj/x")
	payload = strings.Replace(payload, `"repo_state":"brownfield"`, `"repo_state":"damaged"`, 1)
	code, body = rig.postJSON(t, "/api/projects/copy-prompt", payload)
	if code != 200 {
		t.Fatalf("repair copy-prompt: %d %v", code, body)
	}
	if body["source"] != "project-os-bootstrap/repair-project-os" {
		t.Fatalf("damaged provenance: %v", body["source"])
	}
	// Metadata validation still applies.
	code, _ = rig.postJSON(t, "/api/projects/copy-prompt", `{"name":"","root_path":"/proj/x"}`)
	if code != 400 {
		t.Fatalf("invalid metadata must refuse: %d", code)
	}
}

func TestProjectCopyPromptGateOffAbsent(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.postJSON(t, "/api/projects/copy-prompt", projectMetaPayload("/proj/x"))
	if code != 404 || body["code"] != "project_not_found" {
		t.Fatalf("copy-prompt absent when off: %d %v", code, body)
	}
}

// §16: failure after verified writes carries partial_written truth for every
// failure class, not only stale-plan replays.
func TestProjectCorpusWritePartialDetailOnProviderFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based unwritable files do not constrain root")
	}
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "partial")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# operator truth\n"), 0644); err != nil {
		t.Fatal(err)
	}
	id := createTestProject(t, rig, "/proj/partial")
	code, body := rig.postJSON(t, "/api/projects/"+id+"/corpus/plan", `{}`)
	if code != 200 {
		t.Fatalf("plan: %d %v", code, body)
	}
	plan, _ := body["plan"].(map[string]any)
	hash, _ := plan["plan_hash"].(string)
	// Bytes are unchanged, so the base hash still matches — but the backing
	// account cannot write the file, failing mid-apply after earlier writes.
	if err := os.Chmod(filepath.Join(root, "AGENTS.md"), 0444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "AGENTS.md"), 0644) })
	code, body = rig.postJSON(t, "/api/projects/"+id+"/corpus/write", `{"plan_hash":"`+hash+`","confirm":true}`)
	if code == 200 {
		t.Fatalf("unwritable target must fail: %v", body)
	}
	detail, _ := body["detail"].(map[string]any)
	if detail == nil {
		t.Fatalf("partial truth missing from error detail: %d %v", code, body)
	}
	count, _ := detail["partial_write_count"].(float64)
	written, _ := detail["partial_written"].([]any)
	if count < 1 || len(written) != int(count) {
		t.Fatalf("partial write count/list inconsistent: %v", detail)
	}
	for _, path := range written {
		p, _ := path.(string)
		if strings.Contains(p, "AGENTS.md") {
			t.Fatalf("failed target must not appear in verified writes: %v", written)
		}
	}
}

// §16: needs-you counts follow the shell rule — low-confidence waits never
// promote into a project count.
func TestProjectNeedsYouCountExcludesLowConfidence(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	id := createTestProject(t, rig, "/proj/needs")
	ctx := context.Background()
	nullProject := sql.NullString{String: id, Valid: true}
	conf := sql.NullString{String: "low", Valid: true}
	high := sql.NullString{String: "high", Valid: true}
	for _, tc := range []struct {
		sid  string
		conf sql.NullString
	}{
		{"sess-low", conf},
		{"sess-high", high},
		{"sess-noconf", sql.NullString{}},
	} {
		if err := rig.q.CreateSession(ctx, gen.CreateSessionParams{
			ID: tc.sid, Name: tc.sid, TargetKind: "local", TargetID: "local", Cwd: "/tmp",
			Shell: "/bin/sh", State: "waiting-for-input", ProjectID: nullProject, Cols: 80, Rows: 24, Argv: "[]",
		}); err != nil {
			t.Fatalf("insert session: %v", err)
		}
		if err := rig.q.LogSessionState(ctx, gen.LogSessionStateParams{
			SessionID: tc.sid, State: "waiting-for-input", Confidence: tc.conf,
		}); err != nil {
			t.Fatalf("log state: %v", err)
		}
	}
	code, body := rig.getJSON(t, "/api/projects")
	if code != 200 {
		t.Fatalf("list: %d %v", code, body)
	}
	projects, _ := body["projects"].([]any)
	if len(projects) != 1 {
		t.Fatalf("projects: %v", body)
	}
	p, _ := projects[0].(map[string]any)
	if p["session_count"].(float64) != 3 {
		t.Fatalf("session count: %v", p["session_count"])
	}
	// low is excluded; high and unknown-confidence waits count — matching the
	// shell's `confidence !== 'low'` rule exactly.
	if p["needs_you_count"].(float64) != 2 {
		t.Fatalf("needs-you count must exclude low confidence: %v", p["needs_you_count"])
	}
}

// Health retention keeps exactly the newest 20 runs with deterministic
// insertion-order tie-breaking, never the random hex id ordering.
func TestProjectScanRetentionNewestTwentyDeterministic(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "reten")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	id := createTestProject(t, rig, "/proj/reten")
	ctx := context.Background()
	// 21 historical rows sharing one timestamp: retention order must come
	// from insertion order (rowid), not the random hex id.
	for i := 0; i < 21; i++ {
		if _, err := rig.q.CreateProjectHealthRun(ctx, gen.CreateProjectHealthRunParams{
			ID: fmt.Sprintf("hea_t%02d", i), ProjectID: id, TriggerKind: "manual", State: "done",
			FileCount: 1, ByteCount: 1, Capped: 0, FindingsJson: "[]", RepairPrompt: "",
			Error: "", StartedAt: "2026-01-01T00:00:00.000Z", FinishedAt: "2026-01-01T00:00:00.000Z",
		}); err != nil {
			t.Fatalf("insert run %d: %v", i, err)
		}
	}
	code, body := rig.postJSON(t, "/api/projects/"+id+"/scan", `{"trigger_kind":"manual"}`)
	if code != 200 {
		t.Fatalf("scan: %d %v", code, body)
	}
	ids, err := rig.q.ListProjectHealthRunIDs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 20 {
		t.Fatalf("retained %d runs, want 20", len(ids))
	}
	kept := map[string]bool{}
	for _, keptID := range ids {
		kept[keptID] = true
	}
	// The two oldest inserts are pruned; the scan row and the newest
	// historical rows survive.
	if kept["hea_t00"] || kept["hea_t01"] {
		t.Fatalf("oldest rows survived prune: %v", ids)
	}
	if !kept["hea_t20"] {
		t.Fatalf("newest historical row pruned: %v", ids)
	}
	health, _ := body["health"].(map[string]any)
	if scanID, _ := health["id"].(string); scanID == "" || !kept[scanID] {
		t.Fatalf("scan row itself not retained: %v", scanID)
	}
}

// A double delete — the scope row disappearing between the existence check
// and the brokered delete — is not-found truth, never a 500.
func TestProjectScopeDoubleDeleteHonestNotFound(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	id := createTestProject(t, rig, "/proj/scoped")
	insertProjectSession(t, rig, "sess-scope")
	code, body := rig.postJSON(t, "/api/projects/"+id+"/scopes", `{"session_id":"sess-scope","task_ref":"01.01","paths":["internal"]}`)
	if code != 201 {
		t.Fatalf("create scope: %d %v", code, body)
	}
	scope, _ := body["scope"].(map[string]any)
	scopeID, _ := scope["id"].(string)
	if scopeID == "" {
		t.Fatalf("scope id missing: %v", body)
	}
	// Remove the row underneath the route so its pre-delete existence check
	// still passes but the brokered delete affects zero rows.
	ctx := context.Background()
	if _, err := rig.q.DeleteProjectScope(ctx, gen.DeleteProjectScopeParams{ID: scopeID, ProjectID: id}); err != nil {
		t.Fatal(err)
	}
	res := rig.do(t, "DELETE", "/api/projects/"+id+"/scopes/"+scopeID, nil, nil)
	defer res.Body.Close()
	if res.StatusCode != 404 {
		body := decodeBody(res)
		t.Fatalf("double delete must be honest not-found: %d %v", res.StatusCode, body)
	}
	if body := decodeBody(res); body["code"] != "project_scope_not_found" {
		t.Fatalf("double delete code: %v", body)
	}
}
