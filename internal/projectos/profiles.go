package projectos

import (
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

//go:embed corpus/profiles/*.json
var profileFS embed.FS

var (
	profilesOnce sync.Once
	profilesData map[string]ProfileDoc
	profilesErr  error
)

var substitutionTokens = map[string]bool{
	"project_name": true, "purpose": true, "stage": true, "repo_state": true,
	"rigor": true, "corpus_dir": true, "root_path": true,
	"project_name_yaml": true, "purpose_yaml": true, "stage_yaml": true,
	"repo_state_yaml": true, "rigor_yaml": true, "corpus_dir_yaml": true,
	"root_path_yaml": true,
	"stack_lines":    true, "agent_lines": true, "surface_lines": true,
	"evidence_lines": true, "open_question_lines": true,
	"stack_yaml": true, "agent_yaml": true, "surface_yaml": true,
	"open_question_yaml": true,
	"bridge_path":        true,
}

// Profiles loads and validates every embedded profile. Validation failure is
// a build/package defect, so callers receive an error rather than a partial
// registry that would make template behavior depend on which file loaded.
func Profiles() (map[string]ProfileDoc, error) {
	profilesOnce.Do(func() {
		profilesData = map[string]ProfileDoc{}
		entries, err := profileFS.ReadDir("corpus/profiles")
		if err != nil {
			profilesErr = err
			return
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			body, err := profileFS.ReadFile("corpus/profiles/" + ent.Name())
			if err != nil {
				profilesErr = err
				return
			}
			var doc ProfileDoc
			if err := json.Unmarshal(body, &doc); err != nil {
				profilesErr = fmt.Errorf("profile %s: %w", ent.Name(), err)
				return
			}
			if err := validateProfile(doc); err != nil {
				profilesErr = fmt.Errorf("profile %s: %w", ent.Name(), err)
				return
			}
			if _, exists := profilesData[doc.Profile]; exists {
				profilesErr = fmt.Errorf("duplicate profile %q", doc.Profile)
				return
			}
			profilesData[doc.Profile] = doc
		}
	})
	return profilesData, profilesErr
}

func validateProfile(doc ProfileDoc) error {
	if !closed["rigor"][doc.Profile] {
		return fmt.Errorf("unknown profile name %q", doc.Profile)
	}
	if doc.Version <= 0 {
		return fmt.Errorf("version must be positive")
	}
	if len(doc.Files) == 0 {
		return fmt.Errorf("no files")
	}
	seen := map[string]bool{}
	for _, f := range doc.Files {
		if f.Path == "" || f.Content == "" {
			return fmt.Errorf("file entry missing path/content")
		}
		if f.Merge != MergeManagedBlock {
			return fmt.Errorf("%s: unknown merge mode %q", f.Path, f.Merge)
		}
		if seen[f.Path] {
			return fmt.Errorf("duplicate file path %q", f.Path)
		}
		seen[f.Path] = true
		if err := validateTemplateText(f.Path); err != nil {
			return fmt.Errorf("%s path: %w", f.Path, err)
		}
		if err := validateTemplateText(f.Content); err != nil {
			return fmt.Errorf("%s content: %w", f.Path, err)
		}
	}
	ids := map[string]bool{}
	for _, b := range doc.Bridges {
		if !closed["bridge"][b.ID] {
			return fmt.Errorf("unknown bridge id %q", b.ID)
		}
		if ids[b.ID] {
			return fmt.Errorf("duplicate bridge id %q", b.ID)
		}
		ids[b.ID] = true
		if b.Merge != MergeManagedBlock {
			return fmt.Errorf("bridge %s: unknown merge mode", b.ID)
		}
		if err := validateTemplateText(b.Path); err != nil {
			return fmt.Errorf("bridge %s path: %w", b.ID, err)
		}
		if err := validateTemplateText(b.Content); err != nil {
			return fmt.Errorf("bridge %s content: %w", b.ID, err)
		}
	}
	for _, req := range []string{BridgeClaude, BridgeDevin, BridgeCursor, BridgeOpenCode} {
		if !ids[req] {
			return fmt.Errorf("missing bridge %q", req)
		}
	}
	return nil
}

func validateTemplateText(s string) error {
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			if strings.Contains(s, "}}") {
				return fmt.Errorf("unmatched template close")
			}
			return nil
		}
		rest := s[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			return fmt.Errorf("unclosed template token")
		}
		tok := rest[:end]
		if !substitutionTokens[tok] {
			return fmt.Errorf("unknown template token %q", tok)
		}
		s = rest[end+2:]
	}
}

func ProfileInfos() ([]ProfileInfo, error) {
	docs, err := Profiles()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(docs))
	for name := range docs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ProfileInfo, 0, len(names))
	for _, name := range names {
		doc := docs[name]
		inf := ProfileInfo{Profile: doc.Profile, Version: doc.Version, Description: doc.Description}
		for _, f := range doc.Files {
			inf.Files = append(inf.Files, f.Path)
		}
		for _, b := range doc.Bridges {
			inf.Bridges = append(inf.Bridges, b.ID)
		}
		out = append(out, inf)
	}
	return out, nil
}

func renderTemplate(text string, in Input, bridgePath string) string {
	repl := map[string]string{
		"project_name":        in.Name,
		"purpose":             emptyDefault(in.Purpose, "unresolved — confirm before implementation"),
		"stage":               in.Stage,
		"repo_state":          in.RepoState,
		"rigor":               in.Rigor,
		"corpus_dir":          in.CorpusDir,
		"root_path":           in.RootPath,
		"project_name_yaml":   yamlScalar(in.Name),
		"purpose_yaml":        yamlScalar(in.Purpose),
		"stage_yaml":          yamlScalar(in.Stage),
		"repo_state_yaml":     yamlScalar(in.RepoState),
		"rigor_yaml":          yamlScalar(in.Rigor),
		"corpus_dir_yaml":     yamlScalar(in.CorpusDir),
		"root_path_yaml":      yamlScalar(in.RootPath),
		"stack_lines":         stackLines(in.Stack),
		"agent_lines":         bulletLines(in.Agents, "- none declared"),
		"surface_lines":       bulletLines(in.Surfaces, "- none declared"),
		"evidence_lines":      bulletLines(in.Evidence, "- none recorded"),
		"open_question_lines": bulletLines(in.OpenQuestions, "- none recorded"),
		"stack_yaml":          stackYAML(in.Stack),
		"agent_yaml":          yamlList(in.Agents),
		"surface_yaml":        yamlList(in.Surfaces),
		"open_question_yaml":  yamlList(in.OpenQuestions),
		"bridge_path":         bridgePath,
	}
	keys := make([]string, 0, len(repl))
	for k := range repl {
		keys = append(keys, k)
	}
	// strings.Replacer is genuinely single-pass: replacement bytes are never
	// rescanned, so operator metadata containing a literal token spelling is
	// preserved verbatim. Longest-first ordering keeps same-position matches
	// deterministic when one token spelling prefixes another.
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	oldnew := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		oldnew = append(oldnew, "{{"+k+"}}", repl[k])
	}
	return strings.NewReplacer(oldnew...).Replace(text)
}

func bulletLines(items []string, empty string) string {
	if len(items) == 0 {
		return empty
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, "- "+item)
	}
	return strings.Join(out, "\n")
}

func stackLines(stack map[string]string) string {
	if len(stack) == 0 {
		return "- unresolved — confirm commands before relying on them"
	}
	keys := make([]string, 0, len(stack))
	for k := range stack {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if stack[k] == "" {
			out = append(out, "- **"+k+"**: present; exact command unresolved")
		} else {
			out = append(out, "- **"+k+"**: `"+stack[k]+"`")
		}
	}
	return strings.Join(out, "\n")
}

func yamlScalar(v string) string {
	return strconv.Quote(v)
}

func yamlList(items []string) string {
	if len(items) == 0 {
		return "  []"
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, "  - "+strconv.Quote(item))
	}
	return strings.Join(out, "\n")
}

func stackYAML(stack map[string]string) string {
	if len(stack) == 0 {
		return "  {}"
	}
	keys := make([]string, 0, len(stack))
	for k := range stack {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, "  "+strconv.Quote(k)+": "+strconv.Quote(stack[k]))
	}
	return strings.Join(out, "\n")
}
