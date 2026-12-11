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
	baseURL    string
	user       string
	pass       string
	chrome     string
	claudeBin  string
	sessionCwd string
	timeout    time.Duration
	viewport   struct {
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
	flag.StringVar(&o.claudeBin, "claude-bin", "", "path of the fixture claude executable (tool binding is its basename)")
	flag.StringVar(&o.sessionCwd, "session-cwd", "", "cwd for the fixture agent session (carries the project .mcp.json fixture)")
	flag.DurationVar(&o.timeout, "timeout", 45*time.Second, "overall harness timeout")
	flag.IntVar(&o.viewport.width, "width", 390, "emulated viewport width")
	flag.IntVar(&o.viewport.height, "height", 844, "emulated viewport height")
	flag.Parse()
	if o.baseURL == "" || o.user == "" || o.pass == "" {
		return errors.New("-url, -user, and -pass are required")
	}
	if o.claudeBin == "" || o.sessionCwd == "" {
		return errors.New("-claude-bin and -session-cwd are required — the smoke drives a scoped agent session")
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
	// The surface chip insertion is part of the composition under test: the
	// panel appends "\n" + chip name to the active text field, so the exact
	// final value is deterministic and the backend assembly over it is the
	// byte expectation for preview, clipboard, and paste alike.
	chipName := "/smokeprobe"
	fieldAfterInsert := typed + "\n" + chipName
	values[targetKey] = fieldAfterInsert

	expected, err := assemble(ctx, hc, base, cookie, tmpl.ID, values)
	if err != nil {
		return fmt.Errorf("assemble: %w", err)
	}
	if expected == "" {
		return errors.New("backend assembly returned empty text; nothing meaningful to compare")
	}
	// Second-pack expectation for the pack-switch leg: fresh draft = field
	// defaults merged under the first template's values, exactly the panel's
	// own initialization.
	if len(schema.Packs) < 2 {
		return fmt.Errorf("schema has %d pack(s); pack switching needs at least two", len(schema.Packs))
	}
	pack2 := schema.Packs[1]
	if len(pack2.Templates) == 0 || len(pack2.Fields) == 0 {
		return fmt.Errorf("second pack %q is empty — cannot verify pack switching", pack2.Pack)
	}
	tmpl2 := pack2.Templates[0]
	values2 := map[string]any{}
	for _, f := range pack2.Fields {
		if f.Default != nil {
			values2[f.Key] = f.Default
		}
	}
	for k, v := range tmpl2.Values {
		values2[k] = v
	}
	expected2, err := assemble(ctx, hc, base, cookie, tmpl2.ID, values2)
	if err != nil {
		return fmt.Errorf("assemble second pack: %w", err)
	}
	if expected2 == expected {
		return errors.New("both packs assemble to identical bytes — the pack-switch leg would be vacuous")
	}

	// Scoped-agent leg: bind a live fixture agent session so the builder
	// opens with real surface awareness. The profile/launch round trips are
	// the product's own brokered routes — nothing here seeds state behind
	// the server's back.
	profileID, err := createProfile(ctx, hc, base, cookie, "smoke-claude", []string{o.claudeBin})
	if err != nil {
		return fmt.Errorf("create fixture profile: %w", err)
	}
	agentSession, err := launchProfile(ctx, hc, base, cookie, profileID, o.sessionCwd)
	if err != nil {
		return fmt.Errorf("launch fixture agent: %w", err)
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

	// Surface awareness leg: the scoped fixture agent must surface the seeded
	// slash command and both MCP scopes, and credential-shaped config content
	// must never reach the page. This is the end-to-end proof of the redaction
	// boundary — the fixtures carry those values only in args/env/headers.
	var awareness struct {
		Slash     bool `json:"slash"`
		MCPUser   bool `json:"mcpUser"`
		MCPProj   bool `json:"mcpProj"`
		Leak      bool `json:"leak"`
		ChipCount int  `json:"chipCount"`
	}
	awarenessExpr := `(() => {
		const t = document.body.textContent || '';
		return {
			slash: t.includes('/smokeprobe'),
			mcpUser: t.includes('smoke-mcp'),
			mcpProj: t.includes('smoke-project-mcp'),
			leak: (document.documentElement.innerHTML || '').includes('credential-shaped-smoke-secret'),
			chipCount: document.querySelectorAll('.bwrap .chip.surface').length
		};
	})()`
	chipsReady := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := sess.evalJSON(ctx, awarenessExpr, false, &awareness); err == nil && awareness.ChipCount >= 3 {
			chipsReady = true
			break
		}
		time.Sleep(75 * time.Millisecond)
	}
	if !chipsReady {
		return fmt.Errorf("surface chips never rendered for the scoped fixture agent session %s: %+v", agentSession, awareness)
	}
	if !awareness.Slash || !awareness.MCPUser || !awareness.MCPProj {
		return fmt.Errorf("surface awareness incomplete — slash:%v user-mcp:%v project-mcp:%v", awareness.Slash, awareness.MCPUser, awareness.MCPProj)
	}
	if awareness.Leak {
		return errors.New("credential-shaped fixture config content reached the page — redaction boundary broken end-to-end")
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

	// Insert the slash surface chip with a trusted click — the mobile
	// composition flow under test includes chip insertion into the active
	// text field, so the final field value must reflect it exactly.
	chipExpr := fmt.Sprintf(`Array.from(document.querySelectorAll('.bwrap .chip.surface')).find(b => {
		const s = b.querySelector('span');
		return s && s.textContent === %s;
	})`, jsonString(chipName))
	if err := sess.clickElement(ctx, chipExpr, chipName+" chip"); err != nil {
		return fmt.Errorf("insert surface chip: %w", err)
	}
	if err := sess.waitValue(ctx, valueExpr, fieldAfterInsert, &got, "textarea value after chip insert"); err != nil {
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

	// Paste round-trip: the operator's real flow continues past the clipboard
	// into a local paste target. A probe textarea receives trusted Ctrl+V
	// key events; the pasted bytes must be exact too.
	var probeFocused bool
	if err := sess.evalJSON(ctx, `(() => {
		const old = document.getElementById('paste-probe');
		if (old) old.remove();
		const ta = document.createElement('textarea');
		ta.id = 'paste-probe';
		ta.style.cssText = 'position:fixed;left:-9999px;top:0';
		document.body.appendChild(ta);
		ta.focus();
		return document.activeElement === ta;
	})()`, false, &probeFocused); err != nil {
		return fmt.Errorf("paste probe setup: %w", err)
	}
	if !probeFocused {
		return errors.New("paste probe never received focus")
	}
	if err := sess.pasteKeys(ctx); err != nil {
		return fmt.Errorf("paste keystrokes: %w", err)
	}
	var pasted string
	if err := sess.waitValue(ctx, `document.getElementById('paste-probe').value`, expected, &pasted, "pasted bytes"); err != nil {
		return err
	}
	if err := sess.evalJSON(ctx, `(() => { document.getElementById('paste-probe').remove(); return true; })()`, false, new(bool)); err != nil {
		return fmt.Errorf("paste probe cleanup: %w", err)
	}

	// Control sweep: every visible interactive control in the panel must meet
	// the 44px touch line and stay inside the phone-width viewport — the
	// acceptance pass measured this by hand; it is now a hard regression.
	type control struct {
		Tag   string  `json:"tag"`
		Cls   string  `json:"cls"`
		Text  string  `json:"text"`
		H     float64 `json:"h"`
		Right float64 `json:"right"`
	}
	var controls []control
	if err := sess.evalJSON(ctx, `(() => {
		const out = [];
		for (const el of document.querySelectorAll('.bwrap button, .bwrap select, .bwrap textarea, .bwrap input')) {
			const r = el.getBoundingClientRect();
			if (r.width === 0 || r.height === 0) continue;
			const st = getComputedStyle(el);
			if (st.display === 'none' || st.visibility === 'hidden') continue;
			out.push({tag: el.tagName.toLowerCase(), cls: typeof el.className === 'string' ? el.className : '', text: (el.textContent || '').trim().slice(0, 24), h: r.height, right: r.right});
		}
		return out;
	})()`, false, &controls); err != nil {
		return fmt.Errorf("control sweep: %w", err)
	}
	if len(controls) < 10 {
		return fmt.Errorf("control sweep found only %d controls — panel incompletely rendered", len(controls))
	}
	for _, c := range controls {
		if c.H < 44 {
			return fmt.Errorf("control %s.%s %q height %.1fpx is below the 44px touch line", c.Tag, c.Cls, c.Text, c.H)
		}
		if c.Right > float64(o.viewport.width)+0.5 {
			return fmt.Errorf("control %s.%s %q overflows viewport: right edge %.1f > %d", c.Tag, c.Cls, c.Text, c.Right, o.viewport.width)
		}
	}

	// Phone-width layout gate: no horizontal overflow at the document level.
	var overflow bool
	if err := sess.evalJSON(ctx, `document.documentElement.scrollWidth > document.documentElement.clientWidth`, false, &overflow); err != nil {
		return fmt.Errorf("overflow probe: %w", err)
	}
	if overflow {
		return fmt.Errorf("document overflows horizontally at %dpx viewport", o.viewport.width)
	}

	// Pack switching leg: change the workload pack through the same change
	// event the select fires, then require the form to swap and the preview
	// to become the second pack's exact backend bytes.
	switchExpr := fmt.Sprintf(`(() => {
		const sel = document.querySelector('.bwrap .picker select');
		if (!sel) return 'missing';
		sel.value = %s;
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		return sel.value;
	})()`, jsonString(pack2.Pack))
	var switched string
	if err := sess.waitValue(ctx, switchExpr, pack2.Pack, &switched, "pack select"); err != nil {
		return err
	}
	var preview2 string
	if err := sess.waitValue(ctx, previewExpr, expected2, &preview2, "exact backend preview after pack switch"); err != nil {
		return err
	}
	var overflowAfter bool
	if err := sess.evalJSON(ctx, `document.documentElement.scrollWidth > document.documentElement.clientWidth`, false, &overflowAfter); err != nil {
		return fmt.Errorf("post-switch overflow probe: %w", err)
	}
	if overflowAfter {
		return fmt.Errorf("document overflows horizontally at %dpx viewport after pack switch", o.viewport.width)
	}

	fmt.Printf("copy_smoke viewport=%dx%d session=%s pack=%s template=%s typed_bytes=%d preview_bytes=%d clipboard_bytes=%d pasted_bytes=%d controls=%d pack_switch=%s exact_match=true\n",
		o.viewport.width, o.viewport.height, agentSession, pack.Pack, tmpl.Key, len(typed), len(preview), len(clipboard), len(pasted), len(controls), pack2.Pack)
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
	if res.StatusCode < 200 || res.StatusCode >= 300 {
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

func createProfile(ctx context.Context, hc *http.Client, base, cookie, name string, argv []string) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	if err := apiPost(ctx, hc, base, cookie, "/api/agents/profiles", map[string]any{
		"name": name, "argv": argv,
	}, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 {
		return 0, errors.New("profile creation returned no id")
	}
	return out.ID, nil
}

func launchProfile(ctx context.Context, hc *http.Client, base, cookie string, profileID int64, cwd string) (string, error) {
	var out struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	if err := apiPost(ctx, hc, base, cookie, "/api/agents/launch", map[string]any{
		"profile_id": profileID, "cwd": cwd, "cols": 120, "rows": 30,
	}, &out); err != nil {
		return "", err
	}
	if out.Session.ID == "" {
		return "", errors.New("launch returned no session id")
	}
	return out.Session.ID, nil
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
	expr := fmt.Sprintf(`document.querySelector(%s)`, jsonString(selector))
	return s.clickElement(ctx, expr, selector)
}

// clickElement is clickSelector for elements a CSS selector cannot express
// (e.g. matching chip text): elemExpr must evaluate to the element or null.
func (s *cdpSession) clickElement(ctx context.Context, elemExpr, label string) error {
	rectExpr := fmt.Sprintf(`(() => {
		const el = %s;
		if (!el) return null;
		el.scrollIntoView({block: 'center', behavior: 'instant'});
		const r = el.getBoundingClientRect();
		return {x: r.left + r.width / 2, y: r.top + r.height / 2, w: r.width, h: r.height};
	})()`, elemExpr)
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
			return fmt.Errorf("element %s never became visible", label)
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

// pasteKeys dispatches a trusted Ctrl+V chord — rawKeyDown/keyUp pairs with
// the control modifier, the same shape real paste keystrokes arrive in.
func (s *cdpSession) pasteKeys(ctx context.Context) error {
	for _, ev := range []string{"rawKeyDown", "keyUp"} {
		if err := s.call(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": ev, "key": "v", "code": "KeyV",
			"windowsVirtualKeyCode": 86, "modifiers": 2,
		}, nil); err != nil {
			return err
		}
	}
	return nil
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
