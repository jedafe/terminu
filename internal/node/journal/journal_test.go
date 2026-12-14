package journal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotationBound(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, "test", 1, 2) // 1 KiB files, 2 rotations
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer w.Close()
	line := strings.Repeat("x", 700) + "\n"
	for i := 0; i < 10; i++ {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	// at most base + 2 rotations may exist
	if len(entries) > 3 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("files = %v — rotation bound broken", names)
	}
	for _, e := range entries {
		st, _ := e.Info()
		if st.Size() > 1024 {
			t.Fatalf("%s size %d exceeds cap", e.Name(), st.Size())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "test.log")); err != nil {
		t.Fatalf("base journal missing: %v", err)
	}
}

func TestModePrivate(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, "priv", 1, 1)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	w.Write([]byte("hello\n"))
	w.Close()
	st, err := os.Stat(filepath.Join(dir, "priv.log"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm() != 0600 {
		t.Fatalf("mode = %o want 0600", st.Mode().Perm())
	}
}
