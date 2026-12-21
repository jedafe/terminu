package projectos

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jedafe/terminu/internal/files"
)

type ScopeDeclaration struct {
	ID        string   `json:"id"`
	SessionID string   `json:"session_id"`
	TaskRef   string   `json:"task_ref"`
	Paths     []string `json:"paths"`
}

type scanArtifact struct {
	kind    string
	content string
	modTime time.Time
	size    int64
}

var skipScanDirs = set(".git", "node_modules", "vendor", "dist", "build", "target", "coverage", ".next", ".turbo")

// Scan is a deterministic bounded repository-health observation. It does not
// execute code, follow symlinks, call an LLM, infer prose intent, or mutate
// repository files.
func Scan(ctx context.Context, prov files.StorageProvider, rootPath string, raw Input, scopes []ScopeDeclaration, limits ScanLimits) (ScanResult, error) {
	in := raw.normalized()
	if err := ValidateMetadata(in); err != nil {
		return ScanResult{}, err
	}
	if limits.MaxFiles <= 0 || limits.MaxFileBytes <= 0 || limits.MaxTotalBytes <= 0 {
		return ScanResult{}, fmt.Errorf("scan limits must be positive")
	}
	rootMeta, err := prov.Stat(ctx, rootPath)
	if err != nil {
		return ScanResult{}, err
	}
	if rootMeta.Kind != files.KindDir {
		return ScanResult{}, fmt.Errorf("project root is not a directory")
	}
	st := &scanState{
		prov: prov, root: rootPath, limits: limits, corpusDir: in.CorpusDir,
		artifacts:      map[string]scanArtifact{},
		unlisted:       map[string]bool{},
		unreadable:     map[string]bool{},
		contentUnknown: map[string]string{},
		truncatedList:  map[string]bool{},
	}
	st.walk(ctx, "")
	// Cancellation is never partial truth: a walk cut short leaves
	// directories unvisited without any failure marker, so absence findings
	// computed from it would be fabricated. The scan terminates as an error
	// rather than persisting a false done row.
	if err := ctx.Err(); err != nil {
		return ScanResult{}, fmt.Errorf("scan canceled before the walk completed: %w", err)
	}
	res := ScanResult{FileCount: st.files, ByteCount: st.bytes, Capped: st.capped, Findings: []Finding{}}
	emitUnreadableFindings(in, st, &res)
	if st.capped {
		res.Findings = append(res.Findings, Finding{
			Code: "scan_budget_exceeded", Severity: "info", Path: "",
			Message:  "scan stopped at a configured file or byte budget",
			Evidence: fmt.Sprintf("%d entries and %d bytes consumed", st.files, st.bytes),
			Repair:   "narrow generated/vendor output, raise the catalogued budget deliberately, or accept incomplete scan truth",
		})
	}
	checkCorpusShape(in, st, &res)
	checkEntrypoint(st, &res)
	checkMarkdownAndRefs(in, st, &res)
	checkCatalogDuplicates(in, st, &res)
	checkBridges(in, st, &res)
	checkCurrentPhase(in, st, &res)
	checkScopeOverlap(scopes, &res)
	sortFindings(res.Findings)
	res.RepairPrompt = repairPrompt(in, res.Findings)
	return res, nil
}

type scanState struct {
	prov      files.StorageProvider
	root      string
	limits    ScanLimits
	artifacts map[string]scanArtifact
	files     int64
	bytes     int64
	capped    bool
	// unlisted records relative directories ("" is the root) whose listing
	// failed; unreadable records files whose bytes could not be read.
	// contentUnknown records text candidates never read within the scan's
	// budgets or textness rules — never readable-as-empty. All three make
	// dependent truth unknown, never positive absence or emptiness.
	unlisted       map[string]bool
	unreadable     map[string]bool
	contentUnknown map[string]string
	// corpusDir is the declared corpus root, immune to the generated-output
	// skip list: canon must always be descended or absence truth inside it
	// would fabricate. truncatedList records directories whose provider
	// listing was cut at the enumeration soft cap. Unlike unlisted the
	// listing succeeded — the consumed entries are real presence truth —
	// but entries beyond the cap were never observed, so absence inside is
	// exactly as unknowable as if the listing had failed.
	corpusDir     string
	truncatedList map[string]bool
}

func (s *scanState) consumeEntry() bool {
	if s.capped {
		return false
	}
	if s.files+1 > s.limits.MaxFiles {
		s.capped = true
		return false
	}
	s.files++
	return true
}

func (s *scanState) walk(ctx context.Context, relDir string) {
	if s.capped || ctx.Err() != nil {
		return
	}
	fullDir := joinInstance(s.root, relDir)
	entries, err := s.prov.List(ctx, fullDir)
	if err != nil {
		s.unlisted[relDir] = true
		return
	}
	if len(entries) > files.ListSoftCap {
		// The provider contract returns at most cap+1 entries — the
		// plus-one is truncation evidence, never a complete enumeration.
		// Entries beyond the cap were never observed: presence truth for
		// what was consumed stands, but absence inside this directory is
		// unknowable exactly as if the listing had failed, and the scan
		// must say so rather than fabricate it.
		s.truncatedList[relDir] = true
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	for _, ent := range entries {
		if s.capped || ctx.Err() != nil {
			return
		}
		rel := ent.Name
		if relDir != "" {
			rel = relDir + "/" + ent.Name
		}
		if !s.consumeEntry() {
			return
		}
		s.artifacts[rel] = scanArtifact{kind: ent.Kind, modTime: ent.ModTime, size: ent.Size}
		if ent.Kind == files.KindDir {
			if skipScanDirs[ent.Name] && rel != s.corpusDir {
				continue
			}
			s.walk(ctx, rel)
			continue
		}
		if ent.Kind != files.KindFile || !textCandidate(rel) {
			continue
		}
		if ent.Size > s.limits.MaxFileBytes {
			s.contentUnknown[rel] = "exceeds the per-file scan byte budget"
			continue
		}
		remaining := s.limits.MaxTotalBytes - s.bytes
		if remaining <= 0 {
			s.capped = true
			return
		}
		allow := min64(s.limits.MaxFileBytes, remaining)
		if ent.Size > allow {
			s.contentUnknown[rel] = "exceeds the remaining aggregate scan byte budget"
			s.capped = true
			return
		}
		body, truncated, err := readLimited(ctx, s.prov, joinInstance(s.root, rel), allow)
		if err != nil {
			s.unreadable[rel] = true
			continue
		}
		// Charge what the provider actually read, not what proved usable.
		// The aggregate budget bounds scan READS (§16) — bytes consumed
		// for content later rejected as truncated or invalid UTF-8 were
		// still consumed, and skipping them here would let binary-heavy
		// trees read MaxFiles × MaxFileBytes while the budget reports a
		// near-empty scan.
		s.bytes += int64(len(body))
		if truncated {
			s.contentUnknown[rel] = "read truncated at the scan byte budget"
			continue
		}
		if !utf8.Valid(body) {
			s.contentUnknown[rel] = "not valid UTF-8 text"
			continue
		}
		art := s.artifacts[rel]
		art.content = string(body)
		s.artifacts[rel] = art
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func artifact(st *scanState, rel string) (scanArtifact, bool) {
	a, ok := st.artifacts[rel]
	return a, ok
}

// enumerationKnown reports whether the absence of rel is positively known.
// Absence is certain exactly when the scan completely enumerated the deepest
// existing ancestor of rel: the listing succeeded, was not cut at the
// enumeration soft cap, and the ancestor was a real directory the walk
// actually descended — not skipped as generated output (the declared corpus
// root excepted), not a symlink the scan never follows. A file or other
// non-directory ancestor settles the question the opposite way: nothing can
// exist inside it, so absence is certain without any enumeration at all.
// Anything less and absence is undetermined — the scan never claims what it
// did not observe.
func enumerationKnown(st *scanState, rel string) bool {
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	for {
		if dir == "" {
			// Every ancestor above the root floor is absent, so the whole
			// chain is certainly absent exactly when the root enumeration
			// itself is complete.
			return !st.unlisted[""] && !st.truncatedList[""]
		}
		if art, ok := st.artifacts[dir]; ok {
			switch art.kind {
			case files.KindDir:
				if skipScanDirs[path.Base(dir)] && dir != st.corpusDir {
					// Generated-output directories are never descended, so
					// their contents are outside the observation window.
					return false
				}
				return !st.unlisted[dir] && !st.truncatedList[dir]
			case files.KindSymlink:
				// The scan never follows symlinks, so nothing beyond one
				// is observed — a target through it may well exist.
				return false
			default:
				// Files and non-directory artifacts cannot contain rel:
				// its absence is certain regardless of enumeration.
				return true
			}
		}
		// dir itself was never observed as an artifact — whether that
		// absence is true depends on its own parent, so climb.
		nd := path.Dir(dir)
		if nd == "." {
			nd = ""
		}
		dir = nd
	}
}

// corpusRelevantRead reports whether an unread text artifact matters to
// corpus health: the root entrypoint, a declared bridge, or anything inside
// the corpus directory. Unknown content elsewhere is silent because no
// corpus check depends on it — a large lockfile is not health signal.
func corpusRelevantRead(in Input, rel string) bool {
	if rel == "AGENTS.md" || strings.HasPrefix(rel, in.CorpusDir+"/") {
		return true
	}
	for _, id := range in.Bridges {
		if BridgePath(id) == rel {
			return true
		}
	}
	return false
}

func emitUnreadableFindings(in Input, st *scanState, res *ScanResult) {
	truncDirs := make([]string, 0, len(st.truncatedList))
	for rel := range st.truncatedList {
		truncDirs = append(truncDirs, rel)
	}
	sort.Strings(truncDirs)
	for _, rel := range truncDirs {
		shown := rel
		if shown == "" {
			shown = "(project root)"
		}
		res.Findings = append(res.Findings, Finding{
			Code: "scan_listing_truncated", Severity: "medium", Path: rel,
			Message:  "directory enumeration truncated at the provider listing cap; absence truth inside it is unknown rather than verified",
			Evidence: fmt.Sprintf("more than %d entries exist in %s; entries beyond the cap were never observed", files.ListSoftCap, shown),
			Repair:   "this shape is almost always generated or vendored output — exclude it through the scan's skip discipline, split it, or accept that absence findings inside this tree are suppressed as unknown",
		})
	}
	dirs := make([]string, 0, len(st.unlisted))
	for rel := range st.unlisted {
		dirs = append(dirs, rel)
	}
	sort.Strings(dirs)
	for _, rel := range dirs {
		shown := rel
		if shown == "" {
			shown = "(project root)"
		}
		res.Findings = append(res.Findings, Finding{
			Code: "scan_unreadable", Severity: "high", Path: rel,
			Message:  "directory could not be listed; scan truth inside it is unknown rather than absent",
			Evidence: "the confined provider failed to enumerate " + shown,
			Repair:   "fix backing permissions or ownership so the scan can enumerate truth; absence findings inside this tree are suppressed as unknown",
		})
	}
	filesOut := make([]string, 0, len(st.unreadable))
	for rel := range st.unreadable {
		filesOut = append(filesOut, rel)
	}
	sort.Strings(filesOut)
	for _, rel := range filesOut {
		res.Findings = append(res.Findings, Finding{
			Code: "scan_unreadable", Severity: "medium", Path: rel,
			Message:  "text artifact could not be read; content checks against it are unknown",
			Evidence: "the confined provider failed to read the file bytes",
			Repair:   "fix backing permissions or replace the unreadable file; do not treat its contents as verified",
		})
	}
	unknown := make([]string, 0, len(st.contentUnknown))
	for rel := range st.contentUnknown {
		if corpusRelevantRead(in, rel) {
			unknown = append(unknown, rel)
		}
	}
	sort.Strings(unknown)
	for _, rel := range unknown {
		res.Findings = append(res.Findings, Finding{
			Code: "scan_unreadable", Severity: "medium", Path: rel,
			Message:  "text artifact was never read; content checks against it are unknown rather than empty",
			Evidence: st.contentUnknown[rel],
			Repair:   "narrow the file, raise the catalogued scan budget deliberately, or replace it with valid text; do not treat its contents as verified",
		})
	}
}

func checkCorpusShape(in Input, st *scanState, res *ScanResult) {
	if st.capped {
		return
	}
	if a, ok := artifact(st, in.CorpusDir); !ok || a.kind != files.KindDir {
		if !ok && !enumerationKnown(st, in.CorpusDir) {
			return
		}
		res.Findings = append(res.Findings, Finding{
			Code: "corpus_dir_missing", Severity: "high", Path: in.CorpusDir,
			Message:  "declared corpus directory is absent",
			Evidence: in.CorpusDir + " was not observed as a directory",
			Repair:   "run the corpus repair plan and review the diff before writing",
		})
	}
	if in.Rigor == RigorLite {
		return
	}
	master := in.CorpusDir + "/PROJECT-OS.md"
	if _, ok := artifact(st, master); !ok {
		if !enumerationKnown(st, master) {
			return
		}
		res.Findings = append(res.Findings, Finding{
			Code: "master_index_missing", Severity: "high", Path: master,
			Message:  "standard/deep corpus master index is absent",
			Evidence: "rigor is " + in.Rigor,
			Repair:   "restore or regenerate the master index through the reviewed corpus plan",
		})
	}
}

func checkEntrypoint(st *scanState, res *ScanResult) {
	a, ok := artifact(st, "AGENTS.md")
	if !ok || a.kind != files.KindFile {
		if !st.capped && (ok || enumerationKnown(st, "AGENTS.md")) {
			res.Findings = append(res.Findings, Finding{
				Code: "entrypoint_missing", Severity: "high", Path: "AGENTS.md",
				Message:  "root AGENTS.md entrypoint is absent",
				Evidence: "no regular AGENTS.md was observed at the project root",
				Repair:   "create a small always-on agent entrypoint that points into the corpus",
			})
		}
		return
	}
	// Byte oversize is listing truth — it needs no content read, so even a
	// file too large to scan is honestly oversize rather than silently
	// unchecked. The line-count half requires scanned content.
	if a.size > 16*1024 {
		res.Findings = append(res.Findings, Finding{
			Code: "entrypoint_oversize", Severity: "medium", Path: "AGENTS.md",
			Message:  "always-on entrypoint exceeds the small-context budget",
			Evidence: fmt.Sprintf("%d bytes; budget is 16384 bytes and 200 lines", a.size),
			Repair:   "move detail into corpus documents and leave only the load order plus non-negotiable protocol",
		})
		return
	}
	if st.unreadable["AGENTS.md"] {
		return
	}
	if _, unknown := st.contentUnknown["AGENTS.md"]; unknown {
		return
	}
	if a.content == "" {
		return
	}
	lines := strings.Count(a.content, "\n") + 1
	if lines > 200 {
		res.Findings = append(res.Findings, Finding{
			Code: "entrypoint_oversize", Severity: "medium", Path: "AGENTS.md",
			Message:  "always-on entrypoint exceeds the small-context budget",
			Evidence: fmt.Sprintf("%d bytes, %d lines; budget is 16384 bytes and 200 lines", len(a.content), lines),
			Repair:   "move detail into corpus documents and leave only the load order plus non-negotiable protocol",
		})
	}
}

var markdownLinkRe = regexp.MustCompile(`\[[^]\n]*\]\(([^)\s]+)`)
var refRe = regexp.MustCompile(`(?i)\bref:\s*([^\s)\]]+)`)
var taskTokenRe = regexp.MustCompile(`\b\d+\.\d+\b`)
var checkedTaskRe = regexp.MustCompile(`^\s*- \[[xX]\]\s*(\d+\.\d+)`)

// activeTaskTokenRefs extracts task tokens from the tracker's structured
// active-task declaration lines only — never from the file at large. The
// generated template both declares the active task as `**Active task:**
// NN.NN` and instructs the operator to record verification evidence in
// the same file when a task closes. Evidence honestly mentions the
// completed token, so treating every mention as an active reference
// flagged the exact workflow the template mandates: a false-positive
// finding operators learn to ignore. Prose mentions outside the
// declaration are deliberately invisible — the structured field is the
// only authoritative active-task truth a scanner can read without
// guessing.
func activeTaskTokenRefs(content string) []string {
	var out []string
	for _, line := range strings.Split(content, "\n") {
		probe := strings.ReplaceAll(line, "*", "")
		probe = strings.TrimSpace(strings.TrimLeft(probe, "-+> "))
		low := strings.ToLower(probe)
		for _, prefix := range []string{"active task:", "active tasks:"} {
			if strings.HasPrefix(low, prefix) {
				out = append(out, taskTokenRe.FindAllString(probe[len(prefix):], -1)...)
				break
			}
		}
	}
	return out
}

func checkMarkdownAndRefs(in Input, st *scanState, res *ScanResult) {
	if st.capped {
		return
	}
	keys := make([]string, 0, len(st.artifacts))
	for rel := range st.artifacts {
		keys = append(keys, rel)
	}
	sort.Strings(keys)
	master := in.CorpusDir + "/PROJECT-OS.md"
	if in.Rigor == RigorLite {
		master = in.CorpusDir + "/ROADMAP.md"
	}
	for _, rel := range keys {
		a := st.artifacts[rel]
		if a.kind != files.KindFile || a.content == "" {
			continue
		}
		if rel == master && strings.HasSuffix(strings.ToLower(rel), ".md") {
			for _, m := range markdownLinkRe.FindAllStringSubmatch(a.content, -1) {
				link := strings.TrimSpace(m[1])
				if ignorableLink(link) {
					continue
				}
				target := resolveProjectLink(rel, link)
				if target == "" {
					continue
				}
				if _, ok := st.artifacts[target]; !ok {
					if !enumerationKnown(st, target) {
						continue
					}
					res.Findings = append(res.Findings, Finding{
						Code: "broken_master_link", Severity: "high", Path: rel,
						Message:  "relative master-index link does not resolve",
						Evidence: link + " resolves to missing project path " + target,
						Repair:   "create the target document or correct the link; do not remove the index entry silently",
					})
				}
			}
		}
		for _, m := range refRe.FindAllStringSubmatch(a.content, -1) {
			ref := strings.TrimRight(strings.TrimSpace(m[1]), ".,;'\"")
			if ignorableLink(ref) || !strings.Contains(ref, "/") {
				continue
			}
			targets := resolveRefCandidates(in, st, ref)
			if len(targets) == 0 {
				continue
			}
			res.Findings = append(res.Findings, Finding{
				Code: "broken_reference", Severity: "medium", Path: rel,
				Message:  "Ref: project path does not resolve",
				Evidence: ref + " resolves to missing project path " + strings.Join(targets, " or "),
				Repair:   "correct the reference or create the referenced corpus file",
			})
		}
	}
}

func ignorableLink(link string) bool {
	low := strings.ToLower(link)
	return link == "" || strings.HasPrefix(link, "#") || strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "mailto:") || strings.HasPrefix(low, "tel:")
}

func resolveProjectLink(fromRel, link string) string {
	link = strings.Split(strings.Split(link, "#")[0], "?")[0]
	if link == "" {
		return ""
	}
	// Absolute URIs are outside the relative-file checking contract: a
	// leading slash is not a project-relative spelling and is never
	// rewritten into one.
	if strings.HasPrefix(link, "/") {
		return ""
	}
	target := path.Clean(path.Join(path.Dir(fromRel), link))
	if target == "." || strings.HasPrefix(target, "../") || target == ".." {
		return ""
	}
	return target
}

// resolveRefCandidates implements the §16 Ref: contract: spellings already
// rooted at the corpus directory check as written; other slash-containing
// spellings check project-relative first and corpus-relative second. It
// returns the missing candidate spellings only when every candidate is
// positively known-absent — an existing candidate resolves the reference,
// and an unlisted parent chain makes resolution unknown rather than broken.
func resolveRefCandidates(in Input, st *scanState, ref string) []string {
	clean := path.Clean(strings.ReplaceAll(ref, "\\", "/"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return nil
	}
	var candidates []string
	if clean == in.CorpusDir || strings.HasPrefix(clean, in.CorpusDir+"/") {
		candidates = []string{clean}
	} else {
		candidates = []string{clean, in.CorpusDir + "/" + clean}
	}
	absent := []string{}
	unknown := false
	for _, c := range candidates {
		if _, ok := st.artifacts[c]; ok {
			return nil // resolves — no finding
		}
		if !enumerationKnown(st, c) {
			unknown = true
		}
		absent = append(absent, c)
	}
	if unknown {
		return nil
	}
	return absent
}

func checkCatalogDuplicates(in Input, st *scanState, res *ScanResult) {
	if st.capped {
		return
	}
	prefix := in.CorpusDir + "/conventions/"
	keys := make([]string, 0, len(st.artifacts))
	for rel := range st.artifacts {
		keys = append(keys, rel)
	}
	sort.Strings(keys)
	for _, rel := range keys {
		a := st.artifacts[rel]
		if a.kind != files.KindFile || a.content == "" || !strings.HasPrefix(rel, prefix) || !strings.Contains(strings.ToLower(path.Base(rel)), "catalog") {
			continue
		}
		seen := map[string]int{}
		for idx, line := range strings.Split(a.content, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "|") || strings.Contains(line, "---") {
				continue
			}
			cells := strings.Split(line, "|")
			if len(cells) < 3 {
				continue
			}
			key := strings.Trim(strings.TrimSpace(cells[1]), "`")
			if key == "" || strings.EqualFold(key, "variable") || strings.EqualFold(key, "method") || strings.EqualFold(key, "type") || strings.HasPrefix(key, "_") {
				continue
			}
			if first, exists := seen[key]; exists {
				res.Findings = append(res.Findings, Finding{
					Code: "catalog_duplicate", Severity: "medium", Path: rel,
					Message:  "catalog contains a duplicate first-column entry",
					Evidence: fmt.Sprintf("%s first appears at line %d and repeats at line %d", key, first, idx+1),
					Repair:   "merge or rename the duplicate row so clients have one canonical registry entry",
				})
			} else {
				seen[key] = idx + 1
			}
		}
	}
}

func checkBridges(in Input, st *scanState, res *ScanResult) {
	if st.capped {
		return
	}
	for _, id := range in.Bridges {
		rel := BridgePath(id)
		if rel == "" {
			continue
		}
		a, ok := artifact(st, rel)
		if !ok || a.kind != files.KindFile {
			if !ok && !enumerationKnown(st, rel) {
				continue
			}
			res.Findings = append(res.Findings, Finding{
				Code: "bridge_drift", Severity: "medium", Path: rel,
				Message:  "selected compatibility bridge is missing",
				Evidence: "bridge id " + id + " is declared in project metadata",
				Repair:   "regenerate the bridge through the reviewed corpus plan or remove the bridge declaration",
			})
			continue
		}
		if st.unreadable[rel] {
			continue
		}
		if _, unknown := st.contentUnknown[rel]; unknown {
			continue
		}
		// An empty bridge is readable truth: it cannot point at canonical
		// input, so it is drift exactly like a content-diverged one.
		if !strings.Contains(a.content, "AGENTS.md") {
			res.Findings = append(res.Findings, Finding{
				Code: "bridge_drift", Severity: "medium", Path: rel,
				Message:  "compatibility bridge no longer points at canonical agent instructions",
				Evidence: "AGENTS.md is absent from the bridge text",
				Repair:   "restore the pointer shape; do not duplicate detailed canon into the vendor file",
			})
		}
	}
}

func checkCurrentPhase(in Input, st *scanState, res *ScanResult) {
	if st.capped {
		return
	}
	curPath := in.CorpusDir + "/context/current-phase.md"
	roadPath := in.CorpusDir + "/ROADMAP.md"
	cur, ok := artifact(st, curPath)
	if !ok || cur.kind != files.KindFile {
		if !ok && !enumerationKnown(st, curPath) {
			return
		}
		res.Findings = append(res.Findings, Finding{
			Code: "current_phase_missing", Severity: "medium", Path: curPath,
			Message:  "live current-phase tracker is absent",
			Evidence: curPath + " was not observed as a regular file",
			Repair:   "restore the live tracker and record active task plus verification evidence honestly",
		})
		return
	}
	road, roadOK := artifact(st, roadPath)
	if !roadOK || road.content == "" || cur.content == "" {
		return
	}
	staleEvidence := []string{}
	if !cur.modTime.IsZero() && !road.modTime.IsZero() && road.modTime.After(cur.modTime.Add(time.Minute)) {
		staleEvidence = append(staleEvidence, "ROADMAP.md modified after current-phase.md")
	}
	checked := map[string]bool{}
	evidenceMissing := []string{}
	for idx, line := range strings.Split(road.content, "\n") {
		m := checkedTaskRe.FindStringSubmatch(line)
		if len(m) == 0 {
			continue
		}
		checked[m[1]] = true
		low := strings.ToLower(line)
		if !strings.Contains(low, "evidence") && !strings.Contains(low, "verified") && !strings.Contains(low, "ref:") && !strings.Contains(low, "commit") {
			evidenceMissing = append(evidenceMissing, fmt.Sprintf("%s at roadmap line %d", m[1], idx+1))
		}
	}
	for _, tok := range activeTaskTokenRefs(cur.content) {
		if checked[tok] {
			staleEvidence = append(staleEvidence, "completed task "+tok+" is still declared active in live current-phase state")
		}
	}
	if len(staleEvidence) > 0 {
		res.Findings = append(res.Findings, Finding{
			Code: "current_phase_stale", Severity: "low", Path: curPath,
			Message:  "current-phase state appears stale or contradictory",
			Evidence: strings.Join(staleEvidence, "; "),
			Repair:   "update the live tracker to the real active task and record completion evidence before continuing",
		})
	}
	if len(evidenceMissing) > 0 {
		shown := evidenceMissing
		if len(shown) > 4 {
			shown = shown[:4]
		}
		res.Findings = append(res.Findings, Finding{
			Code: "completed_without_evidence", Severity: "low", Path: roadPath,
			Message:  "completed roadmap item lacks evidence text",
			Evidence: strings.Join(shown, "; "),
			Repair:   "attach verification evidence or mark the item incomplete honestly",
		})
	}
}

func checkScopeOverlap(scopes []ScopeDeclaration, res *ScanResult) {
	type one struct {
		scope ScopeDeclaration
		path  string
	}
	active := []one{}
	for _, sc := range scopes {
		for _, p := range sc.Paths {
			p = normalizeScopePath(p)
			if p != "" {
				active = append(active, one{scope: sc, path: p})
			}
		}
	}
	sort.Slice(active, func(i, j int) bool {
		if active[i].path == active[j].path {
			return active[i].scope.SessionID < active[j].scope.SessionID
		}
		return active[i].path < active[j].path
	})
	reported := map[string]bool{}
	for i := 0; i < len(active); i++ {
		for j := i + 1; j < len(active); j++ {
			a, b := active[i], active[j]
			if a.scope.SessionID == b.scope.SessionID || !PathsOverlap(a.path, b.path) {
				continue
			}
			key := a.scope.ID + ":" + b.scope.ID + ":" + a.path + ":" + b.path
			if reported[key] {
				continue
			}
			reported[key] = true
			res.Findings = append(res.Findings, Finding{
				Code: "scope_overlap", Severity: "high", Path: a.path,
				Message:  "active human-assigned scopes overlap on path prefixes",
				Evidence: fmt.Sprintf("session %s declares %s; session %s declares %s", a.scope.SessionID, a.path, b.scope.SessionID, b.path),
				Repair:   "coordinate through the operator, narrow one declaration, or complete/cancel the stale scope; no automatic lock is implied",
			})
		}
	}
}

// NormalizeScopePaths canonicalizes project-relative human declarations.
// Empty after normalization means unscoped/unknown, never a root-wide claim.
func NormalizeScopePaths(paths []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, p := range paths {
		p = normalizeScopePath(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func normalizeScopePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	p = path.Clean(p)
	if p == "." || p == "/" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") || p == ".." {
		return ""
	}
	return strings.TrimSuffix(p, "/")
}

// PathsOverlap is the single canonical overlap predicate — slash-boundary
// prefix or equality. The scanner's findings and the server's registry
// warnings share it so the two surfaces can never diverge.
func PathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func sortFindings(findings []Finding) {
	rank := map[string]int{"high": 0, "medium": 1, "low": 2, "info": 3}
	sort.SliceStable(findings, func(i, j int) bool {
		if rank[findings[i].Severity] != rank[findings[j].Severity] {
			return rank[findings[i].Severity] < rank[findings[j].Severity]
		}
		if findings[i].Code != findings[j].Code {
			return findings[i].Code < findings[j].Code
		}
		return findings[i].Path < findings[j].Path
	})
}

func repairPrompt(in Input, findings []Finding) string {
	if len(findings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("You are repairing the committed Project OS corpus for ")
	b.WriteString(in.Name)
	b.WriteString(". Treat repository canon as truth, preserve existing content outside managed blocks, and do not invent missing facts. Inspect the cited files, verify each finding deterministically, propose exact minimal edits, and wait for human review before applying replacements. Update roadmap/current-phase evidence honestly if you repair drift.\n\nFindings:\n")
	limit := len(findings)
	if limit > 10 {
		limit = 10
	}
	for _, f := range findings[:limit] {
		fmt.Fprintf(&b, "- [%s] %s at %s: %s Evidence: %s Repair direction: %s\n", f.Severity, f.Code, emptyDefault(f.Path, "project root"), f.Message, f.Evidence, f.Repair)
	}
	if len(findings) > limit {
		fmt.Fprintf(&b, "- %d additional findings omitted here; inspect the Project OS health surface.\n", len(findings)-limit)
	}
	return b.String()
}
