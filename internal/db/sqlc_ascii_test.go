package db

import (
	"os"
	"path/filepath"
	"testing"
)

// sqlc v1.31.1's SQLite query splitter misaligns byte offsets when query
// files contain multibyte characters in comments; generated constants can be
// silently corrupted. Keep query files ASCII-only (see sqlite migration
// naming convention).
func TestSQLCQueryFilesAreASCII(t *testing.T) {
	files, err := filepath.Glob("queries/*.sql")
	if err != nil {
		t.Fatalf("glob queries: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no sqlc query files found")
	}
	for _, name := range files {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for i, b := range body {
			if b > 0x7f {
				t.Fatalf("%s byte %d is non-ASCII", name, i)
			}
		}
	}
}
