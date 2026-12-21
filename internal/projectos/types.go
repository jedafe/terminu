// Ref: .teos/sections/16-project-os.md — Project OS domain shapes.
// The package is deterministic filesystem/template machinery only: no
// broker policy, no orchestration, no hidden memory, no network calls.
package projectos

import (
	"fmt"
	"sort"
	"strings"
)

const (
	RigorLite     = "lite"
	RigorStandard = "standard"
	RigorDeep     = "deep"

	MergeManagedBlock = "managed_block"

	BridgeClaude   = "claude"
	BridgeDevin    = "devin"
	BridgeCursor   = "cursor"
	BridgeOpenCode = "opencode"
)

var closed = map[string]map[string]bool{
	"stage":      set("idea", "build", "operating", "maintenance", "uncertain"),
	"repo_state": set("greenfield", "brownfield", "damaged", "uncertain"),
	"rigor":      set(RigorLite, RigorStandard, RigorDeep),
	"bridge":     set(BridgeClaude, BridgeDevin, BridgeCursor, BridgeOpenCode),
	"mode":       set("merge", "replace", "skip"),
}

func set(vals ...string) map[string]bool {
	out := make(map[string]bool, len(vals))
	for _, v := range vals {
		out[v] = true
	}
	return out
}

// Input is operator-confirmed project metadata plus deterministic evidence.
// Empty facts are open questions, never values the engine may invent.
type Input struct {
	Name          string            `json:"name"`
	Purpose       string            `json:"purpose"`
	Stage         string            `json:"stage"`
	RepoState     string            `json:"repo_state"`
	Rigor         string            `json:"rigor"`
	CorpusDir     string            `json:"corpus_dir"`
	RootPath      string            `json:"root_path"`
	Stack         map[string]string `json:"stack"`
	Agents        []string          `json:"agents"`
	Surfaces      []string          `json:"surfaces"`
	Bridges       []string          `json:"bridges"`
	Evidence      []string          `json:"evidence"`
	OpenQuestions []string          `json:"open_questions"`
}

// NormalizeInput is the canonical metadata shape validation and template
// rendering share: trimmed scalar vocabulary, deduplicated bounded lists,
// and nil-free collections. Exporting the normalization keeps the database
// row byte-honest with the exact input later regeneration uses.
func NormalizeInput(in Input) Input { return in.normalized() }

func (in Input) normalized() Input {
	in.Name = strings.TrimSpace(in.Name)
	in.Purpose = strings.TrimSpace(in.Purpose)
	in.Stage = emptyDefault(strings.TrimSpace(in.Stage), "uncertain")
	in.RepoState = emptyDefault(strings.TrimSpace(in.RepoState), "uncertain")
	in.Rigor = emptyDefault(strings.TrimSpace(in.Rigor), RigorStandard)
	in.CorpusDir = emptyDefault(strings.TrimSpace(in.CorpusDir), ".project-os")
	in.Stack = copyMap(in.Stack)
	in.Agents = cleanList(in.Agents)
	in.Surfaces = cleanList(in.Surfaces)
	in.Bridges = cleanList(in.Bridges)
	in.Evidence = cleanList(in.Evidence)
	in.OpenQuestions = cleanList(in.OpenQuestions)
	return in
}

func emptyDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		k = strings.TrimSpace(k)
		if k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

func cleanList(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// ValidateMetadata enforces the closed vocabularies and bounds shared by
// create, update, and pre-create planning. Filesystem validation is separate.
func ValidateMetadata(in Input) error {
	in = in.normalized()
	if in.Name == "" {
		return fmt.Errorf("project name required")
	}
	if len(in.Name) > 128 {
		return fmt.Errorf("project name too long")
	}
	if len(in.Purpose) > 2048 {
		return fmt.Errorf("purpose too long")
	}
	if !closed["stage"][in.Stage] {
		return fmt.Errorf("invalid stage")
	}
	if !closed["repo_state"][in.RepoState] {
		return fmt.Errorf("invalid repo_state")
	}
	if !closed["rigor"][in.Rigor] {
		return fmt.Errorf("invalid rigor")
	}
	if err := ValidateCorpusDir(in.CorpusDir); err != nil {
		return err
	}
	if len(in.Stack) > 64 {
		return fmt.Errorf("stack metadata too large")
	}
	for k, v := range in.Stack {
		if len(k) > 128 || len(v) > 1024 {
			return fmt.Errorf("stack metadata field too long")
		}
	}
	for _, b := range in.Bridges {
		if !closed["bridge"][b] {
			return fmt.Errorf("unknown bridge %q", b)
		}
	}
	for _, a := range append(append([]string{}, in.Agents...), in.Surfaces...) {
		if len(a) > 128 {
			return fmt.Errorf("metadata item too long")
		}
	}
	return nil
}

// ValidateCorpusDir enforces one hidden relative path segment. Keeping the
// directory at root depth makes the write whitelist exact and keeps generated
// canon visible to agents without vendor-specific configuration.
func ValidateCorpusDir(dir string) error {
	if dir == "" || len(dir) > 128 || !strings.HasPrefix(dir, ".") || strings.Contains(dir, "/") || strings.Contains(dir, "\\") || dir == "." || dir == ".." {
		return fmt.Errorf("corpus_dir must be one hidden relative path segment")
	}
	for _, r := range dir {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return fmt.Errorf("corpus_dir contains invalid characters")
	}
	// Version-control control directories are never corpus homes: managed
	// canon inside them is invisible to the agents it exists for, interleaves
	// with the VCS's own metadata namespace, and is overwhelmingly the shape
	// of an operator mistake rather than intent. Agent/tool config dirs are
	// NOT rejected here — bridging canon into a tool's own config directory
	// can be deliberate; corrupting version control never is.
	if vcsControlDirs[dir] {
		return fmt.Errorf("corpus_dir must not be a version-control control directory")
	}
	// Generated-output and cache directories are never corpus homes either:
	// the build toolchains that own them wipe or rewrite them routinely,
	// agents correctly treat their contents as disposable, and the scan's
	// own skip list names them as generated output — canon there is
	// data-loss-by-design wearing a valid configuration. This set mirrors
	// the hidden members of the scan's skipScanDirs; if that list grows a
	// hidden name, it must grow here too.
	if generatedOutputDirs[dir] {
		return fmt.Errorf("corpus_dir must not be a generated-output or cache directory")
	}
	return nil
}

// generatedOutputDirs is the closed set of hidden toolchain-owned output
// namespaces corpus writes may never target.
var generatedOutputDirs = map[string]bool{
	".next":  true,
	".turbo": true,
}

// vcsControlDirs is the closed set of version-control metadata directories
// corpus writes may never target.
var vcsControlDirs = map[string]bool{
	".git": true,
	".hg":  true,
	".svn": true,
	".jj":  true,
	".bzr": true,
}

// ProfileDoc is the embedded data-driven corpus profile contract. Content is
// template text, not code; every substitution token is explicit.
type ProfileDoc struct {
	Profile     string         `json:"profile"`
	Version     int            `json:"version"`
	Description string         `json:"description"`
	Files       []TemplateFile `json:"files"`
	Bridges     []TemplateFile `json:"bridges"`
}

type TemplateFile struct {
	Path         string   `json:"path"`
	Content      string   `json:"content"`
	Merge        string   `json:"merge"`
	Required     bool     `json:"required"`
	WhenSurfaces []string `json:"when_surfaces"`
	ID           string   `json:"id,omitempty"`
}

type ProfileInfo struct {
	Profile     string   `json:"profile"`
	Version     int      `json:"version"`
	Description string   `json:"description"`
	Files       []string `json:"files"`
	Bridges     []string `json:"bridges"`
}

type Operation struct {
	Path        string `json:"path"`
	Action      string `json:"action"`
	Merge       string `json:"merge"`
	BaseSHA256  string `json:"base_sha256,omitempty"`
	AfterSHA256 string `json:"after_sha256,omitempty"`
	Bytes       int64  `json:"bytes"`
	Diff        string `json:"diff,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type Plan struct {
	PlanHash   string      `json:"plan_hash"`
	RootPath   string      `json:"root_path"`
	Profile    string      `json:"profile"`
	Operations []Operation `json:"operations"`
	Warnings   []string    `json:"warnings"`
}

type EvidenceFact struct {
	Code     string `json:"code"`
	Path     string `json:"path,omitempty"`
	Message  string `json:"message"`
	Evidence string `json:"evidence"`
}

type Inspection struct {
	Valid            bool              `json:"valid"`
	Error            string            `json:"error,omitempty"`
	EnumerationError string            `json:"enumeration_error,omitempty"`
	Path             string            `json:"path"`
	RootKey          string            `json:"root_key,omitempty"`
	Exists           bool              `json:"exists"`
	IsDir            bool              `json:"is_dir"`
	RequiresCreate   bool              `json:"requires_create"`
	Git              bool              `json:"git"`
	Existing         map[string]string `json:"existing"`
	StackEvidence    []EvidenceFact    `json:"stack_evidence"`
	Agents           []string          `json:"agents"`
	SecretFileCount  int               `json:"secret_file_count"`
	OpenQuestions    []string          `json:"open_questions"`
}

type Finding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Message  string `json:"message"`
	Evidence string `json:"evidence"`
	Repair   string `json:"repair"`
}

type ScanResult struct {
	FileCount    int64     `json:"file_count"`
	ByteCount    int64     `json:"byte_count"`
	Capped       bool      `json:"capped"`
	Findings     []Finding `json:"findings"`
	RepairPrompt string    `json:"repair_prompt"`
}

type ScanLimits struct {
	MaxFiles      int64
	MaxFileBytes  int64
	MaxTotalBytes int64
}
