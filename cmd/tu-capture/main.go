// Ref: .teos/specs/adapter-design.md §8 — fixtures are real transcripts,
// not hypotheses. tu-capture records a command's PTY session as an
// asciinema-v2 .cast at fixtures/<tool>/<version>/<scenario>.cast:
//
//	tu-capture out.cast -- claude
//
// …run the wait scenario, answer or Ctrl-D to end — the output stream
// lands in the exact format ReplayCast feeds adapters, so a captured
// transcript becomes a regression fixture verbatim.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

type header struct {
	Version   int    `json:"version"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Timestamp int64  `json:"timestamp"`
	Env       envVar `json:"env"`
}
type envVar struct {
	Term string `json:"TERM"`
}

func main() {
	args := os.Args[1:]
	if len(args) < 3 || args[1] != "--" {
		fmt.Fprintln(os.Stderr, "usage: tu-capture <out.cast> -- <cmd> [args...]")
		os.Exit(2)
	}
	out := args[0]
	cmd := exec.Command(args[2], args[3:]...)
	cmd.Env = os.Environ()

	cols, rows := 80, 24
	if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
		cols, rows = w, h
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		os.Exit(1)
	}
	defer func() { _ = ptmx.Close() }()

	// Raw stdin — the operator drives the TUI exactly as a user would.
	if term.IsTerminal(int(os.Stdin.Fd())) {
		old, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err == nil {
			defer func() { _ = term.Restore(int(os.Stdin.Fd()), old) }()
		}
	}
	// Resize follows the operator's terminal — TUI layouts redraw.
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGWINCH)
	go func() {
		for range sigc {
			if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
				_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
			}
		}
	}()
	go func() { _, _ = copyErr(ptmx, os.Stdin) }()

	if dir := filepath.Dir(out); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "create fixture dir:", err)
			os.Exit(1)
		}
	}
	f, err := os.Create(out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "create:", err)
		os.Exit(1)
	}
	w := bufio.NewWriter(f)
	start := time.Now()
	writeJSONLine(w, header{
		Version: 2, Width: cols, Height: rows,
		Timestamp: start.Unix(), Env: envVar{Term: os.Getenv("TERM")},
	})

	// Output loop: pty → stdout + cast events. Chunks record as-read —
	// timing matters less than exact bytes for fixture replay.
	buf := make([]byte, 4096)
	for {
		n, rerr := ptmx.Read(buf)
		if n > 0 {
			data := string(buf[:n])
			_, _ = os.Stdout.Write(buf[:n])
			writeJSONLine(w, [3]any{time.Since(start).Seconds(), "o", data})
		}
		if rerr != nil {
			break
		}
	}
	_ = cmd.Wait()
	_ = w.Flush()
	_ = f.Close()
	fmt.Fprintf(os.Stderr, "\ncaptured → %s\n", out)
}

func writeJSONLine(w *bufio.Writer, v any) {
	b, _ := json.Marshal(v)
	_, _ = w.Write(b)
	_ = w.WriteByte('\n')
	// Timely flush — a Ctrl-C capture keeps everything already written.
	_ = w.Flush()
}

func copyErr(dst *os.File, src *os.File) (int64, error) {
	buf := make([]byte, 1024)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				if strings.Contains(werr.Error(), "closed") {
					return total, werr
				}
			}
			total += int64(n)
		}
		if err != nil {
			return total, err
		}
	}
}
