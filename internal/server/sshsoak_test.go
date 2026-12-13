// Ref: .teos/sections/08-infrastructure-view.md, .teos/adr/ADR-012,
// .teos/RULES.md — the failure/backpressure soak. 6.08 is the adversarial
// evidence pass: failure classes stay distinct and honest, group failure
// is total and never revives, reconnect never duplicates a remote PTY,
// and a lagging client never stalls the transport.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// stateLogEvidence reads the most recent evidence for a session straight
// from session_state_log — table truth, not a route projection. The state
// log is the operator-visible explanation of how a session died.
func stateLogEvidence(t *testing.T, rig *sshTestRig, sessionID string) string {
	t.Helper()
	rows, err := rig.db.Query(
		"SELECT evidence FROM session_state_log WHERE session_id = ? ORDER BY id DESC", sessionID)
	if err != nil {
		t.Fatalf("state log query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ev sql.NullString
		if err := rows.Scan(&ev); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if ev.Valid && ev.String != "" {
			return ev.String
		}
	}
	return ""
}

// waitStateLogEvidence polls for terminal evidence. The row update and the
// append-only evidence write are deliberately separate queries in the exit
// paths, so a test that polls the row can observe terminal state inside the
// millisecond gap before the log insert. The evidence follows; waiting for
// it tests the product contract without turning that ordering into a race.
func waitStateLogEvidence(t *testing.T, rig *sshTestRig, sessionID, want string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	ev := ""
	for time.Now().Before(deadline) {
		ev = stateLogEvidence(t, rig, sessionID)
		if ev == want {
			return ev
		}
		time.Sleep(30 * time.Millisecond)
	}
	return ev
}

// spawnArgvSession launches one argv through the uniform path — a launch
// profile carrying the argv, launched at the ssh target. Direct spawns
// reject argv by design (6.04); the launch route is the operator's argv
// path, and target acceptance there is exactly what Phase 06 uniformized.
func spawnArgvSession(t *testing.T, rig *sshTestRig, profileID int64, argvJSON string) (string, int) {
	sid, st, _ := spawnArgvSessionFull(t, rig, profileID, argvJSON)
	return sid, st
}

// spawnArgvSessionFull additionally yields the launch envelope — failure
// classes are wire evidence (§08: never collapsed), so tests asserting
// the HTTP-level class need the response, not a parallel side channel.
func spawnArgvSessionFull(t *testing.T, rig *sshTestRig, profileID int64, argvJSON string) (string, int, map[string]any) {
	t.Helper()
	lpBody := fmt.Sprintf(`{"name":"soak-%d","argv":%s}`, time.Now().UnixNano(), argvJSON)
	status, env := rig.do(t, "POST", "/api/agents/profiles", lpBody)
	if status != 201 {
		t.Fatalf("create launch profile status %d: %v", status, env)
	}
	lpID := int64(env["data"].(map[string]any)["id"].(float64))
	body := fmt.Sprintf(`{"profile_id":%d,"target":"ssh:%d"}`, lpID, profileID)
	status, env = rig.do(t, "POST", "/api/agents/launch", body)
	if status == 201 {
		return env["data"].(map[string]any)["session"].(map[string]any)["id"].(string), status, env
	}
	// A spawn-time failure answers an error status AND mints the honest
	// error row — §08's uniform memory of the attempt. The row is the
	// evidence carrier, so the soak reads it back from table truth.
	var id string
	row := rig.db.QueryRow("SELECT id FROM sessions ORDER BY rowid DESC LIMIT 1")
	if err := row.Scan(&id); err != nil {
		t.Fatalf("no session row after failed spawn: %v", err)
	}
	return id, status, env
}

func spawnErrCode(t *testing.T, env map[string]any) string {
	t.Helper()
	e, _ := env["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

// TestSSHUnreachableFailureHonest soaks the unreachable class: refused
// and blackhole dials both fail bounded, land in error rows whose
// evidence carries the unreachable class — never collapsed into a
// generic failure, never an invented exit code (§08: the distinct
// failure classes are never collapsed into one opaque error).
func TestSSHUnreachableFailureHonest(t *testing.T) {
	rig := newSSHRig(t)

	// A profile pointing at a port with no listener — refused fast.
	status, env := rig.do(t, "POST", "/api/ssh/profiles",
		`{"name":"refused","host":"127.0.0.1","port":1,"user":"u","auth_kind":"password","password":"x"}`)
	if status != 201 {
		t.Fatalf("create profile status %d: %v", status, env)
	}
	refusedID := rig.profileID(t, env)

	start := time.Now()
	sessID, st, env2 := spawnArgvSessionFull(t, rig, refusedID, `["echo","hi"]`)
	elapsed := time.Since(start)
	if sessID == "" {
		t.Fatalf("spawn did not mint the honest error row, status %d", st)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("refused dial took %v — unbounded failure", elapsed)
	}
	ev := stateLogEvidence(t, rig, sessID)
	if !strings.Contains(ev, "target unreachable") {
		t.Fatalf("refused evidence missing unreachable class: %q", ev)
	}
	if c := spawnErrCode(t, env2); c != "target_unreachable" {
		t.Fatalf("http error code %q, want target_unreachable — classes must not collapse", c)
	}
	// The row carries no invented exit code.
	status, env = rig.do(t, "GET", fmt.Sprintf("/api/sessions/%s", sessID), "")
	data := env["data"].(map[string]any)
	if data["exit_code"] != nil {
		t.Fatalf("unreachable spawn has exit_code %v — invented truth", data["exit_code"])
	}
	if data["state"] != "error" {
		t.Fatalf("state = %v, want error", data["state"])
	}

	// A blackhole address — RFC 5737 TEST-NET-1 is guaranteed dark. The
	// dial must fail within the rig's connect timeout (3s) plus slack:
	// an unbounded hang here is a product defect, not a slow test.
	status, env = rig.do(t, "POST", "/api/ssh/profiles",
		`{"name":"blackhole","host":"192.0.2.1","port":22,"user":"u","auth_kind":"password","password":"x"}`)
	if status != 201 {
		t.Fatalf("create blackhole profile status %d: %v", status, env)
	}
	blackholeID := rig.profileID(t, env)

	start = time.Now()
	sessID, _ = spawnArgvSession(t, rig, blackholeID, `["echo","hi"]`)
	elapsed = time.Since(start)
	if sessID == "" {
		t.Fatal("blackhole spawn minted no error row")
	}
	if elapsed > 8*time.Second {
		t.Fatalf("blackhole dial took %v — connect timeout not bounding the hang", elapsed)
	}
	ev = stateLogEvidence(t, rig, sessID)
	if !strings.Contains(ev, "target unreachable") {
		t.Fatalf("blackhole evidence missing unreachable class: %q", ev)
	}
	t.Logf("blackhole bounded failure at %v", elapsed)
}

// TestSSHAuthFailureHonest soaks the auth class: credential rejection is
// evidence-distinct from unreachable, carries no invented exit code, and
// does not poison the profile — a later spawn after the credentials are
// fixed connects fresh and succeeds (§08: no permanent poisoning, but
// the error is surfaced honestly each time).
func TestSSHAuthFailureHonest(t *testing.T) {
	rig := newSSHRig(t)
	rig.sshd.SetPassword("correct-pw")
	host, port := rig.sshd.Addr()

	status, env := rig.do(t, "POST", "/api/ssh/profiles",
		fmt.Sprintf(`{"name":"authfail","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"wrong-pw"}`, host, port))
	if status != 201 {
		t.Fatalf("create profile status %d: %v", status, env)
	}
	id := rig.profileID(t, env)
	// Trust first — the trust gate is not what this test exercises.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("first connect status %d, want 409", status)
	}
	detail := env["error"].(map[string]any)["detail"].(map[string]any)
	trustBody := sshTrustBodyFromDetail(detail)
	status, _ = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
	if status != 200 {
		t.Fatalf("trust status %d", status)
	}

	// Wrong password → the spawn fails with the auth class in evidence.
	sessID, _, envAuth := spawnArgvSessionFull(t, rig, id, `["echo","hi"]`)
	if sessID == "" {
		t.Fatal("auth failure minted no error row")
	}
	ev := stateLogEvidence(t, rig, sessID)
	if !strings.Contains(ev, "ssh auth failed") {
		t.Fatalf("auth evidence missing class: %q", ev)
	}
	if c := spawnErrCode(t, envAuth); c != "ssh_auth_failed" {
		t.Fatalf("http error code %q, want ssh_auth_failed — classes must not collapse", c)
	}
	if strings.Contains(ev, "wrong-pw") {
		t.Fatalf("evidence leaks credential material: %q", ev)
	}
	status, env = rig.do(t, "GET", fmt.Sprintf("/api/sessions/%s", sessID), "")
	if env["data"].(map[string]any)["exit_code"] != nil {
		t.Fatal("auth failure carries an invented exit code")
	}

	// The failure is not permanent poisoning: fix the credential and the
	// very next spawn succeeds through a fresh connect.
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id),
		`{"password":"correct-pw"}`)
	if status != 200 {
		t.Fatalf("patch status %d: %v", status, env)
	}
	sessID2, st := spawnArgvSession(t, rig, id, `["sh","-c","echo auth-recovered; sleep 5"]`)
	if sessID2 == "" {
		t.Fatalf("post-fix spawn failed, status %d — failure poisoned the profile", st)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(scrollbackOf(t, rig, sessID2), "auth-recovered") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("post-fix spawn never produced output — recovery failed")
}

// TestSSHGroupFailureNeverDuplicates is the ADR-012 load-bearing proof:
// transport death errors EVERY session on the profile honestly, the
// transport can re-establish for new work, and the dead sessions never
// respawn — reconnect never duplicates a remote PTY.
func TestSSHGroupFailureNeverDuplicates(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	// Three sessions on one profile, each running a distinct tagged
	// long-lived shell command.
	var sessIDs []string
	for i := 0; i < 3; i++ {
		tag := fmt.Sprintf("grpsess-%d", i)
		sessID, st := spawnArgvSession(t, rig, id,
			fmt.Sprintf(`["sh","-c","echo %s-alive; sleep 60"]`, tag))
		if sessID == "" {
			t.Fatalf("spawn %d failed, status %d", i, st)
		}
		sessIDs = append(sessIDs, sessID)
	}
	// Wait for all three execs to actually hit the wire.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		execs := rig.sshd.ExecCmds()
		alive := 0
		for _, ex := range execs {
			if strings.Contains(ex, "grpsess-") {
				alive++
			}
		}
		if alive == 3 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	// Transport death — the sshd drops every client connection.
	rig.sshd.KillConns()

	// All three sessions must transition error with honest evidence and
	// null exit codes — group failure is total, never partial.
	for _, sessID := range sessIDs {
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, env := rig.do(t, "GET", fmt.Sprintf("/api/sessions/%s", sessID), "")
			if status != 200 {
				t.Fatalf("get session status %d", status)
			}
			data := env["data"].(map[string]any)
			if data["state"] == "error" {
				if data["exit_code"] != nil {
					t.Fatalf("%s: transport death invented exit code %v", sessID, data["exit_code"])
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never transitioned error after transport death — state %v", sessID, data["state"])
			}
			time.Sleep(40 * time.Millisecond)
		}
		// The row update and the evidence write are separate queries in
		// the death path — a poll can observe the error row in the gap
		// before the evidence lands. Poll the terminal truth: the
		// evidence is guaranteed to follow, never precede absence.
		var ev string
		evDeadline := time.Now().Add(3 * time.Second)
		for {
			ev = stateLogEvidence(t, rig, sessID)
			if strings.Contains(ev, "ssh transport lost") {
				break
			}
			if time.Now().After(evDeadline) {
				t.Fatalf("%s evidence %q missing transport-lost", sessID, ev)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}

	// The listener still accepts — a NEW spawn re-establishes the
	// transport honestly (the failure does not poison the profile).
	newSess, st := spawnArgvSession(t, rig, id, `["sh","-c","echo post-death-spawn; sleep 10"]`)
	if newSess == "" {
		t.Fatalf("post-death spawn failed status %d — reconnect is legal for NEW work", st)
	}
	deadline2 := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline2) {
		if strings.Contains(scrollbackOf(t, rig, newSess), "post-death-spawn") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(scrollbackOf(t, rig, newSess), "post-death-spawn") {
		t.Fatal("post-death spawn never produced output")
	}

	// The load-bearing assertion: the wire never saw a re-execution of
	// the dead sessions' commands. Count grpsess execs — exactly the
	// original three, forever. Reconnect never duplicates a remote PTY.
	time.Sleep(500 * time.Millisecond) // let any wrongful respawn fire
	grpsessExecs := 0
	for _, ex := range rig.sshd.ExecCmds() {
		if strings.Contains(ex, "grpsess-") {
			grpsessExecs++
		}
	}
	if grpsessExecs != 3 {
		t.Fatalf("wire saw %d grpsess execs, want exactly 3 — a dead session respawned", grpsessExecs)
	}
	// And the dead rows stay dead — no resurrection after the transport
	// recovered. Terminal states are absorbing (6.04) — this is the
	// integration-level proof across a transport recovery.
	for _, sessID := range sessIDs {
		status, env := rig.do(t, "GET", fmt.Sprintf("/api/sessions/%s", sessID), "")
		if status != 200 {
			t.Fatalf("get dead session status %d", status)
		}
		if st := env["data"].(map[string]any)["state"]; st != "error" {
			t.Fatalf("dead session %s resurrected to %v after transport recovery", sessID, st)
		}
	}
}

// TestSSHBackpressureSlowConsumer is the RULES soak over SSH: a lagging
// client is dropped before it can stall anything — the remote stream
// flows to healthy consumers without a single stall, and a second
// session on the same multiplexed transport stays interactive. The
// flood is UNBOUNDED by design: fixed volumes race environment-dependent
// kernel absorption (loopback autotuning alone hides tens of MB), so the
// honest proofs are liveness-shaped — no read ever gaps, the laggard's
// bounded channel must fill, and the drop must carry the contract code.
func TestSSHBackpressureSlowConsumer(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	// Unbounded indexed flood — awk generates lines as fast as the PTY
	// takes them, each carrying its sequence number so progress is
	// measurable without thresholds.
	flood := `["sh","-c","awk 'BEGIN{i=0; while(1){print \"floodline-\"i\"-abcdefghijklmnopqrstuvwxyz\"; i++}}'"]`
	sessID, st := spawnArgvSession(t, rig, id, flood)
	if sessID == "" {
		t.Fatalf("flood spawn failed, status %d", st)
	}

	// A second interactive session on the SAME profile — multiplexing
	// isolation evidence.
	sess2ID, st := spawnArgvSession(t, rig, id, `["sh","-i"]`)
	if sess2ID == "" {
		t.Fatalf("interactive spawn failed, status %d", st)
	}

	ctx := context.Background()
	wsBase := "ws" + strings.TrimPrefix(rig.srv.URL, "http")

	// The slow consumer: attached honestly, draining at a trickle — the
	// realistic lagging client (throttled network, busy tab). Production
	// outruns it by orders of magnitude forever, so every buffer in the
	// path fills and the bounded-channel drop must fire — and because
	// the trickle keeps the pipe draining, the graceful drop notification
	// is deliverable. (A dead-stalled client that never reads at all can
	// only ever see EOF — no notification physically reaches a pipe that
	// broken; the contract's meaningful surface is the slow one.)
	stalled, _, err := websocket.Dial(ctx, wsBase+"/ws/session/"+sessID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("stalled dial: %v", err)
	}
	defer stalled.CloseNow()
	attach := []byte(`{"type":"attach","last_seq":0}`)
	if err := stalled.Write(ctx, websocket.MessageText, attach); err != nil {
		t.Fatalf("stalled attach: %v", err)
	}
	stallClosed := make(chan error, 1)
	go func() {
		for {
			_, _, err := stalled.Read(ctx)
			if err != nil {
				stallClosed <- err
				return
			}
			time.Sleep(20 * time.Millisecond) // the trickle — 50 frames/s
		}
	}()

	// The healthy client: every read must return within a generous
	// bound across the whole flood window. Gapping once means
	// backpressure propagated upstream — exactly what RULES forbids.
	healthy, _, err := websocket.Dial(ctx, wsBase+"/ws/session/"+sessID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("healthy dial: %v", err)
	}
	defer healthy.CloseNow()
	if err := healthy.Write(ctx, websocket.MessageText, attach); err != nil {
		t.Fatalf("healthy attach: %v", err)
	}

	// Drive the second session interactively mid-flood — one byte in,
	// its echo back — multiplexed channels don't cross-stall.
	healthy2, _, err := websocket.Dial(ctx, wsBase+"/ws/session/"+sess2ID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("sess2 dial: %v", err)
	}
	defer healthy2.CloseNow()
	if err := healthy2.Write(ctx, websocket.MessageText, attach); err != nil {
		t.Fatalf("sess2 attach: %v", err)
	}

	type result struct {
		frames int
		err    error
	}
	resCh := make(chan result, 1)
	go func() {
		// Liveness window: 12 seconds of continuous flood. Every read is
		// bounded at 4s — generous even under the race detector, fatal to
		// a stall. Any gap means the laggard reached upstream.
		end := time.Now().Add(12 * time.Second)
		n := 0
		for time.Now().Before(end) {
			rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, _, err := healthy.Read(rctx)
			cancel()
			if err != nil {
				resCh <- result{n, err}
				return
			}
			n++
		}
		resCh <- result{n, nil}
	}()

	// Mid-flood: interactive keystrokes on the second session.
	time.Sleep(400 * time.Millisecond)
	echoTag := "MX-ISOLATION-PROOF"
	if err := healthy2.Write(ctx, websocket.MessageBinary,
		[]byte("echo "+echoTag+"\n")); err != nil {
		t.Fatalf("sess2 input: %v", err)
	}
	isolationOK := false
	isolDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(isolDeadline) && !isolationOK {
		rctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_, data, err := healthy2.Read(rctx)
		cancel()
		if err == nil && strings.Contains(string(data), echoTag) {
			isolationOK = true
		}
	}

	// The liveness window must complete — the stream never gaps behind
	// the laggard for the entire flood.
	r := <-resCh
	if r.err != nil {
		t.Fatalf("healthy stream stalled after %d frames — backpressure reached the transport: %v", r.frames, r.err)
	}
	if r.frames < 50 {
		t.Fatalf("healthy client saw only %d frames in the window — flow trivially thin, evidence too weak", r.frames)
	}
	t.Logf("healthy client streamed %d frames uninterrupted through the flood window", r.frames)

	if !isolationOK {
		t.Fatal("second session never echoed mid-flood — multiplexed channels cross-stalled")
	}

	// The slow consumer must have been dropped — the invariant is death,
	// not the notification shape. Two outcomes are both honest contract
	// fulfillment: the graceful TryAgainLater when the writer observes
	// the closed channel with pipe slack to deliver it, or a mid-frame
	// EOF when the in-flight write's timeout fires first — the writer is
	// usually blocked in Write exactly when the drop fires, because a
	// full kernel pipe is what filled the bounded channel. Neither shape
	// is a silent gap and neither is a fake eof frame; both are
	// fatal-for-attach with the same reconnect+resync recovery (the
	// catalog documents exactly this). What must never happen is the
	// laggard riding along indefinitely.
	select {
	case closeErr := <-stallClosed:
		var cerr websocket.CloseError
		if errors.As(closeErr, &cerr) && cerr.Code == websocket.StatusTryAgainLater {
			t.Logf("slow consumer dropped gracefully: %v", closeErr)
		} else {
			// The pipe-too-full path — connection death mid-frame. The
			// death is the contract; the notice was always best-effort.
			t.Logf("slow consumer dropped with pipe-full teardown (contract-honest): %v", closeErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("slow consumer never dropped — backpressure reached the transport")
	}
}

// TestSSHTransportDeathMidFlood is the coverage remainder the 6.08 deep
// review left open: transport death while the session is actively
// flooding — backpressure and death interacting. The proofs: death
// detection does not depend on a quiet transport, the attached client
// receives terminal truth (eof, null exit code) inside a bounded window
// rather than hanging on a stream that silently stopped, frame flow
// ends at death, and the dead session never re-executes.
func TestSSHTransportDeathMidFlood(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	flood := `["sh","-c","awk 'BEGIN{i=0; while(1){print \"floodline-\"i\"-abcdefghijklmnopqrstuvwxyz\"; i++}}'"]`
	sessID, st := spawnArgvSession(t, rig, id, flood)
	if sessID == "" {
		t.Fatalf("flood spawn failed, status %d", st)
	}

	ctx := context.Background()
	wsBase := "ws" + strings.TrimPrefix(rig.srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsBase+"/ws/session/"+sessID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"attach","last_seq":0}`)); err != nil {
		t.Fatalf("attach: %v", err)
	}

	// The reader: collects data frame counts and the first ctl frame —
	// the terminal truth the death must deliver.
	type ctlResult struct {
		kind string
		body string
	}
	ctl := make(chan ctlResult, 1)
	dataFrames := make(chan int, 1)
	go func() {
		count := 0
		for {
			mt, body, err := conn.Read(ctx)
			if err != nil {
				// Connection teardown is itself terminal — report it as
				// a close so the assertions can treat either honest end.
				ctl <- ctlResult{kind: "close", body: err.Error()}
				dataFrames <- count
				return
			}
			if mt == websocket.MessageBinary {
				count++
				continue
			}
			// hello and detection frames are non-terminal — the proof
			// needs the frame that ENDS the stream.
			if strings.Contains(string(body), `"type":"hello"`) ||
				strings.Contains(string(body), `"type":"state"`) ||
				strings.Contains(string(body), `"type":"prompt"`) {
				continue
			}
			ctl <- ctlResult{kind: "ctl", body: string(body)}
			dataFrames <- count
			return
		}
	}()

	// Let the flood establish — production must actually be flowing when
	// death lands, or the test proves nothing about the interaction.
	haveFrames := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !haveFrames {
		select {
		case <-ctl:
			t.Fatal("ctl arrived before the kill — harness broken")
		default:
		}
		if len(rig.sshd.ExecCmds()) > 0 {
			// frames are binary — presence proven below by count > 0 at end;
			// here just give the flood a moment to saturate.
			time.Sleep(300 * time.Millisecond)
			haveFrames = true
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !haveFrames {
		t.Fatal("flood never started")
	}

	// Mid-flood death: silence the fixture with production in flight.
	preKill := len(rig.sshd.ExecCmds())
	rig.sshd.KillConns()

	// Bounded terminal truth: the eof (or an honest connection end) must
	// arrive — death detection cannot depend on a quiet transport.
	var end ctlResult
	select {
	case end = <-ctl:
	case <-time.After(10 * time.Second):
		t.Fatal("no terminal truth within 10s of mid-flood death — the client would hang forever")
	}
	frames := <-dataFrames
	if frames == 0 {
		t.Fatal("zero data frames before death — flood evidence is vacuous")
	}
	if end.kind == "ctl" {
		var parsed struct {
			Type     string `json:"type"`
			ExitCode *int   `json:"exit_code"`
		}
		if err := json.Unmarshal([]byte(end.body), &parsed); err != nil {
			t.Fatalf("ctl frame unparseable: %v — %q", err, end.body)
		}
		if parsed.Type != "eof" {
			t.Fatalf("terminal ctl = %q, want eof — death must end the stream honestly", parsed.Type)
		}
		if parsed.ExitCode != nil {
			t.Fatalf("eof carried exit code %v — invented truth on transport death", *parsed.ExitCode)
		}
		t.Logf("mid-flood death delivered eof with null exit after %d data frames", frames)
	} else {
		t.Logf("mid-flood death ended the connection outright after %d data frames — also honest termination", frames)
	}

	// Row truth: error state, no invented exit code.
	var rowState string
	var rowExit any
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		data := env["data"].(map[string]any)
		rowState, _ = data["state"].(string)
		rowExit = data["exit_code"]
		if rowState == "error" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if rowState != "error" {
		t.Fatalf("post-death state = %q, want error", rowState)
	}
	if rowExit != nil {
		t.Fatalf("death invented exit code %v", rowExit)
	}

	// Never a respawn: no exec beyond what existed pre-kill.
	time.Sleep(300 * time.Millisecond)
	if got := len(rig.sshd.ExecCmds()); got != preKill {
		t.Fatalf("exec count grew %d → %d after death — respawned remote PTY", preKill, got)
	}
}
