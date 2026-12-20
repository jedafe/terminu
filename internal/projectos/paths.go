package projectos

import (
	"path"
	"strings"
)

var bridgePaths = map[string]string{
	BridgeClaude:   "CLAUDE.md",
	BridgeDevin:    ".devin/skills/project-os/SKILL.md",
	BridgeCursor:   ".cursor/rules/project-os.mdc",
	BridgeOpenCode: ".opencode/skills/project-os/SKILL.md",
}

func BridgePath(id string) string { return bridgePaths[id] }

func validRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return false
	}
	if path.Clean(rel) != rel {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func joinInstance(root, rel string) string {
	if rel == "" {
		return root
	}
	return strings.TrimSuffix(root, "/") + "/" + rel
}

func relFromInstance(root, p string) string {
	root = strings.TrimSuffix(root, "/") + "/"
	return strings.TrimPrefix(p, root)
}

// WhitelistedWrite is the closed Project OS repository-write surface. It is
// deliberately narrower than the file manager's root-confined write surface.
func WhitelistedWrite(rel, corpusDir string) bool {
	if !validRelPath(rel) || SecretShaped(rel) {
		return false
	}
	if rel == "AGENTS.md" || rel == "CLAUDE.md" {
		return true
	}
	if strings.HasPrefix(rel, corpusDir+"/") && len(rel) > len(corpusDir)+1 {
		return true
	}
	for _, p := range bridgePaths {
		if rel == p {
			return true
		}
	}
	return false
}

var exactSecretNames = map[string]bool{
	".env": true, ".netrc": true, ".npmrc": true, ".pypirc": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
}

// SecretShaped is the minimum closed exclusion set from §16. The writer's
// whitelist already excludes these paths; scanner/inspection use this to
// avoid ever ingesting their bytes.
func SecretShaped(rel string) bool {
	rel = strings.ReplaceAll(rel, "\\", "/")
	base := path.Base(rel)
	lower := strings.ToLower(base)
	if exactSecretNames[lower] || strings.HasPrefix(lower, ".env.") {
		return true
	}
	if strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".p12") || strings.HasSuffix(lower, ".pfx") {
		return true
	}
	clean := path.Clean(rel)
	return clean == ".devin/config.local.json" || clean == ".devin/mcp_config.local.json"
}

func textCandidate(rel string) bool {
	if SecretShaped(rel) {
		return false
	}
	base := path.Base(rel)
	if base == "AGENTS.md" || base == "CLAUDE.md" || base == "SKILL.md" || base == "Dockerfile" || base == "Makefile" {
		return true
	}
	ext := strings.ToLower(path.Ext(base))
	switch ext {
	case ".md", ".markdown", ".yaml", ".yml", ".json", ".toml", ".go", ".ts", ".tsx", ".js", ".jsx", ".svelte", ".py", ".rs", ".java", ".rb", ".php", ".css", ".sql", ".sh", ".txt", ".mdc":
		return true
	}
	return false
}
