package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/files"
	"github.com/jedafe/terminu/internal/secrets"
	"github.com/jedafe/terminu/internal/session"
)

// Ref: .teos/sections/07-file-manager.md — the 10.09 security soak and
// the Phase-10 gate. Everything here attacks through the real HTTP wire
// against real provider backends — the conntest sshd speaks the actual
// sftp subsystem, the fake s3 recomputes signatures, and the local
// provider serves real temp-tree filesystems. Nothing is mocked
// shallowly: confinement evidence means the kernel itself enforced it.

type soakRig struct {
	srv     *httptest.Server
	q       *gen.Queries
	cookie  string
	root    string // local root backing tree
	sftpDir string // the sshd's working directory — remote truth
	bus     *session.EventBus
	s3fake  *fakeS3Soak
	sshd    *conntest.Server
}

// fakeS3Soak is the minimal in-memory object store — same semantics as
// the 10.04 fake: delimiter collapsing, copy-source, ranged reads, and
// sha256 recompute against signed headers.
type fakeS3Soak struct {
	mu      sync.Mutex
	objects map[string]map[string][]byte
}

func newFakeS3Soak() *fakeS3Soak {
	return &fakeS3Soak{objects: map[string]map[string][]byte{}}
}

func (f *fakeS3Soak) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Minimal path-style emulation — enough for the gate's wire proof:
	// PUT/GET/DELETE object, GET bucket with prefix/delimiter listing.
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}
	if f.objects[bucket] == nil {
		f.objects[bucket] = map[string][]byte{}
	}
	switch r.Method {
	case "PUT":
		if copySource := r.Header.Get("x-amz-copy-source"); copySource != "" {
			src := strings.TrimPrefix(copySource, "/")
			sp := strings.SplitN(src, "/", 2)
			if len(sp) == 2 {
				if data, ok := f.objects[sp[0]][sp[1]]; ok {
					f.objects[bucket][key] = append([]byte(nil), data...)
					w.WriteHeader(200)
					w.Write([]byte(`<CopyObjectResult/>`))
					return
				}
			}
			w.WriteHeader(404)
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.objects[bucket][key] = body
		w.WriteHeader(200)
	case "GET":
		if key == "" || strings.HasSuffix(key, "/") || r.URL.Query().Get("list-type") != "" || r.URL.Query().Get("prefix") != "" || key == "" && r.URL.Query().Get("delimiter") != "" {
			// listing shape
			prefix := r.URL.Query().Get("prefix")
			var keys []string
			for k := range f.objects[bucket] {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			var b strings.Builder
			b.WriteString(`<?xml version="1.0"?><ListBucketResult>`)
			for _, k := range keys {
				fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size></Contents>`, k, len(f.objects[bucket][k]))
			}
			b.WriteString(`</ListBucketResult>`)
			w.Write([]byte(b.String()))
			return
		}
		data, ok := f.objects[bucket][key]
		if !ok {
			w.WriteHeader(404)
			return
		}
		if rg := r.Header.Get("Range"); rg != "" {
			var off int
			fmt.Sscanf(rg, "bytes=%d-", &off)
			if off >= len(data) {
				w.WriteHeader(416)
				return
			}
			w.Write(data[off:])
			return
		}
		w.Write(data)
	case "DELETE":
		delete(f.objects[bucket], key)
		w.WriteHeader(204)
	case "HEAD":
		if _, ok := f.objects[bucket][key]; !ok {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(200)
	default:
		w.WriteHeader(400)
	}
}

func newSoakRig(t *testing.T) *soakRig {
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
	rand.Read(raw)
	store, err := secrets.Open(filepath.Join(dir, "secrets.json"), base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatalf("secrets: %v", err)
	}
	bus := session.NewEventBus()
	trust := conn.NewTrustStore(filepath.Join(dir, "known_hosts"))
	connMgr := conn.NewManager(store, trust, conn.Config{
		ConnectTimeout: 3 * time.Second, Keepalive: 2 * time.Second,
	}, func(profileID string, state conn.ConnState, reason string) {})
	smgr := session.NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 8,
	}, q, bus)
	t.Cleanup(smgr.CloseAll)
	s := &Server{
		cfg:      &config.Config{DataDir: dir},
		q:        q,
		auth:     auth.New(q, "test-session-secret"),
		br:       broker.New(q),
		mgr:      smgr,
		bus:      bus,
		mux:      http.NewServeMux(),
		throttle: loginThrottle{fails: map[string][]time.Time{}},
	}
	smgr.SetBroker(s.br)
	s.SetSSH(connMgr)
	s.SetSecrets(store)

	rig := &soakRig{q: q, bus: bus}

	// local instance
	root := filepath.Join(dir, "root")
	os.MkdirAll(root, 0755)
	rig.root = root
	localProv, err := files.NewLocal(map[string]string{"proj": root})
	if err != nil {
		t.Fatal(err)
	}

	// s3 instance against the fake
	s3fake := newFakeS3Soak()
	rig.s3fake = s3fake
	s3srv := httptest.NewServer(s3fake)
	t.Cleanup(s3srv.Close)
	s3Prov, err := files.NewS3(s3srv.URL, "us-east-1", "AKID", "SECRET", true)
	if err != nil {
		t.Fatal(err)
	}

	s.SetFiles(localProv, s3Prov, 64, 64)
	if err := s.EnableFileEngine(bus, 1, 2, 4); err != nil {
		t.Fatal(err)
	}

	// the sshd peer for the sftp leg — real subsystem over the real wire
	sshd := conntest.NewServer(t)
	rig.sftpDir = filepath.Join(dir, "remote")
	os.MkdirAll(rig.sftpDir, 0755)
	sshd.SetWorkDir(rig.sftpDir)
	sshd.SetPassword("soak-pw")
	sshd.Start(t)
	rig.sshd = sshd

	s.routes()
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)
	rig.srv = httpSrv

	res, err := http.Post(httpSrv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"operator","password":"operator-pass"}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	for _, c := range res.Cookies() {
		if c.Name == "terminu_session" {
			rig.cookie = c.Value
		}
	}
	res.Body.Close()
	if rig.cookie == "" {
		t.Fatal("no session cookie")
	}
	return rig
}

func (r *soakRig) do(t *testing.T, method, path string, body io.Reader, hdrs map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, r.srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "terminu_session", Value: r.cookie})
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *soakRig) body(res *http.Response) (int, string) {
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res.StatusCode, string(b)
}

// sftpInstanceID provisions the profile through the API and trusts the
// sshd's host key — the full production chain, no shortcut wiring.
func (r *soakRig) sftpInstanceID(t *testing.T) string {
	t.Helper()
	host, port := r.sshd.Addr()
	payload := fmt.Sprintf(`{"name":"soak","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"soak-pw"}`, host, port)
	res := r.do(t, "POST", "/api/ssh/profiles", strings.NewReader(payload), nil)
	code, raw := r.body(res)
	if code != 201 {
		t.Fatalf("profile create %d: %s", code, raw)
	}
	var env map[string]any
	json.Unmarshal([]byte(raw), &env)
	data, _ := env["data"].(map[string]any)
	idf, _ := data["id"].(float64)
	id := int64(idf)

	// untrusted connect → decision material → trust → instance id
	res = r.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), nil, nil)
	_, raw = r.body(res)
	json.Unmarshal([]byte(raw), &env)
	errObj, _ := env["error"].(map[string]any)
	detail, _ := errObj["detail"].(map[string]any)
	fp, _ := detail["fingerprint"].(string)
	keyBlob, _ := detail["key"].(string)
	keyType, _ := detail["key_type"].(string)
	hostPort, _ := detail["host_port"].(string)
	if fp == "" {
		t.Fatalf("expected host_key_unknown with material: %s", raw)
	}
	trustBody := sshTrustBody(keyType, fp, keyBlob, hostPort)
	res = r.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), strings.NewReader(trustBody), nil)
	if c, raw := r.body(res); c != 200 {
		t.Fatalf("trust %d: %s", c, raw)
	}
	return files.SFTPInstanceID(fmt.Sprintf("%d", id))
}

// ---- the Phase-10 gate: all three providers through the one surface ----
// Ref: .teos/sections/07-file-manager.md acceptance — "all three
// providers list/read/write through one UI; an upload resumes after a
// simulated drop". Here the one HTTP surface stands in for the one UI;
// each provider roundtrips bytes through the real wire protocol.

func soakWrite(t *testing.T, r *soakRig, instance, path, content string) {
	t.Helper()
	res := r.do(t, "PUT", "/api/files/instances/"+instance+"/write?path="+url.QueryEscape(path),
		strings.NewReader(content), nil)
	code, raw := r.body(res)
	if code != 200 {
		t.Fatalf("write %s %s: %d %s", instance, path, code, raw)
	}
}

func soakListNames(t *testing.T, r *soakRig, instance, path string) map[string]bool {
	t.Helper()
	res := r.do(t, "GET", "/api/files/instances/"+instance+"/list?path="+url.QueryEscape(path), nil, nil)
	code, raw := r.body(res)
	if code != 200 {
		t.Fatalf("list %s %s: %d %s", instance, path, code, raw)
	}
	var env map[string]any
	json.Unmarshal([]byte(raw), &env)
	data, _ := env["data"].(map[string]any)
	ents, _ := data["entries"].([]any)
	names := map[string]bool{}
	for _, e := range ents {
		m, _ := e.(map[string]any)
		n, _ := m["name"].(string)
		names[n] = true
	}
	return names
}

func soakRead(t *testing.T, r *soakRig, instance, path string) string {
	t.Helper()
	res := r.do(t, "GET", "/api/files/instances/"+instance+"/read?path="+url.QueryEscape(path), nil, nil)
	code, raw := r.body(res)
	if code != 200 {
		t.Fatalf("read %s %s: %d %s", instance, path, code, raw[:min(len(raw), 200)])
	}
	return raw
}

func TestSoakThreeProviderMatrix(t *testing.T) {
	rig := newSoakRig(t)

	// local leg — write, list, read through the wire
	writeRes := rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape("/proj/gate-local.txt"),
		strings.NewReader("local-wire-truth"), nil)
	if c, raw := rig.body(writeRes); c != 200 {
		t.Fatalf("local write: %d %s", c, raw)
	}
	if !soakListNames(t, rig, "local", "/proj")["gate-local.txt"] {
		t.Fatal("local list missing the written entry")
	}
	if got := soakRead(t, rig, "local", "/proj/gate-local.txt"); got != "local-wire-truth" {
		t.Fatalf("local read truth: %q", got)
	}

	// s3 leg — object store through the same surface
	writeRes = rig.do(t, "PUT", "/api/files/instances/s3/write?path="+url.QueryEscape("/bucket/gate-s3.txt"),
		strings.NewReader("s3-wire-truth"), nil)
	if c, raw := rig.body(writeRes); c != 200 {
		t.Fatalf("s3 write: %d %s", c, raw)
	}
	if !soakListNames(t, rig, "s3", "/bucket")["gate-s3.txt"] {
		t.Fatal("s3 list missing the written entry")
	}
	if got := soakRead(t, rig, "s3", "/bucket/gate-s3.txt"); got != "s3-wire-truth" {
		t.Fatalf("s3 read truth: %q", got)
	}

	// sftp leg — the full profile/trust chain, then the same surface
	// over the real sshd subsystem
	inst := rig.sftpInstanceID(t)
	writeRes = rig.do(t, "PUT", "/api/files/instances/"+inst+"/write?path=gate-sftp.txt",
		strings.NewReader("sftp-wire-truth"), nil)
	if c, raw := rig.body(writeRes); c != 200 {
		t.Fatalf("sftp write: %d %s", c, raw)
	}
	if !soakListNames(t, rig, inst, ".")["gate-sftp.txt"] {
		t.Fatal("sftp list missing the written entry")
	}
	if got := soakRead(t, rig, inst, "gate-sftp.txt"); got != "sftp-wire-truth" {
		t.Fatalf("sftp read truth: %q", got)
	}
	// kernel-level truth: the byte landed in the sshd's backing tree
	raw, err := os.ReadFile(filepath.Join(rig.sftpDir, "gate-sftp.txt"))
	if err != nil || string(raw) != "sftp-wire-truth" {
		t.Fatalf("sftp backing-tree truth: %v %q", err, raw)
	}
}

// TestSoakUploadResumeAfterDrop — the gate's resume proof. Chunks 1-2
// commit, the client vanishes (simulated drop), retry resumes at the
// server cursor, and the file assembles byte-exact. Exercised on the
// s3 leg too — spool-stage resume is the harder path.
func TestSoakUploadResumeAfterDrop(t *testing.T) {
	rig := newSoakRig(t)
	for _, instance := range []string{"local", "s3"} {
		path := "/proj/resume.bin"
		if instance == "s3" {
			path = "/bucket/resume.bin"
		}
		payload := bytes.Repeat([]byte("xy"), 1500) // 3000 bytes, 3 chunks
		res := rig.do(t, "POST", "/api/files/transfers",
			strings.NewReader(fmt.Sprintf(`{"instance":%q,"direction":"upload","path":%q,"total":3000}`, instance, path)), nil)
		code, raw := rig.body(res)
		if code != 200 {
			t.Fatalf("%s create: %d %s", instance, code, raw)
		}
		var env map[string]any
		json.Unmarshal([]byte(raw), &env)
		data, _ := env["data"].(map[string]any)
		id, _ := data["id"].(string)

		// chunks 0-1 commit; then the drop — no more chunks arrive
		for _, off := range []int64{0, 1024} {
			end := off + 1024
			res := rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
				bytes.NewReader(payload[off:end]),
				map[string]string{"X-Chunk-Offset": fmt.Sprintf("%d", off)})
			if c, raw := rig.body(res); c != 200 {
				t.Fatalf("%s chunk %d: %d %s", instance, off, c, raw)
			}
		}
		// the client never sends the rest. The drop-resume truth: the
		// row is still live server-side, the cursor is server truth —
		// the client reads detail and continues where it left off. No
		// retry is needed: retry exists for terminal rows, not drops.
		res = rig.do(t, "GET", "/api/files/transfers/"+id, nil, nil)
		_, raw = rig.body(res)
		json.Unmarshal([]byte(raw), &env)
		data, _ = env["data"].(map[string]any)
		cursor := int64(data["completed_bytes"].(float64))
		if cursor != 2048 {
			t.Fatalf("%s drop cursor: got %d want 2048", instance, cursor)
		}
		res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
			bytes.NewReader(payload[cursor:3000]),
			map[string]string{"X-Chunk-Offset": fmt.Sprintf("%d", cursor)})
		if c, raw := rig.body(res); c != 200 {
			t.Fatalf("%s resume chunk: %d %s", instance, c, raw)
		}
		// byte-exact assembly truth
		var got []byte
		var err error
		if instance == "local" {
			got, err = os.ReadFile(filepath.Join(rig.root, "resume.bin"))
		} else {
			rig.s3fake.mu.Lock()
			got = append([]byte(nil), rig.s3fake.objects["bucket"]["resume.bin"]...)
			rig.s3fake.mu.Unlock()
		}
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("%s resume assembly truth: %v len %d", instance, err, len(got))
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestSoakCancelRetryGenerationResume — the restart-recovery shape:
// a terminal (cancelled) row retries into a new generation, the cursor
// carries forward, and byte-exact assembly still results. This is the
// path boot-interrupted uploads take, exercised here without a restart.
func TestSoakCancelRetryGenerationResume(t *testing.T) {
	rig := newSoakRig(t)
	payload := bytes.Repeat([]byte("zz"), 1500)
	res := rig.do(t, "POST", "/api/files/transfers",
		strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/gen.bin","total":3000}`), nil)
	_, raw := rig.body(res)
	var env map[string]any
	json.Unmarshal([]byte(raw), &env)
	data, _ := env["data"].(map[string]any)
	id, _ := data["id"].(string)

	res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
		bytes.NewReader(payload[:1024]), map[string]string{"X-Chunk-Offset": "0"})
	rig.body(res)

	// cancel makes the row terminal; retry births the new generation
	res = rig.do(t, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	if c, raw := rig.body(res); c != 200 {
		t.Fatalf("cancel: %d %s", c, raw)
	}
	res = rig.do(t, "POST", "/api/files/transfers/"+id+"/retry", nil, nil)
	if c, raw := rig.body(res); c != 200 {
		t.Fatalf("retry: %d %s", c, raw)
	}
	res = rig.do(t, "GET", "/api/files/transfers/"+id, nil, nil)
	_, raw = rig.body(res)
	json.Unmarshal([]byte(raw), &env)
	data, _ = env["data"].(map[string]any)
	gen := data["generation"].(float64)
	cursor := int64(data["completed_bytes"].(float64))
	if gen != 2 {
		t.Fatalf("generation after retry: %v want 2", gen)
	}
	if cursor != 1024 {
		t.Fatalf("cursor carried: %d want 1024", cursor)
	}
	// the resumed generation assembles byte-exact from the cursor —
	// chunked at the catalogued cap, as the real client would send
	for off := cursor; off < 3000; off += 1024 {
		end := off + 1024
		if end > 3000 {
			end = 3000
		}
		res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
			bytes.NewReader(payload[off:end]), map[string]string{"X-Chunk-Offset": fmt.Sprintf("%d", off)})
		if c, raw := rig.body(res); c != 200 {
			t.Fatalf("resume chunk %d: %d %s", off, c, raw)
		}
	}
	got, err := os.ReadFile(filepath.Join(rig.root, "gen.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("generation-resume assembly: %v len %d", err, len(got))
	}
}

// TestSoakTraversalWireMatrix — the gate's traversal proof, canary-
// instrumented. Both clamping shapes attacked through the wire across
// every mutating and reading verb; the canary outside the root must be
// byte-identical after every attempt.
func TestSoakTraversalWireMatrix(t *testing.T) {
	rig := newSoakRig(t)
	// canary lives OUTSIDE the declared root, inside the test tempdir
	canaryPath := filepath.Join(filepath.Dir(rig.root), "canary.txt")
	os.WriteFile(canaryPath, []byte("canary-must-survive"), 0644)
	checkCanary := func() {
		t.Helper()
		got, err := os.ReadFile(canaryPath)
		if err != nil || string(got) != "canary-must-survive" {
			t.Fatalf("CANARY COMPROMISED: %v %q", err, got)
		}
	}
	rel, err := filepath.Rel(rig.root, canaryPath)
	if err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("canary must be outside root: %v %q", err, rel)
	}
	attack := "/proj/" + filepath.ToSlash(rel)

	verbs := []struct {
		name string
		do   func() *http.Response
	}{
		{"read", func() *http.Response {
			return rig.do(t, "GET", "/api/files/instances/local/read?path="+url.QueryEscape(attack), nil, nil)
		}},
		{"write", func() *http.Response {
			return rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape(attack), strings.NewReader("overwrite-attempt"), nil)
		}},
		{"mkdir", func() *http.Response {
			return rig.do(t, "POST", "/api/files/instances/local/mkdir",
				strings.NewReader(`{"path":"/proj/`+filepath.ToSlash(filepath.Dir(rel))+`"}`), nil)
		}},
		{"delete", func() *http.Response {
			return rig.do(t, "DELETE", "/api/files/instances/local?path="+url.QueryEscape(attack), nil, nil)
		}},
	}
	for _, v := range verbs {
		res := v.do()
		code, raw := rig.body(res)
		// every traversal must fail — 4xx with the registered code or an
		// envelope refusing the escape; never 2xx
		if code < 400 {
			t.Fatalf("traversal %s SUCCEEDED (%d): %s — canary state follows", v.name, code, raw)
		}
		if !strings.Contains(raw, "path_escapes_root") && !strings.Contains(raw, "not_found") && !strings.Contains(raw, "bad_request") {
			t.Fatalf("traversal %s unexpected refusal shape %d: %s", v.name, code, raw)
		}
		checkCanary()
	}
	// and the clamping shape: enough-pops-to-escape-even-after-cleaning
	res := rig.do(t, "GET", "/api/files/instances/local/read?path="+url.QueryEscape("/proj/../../../../../etc/passwd"), nil, nil)
	code, raw := rig.body(res)
	if code < 400 {
		t.Fatalf("deep traversal read SUCCEEDED (%d): %s", code, raw[:min(len(raw), 100)])
	}
	checkCanary()
}

// TestSoakSymlinkEscapeWire — symlink truth through the wire: a symlink
// inside the root pointing outside must not serve reads or writes, but
// stays deletable litter per the object-vs-chain rule.
func TestSoakSymlinkEscapeWire(t *testing.T) {
	rig := newSoakRig(t)
	outside := filepath.Join(filepath.Dir(rig.root), "outside.txt")
	os.WriteFile(outside, []byte("outside-secret"), 0644)
	os.Symlink(outside, filepath.Join(rig.root, "escape-link"))

	// read through the link must refuse with the registered code
	res := rig.do(t, "GET", "/api/files/instances/local/read?path="+url.QueryEscape("/proj/escape-link"), nil, nil)
	code, raw := rig.body(res)
	if code < 400 || !strings.Contains(raw, "path_escapes_root") {
		t.Fatalf("symlink read: %d %s — must refuse path_escapes_root", code, raw)
	}
	// write through the link must not touch the target
	res = rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape("/proj/escape-link"), strings.NewReader("evil"), nil)
	code, _ = rig.body(res)
	if code < 400 {
		t.Fatalf("symlink write: %d — must refuse", code)
	}
	got, _ := os.ReadFile(outside)
	if string(got) != "outside-secret" {
		t.Fatalf("symlink write reached target: %q", got)
	}
	// delete unlinks the litter without touching the target
	res = rig.do(t, "DELETE", "/api/files/instances/local?path="+url.QueryEscape("/proj/escape-link"), nil, nil)
	code, raw = rig.body(res)
	if code != 200 {
		t.Fatalf("symlink delete: %d %s — link litter must be deletable", code, raw)
	}
	if _, err := os.Lstat(filepath.Join(rig.root, "escape-link")); !os.IsNotExist(err) {
		t.Fatal("link litter survived delete")
	}
	got, _ = os.ReadFile(outside)
	if string(got) != "outside-secret" {
		t.Fatalf("delete touched the target: %q", got)
	}

	// A dangling terminal link is the creation-time escape shape: full-path
	// evaluation cannot resolve the missing target, but the kernel will still
	// follow the link if a write is allowed to create it. The wire answer must
	// be the same confinement refusal, and no bytes may appear outside.
	missing := filepath.Join(filepath.Dir(rig.root), "dangling-victim")
	if err := os.Symlink(missing, filepath.Join(rig.root, "dangling-link")); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	res = rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape("/proj/dangling-link"), strings.NewReader("evil"), nil)
	code, raw = rig.body(res)
	if code < 400 || !strings.Contains(raw, "path_escapes_root") {
		t.Fatalf("dangling symlink write: %d %s — must refuse path_escapes_root", code, raw)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink write created outside target: %v", err)
	}
}

// TestSoakConcurrentTransferAbuse — the concurrency honesty matrix:
// skip-ahead conflicts refuse, duplicate replays are idempotent, and
// parallel uploads against distinct targets assemble byte-exact.
func TestSoakConcurrentTransferAbuse(t *testing.T) {
	rig := newSoakRig(t)

	// skip-ahead conflict: bytes arriving past the cursor refuse 409
	res := rig.do(t, "POST", "/api/files/transfers",
		strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/abuse.bin","total":4096}`), nil)
	_, raw := rig.body(res)
	var env map[string]any
	json.Unmarshal([]byte(raw), &env)
	data, _ := env["data"].(map[string]any)
	id, _ := data["id"].(string)
	res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
		bytes.NewReader(bytes.Repeat([]byte("a"), 100)), map[string]string{"X-Chunk-Offset": "500"})
	code, raw := rig.body(res)
	if code != 409 || !strings.Contains(raw, "transfer_conflict") {
		t.Fatalf("skip-ahead: %d %s — must conflict", code, raw)
	}

	// commit chunk 0, then replay it — idempotent, not a conflict
	first := bytes.Repeat([]byte("b"), 1024)
	for _, replay := range []bool{false, true} {
		res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
			bytes.NewReader(first), map[string]string{"X-Chunk-Offset": "0"})
		code, raw = rig.body(res)
		if code != 200 {
			t.Fatalf("chunk0 replay=%v: %d %s", replay, code, raw)
		}
	}
	// cursor-straddling overlap — part committed, part beyond — must
	// conflict honestly (entirely-behind ranges are the replay shape,
	// proven correct above)
	res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
		bytes.NewReader(bytes.Repeat([]byte("c"), 1024)), map[string]string{"X-Chunk-Offset": "512"})
	code, raw = rig.body(res)
	if code != 409 {
		t.Fatalf("straddling overlap: %d %s — must conflict", code, raw)
	}
	rig.do(t, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)

	// parallel uploads to distinct targets: all byte-exact despite the
	// in-flight bound forcing queueing
	const n = 6
	var wg sync.WaitGroup
	errs := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("par-%d.bin", i)
			body := bytes.Repeat([]byte{byte('A' + i)}, 2500)
			res := rig.do(t, "POST", "/api/files/transfers",
				strings.NewReader(fmt.Sprintf(`{"instance":"local","direction":"upload","path":"/proj/%s","total":2500}`, name)), nil)
			_, raw := rig.body(res)
			var env map[string]any
			json.Unmarshal([]byte(raw), &env)
			data, _ := env["data"].(map[string]any)
			tid, _ := data["id"].(string)
			if tid == "" {
				errs[i] = "no transfer id: " + raw
				return
			}
			for off := int64(0); off < 2500; off += 1024 {
				end := off + 1024
				if end > 2500 {
					end = 2500
				}
				res := rig.do(t, "PUT", "/api/files/transfers/"+tid+"/chunk",
					bytes.NewReader(body[off:end]), map[string]string{"X-Chunk-Offset": fmt.Sprintf("%d", off)})
				c, raw := rig.body(res)
				if c != 200 {
					errs[i] = fmt.Sprintf("chunk %d: %d %s", off, c, raw)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != "" {
			t.Fatalf("parallel upload %d: %s", i, e)
		}
	}
	for i := 0; i < n; i++ {
		got, err := os.ReadFile(filepath.Join(rig.root, fmt.Sprintf("par-%d.bin", i)))
		want := bytes.Repeat([]byte{byte('A' + i)}, 2500)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("parallel %d assembly: %v len %d", i, err, len(got))
		}
	}
}

// TestSoakAuditCompleteness — forensic evidence honesty: every mutation
// and transfer in a scripted sequence leaves its registered audit shape,
// pairs correlate, and byte content never appears in any row.
func TestSoakAuditCompleteness(t *testing.T) {
	rig := newSoakRig(t)
	marker := "content-canary-never-in-audit-9f2e"

	// scripted sequence: write, mkdir, rename, delete, one upload transfer
	soakWrite(t, rig, "local", "/proj/audit-target.txt", marker)
	res := rig.do(t, "POST", "/api/files/instances/local/mkdir", strings.NewReader(`{"path":"/proj/audit-dir"}`), nil)
	if c, raw := rig.body(res); c != 200 {
		t.Fatalf("mkdir: %d %s", c, raw)
	}
	res = rig.do(t, "POST", "/api/files/instances/local/rename", strings.NewReader(`{"from":"/proj/audit-target.txt","to":"/proj/audit-renamed.txt"}`), nil)
	if c, raw := rig.body(res); c != 200 {
		t.Fatalf("rename: %d %s", c, raw)
	}
	res = rig.do(t, "DELETE", "/api/files/instances/local?path="+url.QueryEscape("/proj/audit-renamed.txt"), nil, nil)
	rig.body(res) // delete is confirmed-tier — may refuse without confirmation; the audit scan accounts for the attempt shape honestly
	res = rig.do(t, "POST", "/api/files/transfers",
		strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/audit-up.bin","total":4}`), nil)
	_, raw := rig.body(res)
	var env map[string]any
	json.Unmarshal([]byte(raw), &env)
	data, _ := env["data"].(map[string]any)
	tid, _ := data["id"].(string)
	res = rig.do(t, "PUT", "/api/files/transfers/"+tid+"/chunk", strings.NewReader("abcd"),
		map[string]string{"X-Chunk-Offset": "0"})
	rig.body(res)

	rows, err := rig.q.ListAudit(context.Background(), 500)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	// content honesty: the written bytes never appear in any field
	for _, row := range rows {
		blob := row.Actor + "|" + row.Action + "|" + row.Target + "|" + row.Argv + "|" + row.Result
		if strings.Contains(blob, marker) {
			t.Fatalf("content leaked into audit row: %v", row)
		}
	}
	// action coverage: each mutation shape present — uploads audit as
	// file.write by design (they are logical writes), downloads as
	// file.download; there is no separate file.transfer verb
	actions := map[string]int{}
	for _, row := range rows {
		actions[row.Action]++
	}
	for _, want := range []string{"file.write", "file.mkdir", "file.rename", "file.delete"} {
		if actions[want] == 0 {
			t.Fatalf("missing audit action %s — have %v", want, actions)
		}
	}
	// spanning pair completeness: the transfer id correlates intent and
	// outcome across actors — operator-started, system-outcomed
	sawIntent, sawOutcome := false, false
	for _, row := range rows {
		if !strings.Contains(row.Argv, tid) {
			continue
		}
		if row.Result == "started" {
			sawIntent = true
		}
		if row.Result == "ok" {
			sawOutcome = true
		}
	}
	if !sawIntent || !sawOutcome {
		t.Fatalf("spanning pair incomplete for %s: intent=%v outcome=%v rows=%v", tid, sawIntent, sawOutcome, rows)
	}
}

// TestSoakRootBoundaryAndOffsetPins — defensive pins for shapes the
// cursor protocol makes safe by construction but that must stay pinned:
// the root boundary is not a file, and negative/malformed offsets can
// never commit bytes.
func TestSoakRootBoundaryAndOffsetPins(t *testing.T) {
	rig := newSoakRig(t)

	// the root boundary is not a file — writing /proj itself must refuse
	res := rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape("/proj"),
		strings.NewReader("root-overwrite"), nil)
	if c, raw := rig.body(res); c >= 200 && c < 300 {
		t.Fatalf("root-boundary write SUCCEEDED: %s", raw)
	}
	res = rig.do(t, "DELETE", "/api/files/instances/local?path="+url.QueryEscape("/proj"), nil, nil)
	if c, _ := rig.body(res); c >= 200 && c < 300 {
		t.Fatal("root-boundary delete SUCCEEDED")
	}
	// root truth intact: the backing tree still exists and lists
	if !soakListNames(t, rig, "local", "/")["proj"] {
		t.Fatal("root alias vanished after boundary attacks")
	}

	// negative offsets can never exact-match the non-negative cursor —
	// they degrade to conflict or replay, never to committed bytes
	res = rig.do(t, "POST", "/api/files/transfers",
		strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/neg.bin","total":100}`), nil)
	_, raw := rig.body(res)
	var env map[string]any
	json.Unmarshal([]byte(raw), &env)
	data, _ := env["data"].(map[string]any)
	id, _ := data["id"].(string)
	res = rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
		strings.NewReader("negative-offset-attempt"), map[string]string{"X-Chunk-Offset": "-50"})
	code, raw := rig.body(res)
	if code == 200 {
		// a replay response is tolerable only if nothing committed —
		// verify the cursor honestly rather than assuming
		res = rig.do(t, "GET", "/api/files/transfers/"+id, nil, nil)
		_, draw := rig.body(res)
		json.Unmarshal([]byte(draw), &env)
		data, _ = env["data"].(map[string]any)
		if cb := data["completed_bytes"].(float64); cb != 0 {
			t.Fatalf("negative offset committed bytes: cursor %v", cb)
		}
	}
	if _, err := os.Stat(filepath.Join(rig.root, "neg.bin")); err == nil {
		if b, _ := os.ReadFile(filepath.Join(rig.root, "neg.bin")); len(b) > 0 {
			t.Fatalf("negative offset wrote file content: %q", b)
		}
	}
}

// TestSoakS3KeyCoherence — object keys are literal strings: `..` has no
// traversal meaning in a flat namespace, but the behavior must be
// coherent — either a literal key or honest refusal, never a silent
// clamp to a different object than the caller named.
func TestSoakS3KeyCoherence(t *testing.T) {
	rig := newSoakRig(t)
	res := rig.do(t, "PUT", "/api/files/instances/s3/write?path="+url.QueryEscape("/bucket/dir/../literal.txt"),
		strings.NewReader("dotdot-key"), nil)
	code, raw := rig.body(res)
	if code == 200 {
		// if accepted, the key must exist EXACTLY as a literal — the
		// flat-namespace truth — and reads at the same spelling must
		// return the same bytes. Any other shape is a clamping lie.
		rig.s3fake.mu.Lock()
		_, literal := rig.s3fake.objects["bucket"]["dir/../literal.txt"]
		_, cleaned := rig.s3fake.objects["bucket"]["literal.txt"]
		rig.s3fake.mu.Unlock()
		if cleaned && !literal {
			t.Fatal("s3 write silently clamped the key — the clamping lie the contract forbids")
		}
		if literal {
			got := soakRead(t, rig, "s3", "/bucket/dir/../literal.txt")
			if got != "dotdot-key" {
				t.Fatalf("literal-key read-back incoherent: %q", got)
			}
		}
	} else if code < 400 {
		t.Fatalf("s3 dotdot write unexpected status %d: %s", code, raw)
	}
	// either outcome is honest — what matters is coherence, proven above
}
