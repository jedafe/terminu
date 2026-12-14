// Ref: .teos/sections/15-remote-node-daemon.md — bounded metadata-only
// diagnostic journals: per-file byte cap, file-count rotation, never
// terminal payload, secrets, or argv/env values. The writer enforces
// bounds mechanically; content discipline is the caller's contract.
package journal

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Writer is a bounded rotating file writer. Rotation renames
// <name>.log → <name>.1.log … dropping the oldest beyond the file-count
// bound. It is io.Writer so it can back a slog handler.
type Writer struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	maxFiles int
	f        *os.File
	size     int64
	err      error
}

// Open creates/append-opens the journal under dir with mode 0600. The
// directory is created 0700 — node state is never world-accessible.
func Open(dir, name string, maxKB, maxFiles int) (*Writer, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Writer{
		path: path, maxBytes: int64(maxKB) * 1024, maxFiles: maxFiles,
		f: f, size: st.Size(),
	}, nil
}

// Write appends, rotating first when the line would cross the cap.
// Writes are whole-line oriented: one Write call is one record.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	if w.size+int64(len(p)) > w.maxBytes && w.size > 0 {
		if err := w.rotateLocked(); err != nil {
			w.err = err
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	if err != nil {
		w.err = err
	}
	return n, err
}

func (w *Writer) rotateLocked() error {
	w.f.Close()
	// shift .N-1 → .N up to the bound, then base → .1
	for i := w.maxFiles - 1; i >= 1; i-- {
		src := rotated(w.path, i)
		dst := rotated(w.path, i+1)
		if i+1 > w.maxFiles {
			os.Remove(src)
			continue
		}
		os.Rename(src, dst) // missing files are fine
	}
	if w.maxFiles >= 1 {
		os.Rename(w.path, rotated(w.path, 1))
	} else {
		os.Remove(w.path)
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w.f = f
	w.size = 0
	return nil
}

func rotated(path string, i int) string {
	return fmt.Sprintf("%s.%d.log", path[:len(path)-len(".log")], i)
}

// Close flushes and closes the current file.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
