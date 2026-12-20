package projectos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
