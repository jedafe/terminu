package server

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/07-file-manager.md — transfer control-plane
// authorization. Regression pin for the review finding: chunk admission,
// cancel, and retry performed NO role enforcement, so a viewer could
// write bytes through an operator's transfer — the creation gate was
// decorative and the audit outcome misattributed the write. Every
// mutation act now passes the same broker chokepoint as creation.

func viewerSession(t *testing.T, rig *fileRig, username string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := rig.q.CreateUser(ctx, gen.CreateUserParams{
		Username: username, PasswordHash: auth.HashPassword("watcher-pass"), Role: "viewer",
	}); err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	res, err := http.Post(rig.srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"`+username+`","password":"watcher-pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	for _, c := range res.Cookies() {
		if c.Name == "terminu_session" {
			return c.Value
		}
	}
	t.Fatal("no viewer session cookie")
	return ""
}

func asCookie(rig *fileRig, cookie, method, path string, body io.Reader, hdrs map[string]string) *http.Response {
	req, _ := http.NewRequest(method, rig.srv.URL+path, body)
	req.AddCookie(&http.Cookie{Name: "terminu_session", Value: cookie})
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	return r
}

func TestViewerCannotAdmitChunks(t *testing.T) {
	rig := newFileRig(t, true)
	viewer := viewerSession(t, rig, "watcher-a")
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/victim.bin","total":4}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, body)
	}
	id, _ := body["id"].(string)

	// the attack the review proved: viewer admits a chunk at the cursor
	r := asCookie(rig, viewer, "PUT", "/api/files/transfers/"+id+"/chunk", strings.NewReader("evil"),
		map[string]string{"X-Chunk-Offset": "0"})
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("viewer chunk admission = %d, want 403: %s", r.StatusCode, b)
	}
	if !strings.Contains(string(b), "action_restricted") {
		t.Fatalf("expected action_restricted refusal: %s", b)
	}
	// no bytes moved — target must not exist
	if _, err := os.Stat(filepath.Join(rig.root, "victim.bin")); !os.IsNotExist(err) {
		t.Fatalf("viewer bytes reached the target: %v", err)
	}

	// cancel and retry are the same control plane
	for _, verb := range []string{"cancel", "retry"} {
		r := asCookie(rig, viewer, "POST", "/api/files/transfers/"+id+"/"+verb, nil, nil)
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 403 {
			t.Fatalf("viewer %s = %d, want 403: %s", verb, r.StatusCode, b)
		}
	}
	// the operator's transfer is unmolested — still queued, cursor zero
	code, body = rig.getJSON(t, "/api/files/transfers/"+id)
	if code != 200 || body["state"] != "queued" || body["completed_bytes"].(float64) != 0 {
		t.Fatalf("transfer state after viewer attacks: %v", body)
	}
}

func TestViewerDownloadControlIsReadTier(t *testing.T) {
	rig := newFileRig(t, true)
	viewer := viewerSession(t, rig, "watcher-b")
	os.WriteFile(filepath.Join(rig.root, "pub.txt"), []byte("public-bytes"), 0644)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/pub.txt"}`)
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	id, _ := body["id"].(string)
	// downloads are read-tier observation: viewers stream and cancel
	// consistently with their direct file-read access
	r := asCookie(rig, viewer, "GET", "/api/files/transfers/"+id+"/download", nil, nil)
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || !strings.Contains(string(b), "public-bytes") {
		t.Fatalf("viewer download = %d %q", r.StatusCode, b)
	}
}

func TestNegativeOffsetIs400(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/n.bin","total":4}`)
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	id, _ := body["id"].(string)
	res := rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk", strings.NewReader("xy"),
		map[string]string{"X-Chunk-Offset": "-5"})
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatalf("negative offset = %d, want 400: %s", res.StatusCode, b)
	}
}

// TestConcurrentDownloadRowsCoexist — migration 000025's contract:
// duplicate live DOWNLOADS are coherent (readers never interleave),
// while duplicate live UPLOADS stay storage-impossible. The UI creates
// a fresh row per download click, so this is the exact shape the
// over-broad index broke.
func TestConcurrentDownloadRowsCoexist(t *testing.T) {
	rig := newFileRig(t, true)
	os.WriteFile(filepath.Join(rig.root, "shared.txt"), []byte("shared-truth"), 0644)
	var ids []string
	for i := 0; i < 2; i++ {
		code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/shared.txt"}`)
		if code != 200 {
			t.Fatalf("download row %d: %d %v — duplicate live downloads must coexist", i, code, body)
		}
		id, _ := body["id"].(string)
		ids = append(ids, id)
	}
	if ids[0] == ids[1] {
		t.Fatal("rows must be independent")
	}
	// duplicate live upload still conflicts honestly with the registered code
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/dup.bin","total":4}`)
	if code != 200 {
		t.Fatalf("first upload: %d", code)
	}
	code, body = rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/dup.bin","total":4}`)
	if code != 409 {
		t.Fatalf("duplicate live upload = %d, want 409: %v", code, body)
	}
	if body["code"] != "transfer_conflict" {
		t.Fatalf("conflict shape = %v, want the registered code", body)
	}
}

// TestMePublishesChunkDiscovery — the upload protocol's client-visible
// half: the chunk ceiling rides /api/auth/me so the client never
// hardcodes an assumption about TU_FILE_TRANSFER_CHUNK_KB. Zero when
// the manager is disabled, the engine value when enabled.
func TestMePublishesChunkDiscovery(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.getJSON(t, "/api/auth/me")
	if code != 200 {
		t.Fatalf("me: %d", code)
	}
	chunkBytes, _ := body["files_chunk_bytes"].(float64)
	if body["files_enabled"] != true || chunkBytes <= 0 {
		t.Fatalf("enabled rig must publish a positive ceiling, got enabled=%v bytes=%v", body["files_enabled"], body["files_chunk_bytes"])
	}

	off := newFileRig(t, false)
	_, offBody := off.getJSON(t, "/api/auth/me")
	if v, _ := offBody["files_chunk_bytes"].(float64); v != 0 {
		t.Fatalf("disabled rig must publish zero (no honest ceiling exists), got %v", v)
	}
}
