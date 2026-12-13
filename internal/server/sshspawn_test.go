// Ref: .teos/sections/08-infrastructure-view.md — target-aware spawn.
// End-to-end proof that an ssh:<id> target becomes a live session whose
// byte plane, exit truth, audit rows, and honest-death semantics match
// the local contract — driven through the wire-truth conntest sshd.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// sshTrustBody is the endpoint-exact trust decision payload. The server
// rejects omission or mutation-crossed endpoint claims, so tests build the
// body through the same shape the modal sends rather than trusting a bare
// key assertion.
func sshTrustBody(keyType, fingerprint, key, hostPort string) string {
	return fmt.Sprintf(`{"key_type":%s,"fingerprint":%s,"key":%s,"host_port":%s}`,
		jsonString(keyType), jsonString(fingerprint), jsonString(key), jsonString(hostPort))
}

func sshTrustBodyFromDetail(detail map[string]any) string {
	return sshTrustBody(
		detail["key_type"].(string), detail["fingerprint"].(string),
		detail["key"].(string), detail["host_port"].(string))
}

// trustedProfile creates a password-auth profile for the rig's sshd and
// completes the trust loop through the real API — the exact operator
// sequence a first spawn depends on.
func trustedProfile(t *testing.T, rig *sshTestRig) int64 {
	t.Helper()
	rig.sshd.SetPassword("correct-pw")
	host, port := rig.sshd.Addr()
	body := fmt.Sprintf(`{"name":"target","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"correct-pw"}`, host, port)
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create profile status %d: %v", status, env)
	}
	id := rig.profileID(t, env)

	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("first connect status %d, want trust-gate 409", status)
	}
	detail := env["error"].(map[string]any)["detail"].(map[string]any)
	trustBody := sshTrustBodyFromDetail(detail)
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
	if status != 200 {
		t.Fatalf("trust status %d: %v", status, env)
	}
	return id
}

// scrollbackOf polls the session's scrollback until it contains want or
// the deadline passes — output timing over a real PTY+SSH round trip is
// genuinely async; polling is the honest synchronization.
func scrollbackOf(t *testing.T, rig *sshTestRig, id string) string {
	t.Helper()
	req, err := http.NewRequest("GET", rig.srv.URL+"/api/sessions/"+id+"/scrollback", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", rig.cookie)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("scrollback: %v", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestSSHSpawnEndToEnd(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	// Direct interactive spawn through the API — the operator path.
	status, env := rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh","cols":111,"rows":37}`, id))
	if status != 201 {
		t.Fatalf("spawn status %d: %v", status, env)
	}
	data := env["data"].(map[string]any)
	sessID := data["id"].(string)
	tgt, _ := data["target"].(map[string]any)
	if tgt["kind"] != "ssh" || tgt["id"] != fmt.Sprintf("%d", id) {
		t.Fatalf("row target = %v", data["target"])
	}

	// Wire truth: the sshd received one exec whose command composes the
	// login-shell argv through the quoting layer — never a raw join.
	deadline := time.Now().Add(3 * time.Second)
	var cmd string
	for time.Now().Before(deadline) {
		for _, candidate := range rig.sshd.ExecCmds() {
			if strings.Contains(candidate, "'/bin/sh' '-l'") {
				cmd = candidate
				break
			}
		}
		if cmd != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cmd == "" {
		t.Fatal("no exec reached the sshd")
	}
	if !strings.Contains(cmd, "'/bin/sh' '-l'") {
		t.Fatalf("wire command missing quoted login-shell argv: %q", cmd)
	}
	// Geometry propagates as the PTY request's dimensions.
	pc, pr := rig.sshd.PtyDims()
	if pc != 111 || pr != 37 {
		t.Fatalf("pty dims %dx%d, want 111x37", pc, pr)
	}

	// Byte plane: client input → remote shell → output in scrollback.
	// Drive the session over the real WS attach path.
	wsURL := "ws" + strings.TrimPrefix(rig.srv.URL, "http") + "/ws/session/" + sessID
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer c.CloseNow()
	attach, _ := json.Marshal(map[string]any{"type": "attach"})
	if err := c.Write(ctx, websocket.MessageText, attach); err != nil {
		t.Fatalf("attach: %v", err)
	}
	// Binary frame = terminal input (the catalog contract).
	payload := []byte("echo sshplane$((30+12))\n")
	if err := c.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("input write: %v", err)
	}
	deadline = time.Now().Add(4 * time.Second)
	found := false
	for time.Now().Before(deadline) && !found {
		if strings.Contains(scrollbackOf(t, rig, sessID), "sshplane42") {
			found = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !found {
		t.Fatalf("marker never reached scrollback: %q", scrollbackOf(t, rig, sessID))
	}
	// Resize propagates as a window-change the sshd actually receives —
	// §08's geometry contract end-to-end, not just at spawn.
	resize, _ := json.Marshal(map[string]any{"type": "resize", "cols": 150, "rows": 50})
	if err := c.Write(ctx, websocket.MessageText, resize); err != nil {
		t.Fatalf("resize write: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		wc, wr := rig.sshd.WinDims()
		if wc == 150 && wr == 50 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	wc, wr := rig.sshd.WinDims()
	if wc != 150 || wr != 50 {
		t.Fatalf("window-change dims %dx%d, want 150x50", wc, wr)
	}

	// Exit truth: the remote shell exits and the session row transitions
	// to done — remote process death carries real exit semantics.
	if err := c.Write(ctx, websocket.MessageBinary, []byte("exit\n")); err != nil {
		t.Fatalf("exit write: %v", err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		status, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		if status == 200 {
			if st, _ := env["data"].(map[string]any)["state"].(string); st == "done" {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	status, env = rig.do(t, "GET", "/api/sessions/"+sessID, "")
	finalState, _ := env["data"].(map[string]any)["state"].(string)
	if finalState != "done" {
		t.Fatalf("session state after remote exit = %q, want done", finalState)
	}

	// Audit: the broker row carries the full target id and the structured
	// remote argv — never nil, never the wire string.
	rows, err := rig.db.QueryContext(context.Background(),
		`SELECT target, argv FROM audit_log WHERE action = 'terminal.spawn' ORDER BY id`)
	if err != nil {
		t.Fatalf("audit query: %v", err)
	}
	defer rows.Close()
	type auditRow struct{ target, argv string }
	var audits []auditRow
	for rows.Next() {
		var a auditRow
		if err := rows.Scan(&a.target, &a.argv); err != nil {
			t.Fatalf("scan: %v", err)
		}
		audits = append(audits, a)
	}
	if len(audits) == 0 {
		t.Fatal("no spawn audit rows")
	}
	last := audits[len(audits)-1]
	if last.target != fmt.Sprintf("ssh:%d", id) {
		t.Fatalf("audit target = %q, want ssh:%d", last.target, id)
	}
	if !strings.Contains(last.argv, "/bin/sh") || !strings.Contains(last.argv, "-l") {
		t.Fatalf("audit argv = %q — structured remote argv not recorded", last.argv)
	}
}

// §08/ADR-012 centerpiece: transport death is honest death. The session
// transitions to error with evidence — never a resurrected process,
// never an invented exit code (the column stays NULL).
func TestSSHSpawnTransportDeathHonesty(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	status, env := rig.do(t, "POST", "/api/agents/profiles",
		`{"name":"sleeper","tool":"","argv":["sh","-c","sleep 60"]}`)
	if status != 201 {
		t.Fatalf("create launch profile %d: %v", status, env)
	}
	pid := int64(env["data"].(map[string]any)["id"].(float64))

	status, env = rig.do(t, "POST", "/api/agents/launch",
		fmt.Sprintf(`{"profile_id":%d,"target":"ssh:%d"}`, pid, id))
	if status != 201 {
		t.Fatalf("launch status %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["session"].(map[string]any)["id"].(string)

	// The session must be live before death — otherwise we prove nothing.
	deadline := time.Now().Add(3 * time.Second)
	live := false
	for time.Now().Before(deadline) {
		if len(rig.sshd.ExecCmds()) > 0 {
			live = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !live {
		t.Fatal("remote exec never started")
	}

	// A client attached at death time must receive eof with NULL
	// exit_code — the catalog contract: 0 would lie about a clean exit
	// for a process whose fate the transport never reported.
	wsURL := "ws" + strings.TrimPrefix(rig.srv.URL, "http") + "/ws/session/" + sessID
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer c.CloseNow()
	attach, _ := json.Marshal(map[string]any{"type": "attach"})
	if err := c.Write(ctx, websocket.MessageText, attach); err != nil {
		t.Fatalf("attach: %v", err)
	}

	rig.sshd.KillConns()

	eofSeen := false
	readDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(readDeadline) && !eofSeen {
		rc, cancel := context.WithTimeout(ctx, 2*time.Second)
		mt, data, err := c.Read(rc)
		cancel()
		if err != nil {
			break
		}
		if mt != websocket.MessageText {
			continue
		}
		var m map[string]any
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m["type"] == "eof" {
			eofSeen = true
			v, present := m["exit_code"]
			if !present {
				t.Fatal("eof frame missing exit_code key entirely")
			}
			if v != nil {
				t.Fatalf("eof exit_code = %v — transport death must carry null, not a invented code", v)
			}
		}
	}
	if !eofSeen {
		t.Fatal("no eof frame after transport death")
	}

	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		st, _ := env["data"].(map[string]any)["state"].(string)
		if st == "error" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, env = rig.do(t, "GET", "/api/sessions/"+sessID, "")
	data := env["data"].(map[string]any)
	if data["state"] != "error" {
		t.Fatalf("state after transport death = %v, want error", data["state"])
	}
	if data["exit_code"] != nil {
		t.Fatalf("invented exit code %v — transport death has no honest code", data["exit_code"])
	}
	// The state log must carry the evidence string the spec promises.
	rows, err := rig.db.QueryContext(context.Background(),
		`SELECT state, evidence FROM session_state_log WHERE session_id = ? ORDER BY id`, sessID)
	if err != nil {
		t.Fatalf("state log query: %v", err)
	}
	defer rows.Close()
	evidenceFound := false
	for rows.Next() {
		var st string
		var ev sql.NullString
		if err := rows.Scan(&st, &ev); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if st == "error" && ev.Valid && ev.String == "ssh transport lost" {
			evidenceFound = true
		}
	}
	if !evidenceFound {
		t.Fatal("state log missing error row with evidence 'ssh transport lost'")
	}
}

// The trust gate is one gate: spawning into an untrusted host answers
// exactly what connect-test answers — no spawn path skips verification.
func TestSSHSpawnTrustGate(t *testing.T) {
	rig := newSSHRig(t)
	rig.sshd.SetPassword("correct-pw")
	host, port := rig.sshd.Addr()
	body := fmt.Sprintf(`{"name":"gated","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"correct-pw"}`, host, port)
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create profile %d: %v", status, env)
	}
	id := rig.profileID(t, env)

	// No trust established — the spawn must refuse exactly like connect-test.
	status, env = rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh"}`, id))
	if status != 409 {
		t.Fatalf("untrusted spawn status %d, want 409: %v", status, env)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "host_key_unknown" {
		t.Fatalf("spawn gate code = %v, want host_key_unknown", errObj["code"])
	}
	detail := errObj["detail"].(map[string]any)
	if detail["fingerprint"] == "" || detail["key"] == "" {
		t.Fatalf("spawn gate detail missing decision material: %v", detail)
	}
	// The failed spawn leaves the system's honest memory of the attempt —
	// uniform with local spawn failures: an error row whose state log
	// explains why, with no invented exit code. The audit pair records
	// the attempt independently.
	status, env = rig.do(t, "GET", "/api/sessions", "")
	sessions := env["data"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("sessions = %d, want the single honest error row", len(sessions))
	}
	sess := sessions[0].(map[string]any)
	if sess["state"] != "error" {
		t.Fatalf("row state = %v, want error", sess["state"])
	}
	if sess["exit_code"] != nil {
		t.Fatalf("invented exit code %v — no process ever existed", sess["exit_code"])
	}
	if sess["ended_at"] == nil || sess["ended_at"] == "" {
		t.Fatalf("terminal spawn-failure row missing ended_at: %v", sess)
	}
	var ev sql.NullString
	var st string
	row := rig.db.QueryRowContext(context.Background(),
		`SELECT state, evidence FROM session_state_log WHERE session_id = ? AND state = 'error'`, sess["id"])
	if err := row.Scan(&st, &ev); err != nil {
		t.Fatalf("error state log row missing: %v", err)
	}
	if !ev.Valid || !strings.Contains(ev.String, "host key") {
		t.Fatalf("evidence = %v — must name the trust refusal", ev)
	}
}

// Plan-time honesty: bogus targets fail as client errors before any row.
func TestSSHSpawnValidation(t *testing.T) {
	rig := newSSHRig(t)
	status, env := rig.do(t, "POST", "/api/sessions", `{"target":"ssh:999","shell":"/bin/sh"}`)
	if status != 400 {
		t.Fatalf("missing profile spawn status %d, want 400: %v", status, env)
	}
	status, _ = rig.do(t, "POST", "/api/sessions", `{"target":"ssh:notanum","shell":"/bin/sh"}`)
	if status != 400 {
		t.Fatalf("malformed target status %d, want 400", status)
	}
	status, _ = rig.do(t, "POST", "/api/sessions", `{"target":"bogus:abc","shell":"/bin/sh"}`)
	if status != 400 {
		t.Fatalf("unknown target kind status %d, want 400", status)
	}
	// The docker deferral is unchanged — ssh support must not widen it.
	status, _ = rig.do(t, "POST", "/api/sessions", `{"target":"docker:abc","shell":"/bin/sh"}`)
	if status != 400 {
		t.Fatalf("docker target status %d, want 400", status)
	}
}

// Exit-code truth crosses the transport: nonzero is error with the real
// code; zero is done. Neither is flattened or invented.
func TestSSHSpawnExitCodeTruth(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	spawnArgv := func(argvJSON string) string {
		t.Helper()
		status, env := rig.do(t, "POST", "/api/agents/profiles",
			fmt.Sprintf(`{"name":"x","tool":"","argv":%s}`, argvJSON))
		if status != 201 {
			t.Fatalf("create profile %d: %v", status, env)
		}
		pid := int64(env["data"].(map[string]any)["id"].(float64))
		status, env = rig.do(t, "POST", "/api/agents/launch",
			fmt.Sprintf(`{"profile_id":%d,"target":"ssh:%d"}`, pid, id))
		if status != 201 {
			t.Fatalf("launch %d: %v", status, env)
		}
		return env["data"].(map[string]any)["session"].(map[string]any)["id"].(string)
	}
	awaitState := func(sessID, want string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
			data := env["data"].(map[string]any)
			if st, _ := data["state"].(string); st == want {
				return data
			}
			time.Sleep(80 * time.Millisecond)
		}
		_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		t.Fatalf("session never reached %q: %v", want, env["data"])
		return nil
	}

	sessFail := spawnArgv(`["sh","-c","exit 3"]`)
	data := awaitState(sessFail, "error")
	if code, ok := data["exit_code"].(float64); !ok || int(code) != 3 {
		t.Fatalf("exit code = %v, want 3 — real remote codes must survive", data["exit_code"])
	}

	sessOK := spawnArgv(`["sh","-c","exit 0"]`)
	data = awaitState(sessOK, "done")
	if code, ok := data["exit_code"].(float64); !ok || int(code) != 0 {
		t.Fatalf("exit code = %v, want 0", data["exit_code"])
	}
}

// env overlays are honest remote argv — `env K=V …` composes through the
// quoting layer exactly as it does locally.
func TestSSHSpawnEnvOverlayTruth(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	status, env := rig.do(t, "POST", "/api/agents/profiles",
		`{"name":"envtest","tool":"","argv":["sh","-c","echo got-$MARKER_XYZ"],"env":{"MARKER_XYZ":"crossed the wire"}}`)
	if status != 201 {
		t.Fatalf("create profile %d: %v", status, env)
	}
	pid := int64(env["data"].(map[string]any)["id"].(float64))
	status, env = rig.do(t, "POST", "/api/agents/launch",
		fmt.Sprintf(`{"profile_id":%d,"target":"ssh:%d"}`, pid, id))
	if status != 201 {
		t.Fatalf("launch %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["session"].(map[string]any)["id"].(string)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(scrollbackOf(t, rig, sessID), "got-crossed the wire") {
			return // proven
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("env overlay never crossed: %q", scrollbackOf(t, rig, sessID))
}
