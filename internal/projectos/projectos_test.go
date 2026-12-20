package projectos

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/files"
)

func testInput() Input {
	return Input{
		Name: "Example", Purpose: "prove project operating corpora",
		Stage: "build", RepoState: "greenfield", Rigor: RigorStandard,
		CorpusDir: ".project-os", RootPath: "/r/proj",
		Stack:  map[string]string{"test": "go test ./..."},
		Agents: []string{"devin"}, Surfaces: []string{"api"}, Bridges: []string{"claude", "devin"},
		Evidence:      []string{"go.mod exists at the project root"},
		OpenQuestions: []string{"who owns release approval?"},
	}
}

func localFixture(t *testing.T) (context.Context, *files.Local, string) {
	t.Helper()
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	if err := os.Mkdir(proj, 0755); err != nil {
		t.Fatal(err)
	}
	prov, err := files.NewLocal(map[string]string{"r": base})
	if err != nil {
		t.Fatal(err)
	}
	return context.Background(), prov, proj
}

func TestProfilesValidateAndSurfaceConditional(t *testing.T) {
	docs, err := Profiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 3 {
		t.Fatalf("profiles=%d want 3", len(docs))
	}
	for name, doc := range docs {
		for _, f := range append(append([]TemplateFile{}, doc.Files...), doc.Bridges...) {
			if f.Content == f.Path || len(f.Content) < 100 {
				t.Fatalf("%s template %s is placeholder-shaped (%d bytes)", name, f.Path, len(f.Content))
			}
		}
	}
	deepTargets, err := renderTargets(testInput().normalized(), docs[RigorDeep])
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		".project-os/philosophy/OPERATING-PHILOSOPHY.md",
		".project-os/philosophy/DOCTRINE.md",
		".project-os/sections/02-domain-map.md",
		".project-os/audit/review-checklist.md",
	} {
		if target := deepTargets[rel]; len(target.content) < 500 {
			t.Fatalf("deep target %s missing substantive content (%d bytes)", rel, len(target.content))
		}
	}
	in := testInput()
	targets, err := renderTargets(in.normalized(), docs[RigorStandard])
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := targets[".project-os/conventions/api-routes-catalog.md"]; !ok {
		t.Fatal("declared api surface did not include api catalog")
	}
	in.Surfaces = nil
	targets, err = renderTargets(in.normalized(), docs[RigorStandard])
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := targets[".project-os/conventions/api-routes-catalog.md"]; ok {
		t.Fatal("undeclared api surface included conditional catalog")
	}
}

func TestPlanApplyAndBrownfieldPreserve(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if plan.PlanHash == "" || len(plan.Operations) == 0 {
		t.Fatalf("bad plan %+v", plan)
	}
	for _, op := range plan.Operations {
		if op.Action != "create" {
			t.Fatalf("greenfield %s action=%s", op.Path, op.Action)
		}
	}
	res, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != len(plan.Operations) {
		t.Fatalf("written=%d operations=%d", len(res.Written), len(plan.Operations))
	}
	if body, err := os.ReadFile(filepath.Join(proj, "AGENTS.md")); err != nil || !strings.Contains(string(body), "Example — Agent Operating Rules") {
		t.Fatalf("AGENTS missing/incorrect: %v", err)
	}
	again, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range again.Operations {
		if op.Action != "unchanged" {
			t.Fatalf("replan %s action=%s want unchanged", op.Path, op.Action)
		}
	}

	// Brownfield truth outside the managed block survives a template update merge.
	custom := "# Operator canon\n\nThis paragraph is brownfield truth.\n"
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"), []byte(custom), 0644); err != nil {
		t.Fatal(err)
	}
	mergePlan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	var agentsOp Operation
	for _, op := range mergePlan.Operations {
		if op.Path == "AGENTS.md" {
			agentsOp = op
		}
	}
	if agentsOp.Action != "merge" || !strings.Contains(agentsOp.Diff, "brownfield truth") {
		t.Fatalf("merge op wrong: %+v", agentsOp)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, mergePlan, 256*1024); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(proj, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "brownfield truth") || !strings.Contains(string(body), "project-os:managed AGENTS.md") {
		t.Fatal("brownfield truth or managed block missing")
	}
}

func TestApplyRefusesStaleBase(t *testing.T) {
	ctx, prov, _ := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	// Interleave one planned path through the provider itself. The writer must
	// refuse rather than overwrite bytes the operator never reviewed.
	if err := prov.Mkdir(ctx, "/r/proj/.project-os"); err != nil {
		t.Fatal(err)
	}
	if err := prov.Write(ctx, "/r/proj/.project-os/ROADMAP.md", 0, strings.NewReader("interleaving")); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); !errors.Is(err, ErrPlanStale) {
		t.Fatalf("err=%v want stale", err)
	}
}

func TestScanFindsDriftAndOverlap(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	in.Bridges = []string{"claude"}
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	// Break one master link, duplicate a catalog row, and omit evidence on a completed task.
	master := filepath.Join(proj, ".project-os", "PROJECT-OS.md")
	body, err := os.ReadFile(master)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(master, []byte(string(body)+"\n[missing](missing.md)\n"), 0644); err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(proj, ".project-os", "conventions", "env-vars-catalog.md")
	cat, err := os.ReadFile(catalog)
	if err != nil {
		t.Fatal(err)
	}
	dup := strings.Replace(string(cat), "| _none registered yet_ | — | — | Add rows as implementation introduces configuration |", "| FOO | x | y | z |\n| FOO | x | y | z |", 1)
	if err := os.WriteFile(catalog, []byte(dup), 0644); err != nil {
		t.Fatal(err)
	}
	road := filepath.Join(proj, ".project-os", "ROADMAP.md")
	rd, err := os.ReadFile(road)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(road, []byte(strings.Replace(string(rd), "- [ ] 01.01", "- [x] 01.01", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, []ScopeDeclaration{
		{ID: "a", SessionID: "s1", Paths: []string{"internal"}},
		{ID: "b", SessionID: "s2", Paths: []string{"internal/server"}},
	}, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, f := range res.Findings {
		codes[f.Code] = true
	}
	for _, want := range []string{"broken_master_link", "catalog_duplicate", "completed_without_evidence", "current_phase_stale", "scope_overlap"} {
		if !codes[want] {
			t.Fatalf("missing finding %s in %+v", want, res.Findings)
		}
	}
	if res.RepairPrompt == "" {
		t.Fatal("repair prompt absent")
	}
}
