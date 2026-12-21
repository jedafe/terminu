package projectos

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"

	"github.com/jedafe/terminu/internal/files"
)

var stackProbeFiles = []struct {
	code    string
	name    string
	message string
}{
	{"go_module", "go.mod", "Go module file exists"},
	{"package_json", "package.json", "package.json exists"},
	{"bun_lock", "bun.lock", "Bun lockfile exists"},
	{"bun_lockb", "bun.lockb", "Bun binary lockfile exists"},
	{"pyproject", "pyproject.toml", "Python project metadata exists"},
	{"cargo", "Cargo.toml", "Rust crate metadata exists"},
	{"dockerfile", "Dockerfile", "Dockerfile exists"},
	{"compose", "compose.yaml", "compose.yaml exists"},
	{"compose_yml", "compose.yml", "compose.yml exists"},
	{"docker_compose", "docker-compose.yml", "docker-compose.yml exists"},
}

var curatedAgentNames = set("devin", "claude", "codex", "gemini", "opencode", "aider", "cursor", "goose", "crush")

func inspectErrorText(err error) string {
	switch {
	case errors.Is(err, files.ErrEscapesRoot):
		return "path escapes the declared local-provider boundary"
	case errors.Is(err, files.ErrPermission):
		return "the backing account refused access to the path"
	case errors.Is(err, files.ErrUnsupported):
		return "path is not inspectable as project root truth"
	default:
		return "path could not be inspected through the confined provider"
	}
}

var inspectPaths = []string{
	"AGENTS.md", "CLAUDE.md", ".project-os", ".teos", ".ai", ".devin",
	".cursor", ".opencode", "README.md", "README", ".git",
}

// Inspect is deterministic root truth plus file-presence evidence. It never
// ingests arbitrary repository content and never invents commands or intent.
func Inspect(ctx context.Context, prov files.StorageProvider, rootPath string, expectNew bool, installedAgents []string) Inspection {
	out := Inspection{
		Path: rootPath, Existing: map[string]string{}, StackEvidence: []EvidenceFact{},
		Agents: []string{}, OpenQuestions: []string{},
	}
	meta, err := prov.Stat(ctx, rootPath)
	if err == nil {
		out.Exists = true
		out.IsDir = meta.Kind == files.KindDir
		if expectNew {
			out.Error = "path already exists"
			return out
		}
		if !out.IsDir {
			out.Error = "path exists but is not a directory"
			return out
		}
	} else if errors.Is(err, files.ErrNotExist) {
		out.RequiresCreate = true
		if !expectNew {
			out.Error = "directory does not exist"
			return out
		}
		parent := path.Dir(rootPath)
		pm, parentErr := prov.Stat(ctx, parent)
		switch {
		case errors.Is(parentErr, files.ErrNotExist):
			out.Error = "parent directory does not exist"
			return out
		case parentErr != nil:
			out.Error = inspectErrorText(parentErr)
			return out
		case pm.Kind != files.KindDir:
			out.Error = "parent path is not a directory"
			return out
		}
	} else {
		out.Error = inspectErrorText(err)
		return out
	}
	out.RootKey = prov.CanonicalPath(ctx, rootPath)
	out.Valid = true
	if !out.Exists {
		out.OpenQuestions = append(out.OpenQuestions, "what application scaffold, if any, should the operator create outside Project OS?")
		return out
	}
	entries, listErr := prov.List(ctx, rootPath)
	if listErr != nil {
		// Presence probes below still answer individually, but the secret
		// count and top-level truth are partial — never implied-zero.
		out.EnumerationError = inspectErrorText(listErr)
	} else {
		for _, ent := range entries {
			if SecretShaped(ent.Name) && ent.Kind == files.KindFile {
				out.SecretFileCount++
			}
		}
	}
	for _, rel := range inspectPaths {
		st, statErr := prov.Stat(ctx, joinInstance(rootPath, rel))
		if errors.Is(statErr, files.ErrNotExist) {
			out.Existing[rel] = "absent"
			continue
		}
		if statErr != nil {
			out.Existing[rel] = "unknown"
			continue
		}
		out.Existing[rel] = st.Kind
	}
	out.Git = out.Existing[".git"] == files.KindDir || out.Existing[".git"] == files.KindFile
	for _, probe := range stackProbeFiles {
		st, statErr := prov.Stat(ctx, joinInstance(rootPath, probe.name))
		if statErr == nil && st.Kind == files.KindFile {
			out.StackEvidence = append(out.StackEvidence, EvidenceFact{
				Code: probe.code, Path: probe.name, Message: probe.message,
				Evidence: probe.name + " exists at the project root",
			})
		}
	}
	installed := map[string]bool{}
	for _, name := range installedAgents {
		name = strings.TrimSpace(path.Base(name))
		if curatedAgentNames[name] {
			installed[name] = true
		}
	}
	for name := range installed {
		out.Agents = append(out.Agents, name)
	}
	sort.Strings(out.Agents)
	if len(out.StackEvidence) == 0 {
		out.OpenQuestions = append(out.OpenQuestions, "what stack and verification commands does the operator confirm?")
	}
	if len(out.Agents) == 0 {
		out.OpenQuestions = append(out.OpenQuestions, "which agent CLIs should receive project-aware handoffs?")
	}
	if out.Existing["AGENTS.md"] != "absent" || out.Existing["CLAUDE.md"] != "absent" || out.Existing[".teos"] != "absent" || out.Existing[".ai"] != "absent" {
		out.OpenQuestions = append(out.OpenQuestions, "which existing instruction/corpus files must be preserved verbatim outside managed blocks?")
	}
	return out
}
