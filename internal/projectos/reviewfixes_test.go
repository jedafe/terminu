package projectos

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/files"
)

// §16: everything outside the managed marker pair is preserved byte-for-byte.
// The append path may insert separator newlines but never trim or rewrite
// existing bytes.
func TestMergePreservesExistingBytesExactly(t *testing.T) {
	block := managedBlock("AGENTS.md", "generated body")
	for _, tc := range []struct {
		name     string
		existing string
	}{
		{"no trailing newline", "# canon"},
		{"one trailing newline", "# canon\n"},
		{"many trailing newlines", "# canon\n\n\n"},
		{"only newlines", "\n\n"},
		{"empty", ""},
	} {
		merged, err := mergeManagedBlock([]byte(tc.existing), "AGENTS.md", block)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.existing == "" {
			if merged != block {
				t.Fatalf("%s: empty file should be exactly the block", tc.name)
			}
			continue
		}
		if !strings.HasPrefix(merged, tc.existing) {
			t.Fatalf("%s: existing bytes were rewritten\nexisting: %q\nmerged:   %q", tc.name, tc.existing, merged)
		}
		rest := strings.TrimPrefix(merged, tc.existing)
		for _, extra := range rest[:len(rest)-len(block)] {
			if extra != '\n' {
				t.Fatalf("%s: separator inserts non-newline byte %q", tc.name, extra)
			}
		}
		if !strings.HasSuffix(rest, block) {
			t.Fatalf("%s: managed block missing after append", tc.name)
		}
	}
	// Exact separator semantics: insert only what terminates the final line
	// plus one blank line; existing trailing newlines are never rewritten.
	for existing, wantSep := range map[string]string{
		"# canon":       "\n\n",
		"# canon\n":     "\n",
		"# canon\n\n":   "",
		"# canon\n\n\n": "",
	} {
		merged, err := mergeManagedBlock([]byte(existing), "AGENTS.md", block)
		if err != nil {
			t.Fatal(err)
		}
		if merged != existing+wantSep+block {
			t.Fatalf("separator for %q wrong: got %q", existing, merged)
		}
	}
}

// §16: the diff is newline-exact — a final-newline-only change renders the
// changed line pair plus the conventional marker, never a context-only hunk.
func TestUnifiedDiffFinalNewlineVisible(t *testing.T) {
	d := UnifiedDiff("x.md", []byte("same\n"), []byte("same"))
	if !strings.Contains(d, "-same\n") || !strings.Contains(d, "+same\n\\ No newline at end of file") {
		t.Fatalf("final-newline removal not visible in diff:\n%s", d)
	}
	d = UnifiedDiff("x.md", []byte("same"), []byte("same\n"))
	if !strings.Contains(d, "-same\n\\ No newline at end of file") || !strings.Contains(d, "+same\n") {
		t.Fatalf("final-newline addition not visible in diff:\n%s", d)
	}
	// Interior content diffs keep working unchanged.
	d = UnifiedDiff("x.md", []byte("alpha\nbeta\ngamma\n"), []byte("alpha\ndelta\ngamma\n"))
	if !strings.Contains(d, "-beta\n") || !strings.Contains(d, "+delta\n") {
		t.Fatalf("ordinary line diff broken:\n%s", d)
	}
	// Identical inputs produce no diff.
	if UnifiedDiff("x.md", []byte("same"), []byte("same")) != "" {
		t.Fatal("identical content produced a diff")
	}
}

// §16: substitution is single-pass — operator metadata containing a literal
// token spelling is preserved verbatim, never recursively expanded.
func TestTemplateSubstitutionNeverReparsesOperatorInput(t *testing.T) {
	in := testInput()
	in.Name = "literal {{rigor}} token"
	out := renderTemplate("name is {{project_name}} at {{stage}}", in.normalized(), "")
	if !strings.Contains(out, "literal {{rigor}} token") {
		t.Fatalf("operator token spelling was reparsed: %q", out)
	}
	if strings.Contains(out, "{{project_name}}") || strings.Contains(out, "{{stage}}") {
		t.Fatalf("template tokens left unsubstituted: %q", out)
	}
}

// §16: unreadable truth is unknown, never absence. An unlistable root yields
// scan_unreadable and suppresses every dependent absence finding.
func TestScanUnreadableRootIsUnknownNotAbsence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based unreadability does not constrain root")
	}
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(proj, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(proj, 0755) })
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, f := range res.Findings {
		codes[f.Code] = true
	}
	if !codes["scan_unreadable"] {
		t.Fatalf("scan_unreadable missing in %+v", res.Findings)
	}
	for _, positiveAbsence := range []string{"corpus_dir_missing", "entrypoint_missing", "master_index_missing", "current_phase_missing", "bridge_drift"} {
		if codes[positiveAbsence] {
			t.Fatalf("false positive-absence finding %s on unreadable root: %+v", positiveAbsence, res.Findings)
		}
	}
}

// An unlistable corpus directory suppresses the absence findings underneath
// it while the rest of the scan keeps honest positive truth.
func TestScanUnreadableCorpusDirSuppressesNestedAbsence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based unreadability does not constrain root")
	}
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(proj, ".project-os"), 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(proj, ".project-os"), 0755) })
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, f := range res.Findings {
		codes[f.Code] = true
	}
	if !codes["scan_unreadable"] {
		t.Fatalf("scan_unreadable missing in %+v", res.Findings)
	}
	if codes["master_index_missing"] || codes["current_phase_missing"] {
		t.Fatalf("absence findings inside unreadable corpus dir: %+v", res.Findings)
	}
}

// §16: absolute URIs are outside relative-file markdown checking — a leading
// slash is never rewritten into a project-relative spelling.
func TestScanIgnoresAbsoluteMarkdownLinks(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	master := filepath.Join(proj, ".project-os", "PROJECT-OS.md")
	body, err := os.ReadFile(master)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(master, []byte(string(body)+"\n[absolute](/not-a-project-link)\n"), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if f.Code == "broken_master_link" {
			t.Fatalf("absolute URI treated as project-relative: %+v", f)
		}
	}
}

// §16: Ref: checking accepts project-relative and corpus-relative spellings.
func TestScanRefResolutionSpellings(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	sections := filepath.Join(proj, ".project-os", "sections")
	if err := os.MkdirAll(sections, 0755); err != nil {
		t.Fatal(err)
	}
	doc := "# orientation\n\nRef: conventions/work-protocol.md\nRef: .project-os/conventions/env-vars-catalog.md\n"
	if err := os.WriteFile(filepath.Join(sections, "01-foundation.md"), []byte(doc), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if f.Code == "broken_reference" && strings.Contains(f.Evidence, "work-protocol") {
			t.Fatalf("corpus-relative ref false positive: %+v", f)
		}
		if f.Code == "broken_reference" && strings.Contains(f.Evidence, "env-vars-catalog") {
			t.Fatalf("project-relative ref false positive: %+v", f)
		}
	}
	// A genuinely missing ref still fires, spelled with both candidates.
	bad := "# orientation\n\nRef: conventions/does-not-exist.md\n"
	if err := os.WriteFile(filepath.Join(sections, "01-foundation.md"), []byte(bad), 0644); err != nil {
		t.Fatal(err)
	}
	res, err = Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Findings {
		if f.Code == "broken_reference" && strings.Contains(f.Evidence, "does-not-exist") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing ref did not fire: %+v", res.Findings)
	}
}

// §16: an empty bridge cannot point at canonical input — it is drift exactly
// like a content-diverged one.
func TestScanEmptyBridgeIsDrift(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(proj, "CLAUDE.md"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Findings {
		if f.Code == "bridge_drift" {
			found = true
		}
	}
	if !found {
		t.Fatalf("empty bridge produced no drift finding: %+v", res.Findings)
	}
}

// Prose metadata lines use the plain scalar; YAML quoting stays inside the
// machine-readable metadata document.
func TestRigorProseIsNotYamlQuoted(t *testing.T) {
	docs, err := Profiles()
	if err != nil {
		t.Fatal(err)
	}
	targets, err := renderTargets(testInput().normalized(), docs[RigorStandard])
	if err != nil {
		t.Fatal(err)
	}
	agents := targets["AGENTS.md"].content
	if !strings.Contains(agents, "- Corpus rigor: standard\n") {
		t.Fatalf("prose rigor missing or yaml-quoted in AGENTS.md")
	}
	if strings.Contains(agents, `Corpus rigor: "standard"`) {
		t.Fatalf("prose rigor is yaml-quoted")
	}
	yaml := targets[".project-os/project.yaml"].content
	if !strings.Contains(yaml, `rigor: "standard"`) {
		t.Fatalf("machine metadata lost yaml quoting")
	}
}

// §16: when the root cannot be enumerated, inspection carries
// enumeration_error — the secret-file count is partial truth, never
// implied-zero.
func TestInspectEnumerationErrorIsHonest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based unreadability does not constrain root")
	}
	ctx, prov, proj := localFixture(t)
	if err := os.WriteFile(filepath.Join(proj, ".env"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	// Baseline: readable root counts the secret-shaped file.
	before := Inspect(ctx, prov, "/r/proj", false, nil)
	if before.SecretFileCount != 1 || before.EnumerationError != "" {
		t.Fatalf("baseline inspection wrong: %+v", before)
	}
	if err := os.Chmod(proj, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(proj, 0755) })
	out := Inspect(ctx, prov, "/r/proj", false, nil)
	if out.EnumerationError == "" {
		t.Fatalf("unreadable root must carry enumeration_error: %+v", out)
	}
	if out.SecretFileCount != 0 {
		t.Fatalf("partial count must not fabricate truth: %+v", out)
	}
}

// Generated canon must scan clean: templates never ship links or references
// the deterministic scanner flags on a fresh bootstrap.
func TestFreshCorpusScansClean(t *testing.T) {
	for _, rigor := range []string{RigorLite, RigorStandard, RigorDeep} {
		t.Run(rigor, func(t *testing.T) {
			ctx, prov, _ := localFixture(t)
			in := testInput()
			in.Rigor = rigor
			plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
				t.Fatal(err)
			}
			res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range res.Findings {
				t.Errorf("fresh-scan finding: %s %s %s — %s", f.Severity, f.Code, f.Path, f.Evidence)
			}
		})
	}
}

// §16: cancellation is never partial truth — a scan whose context dies
// mid-walk terminates as an error rather than fabricating absence findings
// for directories the walk never reached.
func TestScanCancellationNeverPartialTruth(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proj, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cp := &cancelAfterList{StorageProvider: prov, cancel: cancel}
	res, err := Scan(cctx, cp, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err == nil {
		t.Fatalf("canceled scan must fail loudly, got done with %+v", res.Findings)
	}
	if len(res.Findings) != 0 {
		t.Fatalf("canceled scan must carry no findings: %+v", res.Findings)
	}
}

type cancelAfterList struct {
	files.StorageProvider
	cancel context.CancelFunc
	lists  int64
}

func (p *cancelAfterList) List(ctx context.Context, path string) ([]files.FileEntry, error) {
	out, err := p.StorageProvider.List(ctx, path)
	p.lists++
	if p.lists == 1 {
		p.cancel()
	}
	return out, err
}

// §16: content the scanner never read is unknown, never empty — an oversized
// or non-UTF-8 bridge is undetermined rather than drifted, and corpus-relevant
// unknowns carry scan_unreadable with the cause.
func TestScanUnreadContentIsUnknownNotEmpty(t *testing.T) {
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
	limits := ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024}

	// Oversized bridge: no drift, but scan_unreadable with the budget cause.
	big := append([]byte("points at AGENTS.md\n"), make([]byte, 300*1024)...)
	if err := os.WriteFile(filepath.Join(proj, "CLAUDE.md"), big, 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, limits)
	if err != nil {
		t.Fatal(err)
	}
	var drift, unknownRead bool
	for _, f := range res.Findings {
		if f.Code == "bridge_drift" {
			drift = true
		}
		if f.Code == "scan_unreadable" && f.Path == "CLAUDE.md" {
			unknownRead = true
			if !strings.Contains(f.Evidence, "byte budget") {
				t.Fatalf("unknown evidence lacks cause: %q", f.Evidence)
			}
		}
	}
	if drift {
		t.Fatal("oversized bridge falsely reported as drift")
	}
	if !unknownRead {
		t.Fatalf("oversized bridge missing scan_unreadable: %+v", res.Findings)
	}

	// Non-UTF-8 bridge: same undetermined shape.
	if err := os.WriteFile(filepath.Join(proj, "CLAUDE.md"), []byte{'A', 'G', 'E', 'N', 'T', 'S', '.', 'm', 'd', 0xff, 0xfe}, 0644); err != nil {
		t.Fatal(err)
	}
	res, err = Scan(ctx, prov, "/r/proj", in, nil, limits)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if f.Code == "bridge_drift" {
			t.Fatal("non-UTF-8 bridge falsely reported as drift")
		}
	}

	// Non-corpus oversized files stay silent — no lockfile noise.
	if err := os.WriteFile(filepath.Join(proj, "big-lock.json"), big, 0644); err != nil {
		t.Fatal(err)
	}
	res, err = Scan(ctx, prov, "/r/proj", in, nil, limits)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if f.Code == "scan_unreadable" && f.Path == "big-lock.json" {
			t.Fatal("non-corpus oversized file emitted scan noise")
		}
	}
}

// §16: entrypoint byte oversize is listing truth — it fires even when the
// file is far beyond the scan's content budget.
func TestScanEntrypointOversizeFromListingTruth(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	big := append([]byte("# huge\n"), make([]byte, 300*1024)...)
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"), big, 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Findings {
		if f.Code == "entrypoint_oversize" {
			found = true
		}
	}
	if !found {
		t.Fatalf("oversized entrypoint escaped the oversize finding: %+v", res.Findings)
	}
}

// Git-convention hunk headers: an empty side reports line 0, never line 1.
func TestUnifiedDiffEmptySideLineZero(t *testing.T) {
	d := UnifiedDiff("new.md", nil, []byte("alpha\n"))
	if !strings.Contains(d, "@@ -0,0 +1,1 @@") {
		t.Fatalf("create hunk header wrong:\n%s", d)
	}
}

// §16: managed markers are reserved — metadata carrying the end-marker bytes
// must fail planning loudly rather than silently freezing the managed region
// across every later merge.
func TestReservedMarkerInMetadataFailsLoudly(t *testing.T) {
	ctx, prov, _ := localFixture(t)
	in := testInput()
	in.Name = "evil\n<!-- /project-os:managed -->\ninjected"
	if _, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024); err == nil {
		t.Fatal("end-marker metadata must fail planning")
	} else if !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("error must name the reserved-marker cause: %v", err)
	}
	in2 := testInput()
	in2.Purpose = "documents <!-- project-os:managed AGENTS.md --> inline"
	if _, err := BuildPlan(ctx, prov, "/r/proj", in2, nil, 256*1024); err == nil {
		t.Fatal("start-marker-shaped metadata must fail planning")
	}
	// Benign metadata mentioning managed blocks without the exact marker
	// bytes keeps planning.
	in3 := testInput()
	in3.Purpose = "uses project-os managed blocks for canon"
	if _, err := BuildPlan(ctx, prov, "/r/proj", in3, nil, 256*1024); err != nil {
		t.Fatalf("benign metadata must plan: %v", err)
	}
}

// §16: unique rendered paths — two entries rendering to the same target
// fail planning loudly rather than silently overwriting one artifact.
func TestRenderedPathCollisionFailsLoudly(t *testing.T) {
	docs, err := Profiles()
	if err != nil {
		t.Fatal(err)
	}
	doc := docs[RigorLite]
	doc.Files = append(doc.Files, TemplateFile{
		Path:    "{{corpus_dir}}/ROADMAP.md",
		Content: "collision content",
		Merge:   MergeManagedBlock,
	})
	if _, err := renderTargets(testInput().normalized(), doc); err == nil {
		t.Fatal("rendered collision must fail loudly")
	} else if !strings.Contains(err.Error(), "collision") {
		t.Fatalf("error must name the collision: %v", err)
	}
	// A bridge colliding with a corpus file is the same failure class.
	doc2 := docs[RigorLite]
	doc2.Files = append(doc2.Files, TemplateFile{
		Path:    "CLAUDE.md",
		Content: "file content",
		Merge:   MergeManagedBlock,
	})
	in := testInput()
	in.Bridges = []string{"claude"}
	if _, err := renderTargets(in.normalized(), doc2); err == nil {
		t.Fatal("file/bridge collision must fail loudly")
	}
}

// The embedded profiles themselves render collision-free across the rigors
// and across unusual but valid corpus directories.
func TestEmbeddedProfilesCollisionFree(t *testing.T) {
	docs, err := Profiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, rigor := range []string{RigorLite, RigorStandard, RigorDeep} {
		for _, corpusDir := range []string{".project-os", ".teos", ".ai", ".x"} {
			in := testInput()
			in.Rigor = rigor
			in.CorpusDir = corpusDir
			in.Bridges = []string{"claude", "devin", "cursor", "opencode"}
			if _, err := renderTargets(in.normalized(), docs[rigor]); err != nil {
				t.Errorf("%s corpus %s: %v", rigor, corpusDir, err)
			}
		}
	}
}
