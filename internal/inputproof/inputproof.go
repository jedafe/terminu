// Ref: .teos/adr/ADR-009-prompt-action-input-path.md,
// .teos/specs/adapter-design.md §8 — exact-input proof harness.
// A screen fixture proves extraction only. This package runs a real tool
// binary under a real PTY, waits for the adapter's own detection, writes
// the exact bytes that adapter emitted for one option, and verifies the
// externally observable outcome before InputVerifiedAt may be set.
package inputproof

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/screen"
)

// Scenario is one exact-input proof. Setup steps may use human-equivalent
// keystrokes to reach the prompt, but the proofed write is always the
// adapter's own PromptOption.Input for the selected target option.
type Scenario struct {
	Name      string            `json:"name"`
	Tool      string            `json:"tool"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Cols      int               `json:"cols,omitempty"`
	Rows      int               `json:"rows,omitempty"`
	Setup     []SetupStep       `json:"setup,omitempty"`
	Prompt    PromptSelector    `json:"prompt"`
	Option    OptionSelector    `json:"option"`
	Expect    Expectation       `json:"expect"`
	TimeoutMS int               `json:"timeout_ms,omitempty"`
}

// SetupStep waits for a prompt or literal screen text, then writes raw
// setup bytes. Setup bytes are not proof evidence; they only put the real
// binary into the state whose option is being proved.
type SetupStep struct {
	WaitPrompt *PromptSelector `json:"wait_prompt,omitempty"`
	WaitText   string          `json:"wait_text,omitempty"`
	Send       string          `json:"send"`
}

// PromptSelector identifies the adapter match that owns the proofed
// option. Empty fields are wildcards; title matching is case-insensitive
// containment so surrounding box chrome does not make scenarios brittle.
type PromptSelector struct {
	Kind          string `json:"kind,omitempty"`
	TitleContains string `json:"title_contains,omitempty"`
}

// OptionSelector chooses one option by zero-based index, optionally
// cross-checked against its label. An index is required so a reordered
// prompt cannot silently prove a different answer.
type OptionSelector struct {
	Index         int    `json:"index"`
	LabelContains string `json:"label_contains,omitempty"`
}

// Expectation is the externally visible postcondition. All non-zero
// fields must hold before the timeout expires.
type Expectation struct {
	TextContains string `json:"text_contains,omitempty"`
	TextAbsent   string `json:"text_absent,omitempty"`
	PromptGone   bool   `json:"prompt_gone,omitempty"`
	Exit         bool   `json:"exit,omitempty"`
	ExitCode     *int   `json:"exit_code,omitempty"`
	TimeoutMS    int    `json:"timeout_ms,omitempty"`
}

// Proof is the machine-readable artifact emitted for a passing run.
// Text excerpts are visible-screen snapshots, not scrollback captures;
// they are evidence for review and intentionally bounded.
type Proof struct {
	Name                string      `json:"name"`
	Tool                string      `json:"tool"`
	Binary              string      `json:"binary"`
	BinarySHA256        string      `json:"binary_sha256"`
	BinaryVersion       string      `json:"binary_version"`
	PinConstraint       string      `json:"pin_constraint"`
	VersionSatisfiesPin bool        `json:"version_satisfies_pin"`
	PromptTitle         string      `json:"prompt_title"`
	OptionIndex         int         `json:"option_index"`
	OptionLabel         string      `json:"option_label"`
	Input               string      `json:"input"`
	InputHex            string      `json:"input_hex"`
	StartedAt           time.Time   `json:"started_at"`
	DurationMS          int64       `json:"duration_ms"`
	Expect              Expectation `json:"expect"`
	Exited              bool        `json:"exited"`
	ExitCode            int         `json:"exit_code"`
	BeforeText          string      `json:"before_text,omitempty"`
	AfterText           string      `json:"after_text,omitempty"`
}

// Options controls one run. Adapter is normally nil, meaning the curated
// adapter registered for Scenario.Tool; tests may inject a narrow fake.
type Options struct {
	Binary  string
	Adapter adapter.Adapter
	// DisableVersionProbe exists only for unit tests of non-versioned
	// synthetic targets. Real pinned proofs always probe the binary version.
	DisableVersionProbe bool
	// CastPath optionally records the proof as asciinema-v2, including
	// setup/proof input events. The artifact may contain sensitive screen
	// content and must be reviewed/sanitized before committing.
	CastPath string
}

const (
	defaultCols          = 100
	defaultRows          = 30
	defaultWait          = 12 * time.Second
	defaultExpectWait    = 8 * time.Second
	versionProbeTimeout  = 3 * time.Second
	pollInterval         = 25 * time.Millisecond
	maxScreenExcerptRune = 12000
)

// Run executes one scenario and returns proof only when the adapter's
// exact input bytes produce every requested postcondition. Any mismatch,
// timeout, missing input, wrong version, or process error fails the proof.
func Run(ctx context.Context, sc Scenario, opts Options) (proof *Proof, err error) {
	if err := validateScenario(sc); err != nil {
		return nil, err
	}
	if opts.Binary == "" {
		return nil, errors.New("binary is required")
	}
	binary, err := filepath.Abs(opts.Binary)
	if err != nil {
		return nil, err
	}
	if resolved, rerr := filepath.EvalSymlinks(binary); rerr == nil {
		binary = resolved
	}
	if st, err := os.Stat(binary); err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("binary %s is not executable", binary)
	}

	ad := opts.Adapter
	if ad == nil {
		ad = adapter.ForTool(sc.Tool)
	}
	if ad == nil {
		return nil, fmt.Errorf("no curated adapter for %s", sc.Tool)
	}
	pin := ad.Pin()
	version := ""
	if !opts.DisableVersionProbe {
		version = probeVersion(ctx, binary)
		if version == "" {
			return nil, fmt.Errorf("could not probe a version from %s", binary)
		}
		if !adapter.Satisfies(pin.Constraint, version) {
			return nil, fmt.Errorf("binary version %s does not satisfy pin constraint %q", version, pin.Constraint)
		}
	}

	cols, rows := sc.Cols, sc.Rows
	if cols <= 0 {
		cols = defaultCols
	}
	if rows <= 0 {
		rows = defaultRows
	}
	started := time.Now()
	scr := screen.New(cols, rows, 200)
	var recorder *castRecorder
	if opts.CastPath != "" {
		recorder, err = newCastRecorder(opts.CastPath, cols, rows)
		if err != nil {
			return nil, err
		}
		defer func() {
			if cerr := recorder.Close(); err == nil && cerr != nil {
				err = cerr
			}
		}()
	}
	h, cleanup, err := spawn(ctx, binary, sc, cols, rows, scr, recorder)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	wait := durationMS(sc.TimeoutMS, defaultWait)
	dctx := &adapter.SessionCtx{ScanBottomRows: 12, Trigger: "input-proof"}
	for i, step := range sc.Setup {
		if step.WaitText != "" {
			if err := waitFor(ctx, wait, func() bool {
				return strings.Contains(snapshotText(scr), step.WaitText)
			}); err != nil {
				return nil, fmt.Errorf("setup %d waiting for text %q: %w", i, step.WaitText, err)
			}
		}
		if step.WaitPrompt != nil {
			if _, err := waitPrompt(ctx, scr, ad, dctx, *step.WaitPrompt, wait); err != nil {
				return nil, fmt.Errorf("setup %d waiting for prompt: %w; %s", i, err, h.diagnostic(scr))
			}
		}
		if step.Send == "" {
			return nil, fmt.Errorf("setup %d has empty send bytes", i)
		}
		if err := h.writeString(step.Send); err != nil {
			return nil, fmt.Errorf("setup %d write: %w", i, err)
		}
	}

	match, err := waitPrompt(ctx, scr, ad, dctx, sc.Prompt, wait)
	if err != nil {
		return nil, fmt.Errorf("target prompt: %w; %s", err, h.diagnostic(scr))
	}
	opt, err := selectOption(match, sc.Option)
	if err != nil {
		return nil, err
	}
	if opt.Input == "" {
		return nil, fmt.Errorf("adapter emitted no exact input for option %d (%q)", sc.Option.Index, opt.Label)
	}
	before := excerpt(snapshotText(scr), maxScreenExcerptRune)
	if err := h.writeString(opt.Input); err != nil {
		return nil, fmt.Errorf("proof input write: %w", err)
	}

	expectWait := durationMS(sc.Expect.TimeoutMS, defaultExpectWait)
	met := func() bool { return expectationMet(scr, ad, dctx, sc, h) }
	if err := waitFor(ctx, expectWait, met); err != nil {
		return nil, fmt.Errorf("postcondition not met after exact input %q: %w", opt.Input, err)
	}

	proof = &Proof{
		Name: sc.Name, Tool: sc.Tool, Binary: binary,
		BinarySHA256: sha256File(binary), BinaryVersion: version, PinConstraint: pin.Constraint,
		VersionSatisfiesPin: version != "" && adapter.Satisfies(pin.Constraint, version),
		PromptTitle:         match.Prompt.Title,
		OptionIndex:         sc.Option.Index, OptionLabel: opt.Label, Input: opt.Input, InputHex: hex.EncodeToString([]byte(opt.Input)),
		StartedAt: started, DurationMS: time.Since(started).Milliseconds(),
		Expect: sc.Expect, Exited: h.exited(), ExitCode: h.exitCode(),
		BeforeText: before, AfterText: excerpt(snapshotText(scr), maxScreenExcerptRune),
	}
	return proof, nil
}

func validateScenario(sc Scenario) error {
	if sc.Name == "" {
		return errors.New("scenario name is required")
	}
	if sc.Tool == "" {
		return errors.New("scenario tool is required")
	}
	if sc.Option.Index < 0 {
		return errors.New("scenario option.index is required")
	}
	if sc.Expect.TextContains == "" && sc.Expect.TextAbsent == "" && !sc.Expect.PromptGone && !sc.Expect.Exit {
		return errors.New("scenario expect must contain at least one postcondition")
	}
	for i, step := range sc.Setup {
		if step.WaitPrompt == nil && step.WaitText == "" {
			return fmt.Errorf("setup %d needs wait_prompt or wait_text", i)
		}
	}
	return nil
}

func durationMS(ms int, fallback time.Duration) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return fallback
}

func matchesSelector(m *adapter.StateMatch, sel PromptSelector) bool {
	if m == nil || m.Prompt == nil || m.State != domain.StateWaitingForInput {
		return false
	}
	if sel.Kind != "" && string(m.Kind) != sel.Kind {
		return false
	}
	if sel.TitleContains != "" && !strings.Contains(strings.ToLower(m.Prompt.Title), strings.ToLower(sel.TitleContains)) {
		return false
	}
	return true
}

func waitPrompt(ctx context.Context, scr *screen.Screen, ad adapter.Adapter, dctx *adapter.SessionCtx, sel PromptSelector, wait time.Duration) (*adapter.StateMatch, error) {
	var out *adapter.StateMatch
	err := waitFor(ctx, wait, func() bool {
		m := ad.Detect(scr.Freeze(), dctx)
		if matchesSelector(m, sel) {
			out = m
			return true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func selectOption(m *adapter.StateMatch, sel OptionSelector) (adapter.PromptOption, error) {
	if m == nil || m.Prompt == nil {
		return adapter.PromptOption{}, errors.New("target prompt has no prompt payload")
	}
	if sel.Index >= len(m.Prompt.Options) {
		return adapter.PromptOption{}, fmt.Errorf("option index %d out of range (%d options)", sel.Index, len(m.Prompt.Options))
	}
	opt := m.Prompt.Options[sel.Index]
	if sel.LabelContains != "" && !strings.Contains(strings.ToLower(opt.Label), strings.ToLower(sel.LabelContains)) {
		return adapter.PromptOption{}, fmt.Errorf("option %d label %q does not contain %q", sel.Index, opt.Label, sel.LabelContains)
	}
	return opt, nil
}

func expectationMet(scr *screen.Screen, ad adapter.Adapter, dctx *adapter.SessionCtx, sc Scenario, h *ptyHarness) bool {
	exp := sc.Expect
	if exp.Exit {
		if !h.exited() {
			return false
		}
		if exp.ExitCode != nil && h.exitCode() != *exp.ExitCode {
			return false
		}
	}
	text := ""
	if exp.TextContains != "" || exp.TextAbsent != "" {
		text = snapshotText(scr)
	}
	if exp.TextContains != "" && !strings.Contains(text, exp.TextContains) {
		return false
	}
	if exp.TextAbsent != "" && strings.Contains(text, exp.TextAbsent) {
		return false
	}
	if exp.PromptGone && matchesSelector(ad.Detect(scr.Freeze(), dctx), sc.Prompt) {
		return false
	}
	return true
}

func waitFor(ctx context.Context, wait time.Duration, fn func() bool) error {
	deadline := time.Now().Add(wait)
	for {
		if fn() {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func snapshotText(scr *screen.Screen) string {
	// One frozen frame — the row-by-row read this replaced could splice
	// lines from different frames into the recorded artifact text.
	f := scr.Freeze()
	_, rows := f.Size()
	lines := make([]string, 0, rows)
	for y := 0; y < rows; y++ {
		lines = append(lines, f.RowText(y))
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func excerpt(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n…"
}

// ptyHarness owns the child process, terminal query responder, and exit
// state. The screen itself is synchronized; only process state needs mu.
type ptyHarness struct {
	cmd  *exec.Cmd
	ptmx *os.File

	writeMu         sync.Mutex
	mu              sync.Mutex
	recorder        *castRecorder
	rawTail         []byte
	queriesAnswered *atomic.Int64
	exitedFlag      bool
	exitCodeValue   int
	waitErr         error
}

func prepareSandbox() (root, home, work string, err error) {
	root, err = os.MkdirTemp("", "tu-input-proof-")
	if err != nil {
		return "", "", "", err
	}
	home = filepath.Join(root, "home")
	work = filepath.Join(root, "work")
	for _, dir := range []string{home, work, filepath.Join(home, ".config"), filepath.Join(home, ".local", "share"), filepath.Join(home, ".cache")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return "", "", "", err
		}
	}
	return root, home, work, nil
}

func spawn(ctx context.Context, binary string, sc Scenario, cols, rows int, scr *screen.Screen, recorder *castRecorder) (*ptyHarness, func(), error) {
	root, home, work, err := prepareSandbox()
	if err != nil {
		return nil, nil, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, binary, sc.Args...)
	cmd.Dir = work
	cmd.Env = isolatedEnv(home, root, sc.Env)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		cancel()
		_ = os.RemoveAll(root)
		return nil, nil, err
	}
	h := &ptyHarness{cmd: cmd, ptmx: ptmx, exitCodeValue: -1, recorder: recorder}
	responder := &terminalResponder{}
	var queriesAnswered atomic.Int64
	h.queriesAnswered = &queriesAnswered
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				h.appendRaw(chunk)
				if h.recorder != nil {
					h.recorder.event("o", string(chunk))
				}
				_, _ = scr.Write(chunk)
				responder.feed(chunk, scr, func(resp []byte) {
					if werr := h.writeTerminalResponse(resp); werr == nil {
						queriesAnswered.Add(1)
					}
				})
			}
			if rerr != nil {
				return
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		h.mu.Lock()
		h.exitedFlag = true
		h.waitErr = err
		if cmd.ProcessState != nil {
			h.exitCodeValue = cmd.ProcessState.ExitCode()
		}
		h.mu.Unlock()
	}()

	cleanup := func() {
		cancel()
		_ = ptmx.Close()
		h.mu.Lock()
		done := h.exitedFlag
		h.mu.Unlock()
		if !done && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			h.mu.Lock()
			done = h.exitedFlag
			h.mu.Unlock()
			if done {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = os.RemoveAll(root)
	}
	return h, cleanup, nil
}

func (h *ptyHarness) appendRaw(chunk []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rawTail = append(h.rawTail, chunk...)
	if len(h.rawTail) > 8192 {
		h.rawTail = append([]byte(nil), h.rawTail[len(h.rawTail)-8192:]...)
	}
}

func (h *ptyHarness) diagnostic(scr *screen.Screen) string {
	h.mu.Lock()
	raw := append([]byte(nil), h.rawTail...)
	queries := int64(0)
	if h.queriesAnswered != nil {
		queries = h.queriesAnswered.Load()
	}
	h.mu.Unlock()
	return fmt.Sprintf("queries_answered=%d screen=%q raw_tail=%q", queries, excerpt(snapshotText(scr), 2000), string(raw))
}

func (h *ptyHarness) writeBytes(b []byte) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, err := h.ptmx.Write(b)
	return err
}

// writeTerminalResponse serializes emulator answers with proof input.
// These bytes are not recorded as operator input: they are terminal
// implementation responses to queries the child itself emitted.
func (h *ptyHarness) writeTerminalResponse(b []byte) error {
	return h.writeBytes(b)
}

func (h *ptyHarness) writeString(s string) error {
	err := h.writeBytes([]byte(s))
	if err == nil && h.recorder != nil {
		h.recorder.event("i", s)
	}
	return err
}

func (h *ptyHarness) exited() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.exitedFlag
}

func (h *ptyHarness) exitCode() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.exitCodeValue
}

func sha256File(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// isolatedEnv deliberately does not inherit credentials or TU_* daemon
// configuration. Real startup/login/trust prompts must be provable without
// secrets; a scenario that needs config declares only the exact variables
// it needs in Env.
func isolatedEnv(home, tmp string, extra map[string]string) []string {
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"TMPDIR=" + tmp,
		"PATH=" + os.Getenv("PATH"),
		"TERM=xterm-256color",
	}
	if lang := os.Getenv("LANG"); lang != "" {
		env = append(env, "LANG="+lang)
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		env = append(env, "SHELL="+sh)
	}
	for k, v := range extra {
		if strings.HasPrefix(k, "TU_") || strings.ContainsAny(k, " \t\x00") {
			continue
		}
		env = append(env, k+"="+v)
	}
	return env
}

var inputProofVersionRe = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

// probeVersion tries the two conventional version forms independently and
// extracts the first semver-shaped token. This mirrors production pin
// probing while staying local to the development harness.
func probeVersion(ctx context.Context, binary string) string {
	root, home, work, err := prepareSandbox()
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(root) }()
	env := isolatedEnv(home, root, nil)
	for _, arg := range []string{"--version", "version"} {
		cctx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
		cmd := exec.CommandContext(cctx, binary, arg)
		cmd.Dir = work
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		cancel()
		if v := inputProofVersionRe.FindString(string(out)); v != "" {
			return v
		}
	}
	return ""
}

// castRecorder writes asciinema-v2 events incrementally. Input events are
// proof evidence; terminal-query responses are deliberately not recorded
// because they are emulator implementation details, not operator input.
type castRecorder struct {
	mu       sync.Mutex
	f        *os.File
	w        *bufio.Writer
	start    time.Time
	closed   bool
	writeErr error
}

type castHeader struct {
	Version   int               `json:"version"`
	Width     int               `json:"width"`
	Height    int               `json:"height"`
	Timestamp int64             `json:"timestamp"`
	Env       map[string]string `json:"env"`
}

func newCastRecorder(path string, cols, rows int) (*castRecorder, error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	r := &castRecorder{f: f, w: bufio.NewWriter(f), start: time.Now()}
	r.writeJSON(castHeader{Version: 2, Width: cols, Height: rows, Timestamp: r.start.Unix(), Env: map[string]string{"TERM": "xterm-256color"}})
	return r, nil
}

func (r *castRecorder) event(kind, data string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.writeJSON([]any{time.Since(r.start).Seconds(), kind, data})
}

func (r *castRecorder) writeJSON(v any) {
	if r.writeErr != nil {
		return
	}
	b, err := json.Marshal(v)
	if err == nil {
		_, err = r.w.Write(b)
	}
	if err == nil {
		err = r.w.WriteByte('\n')
	}
	if err == nil {
		err = r.w.Flush()
	}
	if err != nil {
		r.writeErr = err
	}
}

func (r *castRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return r.writeErr
	}
	r.closed = true
	if err := r.w.Flush(); r.writeErr == nil {
		r.writeErr = err
	}
	if err := r.f.Close(); r.writeErr == nil {
		r.writeErr = err
	}
	return r.writeErr
}

// terminalResponder answers the small set of terminal queries real CLIs
// issue before drawing their prompts. Without this the PTY is only half a
// terminal: many TUIs eventually time out, but exact-input proof should
// measure key semantics rather than implementation-specific fallback delays.
type terminalResponder struct {
	buf []byte
}

var terminalQueryRe = regexp.MustCompile(`\x1b\[6n|\x1b\[(?:0)?c|\x1b\[\?u|\x1b\]10;\?(?:\x07|\x1b\\)|\x1b\]11;\?(?:\x07|\x1b\\)`)

func (r *terminalResponder) feed(chunk []byte, scr *screen.Screen, write func([]byte)) {
	r.buf = append(r.buf, chunk...)
	for {
		loc := terminalQueryRe.FindIndex(r.buf)
		if loc == nil {
			break
		}
		q := string(r.buf[loc[0]:loc[1]])
		r.buf = r.buf[loc[1]:]
		switch {
		case q == "\x1b[6n":
			x, y, vis := scr.Cursor()
			if !vis {
				x, y = 0, 0
			}
			write([]byte(fmt.Sprintf("\x1b[%d;%dR", y+1, x+1)))
		case q == "\x1b[c" || q == "\x1b[0c":
			write([]byte("\x1b[?64;1;2;6;9;15;18;21;22c"))
		case q == "\x1b[?u":
			write([]byte("\x1b[?0u"))
		case strings.HasPrefix(q, "\x1b]10;?"):
			write([]byte("\x1b]10;rgb:ffff/ffff/ffff\x07"))
		case strings.HasPrefix(q, "\x1b]11;?"):
			write([]byte("\x1b]11;rgb:0000/0000/0000\x07"))
		}
	}
	// Keep enough tail to join a query split across PTY reads; discard the
	// rest so output volume cannot grow the scanner without bound.
	if len(r.buf) > 64 {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-64:]...)
	}
}
