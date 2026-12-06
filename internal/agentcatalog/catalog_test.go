package agentcatalog

import (
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinCatalogValid(t *testing.T) {
	entries, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 10 {
		t.Fatalf("builtin entries = %d", len(entries))
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[e.ID] {
			t.Fatalf("duplicate id %s", e.ID)
		}
		seen[e.ID] = true
		if e.Logo.Src == "" {
			t.Fatalf("%s missing local logo", e.ID)
		}
	}
}

func TestMergeOverride(t *testing.T) {
	base := []*Entry{{ID: "one", Kind: "agent", Name: "one"}, {ID: "two", Kind: "agent", Name: "two"}}
	extra := []*Entry{{ID: "two", Kind: "agent", Name: "custom"}}
	got := Merge(base, extra)
	if got[1].Name != "custom" || len(got) != 2 {
		t.Fatalf("merge = %#v", got)
	}
}

func TestValidationRejectsRemoteLogoAndHTTPAffiliate(t *testing.T) {
	e := &Entry{ID: "bad", Kind: "agent", Name: "bad", Logo: Logo{Src: "https://example.com/x.svg"}}
	if err := e.Validate(); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("remote logo err = %v", err)
	}
	e = &Entry{ID: "bad", Kind: "agent", Name: "bad", Links: Links{Affiliate: "http://example.com"}}
	if err := e.Validate(); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("http affiliate err = %v", err)
	}
}

func TestDecodeCustom(t *testing.T) {
	entries, err := DecodeCustom(strings.NewReader("id: x\nkind: agent\nname: X\n"))
	if err != nil || len(entries) != 1 || entries[0].Source != "custom" {
		t.Fatalf("decode = %v %#v", err, entries)
	}
}

func TestValidationRejectsShellInstallWrapper(t *testing.T) {
	e := &Entry{
		ID: "bad", Kind: "agent", Name: "bad",
		Install: []InstallMethod{{ID: "x", Label: "x", Argv: []string{"bash", "-c", "curl x | sh"}}},
	}
	if err := e.Validate(); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("shell wrapper err = %v", err)
	}
}

func TestBuiltinLogoAssetsExist(t *testing.T) {
	entries, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		path := filepath.Join("..", "..", "apps", "web", "static", filepath.FromSlash(e.Logo.Src))
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s logo %s: %v", e.ID, e.Logo.Src, err)
		}
		var doc any
		if err := xml.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s logo %s invalid xml: %v", e.ID, e.Logo.Src, err)
		}
	}
}

func TestMergeInheritsNestedFields(t *testing.T) {
	base := []*Entry{{ID: "one", Kind: "agent", Name: "one", Executables: []string{"one"}, Logo: Logo{Src: "/agent-logos/one.svg"}, Launch: Launch{Argv: []string{"one"}}, Install: []InstallMethod{{ID: "x", Label: "x", Argv: []string{"one"}}}}}
	extra := []*Entry{{ID: "one", Kind: "agent", Name: "one", Links: Links{Affiliate: "https://example.com/ref"}}}
	got := Merge(base, extra)[0]
	if got.Links.Affiliate == "" || len(got.Install) != 1 || len(got.Launch.Argv) != 1 || got.Logo.Src == "" {
		t.Fatalf("inherited merge = %#v", got)
	}
}

func TestLoadPartialAffiliateOverlay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "overlay.yaml")
	body := `id: devin
kind: agent
name: Devin CLI
links:
  affiliate: https://example.com/ref
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.ID == "devin" {
			if e.Links.Affiliate != "https://example.com/ref" || len(e.Install) == 0 || len(e.Launch.Argv) == 0 {
				t.Fatalf("overlay merge = %#v", e)
			}
			return
		}
	}
	t.Fatal("devin missing")
}

func TestValidateSetRejectsUnknownModelRuntime(t *testing.T) {
	entries := []*Entry{{ID: "m", Kind: "model", Name: "m", Runtime: "missing", Model: "x"}}
	if err := ValidateSet(entries); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadPartialModelOverlay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "overlay.yaml")
	body := `id: lms-llama31-8b
kind: model
name: Llama 3.1 8B
links:
  affiliate: https://example.com/model-ref
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.ID == "lms-llama31-8b" {
			if e.Runtime != "lmstudio" || e.Model == "" || e.Links.Affiliate == "" {
				t.Fatalf("model overlay = %#v", e)
			}
			return
		}
	}
	t.Fatal("model missing")
}

func TestDecodeSkipsEmptyDocuments(t *testing.T) {
	y := "id: x\nkind: agent\nname: X\n---\n# just a comment\n---\n\n---\nid: y\nkind: agent\nname: Y\n"
	entries, err := DecodeCustom(strings.NewReader(y))
	if err != nil {
		t.Fatalf("decode err = %v", err)
	}
	if len(entries) != 2 || entries[0].ID != "x" || entries[1].ID != "y" {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestLoadToleratesTrailingSeparatorAndCommentOnlyDocs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "overlay.yaml")
	body := `# operator overlay — leading comment

---
id: devin
kind: agent
name: Devin CLI
links:
  affiliate: https://example.com/ref
---
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := Load(path)
	if err != nil {
		t.Fatalf("load err = %v", err)
	}
	for _, e := range entries {
		if e.ID == "devin" && e.Links.Affiliate == "https://example.com/ref" {
			return
		}
	}
	t.Fatal("overlay did not apply")
}

func TestValidationRejectsPrivilegeAndIndirectionWrappers(t *testing.T) {
	for _, exe := range []string{"sudo", "doas", "su", "env", "nice", "xargs", "/usr/bin/sudo", "dash", "busybox"} {
		e := &Entry{
			ID: "bad", Kind: "agent", Name: "bad",
			Install: []InstallMethod{{ID: "x", Label: "x", Argv: []string{exe, "npm", "install", "-g", "y"}}},
		}
		if err := e.Validate(); !errors.Is(err, ErrInvalidCatalog) {
			t.Fatalf("%s wrapper err = %v", exe, err)
		}
	}
}
