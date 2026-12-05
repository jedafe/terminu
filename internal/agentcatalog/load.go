package agentcatalog

import (
	"fmt"
	"os"
)

// Load reads builtin entries and, when path is set, overlays the operator's
// YAML stream. A missing/unreadable custom file is loud — silently dropping
// affiliate/catalog edits would make the gallery lie about its configuration.
func Load(path string) ([]*Entry, error) {
	base, err := Builtin()
	if err != nil {
		return nil, err
	}
	if path == "" {
		return base, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("agent catalog: %w", err)
	}
	defer func() { _ = f.Close() }()
	extra, err := DecodeCustom(f)
	if err != nil {
		return nil, err
	}
	return Merge(base, extra), nil
}
