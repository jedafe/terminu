package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/files"
	"github.com/jedafe/terminu/internal/session"
)

// Ref: .teos/sections/07-file-manager.md — the HTTP surface integration
// matrix: feature gate honesty, instance vocabulary, browse/read truth,
// mutation flows, bookmarks, and the full transfer lifecycle through
// real HTTP — nothing mocked shallowly.

type fileRig struct {
	srv    *httptest.Server
	q      *gen.Queries
	cookie string
	root   string
	bus    *session.EventBus
	dir    string
}

func newFileRig(t *testing.T, enableFiles bool) *fileRig {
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
	bus := session.NewEventBus()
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
	rig := &fileRig{q: q, bus: bus, dir: dir}
	if enableFiles {
		root := filepath.Join(dir, "root")
		os.MkdirAll(root, 0755)
		rig.root = root
		localProv, err := files.NewLocal(map[string]string{"proj": root})
		if err != nil {
			t.Fatal(err)
		}
		s.SetFiles(localProv, nil, 64, 64)
		if err := s.EnableFileEngine(bus, 1, 2); err != nil { // 1KB chunks — small-chunk assembly exercised honestly
			t.Fatal(err)
		}
	}
	s.routes()
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)
	rig.srv = httpSrv

	res, err := http.Post(httpSrv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"operator","password":"operator-pass"}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer res.Body.Close()
	for _, c := range res.Cookies() {
		if c.Name == "terminu_session" {
			rig.cookie = c.Value
		}
	}
	if rig.cookie == "" {
		t.Fatal("no session cookie")
	}
	return rig
}

func (r *fileRig) do(t *testing.T, method, path string, body io.Reader, hdrs map[string]string) *http.Response {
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

// decodeBody unwraps the api-response-format envelope: success payloads
// live under data, error payloads carry the flat code/message shape.
func decodeBody(res *http.Response) map[string]any {
	var raw map[string]any
	json.NewDecoder(res.Body).Decode(&raw)
	if data, ok := raw["data"].(map[string]any); ok {
		return data
	}
	if errObj, ok := raw["error"].(map[string]any); ok {
		return errObj
	}
	return raw
}

func (r *fileRig) getJSON(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	res := r.do(t, "GET", path, nil, nil)
	defer res.Body.Close()
	return res.StatusCode, decodeBody(res)
}

func (r *fileRig) postJSON(t *testing.T, path, payload string) (int, map[string]any) {
	t.Helper()
	res := r.do(t, "POST", path, strings.NewReader(payload), map[string]string{"Content-Type": "application/json"})
	defer res.Body.Close()
	return res.StatusCode, decodeBody(res)
}

func TestFilesGateOffIsHonestEmpty(t *testing.T) {
	rig := newFileRig(t, false)
	code, body := rig.getJSON(t, "/api/files/instances")
	if code != 404 || body["code"] != "not_found" {
		t.Fatalf("gate-off must answer honest not_found: %d %v", code, body)
	}
	// The mutation surface is equally closed.
	code, _ = rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/x","total":1}`)
	if code != 404 {
		t.Fatalf("transfers closed when off: %d", code)
	}
}

func TestInstancesListVocabulary(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.getJSON(t, "/api/files/instances")
	if code != 200 {
		t.Fatalf("instances: %d", code)
	}
	instances, _ := body["instances"].([]any)
	if len(instances) != 1 {
		t.Fatalf("only local configured: %v", instances)
	}
	first, _ := instances[0].(map[string]any)
	if first["id"] != "local" || first["kind"] != "local" {
		t.Fatalf("instance shape: %v", first)
	}
}

func TestBrowseReadWriteLifecycle(t *testing.T) {
	rig := newFileRig(t, true)
	os.WriteFile(filepath.Join(rig.root, "hello.txt"), []byte("hello world"), 0644)
	os.MkdirAll(filepath.Join(rig.root, "sub"), 0755)

	// list
	code, body := rig.getJSON(t, "/api/files/instances/local/list?path=/proj")
	if code != 200 {
		t.Fatalf("list: %d %v", code, body)
	}
	entries, _ := body["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("entries: %v", entries)
	}
	// stat
	code, body = rig.getJSON(t, "/api/files/instances/local/stat?path=/proj/hello.txt")
	if code != 200 || body["kind"] != "file" {
		t.Fatalf("stat: %d %v", code, body)
	}
	if fmt.Sprintf("%v", body["size"]) != "11" {
		t.Fatalf("size truth: %v", body["size"])
	}
	// read
	res := rig.do(t, "GET", "/api/files/instances/local/read?path=/proj/hello.txt", nil, nil)
	data, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(data) != "hello world" {
		t.Fatalf("read bytes: %q", data)
	}
	// write (buffer-save shape)
	res = rig.do(t, "PUT", "/api/files/instances/local/write?path=/proj/new.txt", strings.NewReader("fresh content"), nil)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("write: %d", res.StatusCode)
	}
	got, _ := os.ReadFile(filepath.Join(rig.root, "new.txt"))
	if string(got) != "fresh content" {
		t.Fatalf("write truth: %q", got)
	}
	// mkdir
	code, _ = rig.postJSON(t, "/api/files/instances/local/mkdir", `{"path":"/proj/created"}`)
	if code != 200 {
		t.Fatalf("mkdir: %d", code)
	}
	if st, err := os.Stat(filepath.Join(rig.root, "created")); err != nil || !st.IsDir() {
		t.Fatalf("mkdir truth: %v", err)
	}
	// rename
	code, _ = rig.postJSON(t, "/api/files/instances/local/rename", `{"from":"/proj/new.txt","to":"/proj/renamed.txt"}`)
	if code != 200 {
		t.Fatalf("rename: %d", code)
	}
	if _, err := os.Stat(filepath.Join(rig.root, "renamed.txt")); err != nil {
		t.Fatalf("rename truth: %v", err)
	}
	// delete
	res = rig.do(t, "DELETE", "/api/files/instances/local?path=/proj/renamed.txt", nil, nil)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(rig.root, "renamed.txt")); !os.IsNotExist(err) {
		t.Fatalf("delete truth: %v", err)
	}
	// traversal honesty through the wire
	code, body = rig.getJSON(t, "/api/files/instances/local/stat?path=/proj/../../etc/passwd")
	if code != 403 || body["code"] != "path_escapes_root" {
		t.Fatalf("traversal must reject with the registered code: %d %v", code, body)
	}
}

func TestBookmarkCRUD(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.postJSON(t, "/api/files/bookmarks", `{"instance":"local","path":"/proj","label":"project root"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("bookmark id: %v", body)
	}
	code, body = rig.getJSON(t, "/api/files/bookmarks")
	marks, _ := body["bookmarks"].([]any)
	if code != 200 || len(marks) != 1 {
		t.Fatalf("list: %d %v", code, body)
	}
	// unknown instance rejected honestly
	code, body = rig.postJSON(t, "/api/files/bookmarks", `{"instance":"sftp:999","path":"/x"}`)
	if code != 404 {
		t.Fatalf("unknown instance must not bookmark: %d %v", code, body)
	}
	res := rig.do(t, "DELETE", "/api/files/bookmarks/"+id, nil, nil)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("delete: %d", res.StatusCode)
	}
}

func TestTransferLifecycleThroughHTTP(t *testing.T) {
	rig := newFileRig(t, true)
	// Upload: create, chunk in order through the wire, verify file truth.
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/up.bin","total":2500}`)
	if code != 200 {
		t.Fatalf("create transfer: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("transfer id: %v", body)
	}
	payload := bytes.Repeat([]byte("ab"), 1250)
	chunk := rig.qChunkSize()
	for off := int64(0); off < 2500; off += chunk {
		end := off + chunk
		if end > 2500 {
			end = 2500
		}
		res := rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk",
			bytes.NewReader(payload[off:end]),
			map[string]string{"X-Chunk-Offset": fmt.Sprintf("%d", off)})
		respBody, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("chunk at %d: %d %s", off, res.StatusCode, respBody)
		}
	}
	got, err := os.ReadFile(filepath.Join(rig.root, "up.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("upload assembly truth: %v len %d", err, len(got))
	}
	// Detail reports terminal truth with the cursor.
	code, body = rig.getJSON(t, "/api/files/transfers/"+id)
	if code != 200 || body["state"] != "done" {
		t.Fatalf("terminal detail: %d %v", code, body)
	}
}

func (r *fileRig) qChunkSize() int64 { return 1024 } // EnableFileEngine(bus, 1, 2) — 1KB

func TestDownloadTransferThroughHTTP(t *testing.T) {
	rig := newFileRig(t, true)
	content := strings.Repeat("download-truth ", 200) // 3000 bytes
	os.WriteFile(filepath.Join(rig.root, "dl.txt"), []byte(content), 0644)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	// Full stream
	res := rig.do(t, "GET", "/api/files/transfers/"+id+"/download", nil, nil)
	data, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(data) != content {
		t.Fatalf("stream bytes: %d vs %d", len(data), len(content))
	}
	// Ranged resume — a fresh transfer, bytes from the client's own truth.
	code, body = rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	id2, _ := body["id"].(string)
	res = rig.do(t, "GET", "/api/files/transfers/"+id2+"/download?off=1500", nil, nil)
	tail, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if content[:1500]+string(tail) != content {
		t.Fatalf("ranged resume must complete the exact file")
	}
}

func TestFilesProgressFramesFlow(t *testing.T) {
	rig := newFileRig(t, true)
	sub := rig.bus.Sub()
	defer rig.bus.Unsub(sub)
	rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/f.bin","total":4}`)
	// collect the create response id from the queue listing
	_, body := rig.getJSON(t, "/api/files/transfers")
	transfers, _ := body["transfers"].([]any)
	if len(transfers) == 0 {
		t.Fatal("no transfer row")
	}
	row, _ := transfers[0].(map[string]any)
	id, _ := row["id"].(string)
	rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk", strings.NewReader("abxy"),
		map[string]string{"X-Chunk-Offset": "0"}).Body.Close()
	// drain bus frames — files.progress must appear with terminal truth
	deadline := time.After(2 * time.Second)
	var sawProgress bool
	for {
		select {
		case ev := <-sub:
			if ev.Type == "files.progress" && ev.TransferID == id {
				sawProgress = true
				if ev.Instance != "local" || ev.Direction != "upload" {
					t.Fatalf("frame shape: %+v", ev)
				}
				if ev.State == "done" {
					if ev.Total == nil || *ev.Total != 4 {
						t.Fatalf("terminal frame total: %+v", ev.Total)
					}
					return
				}
			}
		case <-deadline:
			if !sawProgress {
				t.Fatal("no files.progress frame emitted")
			}
			t.Fatal("no terminal done frame")
		}
	}
}
