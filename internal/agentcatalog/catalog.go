// Ref: .teos/sections/13-agent-bootstrap-gallery.md
// Curated agent/runtime/model bootstrap catalog — declarative metadata only.
package agentcatalog

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed agents.yaml
var builtinFS embed.FS

// ErrInvalidCatalog maps catalog schema failures to invalid_manifest-style
// validation in tests; the API never accepts user-authored YAML directly.
var ErrInvalidCatalog = errors.New("invalid_agent_catalog")

type Logo struct {
	Src      string `yaml:"src" json:"src,omitempty"`
	Alt      string `yaml:"alt" json:"alt,omitempty"`
	Fallback string `yaml:"fallback" json:"fallback,omitempty"`
	Color    string `yaml:"color" json:"color,omitempty"`
}

type Links struct {
	Homepage  string `yaml:"homepage" json:"homepage,omitempty"`
	Docs      string `yaml:"docs" json:"docs,omitempty"`
	Signup    string `yaml:"signup" json:"signup,omitempty"`
	Affiliate string `yaml:"affiliate" json:"affiliate,omitempty"`
}

type Variant struct {
	Name string   `yaml:"name" json:"name"`
	Argv []string `yaml:"argv" json:"argv"`
}

type Launch struct {
	Argv      []string          `yaml:"argv" json:"argv"`
	Env       map[string]string `yaml:"env" json:"env,omitempty"`
	Cwd       string            `yaml:"cwd" json:"cwd,omitempty"`
	ResumeCmd []string          `yaml:"resume_cmd" json:"resume_cmd,omitempty"`
	Shell     string            `yaml:"shell" json:"shell,omitempty"`
	Variants  []Variant         `yaml:"variants" json:"variants,omitempty"`
}

type InstallMethod struct {
	ID        string   `yaml:"id" json:"id"`
	Label     string   `yaml:"label" json:"label"`
	Argv      []string `yaml:"argv" json:"argv,omitempty"`
	Copy      string   `yaml:"copy" json:"copy,omitempty"`
	Notes     string   `yaml:"notes" json:"notes,omitempty"`
	Platforms []string `yaml:"platforms" json:"platforms,omitempty"`
	Mutable   bool     `yaml:"mutable" json:"mutable,omitempty"`
}

type Entry struct {
	ID           string          `yaml:"id" json:"id"`
	Kind         string          `yaml:"kind" json:"kind"` // agent | runtime | model
	Name         string          `yaml:"name" json:"name"`
	Tool         string          `yaml:"tool" json:"tool,omitempty"`
	Publisher    string          `yaml:"publisher" json:"publisher,omitempty"`
	Description  string          `yaml:"description" json:"description,omitempty"`
	Executables  []string        `yaml:"executables" json:"executables,omitempty"`
	Runtime      string          `yaml:"runtime" json:"runtime,omitempty"`
	Model        string          `yaml:"model" json:"model,omitempty"`
	Size         string          `yaml:"size" json:"size,omitempty"`
	License      string          `yaml:"license" json:"license,omitempty"`
	Requirements string          `yaml:"requirements" json:"requirements,omitempty"`
	MinFreeGB    int             `yaml:"min_free_gb" json:"min_free_gb,omitempty"`
	ReviewedAt   string          `yaml:"reviewed_at" json:"reviewed_at,omitempty"`
	Logo         Logo            `yaml:"logo" json:"logo"`
	Links        Links           `yaml:"links" json:"links"`
	Launch       Launch          `yaml:"launch" json:"launch"`
	Install      []InstallMethod `yaml:"install" json:"install"`
	Source       string          `yaml:"-" json:"source"`
}

var (
	idRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,127}$`)
	exeRe   = regexp.MustCompile(`^[a-zA-Z0-9_.+-]{1,128}$`)
	colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	dateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

func decode(r io.Reader, source string, validate bool) ([]*Entry, error) {
	dec := yaml.NewDecoder(r)
	var out []*Entry
	for {
		// Decode through the node tree so empty documents — a trailing
		// `---`, a comment-only doc — are skipped instead of surfacing as
		// zero-value entries that fail validation with an empty id.
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: yaml: %v", ErrInvalidCatalog, err)
		}
		if emptyYAMLDoc(&node) {
			continue
		}
		var e Entry
		if err := node.Decode(&e); err != nil {
			return nil, fmt.Errorf("%w: yaml: %v", ErrInvalidCatalog, err)
		}
		e.Source = source
		if validate {
			if err := e.Validate(); err != nil {
				return nil, err
			}
		}
		out = append(out, &e)
	}
	return out, nil
}

// emptyYAMLDoc reports whether the document holds no content — either a
// bare `---` separator or a comment-only body, both of which yaml.v3
// otherwise materializes as a zero-value struct.
func emptyYAMLDoc(n *yaml.Node) bool {
	if n.Kind == 0 {
		return true
	}
	if n.Kind != yaml.DocumentNode || len(n.Content) == 0 {
		return false
	}
	c := n.Content[0]
	return c.Kind == yaml.ScalarNode && c.Tag == "!!null"
}

// Builtin returns the embedded catalog in file order.
func Builtin() ([]*Entry, error) {
	f, err := builtinFS.Open("agents.yaml")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return decode(f, "builtin", true)
}

// DecodeCustom parses one operator catalog stream.
func DecodeCustom(r io.Reader) ([]*Entry, error) { return decode(r, "custom", false) }

func mergeEntry(base, custom *Entry) *Entry {
	out := *custom
	if len(out.Executables) == 0 {
		out.Executables = base.Executables
	}
	if out.Tool == "" {
		out.Tool = base.Tool
	}
	if out.Publisher == "" {
		out.Publisher = base.Publisher
	}
	if out.Description == "" {
		out.Description = base.Description
	}
	if out.Runtime == "" {
		out.Runtime = base.Runtime
	}
	if out.Model == "" {
		out.Model = base.Model
	}
	if out.Size == "" {
		out.Size = base.Size
	}
	if out.ReviewedAt == "" {
		out.ReviewedAt = base.ReviewedAt
	}
	if out.Requirements == "" {
		out.Requirements = base.Requirements
	}
	if out.License == "" {
		out.License = base.License
	}
	if out.MinFreeGB == 0 {
		out.MinFreeGB = base.MinFreeGB
	}
	if out.Logo.Src == "" {
		out.Logo.Src = base.Logo.Src
	}
	if out.Logo.Alt == "" {
		out.Logo.Alt = base.Logo.Alt
	}
	if out.Logo.Fallback == "" {
		out.Logo.Fallback = base.Logo.Fallback
	}
	if out.Logo.Color == "" {
		out.Logo.Color = base.Logo.Color
	}
	if out.Links.Homepage == "" {
		out.Links.Homepage = base.Links.Homepage
	}
	if out.Links.Docs == "" {
		out.Links.Docs = base.Links.Docs
	}
	if out.Links.Signup == "" {
		out.Links.Signup = base.Links.Signup
	}
	if out.Links.Affiliate == "" {
		out.Links.Affiliate = base.Links.Affiliate
	}
	if len(out.Launch.Argv) == 0 && out.Launch.Shell == "" {
		out.Launch = base.Launch
	}
	if len(out.Install) == 0 {
		out.Install = base.Install
	}
	out.Source = custom.Source
	return &out
}

// Merge overlays custom entries by id: empty nested fields inherit the
// builtin so small affiliate/metadata overlays need not copy whole entries.
func Merge(base, extra []*Entry) []*Entry {
	pos := map[string]int{}
	out := make([]*Entry, len(base))
	copy(out, base)
	for i, e := range out {
		pos[e.ID] = i
	}
	for _, e := range extra {
		if i, ok := pos[e.ID]; ok {
			out[i] = mergeEntry(out[i], e)
			continue
		}
		pos[e.ID] = len(out)
		out = append(out, e)
	}
	return out
}

func validHTTPS(u string) bool {
	if u == "" {
		return true
	}
	p, err := url.Parse(u)
	return err == nil && p.Scheme == "https" && p.Host != ""
}

func validLogoSrc(src string) bool {
	return src == "" || (strings.HasPrefix(src, "/agent-logos/") && strings.HasSuffix(src, ".svg") && !strings.Contains(src, ".."))
}

func checkArgv(where string, argv []string) error {
	if len(argv) > 64 {
		return fmt.Errorf("%w: %s argv too long", ErrInvalidCatalog, where)
	}
	for i, a := range argv {
		if len(a) == 0 || len(a) > 4096 {
			return fmt.Errorf("%w: %s argv[%d] invalid length", ErrInvalidCatalog, where, i)
		}
	}
	return nil
}

// ValidateSet checks cross-entry invariants after decoding/merging.
func ValidateSet(entries []*Entry) error {
	seen := map[string]bool{}
	runtimes := map[string]bool{}
	for _, e := range entries {
		if seen[e.ID] {
			return fmt.Errorf("%w: duplicate entry id %s", ErrInvalidCatalog, e.ID)
		}
		seen[e.ID] = true
		if e.Kind == "runtime" {
			runtimes[e.ID] = true
		}
	}
	for _, e := range entries {
		if e.Kind == "model" && !runtimes[e.Runtime] {
			return fmt.Errorf("%w: %s: unknown runtime %s", ErrInvalidCatalog, e.ID, e.Runtime)
		}
	}
	return nil
}

// Validate enforces the declarative/catalog safety contract. It deliberately
// rejects remote logos and non-HTTPS links rather than merely ignoring them.
func (e *Entry) Validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s: %s", ErrInvalidCatalog, e.ID, fmt.Sprintf(format, args...))
	}
	if !idRe.MatchString(e.ID) {
		return bad("id must be lowercase dotted/dashed")
	}
	switch e.Kind {
	case "agent", "runtime", "model":
	default:
		return bad("kind must be agent|runtime|model")
	}
	if strings.TrimSpace(e.Name) == "" {
		return bad("name required")
	}
	if e.Kind == "model" && (e.Runtime == "" || e.Model == "") {
		return bad("model entries require runtime + model")
	}
	if e.ReviewedAt != "" && !dateRe.MatchString(e.ReviewedAt) {
		return bad("reviewed_at must be YYYY-MM-DD")
	}
	if e.MinFreeGB < 0 || e.MinFreeGB > 4096 {
		return bad("min_free_gb out of range")
	}
	if len(e.License) > 160 || len(e.Requirements) > 256 {
		return bad("license/requirements too long")
	}
	for _, x := range e.Executables {
		if !exeRe.MatchString(x) {
			return bad("executable %q must be a bare binary name", x)
		}
	}
	if !validLogoSrc(e.Logo.Src) {
		return bad("logo.src must be a local /agent-logos/*.svg asset")
	}
	if e.Logo.Color != "" && !colorRe.MatchString(e.Logo.Color) {
		return bad("logo.color must be #rrggbb")
	}
	for name, u := range map[string]string{
		"homepage": e.Links.Homepage, "docs": e.Links.Docs,
		"signup": e.Links.Signup, "affiliate": e.Links.Affiliate,
	} {
		if !validHTTPS(u) {
			return bad("links.%s must be HTTPS", name)
		}
	}
	if err := checkArgv("launch", e.Launch.Argv); err != nil {
		return err
	}
	if err := checkArgv("resume", e.Launch.ResumeCmd); err != nil {
		return err
	}
	seenVar := map[string]bool{}
	for _, v := range e.Launch.Variants {
		if strings.TrimSpace(v.Name) == "" || len(v.Name) > 64 || seenVar[v.Name] {
			return bad("variant names required and unique")
		}
		seenVar[v.Name] = true
		if len(v.Argv) == 0 {
			return bad("variant %s argv[0] required", v.Name)
		}
		if err := checkArgv("variant "+v.Name, v.Argv); err != nil {
			return err
		}
	}
	seenMethod := map[string]bool{}
	for _, m := range e.Install {
		if !idRe.MatchString(m.ID) || seenMethod[m.ID] {
			return bad("install method ids required and unique")
		}
		seenMethod[m.ID] = true
		if strings.TrimSpace(m.Label) == "" {
			return bad("install method %s label required", m.ID)
		}
		if len(m.Argv) == 0 && strings.TrimSpace(m.Copy) == "" {
			return bad("install method %s needs argv or copy", m.ID)
		}
		if len(m.Argv) > 0 {
			if strings.TrimSpace(m.Argv[0]) == "" {
				return bad("install method %s argv[0] required", m.ID)
			}
			// Lint, not a security boundary: the catalog is operator-curated,
			// so this catches accidents rather than attacks. Shells are the
			// shell-string shape §13 forbids; the privilege wrappers (sudo,
			// doas, su) contradict every method's "do not use sudo" contract;
			// the indirection wrappers (env, nice, nohup, stdbuf, xargs,
			// busybox) trivially re-introduce all of the above as argv[1].
			switch strings.ToLower(filepath.Base(m.Argv[0])) {
			case "sh", "bash", "zsh", "fish", "cmd", "powershell", "pwsh", "dash", "busybox":
				return bad("install method %s must be a direct package-manager/runtime argv, not a shell wrapper", m.ID)
			case "sudo", "doas", "su":
				return bad("install method %s must not elevate — installs run as the session user", m.ID)
			case "env", "nice", "nohup", "stdbuf", "xargs":
				return bad("install method %s must name the package manager directly, not an indirection wrapper", m.ID)
			}
			if err := checkArgv("install "+m.ID, m.Argv); err != nil {
				return err
			}
		}
		for _, p := range m.Platforms {
			switch p {
			case "linux", "darwin", "windows", "freebsd":
			default:
				return bad("install method %s unknown platform %q", m.ID, p)
			}
		}
	}
	return nil
}
