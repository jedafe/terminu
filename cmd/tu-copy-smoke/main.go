// Ref: .teos/sections/14-prompt-builder.md — committed regression for the
// acceptance line "the preview and copied bytes match the backend output
// exactly". This harness boots no mocks: it talks to a real server with the
// real seeded schema over HTTP, drives real headless Chrome over the
// DevTools protocol at a phone-width viewport, types into the builder form
// with trusted input events, clicks copy with trusted mouse events, and
// compares clipboard bytes with the backend assembly bytes. It never sends
// the composed text anywhere else — copy-only delivery is the contract
// under test.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type options struct {
	baseURL  string
	user     string
	pass     string
	chrome   string
	timeout  time.Duration
	viewport struct {
		width  int
		height int
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "copy smoke: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var o options
	flag.StringVar(&o.baseURL, "url", "", "base HTTP URL of the running server")
	flag.StringVar(&o.user, "user", "", "admin username")
	flag.StringVar(&o.pass, "pass", "", "admin password")
	flag.StringVar(&o.chrome, "chrome", "", "chrome/chromium binary (default: search PATH)")
	flag.DurationVar(&o.timeout, "timeout", 45*time.Second, "overall harness timeout")
	flag.IntVar(&o.viewport.width, "width", 390, "emulated viewport width")
	flag.IntVar(&o.viewport.height, "height", 844, "emulated viewport height")
	flag.Parse()
	if o.baseURL == "" || o.user == "" || o.pass == "" {
		return errors.New("-url, -user, and -pass are required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()

	base := strings.TrimRight(o.baseURL, "/")
	origin := base

	// --- server-side truth: schema + backend assembly -------------------
	hc := &http.Client{Timeout: 10 * time.Second}
	cookie, err := login(ctx, hc, base, o.user, o.pass)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	schema, err := fetchSchema(ctx, hc, base, cookie)
	if err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	if !schema.Enabled || len(schema.Packs) == 0 {
		return errors.New("schema is disabled or empty — boot the server with TU_PROMPT_BUILDER_ENABLED=true")
	}
	// Mirror the panel exactly: first pack, first template, defaults merged
	// under template values (BuilderPanel.initialValues/chooseTemplate).
	pack := schema.Packs[0]
	if len(pack.Templates) == 0 {
		return fmt.Errorf("pack %q has no templates", pack.Pack)
	}
	tmpl := pack.Templates[0]
	values := map[string]any{}
	for _, f := range pack.Fields {
		if f.Default != nil {
			values[f.Key] = f.Default
		}
	}
	for k, v := range tmpl.Values {
		values[k] = v
	}
	targetIndex := -1
	targetKey := ""
	seen := 0
	for _, f := range pack.Fields {
		if f.Type != "text" {
			continue
		}
		if targetKey == "" {
			targetKey = f.Key
			targetIndex = seen
		}
		seen++
	}
	if targetKey == "" {
		return fmt.Errorf("pack %q has no text field to type into", pack.Pack)
	}
	// Multiline exactness probe: unicode, a blank line, shell-hostile bytes.
	// No CR — textarea values normalize CRLF to LF per the HTML standard.
	typed := "smoke task ünïcode ✓ — `backticks` \"quotes\"\n\nsecond paragraph ends here"
	values[targetKey] = typed

	expected, err := assemble(ctx, hc, base, cookie, tmpl.ID, values)
	if err != nil {
		return fmt.Errorf("assemble: %w", err)
	}
	if expected == "" {
		return errors.New("backend assembly returned empty text; nothing meaningful to compare")
	}

	// --- browser: launch + CDP ------------------------------------------
	browserBin, err := resolveChrome(o.chrome)
	if err != nil {
		return err
	}
	chrome, err := launchChrome(ctx, browserBin)
	if err != nil {
		return fmt.Errorf("chrome launch: %w", err)
	}
	defer chrome.close()

	cdp, err := dialCDP(ctx, chrome.wsURL)
	if err != nil {
		return fmt.Errorf("cdp dial: %w", err)
	}
	defer cdp.close()

	target, err := cdp.createTarget(ctx, "about:blank")
	if err != nil {
		return fmt.Errorf("create target: %w", err)
	}
	sess, err := cdp.attach(ctx, target)
	if err != nil {
		return fmt.Errorf("attach: %w", err)
	}
	if err := cdp.grantClipboard(ctx, origin); err != nil {
		return fmt.Errorf("grant clipboard permissions: %w", err)
	}
	for _, step := range []struct {
		method string
		params map[string]any
	}{
		{"Page.enable", nil},
		{"Runtime.enable", nil},
		{"Emulation.setDeviceMetricsOverride", map[string]any{
			"width": o.viewport.width, "height": o.viewport.height,
			"deviceScaleFactor": 2, "mobile": true,
		}},
		{"Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}},
	} {
		if err := sess.call(ctx, step.method, step.params, nil); err != nil {
			return fmt.Errorf("%s: %w", step.method, err)
		}
	}

	if err := sess.navigate(ctx, base+"/"); err != nil {
		return fmt.Errorf("navigate: %w", err)
	}
	// Wait for the navigation to actually commit before evaluating — an
	// evaluate that lands in the previous about:blank context would resolve
	// /api against the wrong origin.
	if err := sess.waitFor(ctx, fmt.Sprintf(`location.origin === %s && document.readyState !== 'loading'`, jsonString(origin)), "app navigation commit"); err != nil {
		return err
	}
	// Log in through the app's own browser surface so the auth cookie is
	// real browser state, then reload into the authenticated app.
	loginExpr := fmt.Sprintf(`(async () => {
		const r = await fetch('/api/auth/login', {
			method: 'POST',
			headers: {'Content-Type': 'application/json'},
			body: JSON.stringify(%s)
		});
		return r.status;
	})()`, jsonString(map[string]string{"username": o.user, "password": o.pass}))
	var status int
	if err := sess.evalJSON(ctx, loginExpr, true, &status); err != nil {
		return fmt.Errorf("in-browser login: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("in-browser login returned status %d", status)
	}
	// Navigation nonce: the reloaded document cannot carry window.__preNav,
	// so waiting for its absence proves the reload committed rather than
	// racing the old document's readyState.
	if err := sess.evalJSON(ctx, `(() => { window.__preNav = true; return true; })()`, false, new(bool)); err != nil {
		return fmt.Errorf("pre-navigation nonce: %w", err)
	}
	if err := sess.navigate(ctx, base+"/"); err != nil {
		return fmt.Errorf("post-login navigate: %w", err)
	}
	if err := sess.waitFor(ctx, `!window.__preNav && document.readyState !== 'loading'`, "post-login navigation commit"); err != nil {
		return err
	}

	// Open the builder with a trusted click on the topbar affordance.
	if err := sess.waitFor(ctx, `!!document.querySelector('button[aria-label="prompt builder"]')`, "prompt builder affordance"); err != nil {
		return err
	}
	if err := sess.clickSelector(ctx, `button[aria-label="prompt builder"]`); err != nil {
		return fmt.Errorf("open builder: %w", err)
	}
	if err := sess.waitFor(ctx, `!!document.querySelector('.bwrap .copy')`, "builder panel"); err != nil {
		return err
	}

	// Type into the target textarea with trusted input, then confirm the
	// DOM value landed exactly before trusting the downstream comparison.
	textareas := `.bwrap .packsec textarea`
	focusExpr := fmt.Sprintf(`(() => {
		const areas = document.querySelectorAll(%s);
		const el = areas[%d];
		if (!el) return 'missing';
		el.focus();
		return document.activeElement === el ? 'focused' : 'focus-failed';
	})()`, jsonString(textareas), targetIndex)
	var focusState string
	if err := sess.waitValue(ctx, focusExpr, "focused", &focusState, "textarea focus"); err != nil {
		return err
	}
	if err := sess.insertText(ctx, typed); err != nil {
		return fmt.Errorf("insert text: %w", err)
	}
	valueExpr := fmt.Sprintf(`document.querySelectorAll(%s)[%d].value`, jsonString(textareas), targetIndex)
	var got string
	if err := sess.waitValue(ctx, valueExpr, typed, &got, "textarea value"); err != nil {
		return err
	}

	// The exact backend bytes must appear in the preview, byte-for-byte,
	// and the copy button must become enabled.
	previewExpr := `(() => { const p = document.querySelector('.bwrap .preview'); return p ? p.textContent : ''; })()`
	var preview string
	if err := sess.waitValue(ctx, previewExpr, expected, &preview, "exact backend preview"); err != nil {
		var berr string
		_ = sess.evalJSON(ctx, `(() => { const e = document.querySelector('.bwrap .berr'); return e ? e.textContent : ''; })()`, false, &berr)
		if berr != "" {
			return fmt.Errorf("%w (ui error banner: %s)", err, berr)
		}
		return err
	}
	if err := sess.waitFor(ctx, `(() => { const b = document.querySelector('.bwrap .copy'); return b && !b.disabled; })()`, "enabled copy button"); err != nil {
		return err
	}

	// Trusted click on copy, then read the clipboard back through the real
	// browser clipboard API — this is the exact operator copy path.
	if err := sess.clickSelector(ctx, `.bwrap .copy`); err != nil {
		return fmt.Errorf("click copy: %w", err)
	}
	if err := sess.waitFor(ctx, `(() => { const b = document.querySelector('.bwrap .copy'); return b && b.textContent.trim() === 'copied'; })()`, "copied confirmation state"); err != nil {
		return err
	}
	var clipboard string
	if err := sess.evalJSON(ctx, `(async () => navigator.clipboard.readText())()`, true, &clipboard); err != nil {
		return fmt.Errorf("clipboard readback: %w", err)
	}
	if clipboard != expected {
		return fmt.Errorf("clipboard bytes differ from backend assembly\nexpected (%d bytes): %q\nclipboard (%d bytes): %q", len(expected), expected, len(clipboard), clipboard)
	}
	if clipboard != preview {
		return fmt.Errorf("clipboard bytes differ from preview bytes\npreview (%d bytes): %q\nclipboard (%d bytes): %q", len(preview), preview, len(clipboard), clipboard)
	}

	// Phone-width layout gates ride along: no horizontal overflow and the
	// copy target meets the 44px touch line from the acceptance criteria.
	var overflow bool
	if err := sess.evalJSON(ctx, `document.documentElement.scrollWidth > document.documentElement.clientWidth`, false, &overflow); err != nil {
		return fmt.Errorf("overflow probe: %w", err)
	}
	if overflow {
		return fmt.Errorf("document overflows horizontally at %dpx viewport", o.viewport.width)
	}
	var copyHeight float64
	if err := sess.evalJSON(ctx, `document.querySelector('.bwrap .copy').getBoundingClientRect().height`, false, &copyHeight); err != nil {
		return fmt.Errorf("copy target probe: %w", err)
	}
	if copyHeight < 44 {
		return fmt.Errorf("copy target height %.1fpx is below the 44px touch line", copyHeight)
	}

	fmt.Printf("copy_smoke viewport=%dx%d pack=%s template=%s typed_bytes=%d preview_bytes=%d clipboard_bytes=%d exact_match=true\n",
		o.viewport.width, o.viewport.height, pack.Pack, tmpl.Key, len(typed), len(preview), len(clipboard))
	return nil
}

// --- server API side ------------------------------------------------------

func login(ctx context.Context, hc *http.Client, base, user, pass string) (string, error) {
	payload, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/auth/login", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Value != "" {
			return c.Name + "=" + c.Value, nil
		}
	}
	return "", errors.New("no session cookie in login response")
}

type schemaOut struct {
	Enabled bool        `json:"enabled"`
	Packs   []schemaPak `json:"packs"`
}

type schemaPak struct {
	Pack      string         `json:"pack"`
	Fields    []schemaField  `json:"fields"`
	Templates []schemaTplate `json:"templates"`
}

type schemaField struct {
	Key     string `json:"key"`
	Type    string `json:"type"`
	Default any    `json:"default"`
}

type schemaTplate struct {
	ID     int            `json:"id"`
	Key    string         `json:"key"`
	Values map[string]any `json:"values"`
}

func apiGet(ctx context.Context, hc *http.Client, base, cookie, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", cookie)
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s status %d: %s", path, res.StatusCode, truncate(body, 200))
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		return fmt.Errorf("%s decode envelope: %w", path, err)
	}
	dec = json.NewDecoder(bytes.NewReader(envelope.Data))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s decode data: %w", path, err)
	}
	return nil
}

func apiPost(ctx context.Context, hc *http.Client, base, cookie, path string, payload, out any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s status %d: %s", path, res.StatusCode, truncate(body, 200))
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		return fmt.Errorf("%s decode envelope: %w", path, err)
	}
	dec = json.NewDecoder(bytes.NewReader(envelope.Data))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s decode data: %w", path, err)
	}
	return nil
}

func fetchSchema(ctx context.Context, hc *http.Client, base, cookie string) (*schemaOut, error) {
	var out schemaOut
	if err := apiGet(ctx, hc, base, cookie, "/api/prompt-builder/schema", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func assemble(ctx context.Context, hc *http.Client, base, cookie string, templateID int, values map[string]any) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	if err := apiPost(ctx, hc, base, cookie, "/api/prompt-builder/assemble", map[string]any{
		"template_id": templateID,
		"values":      values,
	}, &out); err != nil {
		return "", err
	}
	return out.Text, nil
}

// --- chrome process -------------------------------------------------------

type chromeProc struct {
	cmd       *exec.Cmd
	logf      *os.File
	tmp       string
	wsURL     string
	stderrLog string
}

func (c *chromeProc) close() {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		// The single Wait call reaps chrome whether Kill ended it or it
		// exited on its own; the error is irrelevant either way.
		_ = c.cmd.Wait()
	}
	if c.logf != nil {
		_ = c.logf.Close()
	}
	if c.tmp != "" {
		_ = os.RemoveAll(c.tmp)
	}
}

func resolveChrome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("CHROME_BIN"); env != "" {
		return env, nil
	}
	names := []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"}
	if runtime.GOOS == "darwin" {
		names = append(names, "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
		if filepath.IsAbs(n) {
			if st, err := os.Stat(n); err == nil && !st.IsDir() {
				return n, nil
			}
		}
	}
	return "", errors.New("no chrome/chromium binary found (set CHROME_BIN or -chrome)")
}

func launchChrome(ctx context.Context, binary string) (*chromeProc, error) {
	tmp, err := os.MkdirTemp("", "tu-copy-smoke-chrome-*")
	if err != nil {
		return nil, err
	}
	args := []string{
		"--headless=new",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--disable-extensions",
		"--disable-background-networking",
		"--disable-sync",
		"--no-first-run",
		"--no-default-browser-check",
		"--remote-debugging-port=0",
		"--user-data-dir=" + tmp,
	}
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	cmd := exec.Command(binary, args...)
	// stderr goes to a file rather than a memory buffer: os/exec copies
	// pipes from a goroutine, and reading that goroutine's target while
	// chrome is still writing would race.
	stderrLog := filepath.Join(tmp, "chrome-stderr.log")
	logf, err := os.Create(stderrLog)
	if err != nil {
		os.RemoveAll(tmp)
		return nil, err
	}
	cmd.Stdout = nil
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		logf.Close()
		os.RemoveAll(tmp)
		return nil, err
	}
	proc := &chromeProc{cmd: cmd, logf: logf, tmp: tmp, stderrLog: stderrLog}
	// Chrome writes the chosen port + browser websocket path to
	// DevToolsActivePort in the user-data dir once ready.
	portFile := filepath.Join(tmp, "DevToolsActivePort")
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(portFile)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) == 2 {
				proc.wsURL = "ws://127.0.0.1:" + strings.TrimSpace(lines[0]) + strings.TrimSpace(lines[1])
				return proc, nil
			}
		}
		if ctx.Err() != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	tail := ""
	if data, rerr := os.ReadFile(stderrLog); rerr == nil {
		tail = strings.TrimSpace(string(data))
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
	}
	proc.close()
	if tail != "" {
		return nil, fmt.Errorf("chrome did not write DevToolsActivePort in time: %s", tail)
	}
	return nil, errors.New("chrome did not write DevToolsActivePort in time")
}

// --- CDP client -----------------------------------------------------------

type cdpConn struct {
	conn    *websocket.Conn
	wmu     sync.Mutex
	nextID  int64
	pmu     sync.Mutex
	pend    map[int64]chan cdpReply
	done    chan struct{} // closed when the read loop dies; readErr is set before close
	readErr error
}

type cdpReply struct {
	result json.RawMessage
	err    error
}

type cdpMessage struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
	Method string `json:"method"`
}

func dialCDP(ctx context.Context, wsURL string) (*cdpConn, error) {
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(8 << 20)
	c := &cdpConn{conn: conn, pend: map[int64]chan cdpReply{}, done: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) close() {
	_ = c.conn.Close(websocket.StatusNormalClosure, "done")
}

func (c *cdpConn) readLoop() {
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			c.readErr = err
			close(c.done)
			c.pmu.Lock()
			for id, ch := range c.pend {
				ch <- cdpReply{err: err}
				delete(c.pend, id)
			}
			c.pmu.Unlock()
			return
		}
		var msg cdpMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID == 0 {
			continue // event — the harness polls DOM state explicitly
		}
		c.pmu.Lock()
		ch, ok := c.pend[msg.ID]
		if ok {
			delete(c.pend, msg.ID)
		}
		c.pmu.Unlock()
		if ok {
			reply := cdpReply{result: msg.Result}
			if msg.Error != nil {
				reply.err = errors.New(msg.Error.Message)
			}
			ch <- reply
		}
	}
}

func (c *cdpConn) call(ctx context.Context, sessionID, method string, params any, out any) error {
	c.wmu.Lock()
	c.nextID++
	id := c.nextID
	c.wmu.Unlock()

	ch := make(chan cdpReply, 1)
	c.pmu.Lock()
	c.pend[id] = ch
	c.pmu.Unlock()

	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if err := c.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		return fmt.Errorf("%s write: %w", method, err)
	}
	select {
	case reply := <-ch:
		if reply.err != nil {
			return fmt.Errorf("%s: %w", method, reply.err)
		}
		if out != nil && len(reply.result) > 0 {
			if err := json.Unmarshal(reply.result, out); err != nil {
				return fmt.Errorf("%s decode: %w", method, err)
			}
		}
		return nil
	case <-c.done:
		return fmt.Errorf("%s: browser connection lost: %w", method, c.readErr)
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (c *cdpConn) createTarget(ctx context.Context, url string) (string, error) {
	var out struct {
		TargetID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": url}, &out); err != nil {
		return "", err
	}
	return out.TargetID, nil
}

func (c *cdpConn) attach(ctx context.Context, targetID string) (*cdpSession, error) {
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID, "flatten": true,
	}, &out); err != nil {
		return nil, err
	}
	return &cdpSession{conn: c, id: out.SessionID}, nil
}

func (c *cdpConn) grantClipboard(ctx context.Context, origin string) error {
	return c.call(ctx, "", "Browser.grantPermissions", map[string]any{
		"origin":      origin,
		"permissions": []string{"clipboardReadWrite", "clipboardSanitizedWrite"},
	}, nil)
}

type cdpSession struct {
	conn *cdpConn
	id   string
}

func (s *cdpSession) call(ctx context.Context, method string, params any, out any) error {
	return s.conn.call(ctx, s.id, method, params, out)
}

func (s *cdpSession) navigate(ctx context.Context, url string) error {
	return s.call(ctx, "Page.navigate", map[string]any{"url": url}, nil)
}

// evalJSON evaluates expr in page context and unmarshals the JSON-serializable
// return value into out. awaitPromise controls Runtime.evaluate's awaitPromise.
func (s *cdpSession) evalJSON(ctx context.Context, expr string, awaitPromise bool, out any) error {
	var result struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := s.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  awaitPromise,
		"returnByValue": true,
	}, &result); err != nil {
		return err
	}
	if result.ExceptionDetails != nil {
		return fmt.Errorf("page exception: %s", result.ExceptionDetails.Text)
	}
	if len(result.Result.Value) == 0 {
		return errors.New("expression returned no value")
	}
	if err := json.Unmarshal(result.Result.Value, out); err != nil {
		return fmt.Errorf("decode value %s: %w", truncate(result.Result.Value, 120), err)
	}
	return nil
}

// waitFor polls expr until it evaluates to true or the context ends.
func (s *cdpSession) waitFor(ctx context.Context, expr, label string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var ok bool
		if err := s.evalJSON(ctx, expr, false, &ok); err == nil && ok {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		time.Sleep(75 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s", label)
}

// waitValue polls expr until it returns want exactly, storing the last seen
// value in got for diagnostics.
func (s *cdpSession) waitValue(ctx context.Context, expr string, want string, got *string, label string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := s.evalJSON(ctx, expr, false, got); err == nil && *got == want {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		time.Sleep(75 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s\nwant (%d bytes): %q\nlast (%d bytes): %q",
		label, len(want), want, len(*got), *got)
}

// clickSelector resolves the selector's first match, computes its center in
// viewport coordinates, and dispatches trusted mouse press/release events.
func (s *cdpSession) clickSelector(ctx context.Context, selector string) error {
	rectExpr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return null;
		el.scrollIntoView({block: 'center', behavior: 'instant'});
		const r = el.getBoundingClientRect();
		return {x: r.left + r.width / 2, y: r.top + r.height / 2, w: r.width, h: r.height};
	})()`, jsonString(selector))
	var center struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
		W float64 `json:"w"`
		H float64 `json:"h"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var raw json.RawMessage
		err := s.evalRaw(ctx, rectExpr, &raw)
		if err == nil && len(raw) > 0 && string(raw) != "null" {
			if jerr := json.Unmarshal(raw, &center); jerr == nil && center.W > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("element %s never became visible", selector)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		time.Sleep(75 * time.Millisecond)
	}
	for _, ev := range []string{"mousePressed", "mouseReleased"} {
		if err := s.call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": ev, "x": center.X, "y": center.Y,
			"button": "left", "clickCount": 1,
		}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *cdpSession) evalRaw(ctx context.Context, expr string, out *json.RawMessage) error {
	var result struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	}
	if err := s.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
	}, &result); err != nil {
		return err
	}
	*out = result.Result.Value
	return nil
}

func (s *cdpSession) insertText(ctx context.Context, text string) error {
	return s.call(ctx, "Input.insertText", map[string]any{"text": text}, nil)
}

// --- small helpers ---------------------------------------------------------

func jsonString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
