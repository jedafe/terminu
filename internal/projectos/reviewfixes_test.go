package projectos

import (
	"bytes"
	"context"
	"fmt"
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

// TestScanInvalidUTF8ConsumesAggregateByteBudget — bytes the provider
// actually read must charge the aggregate scan budget even when the
// content proves unusable. Before the fix only valid UTF-8 non-truncated
// content was charged: binary-heavy trees read up to
// MaxFiles × MaxFileBytes while the scan reported a near-empty byte
// count, making the configured aggregate budget a lie (§16: max total
// bytes bounds aggregate scan reads).
func TestScanInvalidUTF8ConsumesAggregateByteBudget(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	// Invalid UTF-8 bytes inside .md text candidates — each well under
	// the per-file cap, so every one is genuinely read and rejected.
	blob := append([]byte("binary "), 0xff, 0xfe, 0x00)
	blob = append(blob, bytes.Repeat([]byte{0xff}, 200)...)
	for _, name := range []string{"aa-one.md", "ab-two.md", "ac-three.md"} {
		if err := os.WriteFile(filepath.Join(proj, name), blob, 0644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 100, MaxFileBytes: 1024, MaxTotalBytes: 300})
	if err != nil {
		t.Fatal(err)
	}
	if res.ByteCount == 0 {
		t.Fatalf("invalid UTF-8 reads consumed real provider bytes but charged nothing — the budget-evasion shape: %+v", res)
	}
	if !res.Capped {
		t.Fatalf("aggregate budget must cap once consumed bytes are honestly charged: %+v", res)
	}
	foundBudget := false
	for _, f := range res.Findings {
		foundBudget = foundBudget || f.Code == "scan_budget_exceeded"
	}
	if !foundBudget {
		t.Fatalf("budget finding must surface the cap: %+v", res.Findings)
	}
}

// TestScanMixedValidityByteAccounting — a tree mixing valid content and
// binary files charges both shapes, and valid files read inside budget
// still produce their normal scan truth. Charging must never be a
// usability verdict: it is a read-cost ledger.
func TestScanMixedValidityByteAccounting(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	valid := []byte("# real markdown content\n")
	if err := os.WriteFile(filepath.Join(proj, "aa-valid.md"), valid, 0644); err != nil {
		t.Fatal(err)
	}
	binary := append([]byte("bin"), 0xff, 0xfe)
	binary = append(binary, bytes.Repeat([]byte{0xfe}, 100)...)
	if err := os.WriteFile(filepath.Join(proj, "zz-binary.md"), binary, 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 100, MaxFileBytes: 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	wantMin := int64(len(valid) + len(binary))
	if res.ByteCount < wantMin {
		t.Fatalf("byte count %d below the bytes provably read (%d) — read cost is escaping the ledger", res.ByteCount, wantMin)
	}
	if res.Capped {
		t.Fatalf("small tree inside an honest budget must not cap: %+v", res)
	}
}

// TestCompletedTaskEvidenceIsNotAnActiveReference — the scanner must
// read the structured active-task declaration, not every task-token
// mention in current-phase.md. The generated template itself instructs
// the operator to record verification evidence there when a task closes,
// and honest evidence mentions the completed token. Treating that
// mention as an active reference cried wolf on the mandated workflow.
func TestCompletedTaskEvidenceIsNotAnActiveReference(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	// Complete 01.01 on the roadmap with evidence, advance the declared
	// active task to 01.02, and record completion evidence that honestly
	// mentions the closed token — the exact workflow the template asks for.
	road := filepath.Join(proj, ".project-os", "ROADMAP.md")
	rd, err := os.ReadFile(road)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(road, []byte(strings.Replace(string(rd), "- [ ] 01.01", "- [x] 01.01 — evidence: commit abc123", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	cur := filepath.Join(proj, ".project-os", "context", "current-phase.md")
	curBody := "# Current Phase\n\n" +
		"**Active phase:** 01 — foundation\n" +
		"**Active task:** 01.02\n" +
		"**Last verified update:** 01.01 closed with evidence commit abc123; scan output verified clean.\n\n" +
		"## Notes\n\nThe 01.01 rollout also informed the conventions catalog.\n"
	if err := os.WriteFile(cur, []byte(curBody), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if f.Code == "current_phase_stale" {
			t.Fatalf("completion evidence misread as an active reference — the cry-wolf shape: %+v", f)
		}
	}
}

// TestCompletedTaskDeclaredActiveIsStale — the true-positive half must
// survive the precision fix: a completed task still named in the active
// declaration is exactly the stale state the finding exists for.
func TestCompletedTaskDeclaredActiveIsStale(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	in := testInput()
	plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
		t.Fatal(err)
	}
	// The template's declared active task is 01.01 — complete it on the
	// roadmap without advancing the tracker: genuinely stale state.
	road := filepath.Join(proj, ".project-os", "ROADMAP.md")
	rd, err := os.ReadFile(road)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(road, []byte(strings.Replace(string(rd), "- [ ] 01.01", "- [x] 01.01 — evidence: verified", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Findings {
		if f.Code == "current_phase_stale" {
			found = true
		}
	}
	if !found {
		t.Fatalf("completed task still declared active must flag stale: %+v", res.Findings)
	}
}

// TestCorpusDirRejectsVCSControlDirs — version-control metadata
// directories are never corpus homes: canon inside them is invisible to
// the agents it exists for and interleaves with the VCS's own namespace.
// Validation must reject the whole closed set while leaving ordinary
// hidden segments — including tool config dirs an operator may
// deliberately bridge into — available.
func TestCorpusDirRejectsVCSControlDirs(t *testing.T) {
	for _, dir := range []string{".git", ".hg", ".svn", ".jj", ".bzr"} {
		if err := ValidateCorpusDir(dir); err == nil {
			t.Fatalf("corpus_dir %s accepted — managed canon would interleave with VCS metadata", dir)
		}
	}
	for _, dir := range []string{".project-os", ".devin", ".cursor", ".canon"} {
		if err := ValidateCorpusDir(dir); err != nil {
			t.Fatalf("legitimate corpus_dir %s rejected: %v", dir, err)
		}
	}
	// The pre-existing contract shapes still hold alongside the hardening.
	for _, bad := range []string{"", ".", "..", "visible", ".a/b", ".a\\b"} {
		if err := ValidateCorpusDir(bad); err == nil {
			t.Fatalf("invalid corpus_dir %q accepted", bad)
		}
	}
}

// TestTruncatedListingNeverFabricatesAbsenceTruth — a directory whose
// listing hits the provider enumeration soft cap is INCOMPLETELY
// enumerated: entries beyond the cap were never observed, so absence
// inside it is unknowable exactly as if the listing had failed. Before
// the fix the scan consumed the truncated page as if complete, and with
// an operator-raised scan budget (no capped-scan suppression to hide
// behind) reported fabricated *_missing findings for files that exist in
// the invisible tail. The honest shape: suppression plus a loud
// scan_listing_truncated finding naming the degraded directory.
func TestTruncatedListingNeverFabricatesAbsenceTruth(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	corpus := filepath.Join(proj, ".project-os")
	if err := os.MkdirAll(corpus, 0755); err != nil {
		t.Fatal(err)
	}
	// PROJECT-OS.md is deliberately absent. Whether it would sort into the
	// consumed page is filesystem-order happenstance — the honest behavior
	// must not depend on it: absence inside a truncated directory is
	// unknown either way.
	for i := 0; i < files.ListSoftCap+5; i++ {
		if err := os.WriteFile(filepath.Join(corpus, fmt.Sprintf("A%05d.bin", i)), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	in := testInput()
	in.Rigor = RigorStandard
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{
		MaxFiles: int64(files.ListSoftCap) + 2000, MaxFileBytes: 4096, MaxTotalBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Capped {
		t.Fatalf("scan must complete in this shape — the regression needs a non-capped scan")
	}
	var truncFound bool
	for _, f := range res.Findings {
		if f.Code == "master_index_missing" {
			t.Fatalf("absence fabricated from incomplete enumeration: %+v", f)
		}
		if f.Code == "scan_listing_truncated" {
			truncFound = true
			if f.Path != ".project-os" {
				t.Fatalf("truncation finding must name the degraded directory, got %q", f.Path)
			}
		}
	}
	if !truncFound {
		t.Fatalf("scan_listing_truncated must surface the degraded enumeration honestly: %+v", res.Findings)
	}
}

// TestUntruncatedListingKeepsAbsenceTruth — the complement: below the cap,
// absence findings fire exactly as before. The suppression must never
// overreach into complete enumerations.
func TestUntruncatedListingKeepsAbsenceTruth(t *testing.T) {
	ctx, prov, proj := localFixture(t)
	if err := os.MkdirAll(filepath.Join(proj, ".project-os"), 0755); err != nil {
		t.Fatal(err)
	}
	in := testInput()
	in.Rigor = RigorStandard
	res, err := Scan(ctx, prov, "/r/proj", in, nil, ScanLimits{
		MaxFiles: 2000, MaxFileBytes: 4096, MaxTotalBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	var missing, trunc bool
	for _, f := range res.Findings {
		if f.Code == "master_index_missing" {
			missing = true
		}
		if f.Code == "scan_listing_truncated" {
			trunc = true
		}
	}
	if !missing {
		t.Fatal("complete enumeration must keep honest absence truth")
	}
	if trunc {
		t.Fatal("untruncated listing must never cry truncation")
	}
}

// TestCorpusSkipCollisionTruth — corpus dirs colliding with the scan's
// generated-output skip list are a fabrication class the system closes at
// two independent layers. Validation rejects the known hidden members
// (.turbo/.next) so new projects can never carry them, and every surface —
// plan, scan, write — fails loudly for a hypothetical legacy project rather
// than fabricating findings. Independently, the walk itself never skips the
// declared corpus root: scan truth is structurally immune even if the
// validation set and the skip list ever diverge in the future, because
// absence truth must not depend on two registries staying in sync.
func TestCorpusSkipCollisionTruth(t *testing.T) {
	limits := ScanLimits{MaxFiles: 2000, MaxFileBytes: 4096, MaxTotalBytes: 1 << 20}

	t.Run("rejected inputs fail loudly end to end", func(t *testing.T) {
		ctx, prov, proj := localFixture(t)
		if err := os.MkdirAll(filepath.Join(proj, ".turbo"), 0755); err != nil {
			t.Fatal(err)
		}
		in := testInput()
		in.Rigor = RigorStandard
		in.CorpusDir = ".turbo"
		if _, err := Scan(ctx, prov, "/r/proj", in, nil, limits); err == nil {
			t.Fatal("scan of a validation-rejected corpus dir must fail loudly, never scan blind")
		}
	})

	t.Run("walk never skips the declared corpus root", func(t *testing.T) {
		ctx, prov, proj := localFixture(t)
		corpus := filepath.Join(proj, ".turbo")
		if err := os.MkdirAll(corpus, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corpus, "PROJECT-OS.md"), []byte("# master\n"), 0644); err != nil {
			t.Fatal(err)
		}
		// White-box: construct the walk directly, bypassing input
		// validation — the immunity must live in the walk itself so truth
		// survives any future divergence of the validation and skip sets.
		st := &scanState{
			prov: prov, root: "/r/proj", limits: limits, corpusDir: ".turbo",
			artifacts:      map[string]scanArtifact{},
			unlisted:       map[string]bool{},
			unreadable:     map[string]bool{},
			contentUnknown: map[string]string{},
			truncatedList:  map[string]bool{},
		}
		st.walk(ctx, "")
		if _, ok := artifact(st, ".turbo/PROJECT-OS.md"); !ok {
			t.Fatal("corpus root named like generated output must still be descended")
		}
	})

	t.Run("nested same-named directories still skip", func(t *testing.T) {
		ctx, prov, proj := localFixture(t)
		nested := filepath.Join(proj, ".turbo", "node_modules")
		if err := os.MkdirAll(nested, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nested, "junk.md"), []byte("x\n"), 0644); err != nil {
			t.Fatal(err)
		}
		st := &scanState{
			prov: prov, root: "/r/proj", limits: limits, corpusDir: ".turbo",
			artifacts:      map[string]scanArtifact{},
			unlisted:       map[string]bool{},
			unreadable:     map[string]bool{},
			contentUnknown: map[string]string{},
			truncatedList:  map[string]bool{},
		}
		st.walk(ctx, "")
		if _, ok := artifact(st, ".turbo/node_modules/junk.md"); ok {
			t.Fatal("skip-listed directories inside the corpus must still skip — the exception is exactly the corpus root")
		}
		if _, ok := artifact(st, ".turbo/node_modules"); !ok {
			t.Fatal("the skipped directory itself is still presence truth")
		}
	})
}

// TestCorpusDirRejectsGeneratedOutputDirs — toolchain-owned output and
// cache namespaces are wiped or rewritten by routine builds and correctly
// treated as disposable by every consumer. Canon inside them is
// data-loss-by-design wearing a valid configuration; validation rejects
// the closed set while tool config dirs remain deliberate bridging homes.
func TestCorpusDirRejectsGeneratedOutputDirs(t *testing.T) {
	for _, dir := range []string{".next", ".turbo"} {
		if err := ValidateCorpusDir(dir); err == nil {
			t.Fatalf("corpus_dir %s accepted — toolchain operations would destroy the canon", dir)
		}
	}
	for _, dir := range []string{".project-os", ".devin", ".canon"} {
		if err := ValidateCorpusDir(dir); err != nil {
			t.Fatalf("legitimate corpus_dir %s rejected: %v", dir, err)
		}
	}
}

// TestUnobservedRegionsNeverFabricateBrokenLinks — enumeration truth must
// hold for every region the walk never observes, not only failed or
// truncated listings. Generated-output directories are deliberately
// skipped and symlinks deliberately unfollowed, so targets through them
// are outside the observation window: a link into either may resolve fine
// and reporting it broken fabricates truth. At the same time genuinely
// certain absence must still report — suppression must never swallow true
// findings, or the scanner trades fabrication for blindness.
func TestUnobservedRegionsNeverFabricateBrokenLinks(t *testing.T) {
	limits := ScanLimits{MaxFiles: 2000, MaxFileBytes: 256 * 1024, MaxTotalBytes: 8 * 1024 * 1024}

	build := func(t *testing.T, mutate func(proj string)) ScanResult {
		ctx, prov, proj := localFixture(t)
		in := testInput()
		plan, err := BuildPlan(ctx, prov, "/r/proj", in, nil, 256*1024)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ApplyPlan(ctx, prov, "/r/proj", in, plan, 256*1024); err != nil {
			t.Fatal(err)
		}
		mutate(proj)
		res, err := Scan(ctx, prov, "/r/proj", in, nil, limits)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	linkInto := func(proj, target string) {
		master := filepath.Join(proj, ".project-os", "PROJECT-OS.md")
		body, err := os.ReadFile(master)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(master, []byte(string(body)+"\n[x]("+target+")\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	brokenLinks := func(res ScanResult) []string {
		var out []string
		for _, f := range res.Findings {
			if f.Code == "broken_master_link" {
				out = append(out, f.Evidence)
			}
		}
		return out
	}

	t.Run("link into a skipped directory is undetermined", func(t *testing.T) {
		res := build(t, func(proj string) {
			nm := filepath.Join(proj, "node_modules")
			if err := os.MkdirAll(nm, 0755); err != nil {
				t.Fatal(err)
			}
			// The target EXISTS — proof positive the finding would be a
			// fabrication rather than a mere unverifiable claim.
			if err := os.WriteFile(filepath.Join(nm, "real.md"), []byte("x\n"), 0644); err != nil {
				t.Fatal(err)
			}
			linkInto(proj, "../node_modules/real.md")
		})
		for _, ev := range brokenLinks(res) {
			if strings.Contains(ev, "node_modules") {
				t.Fatalf("fabricated broken link for an existing file inside a skipped directory: %s", ev)
			}
		}
	})

	t.Run("link through a symlinked directory is undetermined", func(t *testing.T) {
		res := build(t, func(proj string) {
			real := filepath.Join(proj, "realdir")
			if err := os.MkdirAll(real, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(real, "real.md"), []byte("x\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("realdir", filepath.Join(proj, "linkdir")); err != nil {
				t.Fatal(err)
			}
			linkInto(proj, "../linkdir/real.md")
		})
		for _, ev := range brokenLinks(res) {
			if strings.Contains(ev, "linkdir") {
				t.Fatalf("fabricated broken link through a symlink the scan never follows: %s", ev)
			}
		}
	})

	t.Run("certain absence in an enumerated tree still reports", func(t *testing.T) {
		res := build(t, func(proj string) {
			linkInto(proj, "../definitely-absent-target.md")
		})
		found := false
		for _, ev := range brokenLinks(res) {
			if strings.Contains(ev, "definitely-absent-target") {
				found = true
			}
		}
		if !found {
			t.Fatal("true broken link in a fully enumerated tree must still report")
		}
	})

	t.Run("target through a regular file is certainly absent", func(t *testing.T) {
		res := build(t, func(proj string) {
			linkInto(proj, "../AGENTS.md/impossible-child.md")
		})
		found := false
		for _, ev := range brokenLinks(res) {
			if strings.Contains(ev, "impossible-child") {
				found = true
			}
		}
		if !found {
			t.Fatal("nothing can exist inside a regular file — absence is certain and must report")
		}
	})
}

// TestSkipListHiddenNamesStayValidationSynced — the corpus validation
// sets and the scan skip list describe the same tool-owned namespaces
// from two sides. Validation rejects what scanning would skip, and the
// scan exception covers divergence — but divergence itself is a design
// smell: a hidden skip-list name an operator could still declare as a
// corpus home invites exactly the confusion both layers exist to
// prevent. This invariant test makes the coupling mechanical instead of
// a comment-born human discipline: every hidden member of the scan skip
// list must be validation-rejected, either as version control or as
// generated output.
func TestSkipListHiddenNamesStayValidationSynced(t *testing.T) {
	for name := range skipScanDirs {
		if !strings.HasPrefix(name, ".") {
			continue
		}
		if !vcsControlDirs[name] && !generatedOutputDirs[name] {
			t.Fatalf("hidden skip-list directory %s is not validation-rejected — operators can still declare a corpus the scanner is biased against", name)
		}
	}
}
