// Ref: .teos/roadmaps/ROADMAP-V1.md — the Phase-06 gate. Gate-line
// evidence that does not exist elsewhere in the suite: key-auth profiles
// connecting through the API trust flow (gate line 1 — every other
// API-level trust test is password-auth, and conn-layer key evidence is
// not the operator surface), and the secrets sweep (gate line 4 —
// secret material never lands in tables, files, or logs, proven by
// scanning raw bytes rather than by reading the code and agreeing).
package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jedafe/terminu/internal/conn"
)

// TestSSHGateKeyAuthTrustAndConnect is gate line 1 end-to-end through
// the operator surface: a key-auth profile refuses before trust with
// decision material, connects after explicit trust, and runs a session
// whose output round-trips — the full stack carrying key material
// correctly, not just the conn layer.
func TestSSHGateKeyAuthTrustAndConnect(t *testing.T) {
	rig := newSSHRig(t)

	// Mint the profile's keypair and teach the sshd to accept it.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	rig.sshd.SetAcceptKey(sshPub)
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(pemBlock))

	host, port := rig.sshd.Addr()
	body := fmt.Sprintf(`{"name":"key-box","host":"%s","port":%d,"user":"operator","auth_kind":"key","key":%s}`,
		host, port, jsonString(keyPEM))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create key profile %d: %v", status, env)
	}
	id := rig.profileID(t, env)

	// Before trust: refusal carries the decision material.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("untrusted key-auth connect = %d, want trust-gate 409", status)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "host_key_unknown" {
		t.Fatalf("code = %v, want host_key_unknown", errObj["code"])
	}
	detail := errObj["detail"].(map[string]any)

	// Explicit trust with the full three-field verification claim.
	trustBody := fmt.Sprintf(`{"key_type":%s,"fingerprint":%s,"key":%s}`,
		jsonString(detail["key_type"].(string)),
		jsonString(detail["fingerprint"].(string)),
		jsonString(detail["key"].(string)))
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
	if status != 200 {
		t.Fatalf("trust %d: %v", status, env)
	}

	// After trust: the key-auth profile connects.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("key-auth connect after trust = %d: %v — gate line 1 fails", status, env)
	}

	// And runs work: spawn over key auth, output round-trips.
	sessID, st := spawnArgvSession(t, rig, id, `["sh","-c","echo key-auth-gate-ok; sleep 30"]`)
	if sessID == "" {
		t.Fatalf("key-auth spawn failed, status %d — gate line 1 fails", st)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(scrollbackOf(t, rig, sessID), "key-auth-gate-ok") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("key-auth session output never arrived — gate line 1 fails")
}

// TestSSHSecretsNeverLandInTablesOrLogs is gate line 4 — the sweep.
// Canary secret material of both kinds is exercised through every
// leakage-risk surface: create, connect success and failure, trust,
// spawn, scrape, transport death, rotation, delete-with-drop. Then the
// proof is a raw-bytes scan of every file in the data dir (the sqlite
// file post-checkpoint covers every table including ones this test does
// not know about) plus the captured log stream — with a positive
// control proving the scan can actually find what it looks for.
func TestSSHSecretsNeverLandInTablesOrLogs(t *testing.T) {
	// Capture everything the process logs during the exercise.
	var logBuf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })

	rig := newSSHRig(t)
	ctx := context.Background()

	// Canaries: unique enough that a hit is never ambient noise.
	canaryPW := "canaryPW-x7f9q2mzp4-leakcheck"
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(pemBlock))
	// The key canary is a slice of the PEM base64 body — long enough
	// that a hit means material leaked, short enough to survive
	// line-wrapping at PEM's 64-column armor.
	pemBody := strings.Join(strings.Split(strings.TrimSpace(keyPEM), "\n")[1:], "")
	if len(pemBody) < 40 {
		t.Fatal("test key PEM body too short for a canary")
	}
	canaryKey := pemBody[4:36]

	rig.sshd.SetPassword(canaryPW)
	rig.sshd.SetAcceptKey(sshPub)
	host, port := rig.sshd.Addr()

	// The positive control: a non-secret string that MUST be findable,
	// proving the scan is not vacuously passing.
	control := "controlstr-PROFILE-NAME-zz9182"

	// Exercise 1 — create both kinds.
	pwBody := fmt.Sprintf(`{"name":%s,"host":"%s","port":%d,"user":"operator","auth_kind":"password","password":%s}`,
		jsonString(control), host, port, jsonString(canaryPW))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", pwBody)
	if status != 201 {
		t.Fatalf("create pw profile %d: %v", status, env)
	}
	pwID := rig.profileID(t, env)

	keyBody := fmt.Sprintf(`{"name":"key-canary-box","host":"%s","port":%d,"user":"operator","auth_kind":"key","key":%s}`,
		host, port, jsonString(keyPEM))
	status, env = rig.do(t, "POST", "/api/ssh/profiles", keyBody)
	if status != 201 {
		t.Fatalf("create key profile %d: %v", status, env)
	}
	keyID := rig.profileID(t, env)

	// Exercise 2 — trust through the full decision flow, then connect
	// both. Trust is host-keyed (correct TOFU: the endpoint, not the
	// profile), so after the first trust the second profile's connect
	// succeeds directly — the exercise takes whichever path the honest
	// semantics present.
	for i, id := range []int64{pwID, keyID} {
		status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
		if status == 409 {
			detail := env["error"].(map[string]any)["detail"].(map[string]any)
			trustBody := fmt.Sprintf(`{"key_type":%s,"fingerprint":%s,"key":%s}`,
				jsonString(detail["key_type"].(string)),
				jsonString(detail["fingerprint"].(string)),
				jsonString(detail["key"].(string)))
			status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
			if status != 200 {
				t.Fatalf("trust %d: %v", status, env)
			}
			status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
		} else if i == 0 {
			t.Fatalf("first profile first connect = %d, want the trust gate 409", status)
		}
		// Successful connect — secret material in flight.
		if status != 200 {
			t.Fatalf("connect profile %d = %d: %v", id, status, env)
		}
	}

	// Exercise 3 — failure paths: wrong-password rejection on a FRESH
	// connection (the established profiles multiplex — connecting them
	// re-auths nothing, which is correct). Server error strings are the
	// classic accidental-echo surface, so the failure must happen with
	// the canary as the offered credential.
	failBody := fmt.Sprintf(`{"name":"fail-box","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":%s}`,
		host, port, jsonString(canaryPW))
	status, env = rig.do(t, "POST", "/api/ssh/profiles", failBody)
	if status != 201 {
		t.Fatalf("create fail profile %d: %v", status, env)
	}
	failID := rig.profileID(t, env)
	rig.sshd.SetPassword("not-the-canary")
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", failID), "")
	if status == 200 {
		t.Fatal("wrong-password connect succeeded — harness broken")
	}
	rig.sshd.SetPassword(canaryPW)

	// Exercise 4 — spawn, scrape window, transport death evidence.
	sessID, st := spawnArgvSession(t, rig, keyID, `["sh","-c","echo sweep-session; sleep 60"]`)
	if sessID == "" {
		t.Fatalf("spawn status %d", st)
	}
	time.Sleep(1500 * time.Millisecond) // at least one scrape interval (rig: 1s)
	rig.sshd.KillConns()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, env2 := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		if env2["data"].(map[string]any)["state"] == "error" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Exercise 5 — rotation through update (write-only secret path) and
	// delete-with-drop for the key profile.
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", pwID),
		fmt.Sprintf(`{"password":%s}`, jsonString(canaryPW+"-rotated")))
	if status != 200 {
		t.Fatalf("rotate %d: %v", status, env)
	}
	status, env = rig.do(t, "DELETE", fmt.Sprintf("/api/ssh/profiles/%d?drop_secrets=true", keyID), "")
	if status != 200 {
		t.Fatalf("delete-with-drop %d: %v", status, env)
	}

	// Force sqlite's WAL into the main file so the raw scan sees
	// current row bytes.
	if _, err := rig.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	// The scan: every file under the data dir, raw bytes.
	dir := rig.dir
	var scanned []string
	hits := map[string][]string{}
	controlFound := false
	err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned = append(scanned, filepath.Base(path))
		for name, canary := range map[string]string{
			"password": canaryPW, "password-rotated": canaryPW + "-rotated", "key": canaryKey,
		} {
			if bytes.Contains(data, []byte(canary)) {
				hits[filepath.Base(path)] = append(hits[filepath.Base(path)], name)
			}
		}
		if bytes.Contains(data, []byte(control)) {
			controlFound = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan walk: %v", err)
	}
	if len(scanned) == 0 {
		t.Fatal("scan covered zero files — vacuous")
	}
	if !controlFound {
		t.Fatalf("positive control %q not found in any file — the scan cannot prove absence", control)
	}
	for file, kinds := range hits {
		t.Errorf("secret canary %v in file %s — gate line 4 FAILS", kinds, file)
	}

	// The log stream. First the capture positive control — a scan that
	// cannot observe its own probe proves nothing.
	const logProbe = "logcapture-probe-zz7711"
	slog.Info(logProbe)
	if !bytes.Contains(logBuf.Bytes(), []byte(logProbe)) {
		t.Fatal("log capture broken: probe line missing — log scan would be vacuous")
	}
	for name, canary := range map[string]string{"password": canaryPW, "password-rotated": canaryPW + "-rotated", "key": canaryKey} {
		if bytes.Contains(logBuf.Bytes(), []byte(canary)) {
			t.Errorf("secret canary %s in captured logs — gate line 4 FAILS", name)
		}
	}
	t.Logf("scanned files: %v; log bytes: %d", scanned, logBuf.Len())
}

// TestSSHTrustRevocationLifecycle is the trust surface end-to-end:
// entries are inspectable, revocation removes them, live transports to
// the host drop with the trust that vouched for them, re-revocation is
// an honest 404, and the sharpest proof — a fresh connect hits the
// trust gate again rather than sailing through on a cached transport.
func TestSSHTrustRevocationLifecycle(t *testing.T) {
	rig := newSSHRig(t)
	host, port := rig.sshd.Addr()
	body := fmt.Sprintf(`{"name":"rev-box","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"pw"}`,
		host, port)
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create %d: %v", status, env)
	}
	id := rig.profileID(t, env)
	rig.sshd.SetPassword("pw")

	// Trust the host through the real decision flow.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("untrusted connect = %d, want 409", status)
	}
	detail := env["error"].(map[string]any)["detail"].(map[string]any)
	trustBody := fmt.Sprintf(`{"key_type":%s,"fingerprint":%s,"key":%s}`,
		jsonString(detail["key_type"].(string)),
		jsonString(detail["fingerprint"].(string)),
		jsonString(detail["key"].(string)))
	status, _ = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
	if status != 200 {
		t.Fatalf("trust = %d", status)
	}
	status, _ = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("connect after trust = %d", status)
	}

	// The list surface: the entry is inspectable with the fingerprint
	// the operator verified — never silently underrepresented.
	status, env = rig.do(t, "GET", "/api/ssh/trust", "")
	if status != 200 {
		t.Fatalf("list trust = %d", status)
	}
	data := env["data"].(map[string]any)
	entries := data["entries"].([]any)
	hostPort := conn.NormalizeHostPort(host, port)
	found := false
	for _, e := range entries {
		entry := e.(map[string]any)
		if entry["host_port"] == hostPort {
			found = true
			if entry["fingerprint"] != detail["fingerprint"] {
				t.Fatalf("listed fingerprint %v != verified %v", entry["fingerprint"], detail["fingerprint"])
			}
		}
	}
	if !found {
		t.Fatalf("trusted host missing from list: %v in %v", hostPort, entries)
	}

	// Revoke: entries removed, the live transport dropped with them.
	status, env = rig.do(t, "DELETE", "/api/ssh/trust/"+url.PathEscape(hostPort), "")
	if status != 200 {
		t.Fatalf("revoke = %d: %v", status, env)
	}
	data = env["data"].(map[string]any)
	if data["entries_removed"].(float64) != 1 {
		t.Fatalf("entries_removed = %v, want 1", data["entries_removed"])
	}
	dropped := data["transports_dropped"].([]any)
	if len(dropped) != 1 || dropped[0] != "rev-box" {
		t.Fatalf("transports_dropped = %v, want [rev-box] — revocation must kill the pipe it no longer vouches for", dropped)
	}

	// Re-revocation is an honest 404, never a lying success.
	status, env = rig.do(t, "DELETE", "/api/ssh/trust/"+url.PathEscape(hostPort), "")
	if status != 404 {
		t.Fatalf("re-revoke = %d, want 404", status)
	}
	if env["error"].(map[string]any)["code"] != "host_not_trusted" {
		t.Fatalf("re-revoke code = %v", env["error"])
	}

	// The sharpest proof: a fresh connect hits the trust gate again.
	// Had the transport survived — or the entries — this would sail
	// through at 200 without any verification at all.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("connect after revocation = %d, want the trust gate 409 — revocation or transport-drop failed", status)
	}
	if env["error"].(map[string]any)["code"] != "host_key_unknown" {
		t.Fatalf("post-revocation code = %v, want host_key_unknown", env["error"])
	}

	// Revocation is a security decision — brokered, audit-paired.
	rows, err := rig.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	revokeRows := 0
	for _, row := range rows {
		if row.Action == "ssh.trust_revoke" {
			revokeRows++
		}
	}
	if revokeRows < 2 {
		t.Fatalf("ssh.trust_revoke audit rows = %d, want at least the started+ok pair", revokeRows)
	}
}
