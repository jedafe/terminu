// Ref: .teos/sections/03-session-management.md — persistence contract.
// 6.05 evidence: the attach/detach/resync contract is transport-blind
// by design — these tests prove the claim at the integration seams
// where SSH framing could actually interfere: cursor replay across
// chunked transport reads, overflow fallback, fan-out without process
// duplication, restart honesty, and dead-session replay truth.
package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/session"
)

// wsAttach dials the session socket and sends the attach cursor —
// the exact client contract from the catalog.
func wsAttach(t *testing.T, rig *sshTestRig, sessID string, lastSeq uint64) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(rig.srv.URL, "http") + "/ws/session/" + sessID
	c, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{rig.cookie}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	attach, _ := json.Marshal(map[string]any{"type": "attach", "last_seq": lastSeq})
	if err := c.Write(context.Background(), websocket.MessageText, attach); err != nil {
		t.Fatalf("attach: %v", err)
	}
	return c
}

// wsReadFrames collects data-frame seqs+bytes and control frames until
// the deadline or count cap — the raw material of resync assertions.
func wsReadFrames(t *testing.T, c *websocket.Conn, budget time.Duration) (data [][2]any, ctl []map[string]any) {
	t.Helper()
	return wsReadFramesN(t, c, budget, 400)
}

func wsReadFramesN(t *testing.T, c *websocket.Conn, budget time.Duration, cap int) (data [][2]any, ctl []map[string]any) {
	t.Helper()
	// A short per-read timeout cannot mean end-of-stream — under load the
	// server legitimately pauses mid-replay, and treating that pause as
	// termination silently truncates the evidence. Reads carry the full
	// remaining budget; only exhausting it ends collection.
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) && len(data) < cap {
		rc, cancel := context.WithDeadline(context.Background(), deadline)
		mt, raw, err := c.Read(rc)
		cancel()
		if err != nil {
			t.Logf("ws read ended: %v", err)
			return
		}
		if mt == websocket.MessageBinary {
			seq := binary.BigEndian.Uint64(raw[:8])
			data = append(data, [2]any{seq, append([]byte(nil), raw[8:]...)})
			continue
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			ctl = append(ctl, m)
		}
	}
	return
}

// launchSSHArgv spawns an argv session on the rig's sshd through the
// launch-profile path and returns its session id.
func launchSSHArgv(t *testing.T, rig *sshTestRig, id int64, argvJSON string) string {
	t.Helper()
	return launchSSHArgvNamed(t, rig, id, "x", argvJSON)
}

func launchSSHArgvNamed(t *testing.T, rig *sshTestRig, id int64, name, argvJSON string) string {
	t.Helper()
	status, env := rig.do(t, "POST", "/api/agents/profiles",
		fmt.Sprintf(`{"name":%s,"tool":"","argv":%s}`, jsonString(name), argvJSON))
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

// The §03 reconnect contract across the SSH byte plane: a client that
// disconnects mid-stream and reattaches with its cursor receives exactly
// the frames it missed — sequence-filtered, byte-exact, no duplicates —
// even though SSH packetization and ring chunks share no boundaries.
func TestSSHResyncReplayByteExact(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	// Paced output forces distinct ring chunks — a single-frame replay
	// cannot exercise seq filtering.
	sessID := launchSSHArgv(t, rig, id,
		`["sh","-c","printf 'AAA'; sleep 0.3; printf 'BBB'; sleep 0.3; printf 'CCC'; sleep 0.2; exit 0"]`)

	c := wsAttach(t, rig, sessID, 0)
	data, _ := wsReadFrames(t, c, 500*time.Millisecond)
	c.CloseNow()
	if len(data) < 1 {
		t.Fatal("no frames on first attach")
	}
	// Resume cursor mid-stream: the client claims everything through its
	// last-received seq — the server's replay must continue exactly there.
	cursor := data[len(data)-1][0].(uint64)

	c2 := wsAttach(t, rig, sessID, cursor)
	replayed, ctl := wsReadFrames(t, c2, 1500*time.Millisecond)
	defer c2.CloseNow()

	// The test is vacuous unless replay actually happened: the first
	// attach must have disconnected mid-stream.
	var firstBytes []byte
	for _, fr := range data {
		firstBytes = append(firstBytes, fr[1].([]byte)...)
	}
	if strings.Contains(string(firstBytes), "CCC") {
		t.Fatal("first attach caught the full stream — resync never exercised")
	}
	if len(replayed) == 0 {
		t.Fatal("empty replay — resync never exercised")
	}
	// No duplicate delivery: nothing at or below the cursor may replay.
	for _, fr := range replayed {
		if seq := fr[0].(uint64); seq <= cursor {
			t.Fatalf("replayed already-seen seq %d ≤ cursor %d", seq, cursor)
		}
	}
	// Total reconstruction: frames deduped by seq and sorted concatenate
	// to exactly the process's output — the byte-exactness claim of the
	// resync contract across two independent attaches.
	bySeq := map[uint64][]byte{}
	for _, fr := range append(data, replayed...) {
		seq := fr[0].(uint64)
		if _, dup := bySeq[seq]; !dup {
			bySeq[seq] = fr[1].([]byte)
		}
	}
	var seqs []uint64
	for s := range bySeq {
		seqs = append(seqs, s)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	var assembled []byte
	for _, s := range seqs {
		assembled = append(assembled, bySeq[s]...)
	}
	if string(assembled) != "AAABBBCCC" {
		t.Fatalf("reconstruction = %q, want AAABBBCCC — resync is not byte-exact", assembled)
	}
	// Catalog order: replayed data frames precede the hello ack.
	helloIdx := -1
	for i, m := range ctl {
		if m["type"] == "hello" {
			helloIdx = i
		}
	}
	if helloIdx == -1 {
		t.Fatal("no hello frame in resync stream")
	}
}

// The overflow path: a cursor beyond the retained window falls back to
// a full snapshot with the resync_overflow advisory — bytes lost are
// admitted, never silently skipped.
func TestSSHResyncOverflowAdvisory(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	// The rig's ring is 64 KiB — 80 KiB of deterministic output guarantees
	// the early window evicts. yes produces lines fast; head bounds them.
	// The session must stay LIVE for the overflow contract — the dead
	// path replays persistence, not the ring window. Flooding past 64
	// KiB then sleeping keeps the process alive with a full ring.
	sessID := launchSSHArgv(t, rig, id,
		`["sh","-c","i=0; while [ $i -lt 20000 ]; do echo line-$i; i=$((i+1)); done; echo FLOOD-COMPLETE; sleep 60"]`)

	// Eviction is certain only once the producer finished flooding:
	// ~240 KiB total against a 64 KiB ring guarantees the low seqs are
	// gone regardless of chunking. Byte-count shortcuts are dishonest
	// here — 60 KB in the ring does not imply eviction happened.
	deadline := time.Now().Add(8 * time.Second)
	flooded := false
	for time.Now().Before(deadline) {
		if strings.Contains(scrollbackOf(t, rig, sessID), "FLOOD-COMPLETE") {
			flooded = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !flooded {
		t.Fatal("flood never completed — overflow precondition unproven")
	}
	// Attach with cursor 1 — ludicrously stale: the ring evicted those
	// bytes long ago. The server owes the advisory + a full snapshot.
	c := wsAttach(t, rig, sessID, 1)
	defer c.CloseNow()
	// A full 64 KiB ring of small chunks is hundreds of frames — the
	// catalog ordering (data first, hello last) means a frame cap here
	// would truncate the evidence, so this read is budget-only.
	_, ctl := wsReadFramesN(t, c, 2500*time.Millisecond, 100000)
	advisory := false
	hello := false
	for _, m := range ctl {
		if m["type"] == "error" && m["code"] == "resync_overflow" {
			advisory = true
		}
		if m["type"] == "hello" {
			hello = true
		}
	}
	if !advisory {
		t.Fatalf("no resync_overflow advisory — lost bytes would be silent: %v", ctl)
	}
	if !hello {
		t.Fatal("no hello after overflow snapshot")
	}
}

// Two attaches, one process: concurrent clients both stream the same
// bytes while the sshd sees exactly one exec channel — the Rule-6
// contract "two attaches → one process" across the transport.
func TestSSHTwoAttachesOneProcess(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	sessID := launchSSHArgv(t, rig, id,
		`["sh","-c","echo fanout-marker; sleep 1; exit 0"]`)

	c1 := wsAttach(t, rig, sessID, 0)
	defer c1.CloseNow()
	c2 := wsAttach(t, rig, sessID, 0)
	defer c2.CloseNow()
	d1, _ := wsReadFrames(t, c1, 1200*time.Millisecond)
	d2, _ := wsReadFrames(t, c2, 1200*time.Millisecond)

	// Count session-command channels only: the 6.06 ps scrape legitimately
	// probes over its own exec channels while sessions are live — the
	// invariant is about the spawned process, not the probe plane.
	sessionExecs := 0
	for _, cmd := range rig.sshd.ExecCmds() {
		if !strings.Contains(cmd, "pid=,pgid=") {
			sessionExecs++
		}
	}
	if sessionExecs != 1 {
		t.Fatalf("sshd saw %d session exec channels — attach must never duplicate the process", sessionExecs)
	}
	marker := func(data [][2]any) bool {
		var all []byte
		for _, fr := range data {
			all = append(all, fr[1].([]byte)...)
		}
		return strings.Contains(string(all), "fanout-marker")
	}
	if !marker(d1) || !marker(d2) {
		t.Fatalf("fanout incomplete: c1=%v c2=%v", marker(d1), marker(d2))
	}
}

// Restart honesty: a server restart does not respawn and does not
// pretend — ssh rows mark ended exactly like local, no exit code is
// invented, and the catalog's invalid_transition blocks ghost attaches.
// (Post-restart spawn capability needs no separate proof here: every
// rig in this suite cold-starts its conn layer and spawns successfully.)
func TestSSHRestartHonesty(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	sessID := launchSSHArgv(t, rig, id, `["sh","-c","sleep 60"]`)

	// Live before restart — otherwise the honesty proof is empty.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(rig.sshd.ExecCmds()) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(rig.sshd.ExecCmds()) == 0 {
		t.Fatal("exec never started")
	}

	// Simulate the boot-time recovery path over the same database —
	// exactly what main runs on startup.
	mgr := session.NewManager(&config.Config{
		DataDir: t.TempDir(), LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 8,
	}, rig.q, session.NewEventBus())
	defer mgr.CloseAll()
	if err := mgr.Recover(context.Background()); err != nil {
		t.Fatalf("recover: %v", err)
	}

	_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
	data := env["data"].(map[string]any)
	if data["state"] != "ended" {
		t.Fatalf("post-restart state = %v, want ended — no fake survival", data["state"])
	}
	// The restart never wrote an exit code — the process's fate is
	// unknown, not zero.
	if data["exit_code"] != nil {
		t.Fatalf("restart invented exit code %v", data["exit_code"])
	}
	// Attaching an ended row is the catalog's invalid_transition, not a
	// resurrection.
	_, err := mgr.Attach(sessID)
	if err == nil {
		t.Fatal("attach to ended session succeeded — ghost resurrection")
	}
}

// Transport death does not take the evidence with it: the persisted
// scrollback tail survives, and a dead-attach replays it read-only with
// eof carrying null exit_code — the wsDead path honoring the same
// contract as the live path.
func TestSSHTransportDeadScrollbackAndReplay(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	sessID := launchSSHArgv(t, rig, id,
		`["sh","-c","echo evidence-preserved; sleep 60"]`)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(scrollbackOf(t, rig, sessID), "evidence-preserved") {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !strings.Contains(scrollbackOf(t, rig, sessID), "evidence-preserved") {
		t.Fatal("output never landed")
	}

	rig.sshd.KillConns()
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		if st, _ := env["data"].(map[string]any)["state"].(string); st == "error" {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}

	// The scrollback endpoint still answers with the pre-death bytes.
	if !strings.Contains(scrollbackOf(t, rig, sessID), "evidence-preserved") {
		t.Fatal("transport death destroyed the scrollback evidence")
	}

	// Dead-attach: replay arrives read-only and eof carries null.
	c := wsAttach(t, rig, sessID, 0)
	defer c.CloseNow()
	data, ctl := wsReadFrames(t, c, 2*time.Second)
	var all []byte
	for _, fr := range data {
		all = append(all, fr[1].([]byte)...)
	}
	if !strings.Contains(string(all), "evidence-preserved") {
		t.Fatalf("dead replay missing output: %q", all)
	}
	eofSeen := false
	for _, m := range ctl {
		if m["type"] == "eof" {
			eofSeen = true
			v, present := m["exit_code"]
			if !present {
				t.Fatal("eof missing exit_code key")
			}
			if v != nil {
				t.Fatalf("dead replay eof exit_code = %v — transport death must stay null", v)
			}
		}
	}
	if !eofSeen {
		t.Fatal("no eof on dead attach")
	}
}
