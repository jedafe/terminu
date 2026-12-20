package projectos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

func outsideDirForTest(t *testing.T) string {
	t.Helper()
	return t.TempDir()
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
	in.Name = "bad: \"project\"\nsecond-line"
	in.Purpose = "purpose: yes\n# not a yaml comment"
	targets, err := renderTargets(in.normalized(), docs[RigorStandard])
	if err != nil {
		t.Fatal(err)
	}
	metadataYAML := targets[".project-os/project.yaml"].content
	if !strings.Contains(metadataYAML, "name: "+strconv.Quote(in.Name)+"\n") ||
		!strings.Contains(metadataYAML, "purpose: "+strconv.Quote(in.Purpose)+"\n") {
		t.Fatalf("project metadata yaml does not quote hostile scalars:\n%s", metadataYAML)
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

type writeInterferenceProvider struct {
	files.StorageProvider
	writes     int
	hostTarget string
}

func (p *writeInterferenceProvider) Write(ctx context.Context, path string, off int64, r io.Reader) error {
	err := p.StorageProvider.Write(ctx, path, off, r)
	if err == nil {
		p.writes++
		if p.writes == 1 {
			// Simulate another process winning the shared-filesystem race after
			// one verified write but before the next planned base check.
			_ = os.MkdirAll(filepath.Dir(p.hostTarget), 0755)
			_ = os.WriteFile(p.hostTarget, []byte("racing operator edit"), 0644)
		}
	}
	return err
}

func TestPartialWriteErrorNamesVerifiedFilesWithoutOverwritingRace(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	actions := WriteActions(plan)
	if len(actions) < 2 {
		t.Fatalf("need at least two write actions, got %d", len(actions))
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].Path < actions[j].Path })
	interfering := &writeInterferenceProvider{StorageProvider: prov, hostTarget: filepath.Join(proj, actions[1].Path)}
	_, err = ApplyPlan(ctx, interfering, "/r/proj", in, plan, 256*1024)
	var partial *PartialWriteError
	if !errors.As(err, &partial) {
		t.Fatalf("err=%v want partial write error", err)
	}
	if !errors.Is(err, ErrPlanStale) {
		t.Fatalf("partial err=%v want stale cause", err)
	}
	if len(partial.Written) != 1 || partial.Written[0] != actions[0].Path {
		t.Fatalf("partial written truth=%v want first sorted action %s", partial.Written, actions[0].Path)
	}
	body, readErr := os.ReadFile(filepath.Join(proj, actions[1].Path))
	if readErr != nil || string(body) != "racing operator edit" {
		t.Fatalf("racing bytes were overwritten or missing: %v %q", readErr, body)
	}
}

func TestHostileTraversalSymlinkAndBudgetBoundaries(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()

	// Lexical escape above the declared provider root is refusal, never a
	// cleaned/clamped write somewhere the operator did not name.
	escapeInput := in
	escapeInput.RootPath = "/r/proj/../../outside"
	if _, err := BuildPlan(ctx, prov, "/r/proj/../../outside", escapeInput, nil, 256*1024); !errors.Is(err, files.ErrEscapesRoot) {
		t.Fatalf("traversal err=%v want ErrEscapesRoot", err)
	}

	// Corpus directory metadata is a closed relative path, so token rendering
	// can never become a traversal primitive either.
	badCorpus := in
	badCorpus.CorpusDir = "../canon"
	if _, err := BuildPlan(ctx, prov, "/r/proj", badCorpus, nil, 256*1024); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("bad corpus err=%v want invalid plan", err)
	}

	// A terminal symlink at a write target is object truth, not a file to
	// follow: the planner marks conflict/preserve instead of overwriting the
	// outside target.
	outsideRoot := outsideDirForTest(t)
	outside := filepath.Join(outsideRoot, "outside-target.md")
	if err := os.WriteFile(outside, []byte("outside truth"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(proj, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	agentAction := ""
	for _, op := range plan.Operations {
		if op.Path == "AGENTS.md" {
			agentAction = op.Action
		}
	}
	if agentAction != "conflict" {
		t.Fatalf("symlinked AGENTS action=%q want conflict", agentAction)
	}
	if body, err := os.ReadFile(outside); err != nil || string(body) != "outside truth" {
		t.Fatalf("outside symlink target changed: %v %q", err, body)
	}

	// An escaping symlink in a parent component is likewise refusal. The
	// provider must not resolve .project-os/PROJECT-OS.md into outside truth.
	if err := os.Symlink(outsideRoot, filepath.Join(proj, ".project-os")); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024); !errors.Is(err, files.ErrEscapesRoot) {
		t.Fatalf("escaping parent symlink err=%v want ErrEscapesRoot", err)
	}
	if err := os.Remove(filepath.Join(proj, ".project-os")); err != nil {
		t.Fatal(err)
	}

	// Scanner walks must not follow symlinked directories into outside trees.
	if err := os.Remove(filepath.Join(proj, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(outsideRoot, "scan")
	if err := os.Mkdir(outsideDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "drift.md"), []byte("Ref: outside/missing.md"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(proj, "linked-outside")); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if strings.Contains(f.Path, "linked-outside") || strings.Contains(f.Evidence, "outside/missing.md") {
			t.Fatalf("scanner followed outside symlink: %+v", f)
		}
	}

	// Budget exhaustion is explicit scan truth, not a silent partial success.
	for i := 0; i < 6; i++ {
		if err := os.WriteFile(filepath.Join(proj, fmt.Sprintf("f%d.md", i)), []byte("small"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	res, err = Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Capped {
		t.Fatalf("scan should cap at two entries: %+v", res)
	}
	foundBudget := false
	for _, f := range res.Findings {
		foundBudget = foundBudget || f.Code == "scan_budget_exceeded"
	}
	if !foundBudget {
		t.Fatalf("scan budget finding missing: %+v", res.Findings)
	}
}

func TestScanByteBudgetsAreHonest(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	big := strings.Repeat("x", 512) + "\nRef: missing-inside-oversize.md\n"
	if err := os.WriteFile(filepath.Join(proj, "aa-large.md"), []byte(big), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "zz-small.md"), []byte(strings.Repeat("z", 80)), 0644); err != nil {
		t.Fatal(err)
	}

	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 100, MaxFileBytes: 128, MaxTotalBytes: 8 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if strings.Contains(f.Evidence, "missing-inside-oversize.md") {
			t.Fatalf("oversize file was read as scan evidence instead of skipped: %+v", f)
		}
	}

	res, err = Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 100, MaxFileBytes: 1024, MaxTotalBytes: 130})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Capped {
		t.Fatalf("total-byte budget did not cap scan: %+v", res)
	}
	foundBudget := false
	for _, f := range res.Findings {
		foundBudget = foundBudget || f.Code == "scan_budget_exceeded"
	}
	if !foundBudget {
		t.Fatalf("total-byte budget finding missing: %+v", res.Findings)
	}
}

func TestDisjointScopesDoNotOverlap(t *testing.T) {
	res := ScanResult{Findings: []Finding{}}
	checkScopeOverlap([]ScopeDeclaration{
		{ID: "a", SessionID: "s1", Paths: []string{"apps/web"}},
		{ID: "b", SessionID: "s2", Paths: []string{"internal/server"}},
	}, &res)
	if len(res.Findings) != 0 {
		t.Fatalf("disjoint scopes warned: %+v", res.Findings)
	}
	// Sibling prefix-shaped names are not containment: src/api and src/apis
	// are disjoint because overlap is slash-boundary aware.
	res = ScanResult{Findings: []Finding{}}
	checkScopeOverlap([]ScopeDeclaration{
		{ID: "a", SessionID: "s1", Paths: []string{"src/api"}},
		{ID: "b", SessionID: "s2", Paths: []string{"src/apis"}},
	}, &res)
	if len(res.Findings) != 0 {
		t.Fatalf("slash-boundary siblings warned: %+v", res.Findings)
	}
}
