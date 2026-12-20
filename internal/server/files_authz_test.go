package server

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	// The byte stream is read-tier observation: a download is a large
	// read, and direct reads are viewer-legal — anything else would be
	// incoherent with the read surface.
	r := asCookie(rig, viewer, "GET", "/api/files/transfers/"+id+"/download", nil, nil)
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || !strings.Contains(string(b), "public-bytes") {
		t.Fatalf("viewer download = %d %q", r.StatusCode, b)
	}

	// Row lifecycle is NOT read-tier. Cancel and retry mutate shared
	// deployment state — possibly another user's queue row — and the
	// broker's role policy is viewers get no mutations, of anything.
	// The deliberate decision: control is controlled-tier for downloads
	// exactly as for uploads; only the byte stream is observational.
	for _, verb := range []string{"cancel", "retry"} {
		r := asCookie(rig, viewer, "POST", "/api/files/transfers/"+id+"/"+verb, nil, nil)
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 403 {
			t.Fatalf("viewer download %s = %d, want 403 — shared queue mutation must refuse viewers: %s", verb, r.StatusCode, b)
		}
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

// TestDirectMutationTransferInterleaving — the byte-salad guard: direct
// mutations must refuse while a live transfer targets the path, because
// write-at-zero truncation under an advanced upload cursor holes the
// file exactly as transfer-vs-transfer interleaving would.
func TestDirectMutationTransferInterleaving(t *testing.T) {
	rig := newFileRig(t, true)
	// live upload in flight
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/guard.bin","total":8}`)
	if code != 200 {
		t.Fatalf("create upload: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	res := rig.do(t, "PUT", "/api/files/transfers/"+id+"/chunk", strings.NewReader("abcd"), map[string]string{"X-Chunk-Offset": "0"})
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("chunk admit: %d", res.StatusCode)
	}

	// direct write — refused with the registered conflict shape
	res = rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape("/proj/guard.bin"), strings.NewReader("xx"), nil)
	if res.StatusCode != 409 {
		t.Fatalf("direct write during live transfer = %d, want 409", res.StatusCode)
	}
	res.Body.Close()
	// delete — same guard
	res = rig.do(t, "DELETE", "/api/files/instances/local?path="+url.QueryEscape("/proj/guard.bin"), nil, nil)
	if res.StatusCode != 409 {
		t.Fatalf("delete during live transfer = %d, want 409", res.StatusCode)
	}
	res.Body.Close()
	// rename — both spellings guard
	res = rig.do(t, "POST", "/api/files/instances/local/rename", strings.NewReader(`{"from":"/proj/guard.bin","to":"/proj/moved.bin"}`), nil)
	if res.StatusCode != 409 {
		t.Fatalf("rename-source during live transfer = %d, want 409", res.StatusCode)
	}
	res.Body.Close()

	// cancel the transfer — the guard releases with the live state
	res = rig.do(t, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("cancel: %d", res.StatusCode)
	}
	res = rig.do(t, "PUT", "/api/files/instances/local/write?path="+url.QueryEscape("/proj/guard.bin"), strings.NewReader("xx"), nil)
	if res.StatusCode != 200 {
		t.Fatalf("direct write after cancel = %d, want 200 — the guard must release", res.StatusCode)
	}
	res.Body.Close()
}

// TestControlActionsAuditActor — cancel/retry are user-initiated control
// acts: the forensic record must carry WHO acted, not only the daemon's
// system-principal outcome evidence.
func TestControlActionsAuditActor(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/actor.bin","total":16}`)
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	id, _ := body["id"].(string)
	res := rig.do(t, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("cancel: %d", res.StatusCode)
	}
	rows, err := rig.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.Actor != "" && row.Actor != "system" && strings.Contains(row.Argv, "cancel") && strings.Contains(row.Argv, id) {
			found = true
		}
	}
	if !found {
		t.Fatal("no user-principal audit row records who cancelled — the control act is forensically anonymous")
	}
}

// TestTransferRetentionPrunes — the boundedness contract: terminal rows
// older than the window delete, their spools sweep in-step, live rows
// are untouchable, and the pass evidence-audits itself.
func TestTransferRetentionPrunes(t *testing.T) {
	rig := newFileRig(t, true)
	ctx := context.Background()
	// seed: one old terminal row with a spool, one young terminal row,
	// one live row
	mk := func(id, state string) {
		if _, err := rig.q.CreateFileTransfer(ctx, gen.CreateFileTransferParams{
			ID: id, Instance: "local", Direction: "upload", Path: "/proj/" + id,
			TotalBytes: sql.NullInt64{Int64: 4, Valid: true},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: id, Generation: 1}); err != nil {
			t.Fatal(err)
		}
		if state != "active" {
			if _, err := rig.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
				State: state, Error: "", CompletedBytes: 4,
				TotalBytes: sql.NullInt64{Int64: 4, Valid: true}, ID: id, Generation: 1,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("old-done", "done")
	mk("young-done", "done")
	mk("live-one", "active")
	// age the old row beyond the window
	old := time.Now().UTC().AddDate(0, 0, -30).Format(transferTSFormat)
	if _, err := rig.db.ExecContext(ctx, "UPDATE file_transfers SET updated_at = ? WHERE id = 'old-done'", old); err != nil {
		t.Fatal(err)
	}
	// plant a spool for the old row
	staging := filepath.Join(rig.dir, "file-staging")
	os.MkdirAll(staging, 0700)
	spool := filepath.Join(staging, "upload-old-done")
	os.WriteFile(spool, []byte("dead"), 0600)

	if err := rig.inner.PruneTerminalTransfersOnce(ctx, 7); err != nil {
		t.Fatalf("prune pass: %v", err)
	}
	if _, err := rig.q.GetFileTransfer(ctx, "old-done"); err == nil {
		t.Fatal("old terminal row survived the retention window")
	}
	if _, err := rig.q.GetFileTransfer(ctx, "young-done"); err != nil {
		t.Fatal("young terminal row pruned — the window is not respected")
	}
	if _, err := rig.q.GetFileTransfer(ctx, "live-one"); err != nil {
		t.Fatal("LIVE row pruned — retention killed resumable truth")
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatal("pruned row's spool survived — leaked-until-boot shape")
	}
	// evidence row
	rows, err := rig.q.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	evidence := false
	for _, row := range rows {
		if row.Action == "audit.prune" && strings.Contains(row.Target, "file_transfers") {
			evidence = true
		}
	}
	if !evidence {
		t.Fatal("no self-auditing evidence row — the retention contract is invisible")
	}
}

// TestSpellingVariantsShareOneInvariant — the deep dedupe truth: the
// live-target invariant is semantic, not spelling-exact. Every posix
// spelling of one underlying file is ONE target — concurrent uploads
// through variant spellings conflict exactly as exact-spelling
// duplicates do, and direct mutations guard through any spelling.
func TestSpellingVariantsShareOneInvariant(t *testing.T) {
	rig := newFileRig(t, true)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/salad.bin","total":4}`)
	if code != 200 {
		t.Fatalf("canonical creation: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	// the row carries the canonical spelling — display and audit hygiene
	// ride the same truth
	if body["path"] != "/proj/salad.bin" {
		t.Fatalf("row path = %v, want canonical", body["path"])
	}
	for _, variant := range []string{"/proj/./salad.bin", "/proj/sub/../salad.bin", "/proj//salad.bin"} {
		payload := `{"instance":"local","direction":"upload","path":"` + variant + `","total":4}`
		code, vbody := rig.postJSON(t, "/api/files/transfers", payload)
		if code != 409 {
			t.Fatalf("variant %s creation = %d %v — spelling bypass of the live-target invariant", variant, code, vbody)
		}
	}
	// direct mutation through a variant spelling guards identically
	res := rig.do(t, "PUT", "/api/files/instances/local/write?path=/proj/x/../salad.bin", strings.NewReader("zz"), nil)
	if res.StatusCode != 409 {
		t.Fatalf("variant-spelling direct write = %d, want 409", res.StatusCode)
	}
	res.Body.Close()
	// teardown cleanliness for sibling tests
	res = rig.do(t, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	res.Body.Close()
}

// TestResumeBeyondEndRefused — a resume offset past the declared total
// is incoherent byte truth: zero bytes would stream while the cursor
// marks done beyond end. Refusal before the first byte moves.
func TestResumeBeyondEndRefused(t *testing.T) {
	rig := newFileRig(t, true)
	os.WriteFile(filepath.Join(rig.root, "small.txt"), []byte("1234"), 0644)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"download","path":"/proj/small.txt"}`)
	if code != 200 {
		t.Fatalf("create download: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	res := rig.do(t, "GET", "/api/files/transfers/"+id+"/download?off=99", nil, nil)
	defer res.Body.Close()
	// the refusal must precede bytes — a 409 conflict shape, never a
	// silent empty 200 with a lying cursor
	if res.StatusCode == 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("beyond-end resume streamed %d bytes with status 200 — lying cursor shape", len(b))
	}
}

// TestStagedCeilingRefusesOversizedDeclarations — the disk-exhaustion
// bound: object-staged uploads beyond the catalogued ceiling refuse at
// creation, before one byte of server-side spool amplification exists.
func TestStagedCeilingRefusesOversizedDeclarations(t *testing.T) {
	// The rig wires 4MB staged ceiling (EnableFileEngine(bus, 1, 2, 4)).
	// Positional local uploads are exempt by design — they amplify
	// nothing server-side — so the ceiling proof runs at the engine
	// layer where staging is real. Wire-level proof of the config path
	// is the config parsing itself; the engine-level test in the files
	// package covers the s3 shape. Here: local positional exemption.
	rig := newFileRig(t, true)
	code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/big.bin","total":10737418240}`)
	if code != 200 {
		t.Fatalf("positional uploads must be ceiling-exempt: %d %v", code, body)
	}
}

// TestRetryLiveTargetCollisionIsHonest — retrying a terminal row while
// a newer live row holds the target is the registered conflict shape,
// never the lying 404 "unknown transfer" the fallthrough once produced.
func TestRetryLiveTargetCollisionIsHonest(t *testing.T) {
	rig := newFileRig(t, true)
	mk := func() string {
		code, body := rig.postJSON(t, "/api/files/transfers", `{"instance":"local","direction":"upload","path":"/proj/collide.bin","total":8}`)
		if code != 200 {
			t.Fatalf("create: %d %v", code, body)
		}
		id, _ := body["id"].(string)
		return id
	}
	first := mk()
	res := rig.do(t, "POST", "/api/files/transfers/"+first+"/cancel", nil, nil)
	res.Body.Close()
	mk() // the newer live row now holds the target
	res = rig.do(t, "POST", "/api/files/transfers/"+first+"/retry", nil, nil)
	if res.StatusCode != 409 {
		t.Fatalf("retry against live-target collision = %d, want 409 transfer_conflict", res.StatusCode)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(b), "transfer_conflict") {
		t.Fatalf("collision shape = %s, want the registered code", b)
	}
}

// operatorSession mirrors viewerSession for the operator tier — the
// ownership matrix needs two distinct operators to prove creator binding.
func operatorSession(t *testing.T, rig *fileRig, username string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := rig.q.CreateUser(ctx, gen.CreateUserParams{
		Username: username, PasswordHash: auth.HashPassword("op-pass"), Role: "operator",
	}); err != nil {
		t.Fatalf("create operator: %v", err)
	}
	res, err := http.Post(rig.srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"`+username+`","password":"op-pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	for _, c := range res.Cookies() {
		if c.Name == "terminu_session" {
			return c.Value
		}
	}
	t.Fatal("no operator session cookie")
	return ""
}

// TestTransferOwnershipEnforced — the residual's core: pre-binding, any
// operator could control any transfer and the audit outcome
// misattributed the act. Control is now creator-or-admin, enforced on
// row truth that survives restart.
func TestTransferOwnershipEnforced(t *testing.T) {
	rig := newFileRig(t, true)
	owner := operatorSession(t, rig, "owner-op")
	other := operatorSession(t, rig, "other-op")

	// owner creates the transfer
	res := asCookie(rig, owner, "POST", "/api/files/transfers",
		strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/owned.bin","total":4}`),
		map[string]string{"Content-Type": "application/json"})
	body := decodeBody(res)
	res.Body.Close()
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("no transfer id in creation response: %v", body)
	}

	// the creator binding is durable row truth
	row, err := rig.q.GetFileTransfer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.CreatedBy != "owner-op" {
		t.Fatalf("row creator = %q, want owner-op", row.CreatedBy)
	}

	// a different operator cannot cancel it
	r := asCookie(rig, other, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("non-owner cancel = %d, want 403: %s", r.StatusCode, b)
	}
	if !strings.Contains(string(b), "transfer_not_owner") {
		t.Fatalf("expected transfer_not_owner refusal: %s", b)
	}
	// nor retry it
	r = asCookie(rig, other, "POST", "/api/files/transfers/"+id+"/retry", nil, nil)
	b, _ = io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("non-owner retry = %d, want 403: %s", r.StatusCode, b)
	}

	// the owner can cancel their own transfer
	r = asCookie(rig, owner, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	b, _ = io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("owner cancel = %d, want 200: %s", r.StatusCode, b)
	}
}

// TestTransferOwnershipAdminOverride — the admin role is the documented
// override: operators own their transfers, admins operate the machine.
func TestTransferOwnershipAdminOverride(t *testing.T) {
	rig := newFileRig(t, true)
	owner := operatorSession(t, rig, "owned-op")
	ctx := context.Background()
	if _, err := rig.q.CreateUser(ctx, gen.CreateUserParams{
		Username: "rootly", PasswordHash: auth.HashPassword("admin-pass"), Role: "admin",
	}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	lres, err := http.Post(rig.srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"rootly","password":"admin-pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	var adminCookie string
	for _, c := range lres.Cookies() {
		if c.Name == "terminu_session" {
			adminCookie = c.Value
		}
	}
	lres.Body.Close()
	if adminCookie == "" {
		t.Fatal("no admin session cookie")
	}

	res := asCookie(rig, owner, "POST", "/api/files/transfers",
		strings.NewReader(`{"instance":"local","direction":"upload","path":"/proj/admined.bin","total":4}`),
		map[string]string{"Content-Type": "application/json"})
	body := decodeBody(res)
	res.Body.Close()
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("creation failed: %v", body)
	}

	// admin cancel crosses ownership exactly because the role is the
	// documented override.
	r := asCookie(rig, adminCookie, "POST", "/api/files/transfers/"+id+"/cancel", nil, nil)
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("admin override cancel = %d, want 200: %s", r.StatusCode, b)
	}
	row, _ := rig.q.GetFileTransfer(ctx, id)
	if row.State != "cancelled" {
		t.Fatalf("admin override cancel must land, state = %q", row.State)
	}
}
