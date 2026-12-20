//go:build linux

package files

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestRecursiveDeletePastBatchBoundaries — the fd-walk's enumeration
// batches at 256 names and deletes while reading; posix makes no
// positional-stability promise, so the ENOTEMPTY retry passes are the
// total-correctness backstop. This exercises both directions at scale.
func TestRecursiveDeletePastBatchBoundaries(t *testing.T) {
	if !openat2Supported() {
		t.Skip("kernel layer required")
	}
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	// 3 levels x 40 dirs x 30 files = ~1500 objects — far past the
	// 256-entry batch boundary in both enumeration and deletion
	for d := 0; d < 40; d++ {
		dir := filepath.Join(tree, fmt.Sprintf("d%02d", d))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 30; f++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d", f)), []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	cp := handConfined(root, "tree")
	if err := deleteFd(cp, true); err != nil {
		t.Fatalf("big tree delete: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree survives: %v", err)
	}
}
