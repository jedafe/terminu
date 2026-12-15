// Ref: .teos/sections/08-infrastructure-view.md — profile routes.
// HTTP-level integration tests: real server, real sqlite, real conn
// manager, and the conntest wire-truth sshd. The trust/connect flows
// are proven through the API surface operators actually use.
package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/secrets"
	"github.com/jedafe/terminu/internal/session"
)

type sshTestRig struct {
	srv     *httptest.Server
	q       *gen.Queries
	db      *sql.DB
	sshd    *conntest.Server
	connMgr *conn.Manager
	cookie  string
	bus     *session.EventBus
	store   *secrets.Store
	smgr    *session.Manager
	dir     string // the rig's data dir — secrets/db/known_hosts all live here
}

func newSSHRig(t *testing.T) *sshTestRig {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	q := gen.New(d)
	if _, err := q.CreateUser(ctx, gen.CreateUserParams{
		Username: "operator", PasswordHash: auth.HashPassword("operator-pass"), Role: "operator",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	store, err := secrets.Open(filepath.Join(dir, "secrets.json"), base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatalf("secrets: %v", err)
	}
	bus := session.NewEventBus()
	trust := conn.NewTrustStore(filepath.Join(dir, "known_hosts"))
	mgr := conn.NewManager(store, trust, conn.Config{
		ConnectTimeout: 3 * time.Second,
		// 2s keepalive — the probe timeout derives at cadence/2 (1s here,
		// floored at 100ms). 200ms/100ms makes a routine goroutine
		// scheduling stall under full-suite parallel load fatal to the
		// connection, which is a test-environment artifact: no real
		// deployment runs anywhere near the production 30s default.
		// Nothing under test asserts keepalive timing itself.
		Keepalive: 2 * time.Second,
	}, func(profileID string, state conn.ConnState, reason string) {
		bus.Pub(session.Event{
			Type: "ssh.connection", ProfileID: profileID,
			State: string(state), Reason: reason,
		})
	})
	smgr := session.NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 8,
		SSHPSIntervalSec: 1, // the floor — integration evidence can't wait out production cadence
	}, q, bus)
	smgr.SetSSH(mgr)
	t.Cleanup(smgr.CloseAll)
	s := &Server{
		cfg:      &config.Config{},
		q:        q,
		auth:     auth.New(q, "test-session-secret"),
		br:       broker.New(q),
		mgr:      smgr,
		bus:      bus,
		mux:      http.NewServeMux(),
		throttle: loginThrottle{fails: map[string][]time.Time{}},
	}
	smgr.SetBroker(s.br) // the constructor path wires this — rigs must mirror it or daemon probes run unaudited-invisible
	s.SetSSH(mgr)
	s.SetSecrets(store)
	s.routes()
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)

	res, err := http.Post(httpSrv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"operator","password":"operator-pass"}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	res.Body.Close()
	var cookie string
	for _, ck := range res.Cookies() {
		if ck.Name == auth.CookieName {
			cookie = ck.Name + "=" + ck.Value
		}
	}
	if cookie == "" {
		t.Fatal("no session cookie")
	}
	sshd := conntest.NewServer(t)
	sshd.Start(t)
	t.Cleanup(sshd.Close)
	return &sshTestRig{srv: httpSrv, q: q, db: d, sshd: sshd, connMgr: mgr, cookie: cookie, bus: bus, store: store, smgr: smgr, dir: dir}
}

func (rig *sshTestRig) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequest(method, rig.srv.URL+path, reader)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Cookie", rig.cookie)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	var env map[string]any
	_ = json.NewDecoder(res.Body).Decode(&env)
	return res.StatusCode, env
}

func (rig *sshTestRig) profileID(t *testing.T, env map[string]any) int64 {
	t.Helper()
	data, ok := env["data"].(map[string]any)
	if !ok {
		t.Fatalf("no data envelope in %v", env)
	}
	id, ok := data["id"].(float64)
	if !ok {
		t.Fatalf("no id in %v", data)
	}
	return int64(id)
}

func testKeyPEM(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestSSHProfileCRUDAndRedaction(t *testing.T) {
	rig := newSSHRig(t)
	key := testKeyPEM(t)
	body := fmt.Sprintf(`{"name":"prod-box","host":"127.0.0.1","port":22,"user":"operator","auth_kind":"key","key":%s}`,
		jsonString(key))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create status %d: %v", status, env)
	}
	id := rig.profileID(t, env)

	// The create response must carry presence truth and never material.
	data := env["data"].(map[string]any)
	if data["has_key"] != true || data["has_password"] != false {
		t.Fatalf("presence booleans wrong: %v", data)
	}
	raw, _ := json.Marshal(env)
	if strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatal("key material echoed in create response")
	}

	// List + detail redaction: scan the full serialized body for material.
	status, env = rig.do(t, "GET", "/api/ssh/profiles", "")
	if status != 200 {
		t.Fatalf("list status %d", status)
	}
	raw, _ = json.Marshal(env)
	if strings.Contains(string(raw), "PRIVATE KEY") || strings.Contains(string(raw), key[80:120]) {
		t.Fatal("key material present in list response")
	}
	status, env = rig.do(t, "GET", fmt.Sprintf("/api/ssh/profiles/%d", id), "")
	if status != 200 {
		t.Fatalf("detail status %d", status)
	}
	data = env["data"].(map[string]any)
	if data["has_key"] != true {
		t.Fatalf("detail has_key = %v", data["has_key"])
	}

	// PATCH without secret fields leaves the stored secret untouched.
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id),
		`{"name":"prod-box-renamed"}`)
	if status != 200 {
		t.Fatalf("patch status %d: %v", status, env)
	}
	data = env["data"].(map[string]any)
	if data["name"] != "prod-box-renamed" || data["has_key"] != true {
		t.Fatalf("patch lost secret or name: %v", data)
	}

	// PATCH with fresh key material — the rotation path, so the audit
	// assertions below cover both token shapes truthfully.
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id),
		fmt.Sprintf(`{"key":%s}`, jsonString(testKeyPEM(t))))
	if status != 200 {
		t.Fatalf("rotation patch status %d: %v", status, env)
	}

	// Duplicate name: clean 400, and the failed attempt's freshly minted
	// secret is rolled back — never orphaned garbage in the store.
	before := len(rig.store.Refs())
	dupBody := fmt.Sprintf(`{"name":"prod-box-renamed","host":"h2","user":"op","auth_kind":"key","key":%s}`,
		jsonString(testKeyPEM(t)))
	status, env = rig.do(t, "POST", "/api/ssh/profiles", dupBody)
	if status != 400 {
		t.Fatalf("duplicate create status %d, want 400: %v", status, env)
	}
	if after := len(rig.store.Refs()); after != before {
		t.Fatalf("failed create orphaned secrets: before=%d after=%d", before, after)
	}

	// DELETE without drop leaves the secret; with drop collects it (unshared).
	status, env = rig.do(t, "DELETE", fmt.Sprintf("/api/ssh/profiles/%d", id), "")
	if status != 200 {
		t.Fatalf("delete status %d: %v", status, env)
	}
	status, env = rig.do(t, "GET", fmt.Sprintf("/api/ssh/profiles/%d", id), "")
	if status != 404 {
		t.Fatalf("post-delete detail status %d, want 404", status)
	}
	errData := env["error"].(map[string]any)
	if errData["code"] != "ssh_profile_not_found" {
		t.Fatalf("delete lookup code = %v", errData["code"])
	}

	// Gate line 5: every mutation writes its broker audit pair. Assert
	// each kind this test exercised — create, update, delete — and that
	// the security-relevant semantics ride the argv as bare tokens the
	// redactor cannot eat: rotation on update, keep/drop on delete.
	rows, err := rig.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	seen := map[string]int{}
	var metaOnlyRows, rotationRows int
	for _, r := range rows {
		if r.Result != "ok" {
			continue
		}
		seen[r.Action]++
		if r.Action == "ssh.profile.update" {
			if strings.Contains(r.Argv, "metadata-only") {
				metaOnlyRows++
			} else if strings.Contains(r.Argv, "rotation") {
				rotationRows++
			} else {
				t.Errorf("update audit argv missing rotation semantics: %s", r.Argv)
			}
		}
		if r.Action == "ssh.profile.delete" {
			if !strings.Contains(r.Argv, "keep-secrets") && !strings.Contains(r.Argv, "drop-secrets") {
				t.Errorf("delete audit argv missing drop semantics: %s", r.Argv)
			}
		}
	}
	// Both shapes exercised above: the rename was metadata-only, the
	// key patch a rotation — the tokens must tell them apart truthfully.
	if metaOnlyRows == 0 || rotationRows == 0 {
		t.Errorf("rotation token shapes incomplete: metadata-only=%d rotation=%d", metaOnlyRows, rotationRows)
	}
	for _, action := range []string{"ssh.profile.create", "ssh.profile.update", "ssh.profile.delete"} {
		if seen[action] == 0 {
			t.Errorf("no completed audit row for %s — gate line 5 fails", action)
		}
	}
}

func TestSSHEndpointIdentityChangeComparison(t *testing.T) {
	existing := gen.SshProfile{Host: "EXAMPLE.com", Port: 22, User: "operator"}
	same := gen.CreateSSHProfileParams{Host: "example.com", Port: 22, User: "operator"}
	if sshEndpointIdentityChanged(existing, same) {
		t.Fatal("DNS case-only spelling compared as endpoint mutation")
	}
	same.Port = 2222
	if !sshEndpointIdentityChanged(existing, same) {
		t.Fatal("port movement did not compare as endpoint mutation")
	}
	same.Port = 22
	same.User = "other"
	if !sshEndpointIdentityChanged(existing, same) {
		t.Fatal("user movement did not compare as endpoint mutation")
	}
}

func TestSSHProfileValidation(t *testing.T) {
	rig := newSSHRig(t)
	cases := []struct {
		name, body string
	}{
		{"empty host", `{"name":"x","host":"","user":"op","auth_kind":"agent"}`},
		{"metacharacter host", `{"name":"x","host":"a;touch x","user":"op","auth_kind":"agent"}`},
		{"bad user", `{"name":"x","host":"h","user":"root;rm","auth_kind":"agent"}`},
		{"bad port", `{"name":"x","host":"h","port":0,"user":"op","auth_kind":"agent"}`},
		{"missing key material", `{"name":"x","host":"h","user":"op","auth_kind":"key"}`},
		{"agent with material", `{"name":"x","host":"h","user":"op","auth_kind":"agent","password":"pw"}`},
		{"unknown auth kind", `{"name":"x","host":"h","user":"op","auth_kind":"kerberos"}`},
		{"invalid PEM", `{"name":"x","host":"h","user":"op","auth_kind":"key","key":"not-a-key"}`},
		{"unknown shared ref", `{"name":"x","host":"h","user":"op","auth_kind":"key","secret_ref":"sec_nonexistent"}`},
		{"relative shell", `{"name":"x","host":"h","user":"op","auth_kind":"agent","shell":"bash"}`},
	}
	for _, tc := range cases {
		status, env := rig.do(t, "POST", "/api/ssh/profiles", tc.body)
		if status != 400 {
			t.Errorf("%s: status %d, want 400 — %v", tc.name, status, env)
		}
	}
	// Passphrase-protected keys are out of scope — honest rejection at save.
	priv := encryptedKeyPEM(t)
	body := fmt.Sprintf(`{"name":"x","host":"h","user":"op","auth_kind":"key","key":%s}`, jsonString(priv))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 400 {
		t.Fatalf("passphrase key status %d, want 400 — %v", status, env)
	}
}

func encryptedKeyPEM(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "test", []byte("pass"))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestSSHConnectTrustFlowThroughAPI(t *testing.T) {
	rig := newSSHRig(t)
	rig.sshd.SetPassword("correct-pw")
	host, port := rig.sshd.Addr()
	body := fmt.Sprintf(`{"name":"target","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"correct-pw"}`, host, port)
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create status %d: %v", status, env)
	}
	id := rig.profileID(t, env)
	if env["data"].(map[string]any)["conn_state"] != "disconnected" {
		t.Fatalf("new profile conn_state = %v, want disconnected snapshot", env["data"])
	}

	// Unknown host key: 409 carrying the operator's decision material.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("untrusted connect status %d, want 409: %v", status, env)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "host_key_unknown" {
		t.Fatalf("code = %v", errObj["code"])
	}
	detail := errObj["detail"].(map[string]any)
	fp, _ := detail["fingerprint"].(string)
	keyBlob, _ := detail["key"].(string)
	keyType, _ := detail["key_type"].(string)
	if fp == "" || keyBlob == "" || keyType == "" {
		t.Fatalf("detail missing trust material: %v", detail)
	}

	// The ssh.connection frame chain must surface on the bus — the WS
	// contract's server-side origin.
	sub := rig.bus.Sub()
	defer rig.bus.Unsub(sub)

	// Trust the presented key, then connect succeeds.
	trustBody := sshTrustBody(keyType, fp, keyBlob, detail["host_port"].(string))
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
	if status != 200 {
		t.Fatalf("trust status %d: %v", status, env)
	}
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("trusted connect status %d: %v", status, env)
	}
	data := env["data"].(map[string]any)
	if data["state"] != "connected" {
		t.Fatalf("connect state = %v", data)
	}
	status, env = rig.do(t, "GET", fmt.Sprintf("/api/ssh/profiles/%d", id), "")
	if status != 200 || env["data"].(map[string]any)["conn_state"] != "connected" {
		t.Fatalf("profile snapshot after connect = %d %v, want conn_state connected", status, env)
	}
	// At least one ssh.connection frame must have arrived by now.
	deadline := time.Now().Add(2 * time.Second)
	seen := false
	for time.Now().Before(deadline) && !seen {
		select {
		case ev := <-sub:
			if ev.Type == "ssh.connection" && ev.State == "connected" {
				seen = true
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	if !seen {
		t.Fatal("no ssh.connection connected frame on the bus")
	}

	// Wrong-password auth failure: 502 ssh_auth_failed, never the secret.
	rig.sshd.SetPassword("rotated-pw")
	rig2 := *rig // shallow — reuse server; new profile with wrong secret
	_ = rig2
	body = fmt.Sprintf(`{"name":"wrongpw","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"stale-pw"}`, host, port)
	status, env = rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create wrongpw status %d: %v", status, env)
	}
	id2 := rig.profileID(t, env)
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id2), "")
	if status != 502 {
		t.Fatalf("auth failure status %d, want 502: %v", status, env)
	}
	errObj = env["error"].(map[string]any)
	if errObj["code"] != "ssh_auth_failed" {
		t.Fatalf("code = %v", errObj["code"])
	}
	raw, _ := json.Marshal(env)
	if strings.Contains(string(raw), "stale-pw") {
		t.Fatal("auth error echoes secret material")
	}

	// Changed key: hard failure carrying both fingerprints, then audited
	// re-trust restores connectivity — the full operator loop, never silent.
	rig.sshd.RegenHostKey(t)
	// The changed-key gate applies at handshake time — a still-live
	// multiplexed connection legitimately keeps working without one.
	// The real-world shape is sshd restarting with a new key: kill the
	// transport, let death settle, and the next dial re-handshakes.
	rig.sshd.KillConns()
	deadline2 := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline2) {
		status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
		if status == 409 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status != 409 {
		t.Fatalf("changed-key connect status %d, want 409: %v", status, env)
	}
	errObj = env["error"].(map[string]any)
	if errObj["code"] != "host_key_changed" {
		t.Fatalf("code = %v, want host_key_changed", errObj["code"])
	}
	detail = errObj["detail"].(map[string]any)
	newFP, _ := detail["fingerprint"].(string)
	storedFP, _ := detail["stored_fingerprint"].(string)
	newKeyBlob, _ := detail["key"].(string)
	if newFP == "" || storedFP == "" || newFP == storedFP {
		t.Fatalf("changed-key detail must carry distinct fingerprints: %v", detail)
	}
	newKeyType, _ := detail["key_type"].(string)
	trustBody = sshTrustBody(newKeyType, newFP, newKeyBlob, detail["host_port"].(string))
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), trustBody)
	if status != 200 {
		t.Fatalf("re-trust status %d: %v", status, env)
	}
	// The auth-failure leg rotated the server's accepted password — restore
	// the credential this profile actually carries before reconnecting.
	rig.sshd.SetPassword("correct-pw")
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("post-retrust connect status %d: %v", status, env)
	}

	// Fingerprint/key mismatch is rejected — the store never records a
	// bare assertion.
	badTrust := fmt.Sprintf(`{"key_type":%s,"fingerprint":"SHA256:wrongwrongwrong","key":%s,"host_port":%s}`,
		jsonString(keyType), jsonString(newKeyBlob), jsonString(detail["host_port"].(string)))
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), badTrust)
	if status != 400 {
		t.Fatalf("mismatched trust status %d, want 400", status)
	}

	// The decision is endpoint-exact: neither omission nor a stale/modal
	// endpoint can record key material against a different machine than
	// the one whose fingerprint the operator inspected.
	wrongEndpoint := sshTrustBody(newKeyType, newFP, newKeyBlob, conn.NormalizeHostPort(host, port+1))
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), wrongEndpoint)
	if status != 400 || !strings.Contains(fmt.Sprint(env["error"]), "host_port does not match") {
		t.Fatalf("endpoint-mismatched trust = %d %v, want a 400 host_port refusal", status, env)
	}
	omittedEndpoint := fmt.Sprintf(`{"key_type":%s,"fingerprint":%s,"key":%s}`,
		jsonString(newKeyType), jsonString(newFP), jsonString(newKeyBlob))
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), omittedEndpoint)
	if status != 400 || !strings.Contains(fmt.Sprint(env["error"]), "host_port is required") {
		t.Fatalf("endpoint-less trust = %d %v, want a 400 host_port requirement", status, env)
	}

	// The audit trail shows every mutation as a brokered pair.
	var trustRows, connectRows, retrustRows int
	rows, err := rig.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	for _, row := range rows {
		if row.Action == "ssh.trust" && row.Result == "ok" {
			trustRows++
			if strings.Contains(row.Argv, "re-trust") {
				retrustRows++
			}
		}
		if row.Action == "ssh.connect" {
			connectRows++
		}
	}
	if trustRows == 0 || connectRows == 0 {
		t.Fatalf("audit missing: trust ok rows=%d connect rows=%d", trustRows, connectRows)
	}
	// §08: the re-trust after the changed-key hard failure is prominent in
	// the trail — distinguishable from a first trust, never silent.
	if retrustRows == 0 {
		t.Fatal("re-trust marker missing from audit argv — a key replacement is indistinguishable from first trust")
	}
}

func TestSSHDropSecretsSharingSemantics(t *testing.T) {
	rig := newSSHRig(t)
	key := testKeyPEM(t)
	body := fmt.Sprintf(`{"name":"one","host":"h1","user":"op","auth_kind":"key","key":%s}`, jsonString(key))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create one: %v", env)
	}
	id1 := rig.profileID(t, env)
	ref := env["data"].(map[string]any)["secret_ref"].(string)
	if ref == "" {
		t.Fatal("no secret_ref in create response — sharing requires it")
	}
	// Second profile shares the same ref — the deliberate-sharing path.
	body = fmt.Sprintf(`{"name":"two","host":"h2","user":"op","auth_kind":"key","secret_ref":%s}`, jsonString(ref))
	status, env = rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create two with shared ref: status %d %v", status, env)
	}
	id2 := rig.profileID(t, env)

	// Delete one with drop — secret survives because profile two references
	// it, and the response must SAY the drop was not honored: an operator
	// believing a shared secret is gone is false confidence.
	status, env = rig.do(t, "DELETE", fmt.Sprintf("/api/ssh/profiles/%d?drop_secrets=true", id1), "")
	if status != 200 {
		t.Fatalf("delete one status %d", status)
	}
	if env["data"].(map[string]any)["secrets_dropped"] != false {
		t.Fatalf("shared delete secrets_dropped = %v, want false — the response must not lie about collection", env["data"])
	}
	// Delete two with drop — now unshared, the secret is collected and
	// the response says so.
	status, env = rig.do(t, "DELETE", fmt.Sprintf("/api/ssh/profiles/%d?drop_secrets=true", id2), "")
	if status != 200 {
		t.Fatalf("delete two status %d", status)
	}
	if env["data"].(map[string]any)["secrets_dropped"] != true {
		t.Fatalf("unshared delete secrets_dropped = %v, want true", env["data"])
	}
	// Proof of collection: a new profile referencing the old ref must fail.
	body = fmt.Sprintf(`{"name":"three","host":"h3","user":"op","auth_kind":"key","secret_ref":%s}`, jsonString(ref))
	status, env = rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 400 {
		t.Fatalf("dropped ref reuse status %d, want 400", status)
	}

	// The audit rows must show the drop request — a delete that dropped
	// secrets is forensically indistinguishable from one that kept them
	// without it (gate line 5: the mutation's irreversible half is what
	// audit exists to remember).
	rows, err := rig.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	// Count the outcome rows — the brokered pair writes started+ok for
	// one operation, and operations are the forensic unit.
	dropFlagged := 0
	for _, r := range rows {
		if r.Action == "ssh.profile.delete" && r.Result == "ok" && strings.Contains(r.Argv, "drop-secrets") {
			dropFlagged++
		}
		if r.Action == "ssh.profile.delete" && strings.Contains(r.Argv, "PRIVATE KEY") {
			t.Fatal("delete audit argv carries key material — audit is never a leak path")
		}
	}
	if dropFlagged != 2 {
		t.Fatalf("drop-flagged delete audit operations = %d, want 2 — the mutation's irreversible half must be visible", dropFlagged)
	}
}

func TestSSHProfileRoleGating(t *testing.T) {
	rig := newSSHRig(t)
	ctx := context.Background()
	if _, err := rig.q.CreateUser(ctx, gen.CreateUserParams{
		Username: "viewer", PasswordHash: auth.HashPassword("viewer-pass"), Role: "viewer",
	}); err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	res, err := http.Post(rig.srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"viewer","password":"viewer-pass"}`))
	if err != nil {
		t.Fatalf("viewer login: %v", err)
	}
	res.Body.Close()
	var cookie string
	for _, ck := range res.Cookies() {
		if ck.Name == auth.CookieName {
			cookie = ck.Name + "=" + ck.Value
		}
	}
	req, _ := http.NewRequest("POST", rig.srv.URL+"/api/ssh/profiles",
		strings.NewReader(`{"name":"x","host":"h","user":"op","auth_kind":"agent"}`))
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Content-Type", "application/json")
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("viewer post: %v", err)
	}
	res2.Body.Close()
	if res2.StatusCode != 403 {
		t.Fatalf("viewer create status %d, want 403", res2.StatusCode)
	}
	// Reads stay open to viewers — connectivity visibility is not a mutation.
	req, _ = http.NewRequest("GET", rig.srv.URL+"/api/ssh/profiles", nil)
	req.Header.Set("Cookie", cookie)
	res3, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("viewer list: %v", err)
	}
	res3.Body.Close()
	if res3.StatusCode != 200 {
		t.Fatalf("viewer list status %d, want 200", res3.StatusCode)
	}
}

// rotationToken is the audit-forensics contract in miniature: every
// credential-affecting update shape must be distinguishable from
// metadata-only, because the audit row is the only place an operator
// can later ask "did authentication change here".
func TestSSHRotationTokenShapes(t *testing.T) {
	key := "k"
	pw := "p"
	ref := "sec_x"
	cases := []struct {
		name string
		in   sshProfileIn
		want string
	}{
		{"key material is rotation", sshProfileIn{Key: &key}, "rotation"},
		{"password material is rotation", sshProfileIn{Password: &pw}, "rotation"},
		{"ref set is rebind", sshProfileIn{SecretRef: &ref}, "rebind"},
		{"ref clear is rebind — binding moved", sshProfileIn{SecretRef: strPtr("")}, "rebind"},
		{"nothing credential-shaped is metadata-only", sshProfileIn{}, "metadata-only"},
	}
	for _, tc := range cases {
		if got := rotationToken(tc.in); got != tc.want {
			t.Errorf("%s: rotationToken = %q, want %q", tc.name, got, tc.want)
		}
	}
	if endpointToken(true) != "endpoint-mutation" || endpointToken(false) != "endpoint-unchanged" {
		t.Fatal("endpoint audit tokens drifted — mutation/unchanged must stay distinguishable")
	}
}

func strPtr(s string) *string { return &s }

// TestSSHSecretsManagementSurface is the collection lifecycle the
// rotated-secret gap needed: rotation orphans the old ref, the list
// surface shows it orphaned, collection is explicit, the two refusals
// are honest, and the profile referencing its own secret is never
// bricked. The accumulation path that previously ran forever now has
// its operator-controlled drain.
func TestSSHSecretsManagementSurface(t *testing.T) {
	rig := newSSHRig(t)
	key := testKeyPEM(t)
	body := fmt.Sprintf(`{"name":"life","host":"h1","user":"op","auth_kind":"key","key":%s}`, jsonString(key))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create: %v", env)
	}
	id := rig.profileID(t, env)
	oldRef := env["data"].(map[string]any)["secret_ref"].(string)
	if oldRef == "" {
		t.Fatal("no ref on create")
	}

	// Rotate: fresh material mints a new ref, orphaning the old one.
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id),
		fmt.Sprintf(`{"key":%s}`, jsonString(testKeyPEM(t))))
	if status != 200 {
		t.Fatalf("rotate: %v", env)
	}
	newRef := env["data"].(map[string]any)["secret_ref"].(string)
	if newRef == "" || newRef == oldRef {
		t.Fatalf("rotation did not mint a fresh ref: old=%q new=%q", oldRef, newRef)
	}

	// The list surface: both refs present, the orphan visibly profileless,
	// never any material.
	status, env = rig.do(t, "GET", "/api/secrets", "")
	if status != 200 {
		t.Fatalf("list secrets status %d", status)
	}
	entries := env["data"].(map[string]any)["secrets"].([]any)
	usage := map[string]int{}
	prevRef := ""
	for _, e := range entries {
		entry := e.(map[string]any)
		ref := entry["ref"].(string)
		if prevRef != "" && ref < prevRef {
			t.Fatalf("refs not sorted — map-order jitter is operator-visible: %q after %q", ref, prevRef)
		}
		prevRef = ref
		usage[ref] = len(entry["profiles"].([]any))
		raw := fmt.Sprintf("%v", entry)
		if strings.Contains(raw, "PRIVATE KEY") {
			t.Fatal("secret material in list response — refs only, forever")
		}
	}
	if usage[oldRef] != 0 {
		t.Fatalf("rotated-away ref shows %d profiles, want orphaned", usage[oldRef])
	}
	if usage[newRef] != 1 {
		t.Fatalf("current ref shows %d profiles, want 1", usage[newRef])
	}

	// Deleting the IN-USE ref refuses honestly — the detail names the
	// profile, and nothing is bricked.
	status, env = rig.do(t, "DELETE", "/api/secrets/"+newRef, "")
	if status != 409 {
		t.Fatalf("in-use delete status %d, want 409", status)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "secret_in_use" {
		t.Fatalf("in-use code = %v", errObj["code"])
	}
	detail := errObj["detail"].(map[string]any)
	profs := detail["profiles"].([]any)
	if len(profs) != 1 || profs[0] != "life" {
		t.Fatalf("in-use detail does not name the referencing profile: %v", detail)
	}
	if !rig.store.Has(newRef) {
		t.Fatal("refused delete collected the secret anyway — profile bricked")
	}

	// Collecting the orphan succeeds — the exact accumulation path now
	// has its drain.
	status, env = rig.do(t, "DELETE", "/api/secrets/"+oldRef, "")
	if status != 200 {
		t.Fatalf("orphan delete status %d: %v", status, env)
	}
	if rig.store.Has(oldRef) {
		t.Fatal("orphan secret survived explicit collection")
	}

	// Unknown refs are an honest 404, never a silent success.
	status, env = rig.do(t, "DELETE", "/api/secrets/"+oldRef, "")
	if status != 404 {
		t.Fatalf("re-delete status %d, want 404", status)
	}
	if env["error"].(map[string]any)["code"] != "secrets_unknown" {
		t.Fatalf("re-delete code = %v", env["error"])
	}

	// Collection is brokered: the audit pair records the irreversible op.
	rows, err := rig.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	dropRows := 0
	for _, r := range rows {
		if r.Action == "secrets.drop" && r.Result == "ok" {
			dropRows++
			if !strings.Contains(r.Argv, oldRef) {
				t.Error("drop audit argv missing the ref — collection is irreversible, the row must say what")
			}
		}
	}
	if dropRows != 1 {
		t.Fatalf("secrets.drop audit rows = %d, want 1", dropRows)
	}
}
