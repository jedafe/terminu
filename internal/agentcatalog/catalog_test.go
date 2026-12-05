package agentcatalog

import (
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
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s logo %s: %v", e.ID, e.Logo.Src, err)
		}
	}
}
