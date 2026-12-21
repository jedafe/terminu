//go:build linux

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/files"
	"github.com/jedafe/terminu/internal/projectos"
)

// Ref: .teos/sections/16-project-os.md — registry, exact-plan writes,
// scans, grouping, and informational scope integration over real HTTP.

func enableProjectRig(t *testing.T, rig *fileRig) {
	t.Helper()
	prov, err := files.NewLocal(map[string]string{"proj": rig.root})
	if err != nil {
		t.Fatal(err)
	}
	rig.inner.cfg.ProjectsEnabled = true
	rig.inner.SetProjects(prov, 2000, 256, 8192, 256)
}

func projectMetaPayload(root string) string {
	return fmt.Sprintf(`{
		"name":"alpha", "purpose":"test project", "stage":"build",
		"repo_state":"brownfield", "rigor":"standard", "corpus_dir":".project-os",
		"root_path":%q, "stack":{"test":"go test ./..."},
		"agents":["devin"], "surfaces":["api"], "bridges":["claude"],
		"evidence":["go.mod exists"], "open_questions":["who owns deploy?"]
	}`, root)
}

func createTestProject(t *testing.T, rig *fileRig, root string) string {
	t.Helper()
	payload := projectMetaPayload(root)
	createDir := true
	if strings.HasPrefix(root, "/proj/") {
		if st, err := os.Stat(filepath.Join(rig.root, strings.TrimPrefix(root, "/proj/"))); err == nil && st.IsDir() {
			createDir = false
		}
	}
	payload = payload[:len(payload)-1] + fmt.Sprintf(`,"create_directory":%t,"setup_workspace":true,"setup_profiles":true}`, createDir)
	code, body := rig.postJSON(t, "/api/projects", payload)
	if code != 201 {
		t.Fatalf("create project: %d %v", code, body)
	}
	project, _ := body["project"].(map[string]any)
	id, _ := project["id"].(string)
	if id == "" {
		t.Fatalf("project id missing: %v", body)
	}
	return id
}

func insertProjectSession(t *testing.T, rig *fileRig, id string) {
	t.Helper()
	if err := rig.q.CreateSession(context.Background(), gen.CreateSessionParams{
		ID: id, Name: id, TargetKind: "local", TargetID: "local", Cwd: "/tmp",
		Shell: "/bin/sh", State: "working", Cols: 80, Rows: 24, Argv: "[]",
	}); err != nil {
		t.Fatalf("insert session: %v", err)
	}
}

func TestProjectGateOffHonesty(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.getJSON(t, "/api/projects")
	if code != 200 || body["enabled"] != false {
		t.Fatalf("collection honest-empty shape: %d %v", code, body)
	}
	if projects, _ := body["projects"].([]any); len(projects) != 0 {
		t.Fatalf("disabled projects must be empty: %v", projects)
	}
	code, body = rig.getJSON(t, "/api/projects/prj_missing")
	if code != 404 || body["code"] != "project_not_found" {
		t.Fatalf("detail absent when off: %d %v", code, body)
	}
	code, body = rig.postJSON(t, "/api/projects", `{"name":"x","root_path":"/proj/x"}`)
	if code != 404 || body["code"] != "project_not_found" {
		t.Fatalf("mutation absent when off: %d %v", code, body)
	}
	code, body = rig.postJSON(t, "/api/projects/inspect", `{"path":"/proj/x","create":true}`)
	if code != 200 || body["enabled"] != false || body["valid"] != false {
		t.Fatalf("inspect honest-disabled shape: %d %v", code, body)
	}
	if _, ok := body["stack_evidence"].([]any); !ok {
		t.Fatalf("disabled inspect evidence must be an empty array: %v", body)
	}
	code, body = rig.getJSON(t, "/api/auth/me")
	if code != 200 || body["projects_enabled"] != false {
		t.Fatalf("auth feature bit: %d %v", code, body)
	}
}

func TestProjectInspectCreateDetailAndConflict(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "repo")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	code, body := rig.postJSON(t, "/api/projects/inspect", `{"path":"/proj/repo"}`)
	if code != 200 {
		t.Fatalf("inspect: %d %v", code, body)
	}
	if body["valid"] != true || body["exists"] != true || body["is_dir"] != true {
		t.Fatalf("inspect root truth: %v", body)
	}
	evidence, _ := body["stack_evidence"].([]any)
	if len(evidence) == 0 {
		t.Fatalf("go.mod evidence missing: %v", body)
	}
	if err := os.Mkdir(filepath.Join(rig.root, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	code, body = rig.postJSON(t, "/api/projects/inspect", `{"path":"/proj/empty"}`)
	if code != 200 {
		t.Fatalf("empty inspect: %d %v", code, body)
	}
	if _, ok := body["stack_evidence"].([]any); !ok {
		t.Fatalf("empty stack evidence must encode as an array, not null: %v", body["stack_evidence"])
	}
	if _, ok := body["agents"].([]any); !ok {
		t.Fatalf("empty agent evidence must encode as an array, not null: %v", body["agents"])
	}
	if _, ok := body["open_questions"].([]any); !ok {
		t.Fatalf("open questions must encode as an array, not null: %v", body["open_questions"])
	}

	planPayload := projectMetaPayload("/proj/newrepo")
	planPayload = planPayload[:len(planPayload)-1] + `,"overrides":{}}`
	code, body = rig.postJSON(t, "/api/projects/plan", planPayload)
	if code != 200 {
		t.Fatalf("greenfield pre-create plan: %d %v", code, body)
	}
	plan, _ := body["plan"].(map[string]any)
	ops, _ := plan["operations"].([]any)
	if len(ops) == 0 {
		t.Fatalf("greenfield plan operations missing: %v", body)
	}
	for _, raw := range ops {
		op, _ := raw.(map[string]any)
		if op["action"] != "create" {
			t.Fatalf("greenfield operation should create, got %v", op)
		}
	}
	if st, err := os.Stat(filepath.Join(rig.root, "newrepo")); !os.IsNotExist(err) {
		t.Fatalf("read-tier plan created the root: %v %v", st, err)
	}
	missingNested := projectMetaPayload("/proj/absent-parent/newrepo")
	missingNested = missingNested[:len(missingNested)-1] + `,"overrides":{}}`
	code, body = rig.postJSON(t, "/api/projects/plan", missingNested)
	if code != 400 || body["code"] != "project_root_invalid" {
		t.Fatalf("missing parent must refuse greenfield plan honestly: %d %v", code, body)
	}
	code, body = rig.postJSON(t, "/api/projects/inspect", `{"path":"/proj/absent-parent/newrepo","create":true}`)
	if code != 200 || body["valid"] != false || !strings.Contains(body["error"].(string), "parent") {
		t.Fatalf("missing parent must be inspection truth before planning: %d %v", code, body)
	}

	id := createTestProject(t, rig, "/proj/newrepo")
	if st, err := os.Stat(filepath.Join(rig.root, "newrepo")); err != nil || !st.IsDir() {
		t.Fatalf("root directory not created: %v %v", st, err)
	}
	code, body = rig.getJSON(t, "/api/projects/"+id)
	if code != 200 {
		t.Fatalf("detail: %d %v", code, body)
	}
	project, _ := body["project"].(map[string]any)
	if project["root_path"] != "/proj/newrepo" || project["rigor"] != "standard" {
		t.Fatalf("project detail: %v", project)
	}
	if profiles, _ := body["launch_profiles"].([]any); len(profiles) != 1 {
		t.Fatalf("expected one associated launch profile: %v", body)
	}
	if workspaces, _ := body["workspaces"].([]any); len(workspaces) != 1 {
		t.Fatalf("expected one associated workspace: %v", body)
	}

	code, body = rig.postJSON(t, "/api/projects", projectMetaPayload("/proj/newrepo")[:len(projectMetaPayload("/proj/newrepo"))-1]+`,"create_directory":false}`)
	if code != 409 || body["code"] != "project_conflict" {
		t.Fatalf("canonical duplicate must conflict: %d %v", code, body)
	}
}

func TestProjectCorpusExactPlanWriteAndStaleRefusal(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "brown")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	original := "# existing operator truth\n\nkeep this outside the managed block\n"
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	id := createTestProject(t, rig, "/proj/brown")

	code, body := rig.postJSON(t, "/api/projects/"+id+"/corpus/plan", `{}`)
	if code != 200 {
		t.Fatalf("plan: %d %v", code, body)
	}
	plan, _ := body["plan"].(map[string]any)
	hash, _ := plan["plan_hash"].(string)
	if len(hash) != 64 {
		t.Fatalf("plan hash missing: %v", plan)
	}
	ops, _ := plan["operations"].([]any)
	if len(ops) == 0 {
		t.Fatalf("operations missing: %v", plan)
	}
	actions := map[string]string{}
	for _, raw := range ops {
		op, _ := raw.(map[string]any)
		actions[op["path"].(string)], _ = op["action"].(string)
		if op["action"] == "merge" && op["diff"] == "" {
			t.Fatalf("merge must carry display diff: %v", op)
		}
	}
	if actions["AGENTS.md"] != "merge" {
		t.Fatalf("brownfield AGENTS should merge, got %v", actions["AGENTS.md"])
	}

	code, body = rig.postJSON(t, "/api/projects/"+id+"/corpus/write", `{"plan_hash":"`+hash+`"}`)
	if code != 400 {
		t.Fatalf("write without confirm must refuse: %d %v", code, body)
	}
	code, body = rig.postJSON(t, "/api/projects/"+id+"/corpus/write", `{"plan_hash":"`+hash+`","confirm":true}`)
	if code != 200 {
		t.Fatalf("write: %d %v", code, body)
	}
	agents, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agents), "keep this outside the managed block") || !strings.Contains(string(agents), "project-os:managed AGENTS.md") {
		t.Fatalf("managed merge did not preserve outside truth:\n%s", agents)
	}
	if _, err := os.Stat(filepath.Join(root, ".project-os", "PROJECT-OS.md")); err != nil {
		t.Fatalf("corpus master missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatalf("selected bridge missing: %v", err)
	}

	var auditRows []map[string]any
	rows, err := rig.db.Query("SELECT action, argv FROM audit_log WHERE action = 'project.corpus_write'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action, argv string
		if err := rows.Scan(&action, &argv); err != nil {
			t.Fatal(err)
		}
		auditRows = append(auditRows, map[string]any{"action": action, "argv": argv})
	}
	if len(auditRows) != 2 { // broker intent + outcome
		t.Fatalf("corpus write audit rows: %v", auditRows)
	}
	argv := auditRows[0]["argv"].(string)
	if strings.Contains(argv, "keep this outside") || strings.Contains(argv, "project-os:managed") {
		t.Fatalf("audit argv leaked content: %s", argv)
	}
	// §16: the audit argv carries id/root/count/bytes — numeric forensic
	// truth, never redacted shells of it. The env-shaped-assignment
	// redaction exists for real credential material; server-generated
	// counts must survive it intact.
	var tokens []string
	if err := json.Unmarshal([]byte(argv), &tokens); err != nil {
		t.Fatalf("audit argv is not the JSON array shape: %v (%s)", err, argv)
	}
	var filesTok, bytesTok string
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "files:") {
			filesTok = strings.TrimPrefix(tok, "files:")
		}
		if strings.HasPrefix(tok, "bytes:") {
			bytesTok = strings.TrimPrefix(tok, "bytes:")
		}
	}
	if strings.Contains(argv, "[redacted]") {
		t.Fatalf("corpus-write audit counts destroyed by redaction: %s", argv)
	}
	fileCount, ferr := strconv.Atoi(filesTok)
	byteCount, berr := strconv.Atoi(bytesTok)
	if ferr != nil || fileCount < 1 || berr != nil || byteCount < 1 {
		t.Fatalf("audit argv lacks numeric count/byte forensics (files=%q bytes=%q): %s", filesTok, bytesTok, argv)
	}
	if !strings.Contains(argv, "/proj/brown") {
		t.Fatalf("audit argv lacks project root: %s", argv)
	}

	// Review one hash, then change a base file externally: exact replay is
	// stale truth rather than a silent overwrite.
	code, body = rig.postJSON(t, "/api/projects/"+id+"/corpus/plan", `{}`)
	if code != 200 {
		t.Fatalf("second plan: %d %v", code, body)
	}
	plan, _ = body["plan"].(map[string]any)
	freshHash, _ := plan["plan_hash"].(string)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("operator raced the plan\n"), 0644); err != nil {
		t.Fatal(err)
	}
	code, body = rig.postJSON(t, "/api/projects/"+id+"/corpus/write", `{"plan_hash":"`+freshHash+`","confirm":true}`)
	if code != 409 || body["code"] != "project_plan_stale" {
		t.Fatalf("stale base replay must conflict: %d %v", code, body)
	}
}

func TestProjectScanHealthAndScopeOverlap(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "scanrepo")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	id := createTestProject(t, rig, "/proj/scanrepo")
	insertProjectSession(t, rig, "s_alpha")
	insertProjectSession(t, rig, "s_beta")

	code, body := rig.postJSON(t, "/api/projects/"+id+"/scan", `{"trigger_kind":"manual"}`)
	if code != 200 {
		t.Fatalf("scan: %d %v", code, body)
	}
	health, _ := body["health"].(map[string]any)
	if health["state"] != "done" {
		t.Fatalf("scan terminal state: %v", health)
	}
	findings, _ := health["findings"].([]any)
	codes := map[string]bool{}
	for _, raw := range findings {
		f, _ := raw.(map[string]any)
		codes[f["code"].(string)] = true
	}
	if !codes["entrypoint_missing"] || !codes["corpus_dir_missing"] {
		t.Fatalf("expected deterministic missing-corpus findings: %v", codes)
	}
	if health["repair_prompt"] == "" {
		t.Fatalf("repair prompt missing: %v", health)
	}
	code, body = rig.getJSON(t, "/api/projects/"+id+"/health")
	if code != 200 || body["health"] == nil {
		t.Fatalf("health readback: %d %v", code, body)
	}

	mkscope := func(session, task, paths string) (int, map[string]any) {
		return rig.postJSON(t, "/api/projects/"+id+"/scopes",
			fmt.Sprintf(`{"session_id":%q,"task_ref":%q,"scope_text":"owner assigned","paths":[%s]}`, session, task, paths))
	}
	code, body = mkscope("s_alpha", "01.01", `"src"`)
	if code != 201 {
		t.Fatalf("scope create alpha: %d %v", code, body)
	}
	code, body = mkscope("s_beta", "01.02", `"src/internal"`)
	if code != 201 {
		t.Fatalf("scope create beta: %d %v", code, body)
	}
	code, body = mkscope("s_beta", "01.02", `"/src/internal"`)
	if code != 400 {
		t.Fatalf("absolute project scope path must refuse instead of silently becoming unscoped: %d %v", code, body)
	}
	code, body = rig.getJSON(t, "/api/projects/"+id+"/scopes")
	if code != 200 {
		t.Fatalf("scope list: %d %v", code, body)
	}
	warnings, _ := body["overlap_warnings"].([]any)
	if len(warnings) == 0 {
		t.Fatalf("mechanical overlap warning missing: %v", body)
	}

	scopes, _ := body["scopes"].([]any)
	first, _ := scopes[0].(map[string]any)
	scopeID, _ := first["id"].(string)
	res := rig.do(t, "PATCH", "/api/projects/"+id+"/scopes/"+scopeID, strings.NewReader(`{"status":"completed"}`), map[string]string{"Content-Type": "application/json"})
	body = decodeBody(res)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("scope complete: %d %v", res.StatusCode, body)
	}
	scope, _ := body["scope"].(map[string]any)
	if scope["status"] != "completed" || scope["completed_at"] == "" {
		t.Fatalf("completion truth: %v", scope)
	}
}

func TestProjectAssociationsSpawnProfilesAndWorkspace(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	id := createTestProject(t, rig, "/proj/assocrepo")

	code, body := rig.postJSON(t, "/api/sessions", `{"target":"local","shell":"/bin/sh","project_id":"prj_missing"}`)
	if code != 404 || body["code"] != "project_not_found" {
		t.Fatalf("unknown spawn association must refuse: %d %v", code, body)
	}

	code, body = rig.postJSON(t, "/api/agents/profiles", fmt.Sprintf(`{
		"name":"assoc shell", "argv":["/bin/sh","-c","exit 0"], "cwd":"/tmp", "project_id":%q
	}`, id))
	if code != 201 {
		t.Fatalf("profile create: %d %v", code, body)
	}
	profileID, _ := body["id"].(float64)
	if body["project_id"] != id {
		t.Fatalf("profile projection loses grouping: %v", body)
	}
	code, body = rig.postJSON(t, "/api/agents/launch", fmt.Sprintf(`{"profile_id":%d}`, int64(profileID)))
	if code != 201 {
		t.Fatalf("profile launch: %d %v", code, body)
	}
	sess, _ := body["session"].(map[string]any)
	if sess["project_id"] != id {
		t.Fatalf("launch did not propagate profile grouping: %v", sess)
	}
	sessionID, _ := sess["id"].(string)
	if sessionID == "" {
		t.Fatalf("session id missing: %v", body)
	}

	res := rig.do(t, "PATCH", "/api/sessions/"+sessionID, strings.NewReader(`{"project_id":null}`), map[string]string{"Content-Type": "application/json"})
	body = decodeBody(res)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("clear association: %d %v", res.StatusCode, body)
	}
	row, err := rig.q.GetSession(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ProjectID.Valid {
		t.Fatalf("association did not clear: %+v", row.ProjectID)
	}

	res = rig.do(t, "PATCH", "/api/sessions/"+sessionID, strings.NewReader(fmt.Sprintf(`{"project_id":%q}`, id)), map[string]string{"Content-Type": "application/json"})
	body = decodeBody(res)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("set association: %d %v", res.StatusCode, body)
	}
	row, err = rig.q.GetSession(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ProjectID.String != id || !row.ProjectID.Valid {
		t.Fatalf("association did not persist: %+v", row.ProjectID)
	}

	res = rig.do(t, "PUT", "/api/workspaces/77", strings.NewReader(fmt.Sprintf(`{"name":"assoc ws","layout":"{}","project_id":%q}`, id)), map[string]string{"Content-Type": "application/json"})
	body = decodeBody(res)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("workspace association: %d %v", res.StatusCode, body)
	}
	code, body = rig.getJSON(t, "/api/workspaces")
	if code != 200 {
		t.Fatalf("workspace list: %d %v", code, body)
	}
	arr, _ := body["data"].([]any)
	_ = arr // decodeBody already unwraps data; workspace shape is asserted through SQL below.
	ws, err := rig.q.GetWorkspace(context.Background(), 77)
	if err != nil {
		t.Fatal(err)
	}
	if ws.ProjectID.String != id || !ws.ProjectID.Valid {
		t.Fatalf("workspace grouping did not persist: %+v", ws.ProjectID)
	}
}

func TestProjectMetadataNormalizesBeforePersistence(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	payload := projectMetaPayload("/proj/normrepo")
	payload = strings.Replace(payload, `"stage":"build"`, `"stage":" build "`, 1)
	payload = strings.Replace(payload, `"agents":["devin"]`, `"agents":[" devin ", "devin", ""]`, 1)
	payload = payload[:len(payload)-1] + `,"create_directory":true}`
	code, body := rig.postJSON(t, "/api/projects", payload)
	if code != 201 {
		t.Fatalf("normalized create: %d %v", code, body)
	}
	project, _ := body["project"].(map[string]any)
	id, _ := project["id"].(string)
	row, err := rig.q.GetProject(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Stage != "build" || row.AgentsJson != `["devin"]` {
		t.Fatalf("metadata persisted unnormalized: stage=%q agents=%s", row.Stage, row.AgentsJson)
	}
}

func loginProjectUser(t *testing.T, rig *fileRig, username, password string) string {
	t.Helper()
	res := rig.do(t, "POST", "/api/auth/login", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)), map[string]string{"Content-Type": "application/json"})
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("login %s: %d", username, res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == "terminu_session" {
			return c.Value
		}
	}
	t.Fatal("login cookie missing")
	return ""
}

func (r *fileRig) postJSONAs(t *testing.T, cookie, path, payload string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("POST", r.srv.URL+path, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "terminu_session", Value: cookie})
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	return res.StatusCode, decodeBody(res)
}

func TestProjectMutationsRefuseViewer(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	if _, err := rig.q.CreateUser(context.Background(), gen.CreateUserParams{
		Username: "viewer", PasswordHash: auth.HashPassword("viewer-pass"), Role: "viewer",
	}); err != nil {
		t.Fatal(err)
	}
	viewer := loginProjectUser(t, rig, "viewer", "viewer-pass")
	id := createTestProject(t, rig, "/proj/viewerrepo")
	insertProjectSession(t, rig, "s_viewer")
	if err := os.Mkdir(filepath.Join(rig.root, "other"), 0755); err != nil {
		t.Fatal(err)
	}

	code, body := rig.postJSONAs(t, viewer, "/api/projects", projectMetaPayload("/proj/other"))
	if code != 403 || body["code"] != "action_restricted" {
		t.Fatalf("viewer project create: %d %v", code, body)
	}
	code, body = rig.postJSONAs(t, viewer, "/api/projects", projectMetaPayload("/missing-alias/other"))
	if code != 403 || body["code"] != "action_restricted" {
		t.Fatalf("viewer create with invalid root must still be policy-first: %d %v", code, body)
	}
	code, body = rig.postJSONAs(t, viewer, "/api/projects/"+id+"/scopes", `{"session_id":"s_viewer","task_ref":"01.01","paths":["src"]}`)
	if code != 403 || body["code"] != "action_restricted" {
		t.Fatalf("viewer scope save: %d %v", code, body)
	}
	code, body = rig.postJSONAs(t, viewer, "/api/agents/profiles", fmt.Sprintf(`{"name":"viewer profile","argv":["/bin/sh"],"project_id":%q}`, id))
	if code != 403 || body["code"] != "action_restricted" {
		t.Fatalf("viewer grouped profile create: %d %v", code, body)
	}
	code, body = rig.postJSONAs(t, viewer, "/api/projects/"+id+"/corpus/plan", `{}`)
	if code != 200 {
		t.Fatalf("viewer read-tier plan should remain readable: %d %v", code, body)
	}
	plan, _ := body["plan"].(map[string]any)
	hash, _ := plan["plan_hash"].(string)
	code, body = rig.postJSONAs(t, viewer, "/api/projects/"+id+"/corpus/write", `{"plan_hash":"`+hash+`","confirm":true}`)
	if code != 403 || body["code"] != "action_restricted" {
		t.Fatalf("viewer corpus write: %d %v", code, body)
	}
}

// TestCanceledScanPersistsTerminalErrorRow — §16 cancellation truth: a
// scan whose context dies must terminate in the error state, and that
// terminal row is integrity evidence — it must persist even though the
// request context that carried the scan is already dead. Before the fix
// the persistence write shared the dead request context and the scan's
// outcome vanished entirely: no row, no error truth, nothing.
func TestCanceledScanPersistsTerminalErrorRow(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "cancelscan")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	id := createTestProject(t, rig, "/proj/cancelscan")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client disconnected; the scan already ran or errored
	hr, err := rig.inner.persistScanOutcome(ctx, id, "manual", utcNowString(), projectos.ScanResult{}, context.Canceled)
	if err != nil {
		t.Fatalf("persistence must survive request cancellation: %v", err)
	}
	if hr.State != "error" {
		t.Fatalf("canceled scan terminal state = %s, want error", hr.State)
	}
	if !strings.Contains(hr.Error, "canceled") {
		t.Fatalf("error text must carry cancellation truth: %q", hr.Error)
	}
	// And the row is really in the store — visible to later reads with
	// live contexts, not just the detached writer.
	row, err := rig.q.GetLatestProjectHealthRun(context.Background(), id)
	if err != nil {
		t.Fatalf("terminal row absent after canceled scan: %v", err)
	}
	if row.ID != hr.ID || row.State != "error" {
		t.Fatalf("persisted row shape: %+v", row)
	}
}

// TestScanProjectEndToEndCancellationErrorRow — the full-route shape:
// the scan itself stays cancelable (the walk aborts instead of burning
// seconds on a disconnected client), yet exactly one terminal error row
// must land. The walk is long enough that cancellation always lands
// mid-scan: 4000 entries cost multiple milliseconds of syscalls even in
// the theoretical floor, while the pre-scan scope read is a single
// indexed point query — cancellation at 2ms sits between those floors
// with an order-of-magnitude margin on both sides.
func TestScanProjectEndToEndCancellationErrorRow(t *testing.T) {
	rig := newFileRig(t, true)
	prov, err := files.NewLocal(map[string]string{"proj": rig.root})
	if err != nil {
		t.Fatal(err)
	}
	rig.inner.cfg.ProjectsEnabled = true
	rig.inner.SetProjects(prov, 8000, 256, 8192, 256)

	root := filepath.Join(rig.root, "bigscan")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4000; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%04d.md", i)), []byte("scan me\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	id := createTestProject(t, rig, "/proj/bigscan")

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/api/projects/"+id+"/scan", strings.NewReader(`{"trigger_kind":"manual"}`)).WithContext(ctx)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		rig.inner.scanProject(rec, req)
		close(done)
	}()
	time.Sleep(2 * time.Millisecond)
	cancel()
	<-done

	if rec.Code != http.StatusOK {
		t.Fatalf("canceled scan must still answer its terminal truth, got %d: %s", rec.Code, rec.Body.String())
	}
	rows, err := rig.db.Query("SELECT state, error FROM project_health_runs WHERE project_id = ?", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var states []string
	var errText string
	for rows.Next() {
		var st, et string
		if err := rows.Scan(&st, &et); err != nil {
			t.Fatal(err)
		}
		states = append(states, st)
		errText = et
	}
	if len(states) != 1 || states[0] != "error" {
		t.Fatalf("canceled scan must persist exactly one terminal error row, got %v", states)
	}
	if !strings.Contains(errText, "canceled") {
		t.Fatalf("row error must carry cancellation truth: %q", errText)
	}
}

// TestWizardPrecreatePlanHashMatchesStoredWritePath — the wizard's
// review-write consistency chain: the plan hash the operator reviews
// pre-create must be exactly the hash the stored-row write path
// regenerates and revalidates. If the two generation paths ever drift
// apart, the confirmed hash would review one plan and apply another.
func TestWizardPrecreatePlanHashMatchesStoredWritePath(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	planPayload := projectMetaPayload("/proj/wizmatch")
	planPayload = planPayload[:len(planPayload)-1] + `,"overrides":{}}`
	code, body := rig.postJSON(t, "/api/projects/plan", planPayload)
	if code != 200 {
		t.Fatalf("pre-create plan: %d %v", code, body)
	}
	plan, _ := body["plan"].(map[string]any)
	preHash, _ := plan["plan_hash"].(string)
	if preHash == "" {
		t.Fatalf("pre-create plan hash missing: %v", plan)
	}

	id := createTestProject(t, rig, "/proj/wizmatch")
	code, body = rig.postJSON(t, "/api/projects/"+id+"/corpus/plan", `{}`)
	if code != 200 {
		t.Fatalf("stored plan: %d %v", code, body)
	}
	storedPlan, _ := body["plan"].(map[string]any)
	storedHash, _ := storedPlan["plan_hash"].(string)
	if storedHash != preHash {
		t.Fatalf("wizard review hash %s diverges from stored write path %s — review-write chain broken", preHash, storedHash)
	}
}

// TestScanProjectCanceledBeforeStartStillPersistsErrorRow — the strict
// reading of §16: cancellation "at ANY point before the walk completes"
// includes before the walk even begins. A client that disconnects in the
// gap between request and scan start must still leave terminal error
// truth — the pre-scan reads are cancellation-detached so the scan
// commits, fails immediately on the dead walk context, and persists.
func TestScanProjectCanceledBeforeStartStillPersistsErrorRow(t *testing.T) {
	rig := newFileRig(t, true)
	enableProjectRig(t, rig)
	root := filepath.Join(rig.root, "prestartscan")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f.md"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	id := createTestProject(t, rig, "/proj/prestartscan")

	// Already dead before the handler runs — the client disconnected in
	// the gap before the scan could even begin.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("POST", "/api/projects/"+id+"/scan", strings.NewReader(`{"trigger_kind":"manual"}`)).WithContext(ctx)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	rig.inner.scanProject(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("pre-canceled scan must still answer terminal truth, got %d: %s", rec.Code, rec.Body.String())
	}
	rows, err := rig.db.Query("SELECT state, error FROM project_health_runs WHERE project_id = ?", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var states []string
	var errText string
	for rows.Next() {
		var st, et string
		if err := rows.Scan(&st, &et); err != nil {
			t.Fatal(err)
		}
		states = append(states, st)
		errText = et
	}
	if len(states) != 1 || states[0] != "error" {
		t.Fatalf("pre-canceled scan must persist exactly one terminal error row, got %v", states)
	}
	if !strings.Contains(errText, "canceled") {
		t.Fatalf("row error must carry cancellation truth: %q", errText)
	}
}
