package server

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	inner  *Server
	db     *sql.DB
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
	rig := &fileRig{q: q, bus: bus, dir: dir, db: d, inner: s}
	if enableFiles {
		root := filepath.Join(dir, "root")
		os.MkdirAll(root, 0755)
		rig.root = root
		localProv, err := files.NewLocal(map[string]string{"proj": root})
		if err != nil {
			t.Fatal(err)
		}
		s.SetFiles(localProv, nil, 64, 64)
		if err := s.EnableFileEngine(bus, 1, 2, 4); err != nil { // 1KB chunks — small-chunk assembly exercised honestly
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

// ---- 10.08: broker/risk wiring evidence ----------------------------------

func auditRowsFor(t *testing.T, q *gen.Queries, action string) []gen.AuditLog {
	t.Helper()
	rows, err := q.ListAudit(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	var out []gen.AuditLog
	for _, r := range rows {
		if r.Action == action {
			out = append(out, r)
		}
	}
	return out
}

func TestMutationsWriteAuditPairs(t *testing.T) {
	rig := newFileRig(t, true)
	// write
	rig.do(t, "PUT", "/api/files/instances/local/write?path=/proj/a.txt", strings.NewReader("some secret content"), nil).Body.Close()
	rows := auditRowsFor(t, rig.q, "file.write")
	if len(rows) != 2 {
		t.Fatalf("write pair: %d rows", len(rows))
	}
	var started, outcome bool
	for _, r := range rows {
		if r.Result == "started" {
			started = true
		}
		if r.Result == "ok" {
			outcome = true
		}
		// argv carries byte count, never content — the spec's hard rule.
		if strings.Contains(r.Argv, "secret content") {
			t.Fatalf("content leaked into audit argv: %s", r.Argv)
		}
		if !strings.Contains(r.Argv, "proj") || !strings.Contains(r.Argv, "a.txt") {
			t.Fatalf("argv shape: %s", r.Argv)
		}
		if r.Actor != "operator" {
			t.Fatalf("actor: %s", r.Actor)
		}
	}
	if !started || !outcome {
		t.Fatalf("pair incomplete: started=%v outcome=%v", started, outcome)
	}
	// byte count present: "some secret content" is 19 bytes
	found19 := false
	for _, r := range rows {
		if strings.Contains(r.Argv, "19") {
			found19 = true
		}
	}
	if !found19 {
		t.Fatalf("byte count missing from argv: %+v", rows)
	}

	// mkdir / rename / delete actions exist with their shapes
	rig.postJSON(t, "/api/files/instances/local/mkdir", `{"path":"/proj/d"}`)
	if len(auditRowsFor(t, rig.q, "file.mkdir")) != 2 {
		t.Fatal("mkdir pair missing")
	}
	rig.postJSON(t, "/api/files/instances/local/rename", `{"from":"/proj/a.txt","to":"/proj/b.txt"}`)
	renRows := auditRowsFor(t, rig.q, "file.rename")
	if len(renRows) != 2 {
		t.Fatal("rename pair missing")
	}
	if !strings.Contains(renRows[0].Argv, "a.txt") || !strings.Contains(renRows[0].Argv, "b.txt") {
		t.Fatalf("rename argv carries from+to: %s", renRows[0].Argv)
	}
	rig.do(t, "DELETE", "/api/files/instances/local?path=/proj/b.txt", nil, nil).Body.Close()
	delRows := auditRowsFor(t, rig.q, "file.delete")
	if len(delRows) != 2 {
		t.Fatal("delete pair missing")
	}
	if !strings.Contains(delRows[0].Argv, "false") {
		t.Fatalf("delete argv carries recursive truth: %s", delRows[0].Argv)
	}
}

func TestViewerMutationsRefused(t *testing.T) {
	rig := newFileRig(t, true)
	// add a viewer user and log in as them
	rig.q.CreateUser(context.Background(), gen.CreateUserParams{
		Username: "watcher", PasswordHash: auth.HashPassword("watcher-pass"), Role: "viewer",
	})
	res, err := http.Post(rig.srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"watcher","password":"watcher-pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	var viewerCookie string
	for _, c := range res.Cookies() {
		if c.Name == "terminu_session" {
			viewerCookie = c.Value
		}
	}
	res.Body.Close()
	asViewer := func(method, path string, body io.Reader) *http.Response {
		req, _ := http.NewRequest(method, rig.srv.URL+path, body)
		req.AddCookie(&http.Cookie{Name: "terminu_session", Value: viewerCookie})
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// controlled write refuses
	r := asViewer("PUT", "/api/files/instances/local/write?path=/proj/x", strings.NewReader("x"))
	if r.StatusCode != 403 {
		t.Fatalf("viewer write: %d", r.StatusCode)
	}
	r.Body.Close()
	// confirmed delete refuses
	r = asViewer("DELETE", "/api/files/instances/local?path=/proj/x", nil)
	if r.StatusCode != 403 {
		t.Fatalf("viewer delete: %d", r.StatusCode)
	}
	r.Body.Close()
	// upload transfer creation refuses (controlled file.write)
	r = asViewer("POST", "/api/files/transfers", strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/x","total":1}`))
	if r.StatusCode != 403 {
		t.Fatalf("viewer upload transfer: %d", r.StatusCode)
	}
	r.Body.Close()
	// the refusal happened BEFORE creation — no row exists
	_, body := rig.getJSON(t, "/api/files/transfers")
	transfers, _ := body["transfers"].([]any)
	if len(transfers) != 0 {
		t.Fatalf("refused transfer must not exist: %v", transfers)
	}
	// reads still work for the viewer — observation is not mutation
	r = asViewer("GET", "/api/files/instances/local/list?path=/proj", nil)
	if r.StatusCode != 200 {
		t.Fatalf("viewer read-tier list: %d", r.StatusCode)
	}
	r.Body.Close()
}

func TestTransferAuditPairSpansLifecycle(t *testing.T) {
	rig := newFileRig(t, true)
	// upload transfer: intent at creation, outcome at terminal
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/sp.bin","total":4}`)
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	id, _ := body["id"].(string)
	rows := auditRowsFor(t, rig.q, "file.write")
	var intentFound bool
	for _, r := range rows {
		if strings.Contains(r.Argv, id) && r.Result == "started" {
			intentFound = true
			if r.Actor != "operator" {
				t.Fatalf("intent actor: %s", r.Actor)
			}
		}
	}
	if !intentFound {
		t.Fatalf("no intent row correlated by transfer id %s", id)
	}
	// complete the transfer
	rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk", strings.NewReader("abcd"),
		map[string]string{"X-Chunk-Offset": "0"}).Body.Close()
	// outcome row: system actor, final byte count, same id correlation
	var outcomeFound bool
	for _, r := range auditRowsFor(t, rig.q, "file.write") {
		if strings.Contains(r.Argv, id) && r.Result == "ok" {
			outcomeFound = true
			if r.Actor != "system" {
				t.Fatalf("outcome actor must be system evidence: %s", r.Actor)
			}
			if !strings.Contains(r.Argv, "sp.bin") {
				t.Fatalf("outcome argv carries path: %s", r.Argv)
			}
		}
	}
	if !outcomeFound {
		t.Fatal("no terminal outcome row — the pair does not span")
	}
}

func TestTransferCancelAuditsHonestly(t *testing.T) {
	rig := newFileRig(t, true)
	rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/c.bin","total":4000}`)
	_, body := rig.getJSON(t, "/api/files/transfers")
	transfers, _ := body["transfers"].([]any)
	row, _ := transfers[0].(map[string]any)
	id, _ := row["id"].(string)
	rig.postJSON(t, "/api/files/transfers/"+id+"/cancel", `{}`)
	var cancelFound bool
	for _, r := range auditRowsFor(t, rig.q, "file.write") {
		if strings.Contains(r.Argv, id) && r.Result == "cancelled" {
			cancelFound = true
		}
	}
	if !cancelFound {
		t.Fatal("cancellation must close the generation's outcome honestly")
	}
}

// ---- mid-stream download corruption truth --------------------------------

// mutatingResponseWriter rewrites the download source underneath the
// stream inside the first Write — the deterministic shape of external
// mutation landing mid-transfer. The engine's pre-stream check has
// already passed; the post-stream identity check must catch it.
type mutatingResponseWriter struct {
	header  http.Header
	buf     bytes.Buffer
	mutate  func()
	mutated bool
}

func (w *mutatingResponseWriter) Header() http.Header { return w.header }
func (w *mutatingResponseWriter) WriteHeader(int)     {}
func (w *mutatingResponseWriter) Write(p []byte) (int, error) {
	if !w.mutated {
		w.mutated = true
		w.mutate()
	}
	return w.buf.Write(p)
}

func replaceFileAtomically(t *testing.T, path string, content []byte) {
	t.Helper()
	tmp := path + ".repl"
	if err := os.WriteFile(tmp, content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// TestDownloadMidStreamMutationAbortsWithoutErrorEnvelope — the P1
// contract: once file bytes have committed to a 200 response, appending
// a structured JSON error would corrupt the stream while keeping it
// success-shaped. The only honest signal left is a truncated stream:
// the handler aborts the connection, the transfer row carries the
// structured truth, and the byte stream never contains the envelope.
func TestDownloadMidStreamMutationAbortsWithoutErrorEnvelope(t *testing.T) {
	rig := newFileRig(t, true)
	content := []byte(strings.Repeat("download-mutation-truth ", 400)) // 9600 bytes
	target := filepath.Join(rig.root, "dl.txt")
	if err := os.WriteFile(target, content, 0644); err != nil {
		t.Fatal(err)
	}
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)

	mw := &mutatingResponseWriter{
		header: http.Header{},
		mutate: func() {
			// Replace-and-rewrite: same length region, new inode — the
			// shape length checks cannot see but identity evidence must.
			replaceFileAtomically(t, target, bytes.Repeat([]byte("z"), len(content)))
		},
	}
	req := httptest.NewRequest("GET", "/api/files/transfers/"+id+"/download", nil)
	req.SetPathValue("id", id)
	var panicValue any
	func() {
		defer func() { panicValue = recover() }()
		rig.inner.downloadFileTransfer(mw, req)
	}()
	if panicValue != http.ErrAbortHandler {
		t.Fatalf("post-byte failure must abort the stream, panic=%v", panicValue)
	}
	out := mw.buf.Bytes()
	if bytes.Contains(out, []byte(`{"error"`)) || bytes.Contains(out, []byte(`"error"`)) {
		t.Fatal("error envelope appended to file bytes — the success-shaped-corruption lie")
	}
	if len(out) > len(content) {
		t.Fatalf("served %d bytes for a %d-byte file — contamination in the stream", len(out), len(content))
	}
	row, err := rig.q.GetFileTransfer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != "error" {
		t.Fatalf("transfer row = %s — mutation must terminate in error truth", row.State)
	}
}

// TestDownloadPreByteFailureStaysStructured — the complementary half:
// before the first byte commits, the response is still uncommitted and
// the honest shape remains a structured error — no abort, no truncation.
func TestDownloadPreByteFailureStaysStructured(t *testing.T) {
	rig := newFileRig(t, true)
	target := filepath.Join(rig.root, "dl.txt")
	if err := os.WriteFile(target, []byte("prebye"), 0644); err != nil {
		t.Fatal(err)
	}
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	// Mutation lands BEFORE streaming starts — the pre-stream check
	// catches it without a single byte moving.
	replaceFileAtomically(t, target, []byte("replaced"))
	mw := &mutatingResponseWriter{header: http.Header{}, mutate: func() {}}
	req := httptest.NewRequest("GET", "/api/files/transfers/"+id+"/download", nil)
	req.SetPathValue("id", id)
	var panicValue any
	func() {
		defer func() { panicValue = recover() }()
		rig.inner.downloadFileTransfer(mw, req)
	}()
	if panicValue != nil {
		t.Fatalf("pre-byte failure must stay a structured error, not an abort: %v", panicValue)
	}
	if !bytes.Contains(mw.buf.Bytes(), []byte("transfer_conflict")) {
		t.Fatalf("pre-byte failure lost its structured truth: %q", mw.buf.Bytes())
	}
}

// TestDownloadUnknownTransferIsNeverEmptySuccess — the unclassified-error
// fallthrough: a download for a transfer that does not exist (or any
// pre-byte failure outside the provider vocabulary — fd exhaustion, raw
// errno shapes, db errors) must never fall through into silence. An
// empty 200 body is success-shaped byte truth for a download that never
// happened; the honest shapes are the registered not-found or internal
// error.
func TestDownloadUnknownTransferIsNeverEmptySuccess(t *testing.T) {
	rig := newFileRig(t, true)
	res := rig.do(t, "GET", "/api/files/transfers/tr_no_such_row/download", nil, nil)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode == http.StatusOK {
		t.Fatalf("unknown transfer download answered 200 — success-shaped silence: %q", body)
	}
	if res.StatusCode != http.StatusNotFound || !bytes.Contains(body, []byte("transfer_not_found")) {
		t.Fatalf("unknown transfer must be the registered not-found shape, got %d %q", res.StatusCode, body)
	}
}

// TestDownloadDeletedRowMidSetupIsStructured — same fallthrough family
// through the direct handler: a row pruned between creation and download
// is unclassified sql.ErrNoRows truth, and the response must stay
// structured rather than empty-200.
func TestDownloadDeletedRowMidSetupIsStructured(t *testing.T) {
	rig := newFileRig(t, true)
	if err := os.WriteFile(filepath.Join(rig.root, "dl.txt"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if _, err := rig.db.Exec("DELETE FROM file_transfers WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	mw := &mutatingResponseWriter{header: http.Header{}, mutate: func() {}}
	req := httptest.NewRequest("GET", "/api/files/transfers/"+id+"/download", nil)
	req.SetPathValue("id", id)
	rig.inner.downloadFileTransfer(mw, req)
	out := mw.buf.Bytes()
	if len(out) == 0 {
		t.Fatal("deleted-row download fell through into empty silence — the success-shaped lie")
	}
	if !bytes.Contains(out, []byte("transfer_not_found")) {
		t.Fatalf("deleted-row download must be structured not-found truth: %q", out)
	}
}

// hijackCaptureWriter implements http.Hijacker so the post-byte abort
// exercises its production branch: connection hijack plus close, no
// panic, no further writes.
type hijackCaptureWriter struct {
	header   http.Header
	buf      bytes.Buffer
	mutate   func()
	mutated  bool
	hijacked bool
	closed   bool
}

func (w *hijackCaptureWriter) Header() http.Header { return w.header }
func (w *hijackCaptureWriter) WriteHeader(int)     {}
func (w *hijackCaptureWriter) Write(p []byte) (int, error) {
	if !w.mutated {
		w.mutated = true
		w.mutate()
	}
	return w.buf.Write(p)
}

type fakeHijackConn struct {
	closed *bool
}

func (c fakeHijackConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c fakeHijackConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c fakeHijackConn) Close() error                     { *c.closed = true; return nil }
func (c fakeHijackConn) LocalAddr() net.Addr              { return nil }
func (c fakeHijackConn) RemoteAddr() net.Addr             { return nil }
func (c fakeHijackConn) SetDeadline(time.Time) error      { return nil }
func (c fakeHijackConn) SetReadDeadline(time.Time) error  { return nil }
func (c fakeHijackConn) SetWriteDeadline(time.Time) error { return nil }

func (w *hijackCaptureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return fakeHijackConn{closed: &w.closed}, bufio.NewReadWriter(bufio.NewReader(bytes.NewReader(nil)), bufio.NewWriter(io.Discard)), nil
}

// TestDownloadMidStreamMutationHijacksWhenPossible — the production
// abort branch: where the connection can be hijacked, the post-byte
// failure closes it outright. No panic to soften, no error envelope, no
// clean-EOF — the strongest truncation signal the transport allows.
func TestDownloadMidStreamMutationHijacksWhenPossible(t *testing.T) {
	rig := newFileRig(t, true)
	content := []byte(strings.Repeat("hijack-truth ", 400))
	target := filepath.Join(rig.root, "dl.txt")
	if err := os.WriteFile(target, content, 0644); err != nil {
		t.Fatal(err)
	}
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)

	hw := &hijackCaptureWriter{
		header: http.Header{},
		mutate: func() {
			replaceFileAtomically(t, target, bytes.Repeat([]byte("z"), len(content)))
		},
	}
	req := httptest.NewRequest("GET", "/api/files/transfers/"+id+"/download", nil)
	req.SetPathValue("id", id)
	var panicValue any
	func() {
		defer func() { panicValue = recover() }()
		rig.inner.downloadFileTransfer(hw, req)
	}()
	if panicValue != nil {
		t.Fatalf("hijack-capable abort must not panic — the panic is only the fallback: %v", panicValue)
	}
	if !hw.hijacked || !hw.closed {
		t.Fatalf("post-byte failure must hijack and close the connection: hijacked=%v closed=%v", hw.hijacked, hw.closed)
	}
	if bytes.Contains(hw.buf.Bytes(), []byte(`"error"`)) {
		t.Fatal("error envelope appended to file bytes — the success-shaped-corruption lie")
	}
	row, err := rig.q.GetFileTransfer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != "error" {
		t.Fatalf("transfer row = %s — mutation must terminate in error truth", row.State)
	}
}

// TestByteSurfacesRejectMalformedOffsets — input truth on byte surfaces:
// a malformed offset is a bad request, never a silent restart from zero.
// A resume client reassembling bytes it believes start at X must never
// receive bytes that start at 0 because its offset failed to parse.
func TestByteSurfacesRejectMalformedOffsets(t *testing.T) {
	rig := newFileRig(t, true)
	if err := os.WriteFile(filepath.Join(rig.root, "dl.txt"), []byte("offset truth"), 0644); err != nil {
		t.Fatal(err)
	}
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/dl.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	res := rig.do(t, "GET", "/api/files/transfers/"+id+"/download?off=notanumber", nil, nil)
	msg, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed download offset = %d %q — silent zero coercion is byte-truth reinterpretation", res.StatusCode, msg)
	}
	res = rig.do(t, "GET", "/api/files/transfers/"+id+"/download?off=-5", nil, nil)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative download offset = %d", res.StatusCode)
	}
	res = rig.do(t, "GET", "/api/files/instances/local/read?path=/proj/dl.txt&off=garbage", nil, nil)
	msg, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed preview offset = %d %q", res.StatusCode, msg)
	}
	// Absent offset remains the honest zero — the empty form is not
	// malformed input.
	res = rig.do(t, "GET", "/api/files/transfers/"+id+"/download", nil, nil)
	data, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || string(data) != "offset truth" {
		t.Fatalf("absent-offset download broke: %d %q", res.StatusCode, data)
	}
}
