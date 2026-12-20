package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

func TestBuilderSeedDocumentsValidate(t *testing.T) {
	docs, err := loadBuilderSeedDocuments()
	if err != nil {
		t.Fatalf("load embedded seeds: %v", err)
	}
	if len(docs) != 4 {
		t.Fatalf("seed pack count = %d", len(docs))
	}
	packs := map[string]bool{}
	wantVersions := map[string]int64{"coding": 1, "content-creation": 1, "ops": 1, "project-os-bootstrap": 2}
	for _, doc := range docs {
		packs[doc.Pack] = true
		if doc.SeedVersion != wantVersions[doc.Pack] {
			t.Fatalf("%s seed_version = %d", doc.Pack, doc.SeedVersion)
		}
		if len(doc.Fields) == 0 || len(doc.Templates) == 0 {
			t.Fatalf("%s has %d fields/%d templates", doc.Pack, len(doc.Fields), len(doc.Templates))
		}
	}
	for _, pack := range []string{"coding", "content-creation", "ops", "project-os-bootstrap"} {
		if !packs[pack] {
			t.Fatalf("missing seed pack %s", pack)
		}
	}
}

func TestSyncBuilderSeedsInstallsIdempotentlyAndPreservesDivergence(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	q := gen.New(f.db)
	fields, err := q.ListBuilderFields(ctx)
	if err != nil {
		t.Fatalf("list fields: %v", err)
	}
	templates, err := q.ListBuilderTemplates(ctx)
	if err != nil {
		t.Fatalf("list templates: %v", err)
	}
	if len(fields) != 32 || len(templates) != 11 {
		t.Fatalf("seed counts fields/templates = %d/%d", len(fields), len(templates))
	}
	firstVersions := map[string]int64{}
	for _, row := range fields {
		wantSeed := int64(1)
		if row.Pack == "project-os-bootstrap" {
			wantSeed = 2
		}
		if row.Origin != "seed" || row.SeedVersion != wantSeed || row.Enabled != 1 {
			t.Fatalf("bad seeded field row: %+v", row)
		}
		firstVersions[row.Pack+"/"+row.Key] = row.Version
	}
	firstTemplateVersions := map[string]int64{}
	for _, row := range templates {
		firstTemplateVersions[row.Pack+"/"+row.Key] = row.Version
	}
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	again, err := q.ListBuilderFields(ctx)
	if err != nil {
		t.Fatalf("list fields after second sync: %v", err)
	}
	if len(again) != len(fields) {
		t.Fatalf("sync duplicated fields: %d then %d", len(fields), len(again))
	}
	for _, row := range again {
		if got, want := row.Version, firstVersions[row.Pack+"/"+row.Key]; got != want {
			t.Fatalf("unchanged seed field %s/%s version churned: %d -> %d", row.Pack, row.Key, want, got)
		}
	}
	againTemplates, err := q.ListBuilderTemplates(ctx)
	if err != nil {
		t.Fatalf("list templates after second sync: %v", err)
	}
	for _, row := range againTemplates {
		if got, want := row.Version, firstTemplateVersions[row.Pack+"/"+row.Key]; got != want {
			t.Fatalf("unchanged seed template %s/%s version churned: %d -> %d", row.Pack, row.Key, want, got)
		}
	}

	// A changed uncustomized row is still repaired: the no-op guard must not
	// become a never-update guard.
	if _, err := f.db.Exec(`UPDATE builder_fields SET label = 'stale label' WHERE pack = 'coding' AND "key" = 'context'`); err != nil {
		t.Fatalf("corrupt uncustomized field for refresh check: %v", err)
	}
	if _, err := f.db.Exec(`UPDATE builder_templates SET name = 'stale name' WHERE pack = 'coding' AND "key" = 'implement-task'`); err != nil {
		t.Fatalf("corrupt uncustomized template for refresh check: %v", err)
	}
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("refresh sync: %v", err)
	}
	contextRow, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "context"})
	if err != nil {
		t.Fatalf("get refreshed field: %v", err)
	}
	if contextRow.Label == "stale label" || contextRow.Version <= firstVersions["coding/context"] {
		t.Fatalf("changed seed field not refreshed with version increment: %+v", contextRow)
	}
	implementTemplate, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "coding", Key: "implement-task"})
	if err != nil {
		t.Fatalf("get refreshed template: %v", err)
	}
	if implementTemplate.Name == "stale name" || implementTemplate.Version <= firstTemplateVersions["coding/implement-task"] {
		t.Fatalf("changed seed template not refreshed with version increment: %+v", implementTemplate)
	}

	// Admin mutation freezes a seed row; the next sync must not overwrite or
	// re-enable it.
	task, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "task"})
	if err != nil {
		t.Fatalf("get coding/task: %v", err)
	}
	if _, err := q.UpdateBuilderField(ctx, gen.UpdateBuilderFieldParams{
		Label: "Operator task", Type: task.Type, Help: task.Help, OptionsJson: task.OptionsJson,
		Fragment: "CUSTOM {{value}}", DefaultJson: task.DefaultJson, Sort: task.Sort,
		Enabled: 0, ID: task.ID, Version: task.Version,
	}); err != nil {
		t.Fatalf("customize seed field: %v", err)
	}
	// An uncustomized seed row absent from the embedded document is disabled,
	// not physically deleted.
	if err := q.UpsertSeedBuilderField(ctx, gen.UpsertSeedBuilderFieldParams{
		Pack: "retired", Key: "old", Label: "Old", Type: "text", Help: "", OptionsJson: "[]",
		Fragment: "", DefaultJson: sql.NullString{}, Sort: 0, Enabled: 1, SeedVersion: 1,
	}); err != nil {
		t.Fatalf("insert retired seed row: %v", err)
	}
	if err := q.UpsertSeedBuilderTemplate(ctx, gen.UpsertSeedBuilderTemplateParams{
		Pack: "retired", Key: "old-template", Name: "Old template", Description: "", Skeleton: "old",
		ValuesJson: "{}", Sort: 0, Enabled: 1, SeedVersion: 1,
	}); err != nil {
		t.Fatalf("insert retired seed template: %v", err)
	}
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	frozen, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "task"})
	if err != nil {
		t.Fatalf("get frozen field: %v", err)
	}
	if frozen.Label != "Operator task" || frozen.Fragment != "CUSTOM {{value}}" || frozen.Enabled != 0 || !frozen.CustomizedAt.Valid {
		t.Fatalf("customized seed overwritten: %+v", frozen)
	}
	retired, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "retired", Key: "old"})
	if err != nil {
		t.Fatalf("get retired row: %v", err)
	}
	if retired.Enabled != 0 || retired.CustomizedAt.Valid {
		t.Fatalf("retired uncustomized row not disabled: %+v", retired)
	}
	retiredTemplate, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "retired", Key: "old-template"})
	if err != nil {
		t.Fatalf("get retired template: %v", err)
	}
	if retiredTemplate.Enabled != 0 || retiredTemplate.CustomizedAt.Valid {
		t.Fatalf("retired uncustomized template not disabled: %+v", retiredTemplate)
	}
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("fourth sync: %v", err)
	}
	retiredAgain, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "retired", Key: "old"})
	if err != nil {
		t.Fatalf("reload retired row: %v", err)
	}
	if retiredAgain.Version != retired.Version {
		t.Fatalf("already-retired field version churned: %d -> %d", retired.Version, retiredAgain.Version)
	}
	retiredTemplateAgain, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "retired", Key: "old-template"})
	if err != nil {
		t.Fatalf("reload retired template: %v", err)
	}
	if retiredTemplateAgain.Version != retiredTemplate.Version {
		t.Fatalf("already-retired template version churned: %d -> %d", retiredTemplate.Version, retiredTemplateAgain.Version)
	}
}

func TestSyncBuilderSeedsDoesNotOverwriteCustomKeyOwner(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	q := gen.New(f.db)
	if _, err := q.CreateBuilderField(ctx, gen.CreateBuilderFieldParams{
		Pack: "coding", Key: "task", Label: "Custom task", Type: "text", Help: "",
		OptionsJson: "[]", Fragment: "custom {{value}}", DefaultJson: sql.NullString{},
		Sort: 0, Enabled: 1, Origin: "custom", SeedVersion: 0,
	}); err != nil {
		t.Fatalf("create custom key owner: %v", err)
	}
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("sync: %v", err)
	}
	row, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "task"})
	if err != nil {
		t.Fatalf("get key owner: %v", err)
	}
	if row.Origin != "custom" || row.Label != "Custom task" || row.Fragment != "custom {{value}}" {
		t.Fatalf("custom key owner overwritten: %+v", row)
	}
}

func TestBuilderAssembleAPIExactDirectAndTemplateModes(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("sync seeds: %v", err)
	}
	operator := f.login("operator", "operator-pass")

	res := builderRequest(t, f, http.MethodPost, "/api/prompt-builder/assemble", operator, `{
		"pack":"coding",
		"skeleton":"Do this.\n{{field:task}}{{field:constraints}}",
		"values":{"task":"Fix the exact bug","constraints":["conventions","tests"]}
	}`)
	if res.status != http.StatusOK {
		t.Fatalf("direct assemble = %d %s", res.status, res.body)
	}
	var direct struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(res.data, &direct); err != nil {
		t.Fatalf("decode direct response: %v", err)
	}
	want := "Do this.\n\n## Task\nFix the exact bug\n\n## Constraints\nwrite or update regression tests, follow existing project conventions.\n"
	if direct.Text != want {
		t.Fatalf("direct text mismatch\nwant %q\n got %q", want, direct.Text)
	}

	q := gen.New(f.db)
	tmpl, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "coding", Key: "implement-task"})
	if err != nil {
		t.Fatalf("get seed template: %v", err)
	}
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/assemble", operator,
		`{"template_id":`+strconv.FormatInt(tmpl.ID, 10)+`,"values":{"task":"Write the implementation","verification":"go test ./..."}}`)
	if res.status != http.StatusOK {
		t.Fatalf("template assemble = %d %s", res.status, res.body)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(res.data, &out); err != nil {
		t.Fatalf("decode template response: %v", err)
	}
	if !strings.Contains(out.Text, "Write the implementation") || !strings.Contains(out.Text, "go test ./...") || !strings.Contains(out.Text, "Implement the change end-to-end") {
		t.Fatalf("template output missing expected content: %q", out.Text)
	}

	var auditCount int
	if err := f.db.QueryRow(`SELECT COUNT(1) FROM audit_log`).Scan(&auditCount); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if auditCount != 0 {
		t.Fatalf("non-executing assembly wrote %d audit rows", auditCount)
	}
}

func TestBuilderAssembleAPIValidationAndGate(t *testing.T) {
	enabled := newBuilderAPIFixture(t, true)
	defer enabled.close()
	if err := SyncBuilderSeeds(context.Background(), enabled.db); err != nil {
		t.Fatalf("sync seeds: %v", err)
	}
	admin := enabled.login("admin", "admin-pass")
	res := builderRequest(t, enabled, http.MethodPost, "/api/prompt-builder/assemble", admin,
		`{"pack":"coding","skeleton":"{{field:missing}}","values":{}}`)
	if res.status != http.StatusBadRequest || res.code != "builder_assembly_invalid" {
		t.Fatalf("unknown reference = %d %s", res.status, res.body)
	}
	res = builderRequest(t, enabled, http.MethodPost, "/api/prompt-builder/assemble", admin,
		`{"template_id":99999,"values":{}}`)
	if res.status != http.StatusNotFound || res.code != "builder_template_not_found" {
		t.Fatalf("unknown template = %d %s", res.status, res.body)
	}
	res = builderRequest(t, enabled, http.MethodPost, "/api/prompt-builder/assemble", admin,
		`{"pack":"coding","skeleton":"{{field:task}}","values":{"task":null}}`)
	if res.status != http.StatusBadRequest || res.code != "builder_assembly_invalid" {
		t.Fatalf("null value = %d %s", res.status, res.body)
	}

	disabled := newBuilderAPIFixture(t, false)
	defer disabled.close()
	admin = disabled.login("admin", "admin-pass")
	res = builderRequest(t, disabled, http.MethodPost, "/api/prompt-builder/assemble", admin,
		`{"pack":"coding","skeleton":"{{field:task}}","values":{"task":"x"}}`)
	if res.status != http.StatusNotFound || res.code != "not_found" {
		t.Fatalf("disabled assemble = %d %s", res.status, res.body)
	}
}

func TestProjectOSSeedV2CoversProjectAwareTemplates(t *testing.T) {
	docs, err := loadBuilderSeedDocuments()
	if err != nil {
		t.Fatalf("load seeds: %v", err)
	}
	var doc builderSeedDocument
	for _, d := range docs {
		if d.Pack == "project-os-bootstrap" {
			doc = d
		}
	}
	if doc.Pack == "" || doc.SeedVersion != 2 {
		t.Fatalf("project-os seed v2 missing: %+v", doc)
	}
	fieldKeys := map[string]bool{}
	for _, f := range doc.Fields {
		fieldKeys[f.Key] = true
	}
	for _, key := range []string{"rigor", "corpus_dir", "evidence", "open_questions", "roadmap_task", "owning_sections", "exact_scope", "verification", "deterministic_findings"} {
		if !fieldKeys[key] {
			t.Fatalf("project-aware seed field %s missing", key)
		}
	}
	var repoField *builderSeedField
	for i := range doc.Fields {
		if doc.Fields[i].Key == "repo_state" {
			repoField = &doc.Fields[i]
		}
	}
	if repoField == nil {
		t.Fatal("repo_state field missing")
	}
	repoValues := map[string]bool{}
	for _, opt := range repoField.Options {
		repoValues[opt.Value] = true
	}
	for _, required := range []string{"greenfield", "brownfield", "damaged", "uncertain"} {
		if !repoValues[required] {
			t.Fatalf("repo_state seed vocabulary missing %s", required)
		}
	}
	templates := map[string]builderSeedTemplate{}
	for _, tmpl := range doc.Templates {
		templates[tmpl.Key] = tmpl
		if v, _ := tmpl.Values["repo_state"].(string); v != "" && !repoValues[v] {
			t.Fatalf("template %s default repo_state %q outside project vocabulary", tmpl.Key, v)
		}
	}
	for _, key := range []string{"bootstrap-project-os", "repair-project-os", "agent-handoff", "project-os-drift-audit"} {
		if _, ok := templates[key]; !ok {
			t.Fatalf("project-aware template %s missing", key)
		}
	}
	handoff := templates["agent-handoff"].Skeleton
	for _, required := range []string{"{{field:roadmap_task}}", "{{field:owning_sections}}", "{{field:exact_scope}}", "{{field:verification}}", "current-phase/roadmap/handoff truth with evidence"} {
		if !strings.Contains(handoff, required) {
			t.Fatalf("handoff template missing %q: %s", required, handoff)
		}
	}
	drift := templates["project-os-drift-audit"].Skeleton
	if !strings.Contains(drift, "{{field:deterministic_findings}}") || !strings.Contains(drift, "cite exact evidence") {
		t.Fatalf("drift audit template is not evidence-bound: %s", drift)
	}
}

func TestProjectOSBootstrapSeedCustomizeCycle(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	q := gen.New(f.db)
	row, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "project-os-bootstrap", Key: "handoff_notes"})
	if err != nil {
		t.Fatalf("project-os seed field missing: %v", err)
	}
	if _, err := q.UpdateBuilderField(ctx, gen.UpdateBuilderFieldParams{
		Label: "Operator handoff notes", Type: row.Type, Help: row.Help, OptionsJson: row.OptionsJson,
		Fragment: "\n## Operator notes\n{{value}}\n", DefaultJson: row.DefaultJson,
		Sort: row.Sort, Enabled: 0, ID: row.ID, Version: row.Version,
	}); err != nil {
		t.Fatalf("customize project-os seed: %v", err)
	}
	// Simulate repeated restarts: seed sync must treat the Project OS override
	// as deliberate divergence and preserve both content and disabled state.
	for i := 0; i < 2; i++ {
		if err := SyncBuilderSeeds(ctx, f.db); err != nil {
			t.Fatalf("restart sync %d: %v", i+1, err)
		}
	}
	got, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "project-os-bootstrap", Key: "handoff_notes"})
	if err != nil {
		t.Fatalf("reload customized project-os seed: %v", err)
	}
	if got.Label != "Operator handoff notes" || got.Fragment != "\n## Operator notes\n{{value}}\n" || got.Enabled != 0 || !got.CustomizedAt.Valid {
		t.Fatalf("project-os customization did not survive restart cycles: %+v", got)
	}
	tmpl, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "project-os-bootstrap", Key: "bootstrap-project-os"})
	if err != nil {
		t.Fatalf("project-os template missing: %v", err)
	}
	if tmpl.Enabled != 1 || tmpl.Origin != "seed" || tmpl.CustomizedAt.Valid {
		t.Fatalf("uncustomized project-os template disturbed: %+v", tmpl)
	}
}

func TestBuilderSeedRowsRejectPhysicalDelete(t *testing.T) {
	ctx := context.Background()
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	if err := SyncBuilderSeeds(ctx, f.db); err != nil {
		t.Fatalf("sync: %v", err)
	}
	q := gen.New(f.db)
	field, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "task"})
	if err != nil {
		t.Fatalf("seed field: %v", err)
	}
	tmpl, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "coding", Key: "implement-task"})
	if err != nil {
		t.Fatalf("seed template: %v", err)
	}
	admin := f.login("admin", "admin-pass")
	fieldURL := "/api/prompt-builder/fields/" + strconv.FormatInt(field.ID, 10)
	res := builderRequest(t, f, http.MethodDelete, fieldURL, admin, "")
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("missing-version seed field delete = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodDelete, fieldURL+"?expected_version="+strconv.FormatInt(field.Version+1, 10), admin, "")
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("stale-version seed field delete = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodDelete, fieldURL+"?expected_version="+strconv.FormatInt(field.Version, 10), admin, "")
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("versioned seed field delete = %d %s", res.status, res.body)
	}

	templateURL := "/api/prompt-builder/templates/" + strconv.FormatInt(tmpl.ID, 10)
	res = builderRequest(t, f, http.MethodDelete, templateURL, admin, "")
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("missing-version seed template delete = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodDelete, templateURL+"?expected_version="+strconv.FormatInt(tmpl.Version+1, 10), admin, "")
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("stale-version seed template delete = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodDelete, templateURL+"?expected_version="+strconv.FormatInt(tmpl.Version, 10), admin, "")
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("versioned seed template delete = %d %s", res.status, res.body)
	}
}
