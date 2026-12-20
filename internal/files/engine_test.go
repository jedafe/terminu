package files

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/07-file-manager.md — the transfer-engine matrix.
// The cursor protocol, completion derivation, staging honesty, and
// cancel/retry/recovery semantics are proven against real providers and
// the real generated query surface — nothing is mocked shallowly.

type engineFixture struct {
	engine   *Engine
	provider *Local
	root     string
	staging  string
	frames   []ProgressFrame
	mu       sync.Mutex
	q        *gen.Queries
	db       *sql.DB
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	os.MkdirAll(root, 0755)
	prov, err := NewLocal(map[string]string{"proj": root})
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(context.Background(), filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	fx := &engineFixture{root: root, staging: filepath.Join(base, "staging"), provider: prov, db: d}
	fx.q = gen.New(d)
	resolve := func(ctx context.Context, instance string) (StorageProvider, error) {
		return prov, nil
	}
	emit := func(f ProgressFrame) {
		fx.mu.Lock()
		fx.frames = append(fx.frames, f)
		fx.mu.Unlock()
	}
	fx.engine = NewEngine(fx.q, resolve, emit, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: fx.staging,
	})
	return fx
}

func seedFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, rel)
	os.MkdirAll(filepath.Dir(abs), 0755)
	if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestUploadHappyPathExactBytes(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	total := int64(2500)
	if _, err := fx.engine.CreateUpload(ctx, "t1", "local", "/proj/blob.bin", total, "tester"); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Three chunks: 1024 + 1024 + 452 — exact-size assembly.
	payload := bytes.Repeat([]byte("ab"), 1250)
	off := int64(0)
	for off < total {
		end := off + 1024
		if end > total {
			end = total
		}
		out, err := fx.engine.AdmitChunk(ctx, "t1", off, bytes.NewReader(payload[off:end]))
		if err != nil {
			t.Fatalf("chunk at %d: %v", off, err)
		}
		if out.Committed != end {
			t.Fatalf("cursor: %d want %d", out.Committed, end)
		}
		off = end
	}
	got, err := os.ReadFile(filepath.Join(fx.root, "blob.bin"))
	if err != nil {
		t.Fatalf("destination missing: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("byte-exactness broken: len %d vs %d", len(got), len(payload))
	}
	row, _ := fx.q.GetFileTransfer(ctx, "t1")
	if row.State != "done" {
		t.Fatalf("completion must derive at cursor==total: %s", row.State)
	}
}

func TestChunkAdmissionConflictShapes(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/x", 3000, "tester")
	// Skip ahead of the cursor: honest conflict.
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 512, strings.NewReader("x")); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("skip-ahead must conflict: %v", err)
	}
	// Oversize chunk.
	big := make([]byte, 1025)
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize chunk: %v", err)
	}
	// Commit two chunks within the total, then overrun it.
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(make([]byte, 1024))); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 1024, bytes.NewReader(make([]byte, 1024))); err != nil {
		t.Fatalf("second chunk ends at 2048 within total 3000 — must succeed: %v", err)
	}
	// Third chunk overruns 3000 (cursor 2048 + 1024 = 3072) (cursor 2048 + 1024 = 3072).
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 2048, bytes.NewReader(make([]byte, 1024))); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("total overrun must conflict: %v", err)
	}
}

func TestChunkIdempotentReplay(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/x", 2048, "tester")
	first := bytes.Repeat([]byte("z"), 1024)
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(first)); err != nil {
		t.Fatal(err)
	}
	// Lost response → client resends the same range: idempotent success,
	// no rewrite, cursor unmoved.
	out, err := fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(first))
	if err != nil {
		t.Fatalf("replay must succeed idempotently: %v", err)
	}
	if !out.Replayed || out.Committed != 1024 {
		t.Fatalf("replay shape: %+v", out)
	}
	// Partial overlap is neither replay nor continuation — conflict.
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 512, bytes.NewReader(make([]byte, 1024))); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("partial overlap must conflict: %v", err)
	}
}

func TestUploadTerminalAdmissionRejected(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/x", 1024, "tester")
	if err := fx.engine.Cancel(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.engine.AdmitChunk(ctx, "t1", 0, strings.NewReader("x")); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("post-cancel chunk must conflict: %v", err)
	}
}

func TestDownloadStreamAndCompletion(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	content := strings.Repeat("download-me", 200) // 2200 bytes
	seedFile(t, fx.root, "file.txt", content)
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/file.txt", "tester"); err != nil {
		t.Fatalf("create: %v", err)
	}
	var buf bytes.Buffer
	if err := fx.engine.StreamDownload(ctx, "d1", 0, &buf); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if buf.String() != content {
		t.Fatalf("byte-exactness: %d vs %d", buf.Len(), len(content))
	}
	row, _ := fx.q.GetFileTransfer(ctx, "d1")
	if row.State != "done" || row.CompletedBytes != int64(len(content)) {
		t.Fatalf("completion: %+v", row)
	}
}

func TestDownloadRangedResume(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	content := strings.Repeat("abcdefgh", 300) // 2400
	seedFile(t, fx.root, "file.txt", content)
	// Simulated partial client file: 800 bytes already held.
	partial := content[:800]
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/file.txt", "tester"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := fx.engine.StreamDownload(ctx, "d1", 800, &buf); err != nil {
		t.Fatalf("resume stream: %v", err)
	}
	if partial+buf.String() != content {
		t.Fatalf("resume must complete the exact file")
	}
}

func TestDownloadCancelMidStream(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "big.txt", strings.Repeat("x", 1<<20))
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/big.txt", "tester"); err != nil {
		t.Fatal(err)
	}
	// A writer that cancels the transfer after the first write.
	var cancelOnce sync.Once
	w := &cancelWriter{cancel: func() { cancelOnce.Do(func() { fx.engine.Cancel(ctx, "d1") }) }}
	err := fx.engine.StreamDownload(ctx, "d1", 0, w)
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("mid-stream cancel must interrupt honestly: %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "d1")
	if row.State != "cancelled" {
		t.Fatalf("state: %s", row.State)
	}
}

type cancelWriter struct {
	cancel  func()
	written bool
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	if !w.written {
		w.written = true
		w.cancel()
	}
	return len(p), nil
}

func TestRetryCarriesCursorAndCompletes(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/x", 2048, "tester")
	first := bytes.Repeat([]byte("a"), 1024)
	fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(first))
	// Simulate failure: error the row, then retry — cursor must carry.
	fx.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
		State: "error", Error: "conn reset", CompletedBytes: 1024,
		TotalBytes: genNullTotal(2048), ID: "t1", Generation: 1,
	})
	if err := fx.engine.Retry(ctx, "t1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "t1")
	if row.Generation != 2 || row.State != "queued" || row.CompletedBytes != 1024 {
		t.Fatalf("retry semantics: %+v", row)
	}
	// Resume: second chunk at exactly the carried cursor.
	second := bytes.Repeat([]byte("b"), 1024)
	out, err := fx.engine.AdmitChunk(ctx, "t1", 1024, bytes.NewReader(second))
	if err != nil {
		t.Fatalf("resume chunk: %v", err)
	}
	if !out.Done {
		t.Fatalf("resume must complete: %+v", out)
	}
	got, _ := os.ReadFile(filepath.Join(fx.root, "x"))
	if !bytes.Equal(got, append(first, second...)) {
		t.Fatalf("resumed assembly byte-exactness broken")
	}
}

func genNullTotal(v int64) sql.NullInt64 {
	return sql.NullInt64{Int64: v, Valid: true}
}

func TestRecoverAtBootInterruptsLiveRows(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/x", 2048, "tester")
	fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(make([]byte, 512)))
	// Simulate restart: the row is active — recovery must error it honestly.
	n, err := fx.engine.RecoverAtBoot(ctx)
	if err != nil || n != 1 {
		t.Fatalf("recovery: n=%d err=%v", n, err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "t1")
	if row.State != "error" || !strings.Contains(row.Error, "restart") {
		t.Fatalf("interrupted truth: %+v", row)
	}
	// Retry after interruption resumes the cursor.
	if err := fx.engine.Retry(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	out, err := fx.engine.AdmitChunk(ctx, "t1", 512, bytes.NewReader(make([]byte, 512)))
	if err != nil || out.Committed != 1024 {
		t.Fatalf("post-recovery resume: %+v %v", out, err)
	}
}

func TestProgressFramesFlow(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/x", 1024, "tester")
	fx.engine.AdmitChunk(ctx, "t1", 0, bytes.NewReader(make([]byte, 1024)))
	fx.mu.Lock()
	defer fx.mu.Unlock()
	if len(fx.frames) == 0 {
		t.Fatal("no progress frames emitted")
	}
	last := fx.frames[len(fx.frames)-1]
	if last.State != "done" || last.TransferID != "t1" {
		t.Fatalf("terminal frame: %+v", last)
	}
	if last.Total == nil || *last.Total != 1024 {
		t.Fatalf("total must be honestly present: %+v", last.Total)
	}
	for _, f := range fx.frames {
		if f.Instance != "local" || f.Direction != "upload" {
			t.Fatalf("frame shape: %+v", f)
		}
	}
}

func TestEmptyUploadCompletesInline(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	row, err := fx.engine.CreateUpload(ctx, "e1", "local", "/proj/empty.bin", 0, "tester")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.State != "done" {
		t.Fatalf("empty upload finalizes inline — no chunk will ever arrive: %s", row.State)
	}
	got, err := os.ReadFile(filepath.Join(fx.root, "empty.bin"))
	if err != nil {
		t.Fatalf("empty file must materialize at destination: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("empty means empty: %d", len(got))
	}
}

func TestEmptyStagedUploadWritesEmptyObject(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	row, err := fx.engine.CreateUpload(ctx, "e1", "s3", "/media/empty.bin", 0, "tester")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.State != "done" {
		t.Fatalf("state: %s", row.State)
	}
	got, ok := fx.fake.objects["media"]["empty.bin"]
	if !ok {
		t.Fatal("empty object must materialize through the atomic write")
	}
	if len(got) != 0 {
		t.Fatalf("empty means empty: %d", len(got))
	}
}

// TestConcurrentStreamsRefused — the single-streamer contract: a second
// stream of the same row while the first is in flight is refused
// honestly at admission, never allowed to race byte movement and die
// mid-stream after partial writes.
func TestConcurrentStreamsRefused(t *testing.T) {
	fx := newEngineFixture(t)
	seedFile(t, fx.root, "dl.bin", strings.Repeat("x", 4096))
	ctx := context.Background()
	if _, err := fx.engine.CreateDownload(ctx, "dl1", "local", "/proj/dl.bin", "tester"); err != nil {
		t.Fatal(err)
	}

	// first stream in flight — held open by a writer that never drains
	// until released
	stopWriter := make(chan struct{})
	type writeResult struct{ err error }
	firstDone := make(chan writeResult, 1)
	go func() {
		w := &hangingWriter{release: stopWriter}
		firstDone <- writeResult{fx.engine.StreamDownload(ctx, "dl1", 0, w)}
	}()

	// wait until the first stream is genuinely inside its copy loop
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fx.engine.lockFor("dl1").Lock()
		active := fx.engine.activeStreams["dl1"]
		fx.engine.lockFor("dl1").Unlock()
		if active {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// second concurrent stream — refused at admission with the conflict shape
	err := fx.engine.StreamDownload(ctx, "dl1", 0, io.Discard)
	if err == nil || !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("second stream = %v, want transfer conflict", err)
	}

	// release the first stream's writer and confirm the registry frees
	close(stopWriter)
	select {
	case res := <-firstDone:
		_ = res // outcome irrelevant — the writer abort shapes it
	case <-time.After(2 * time.Second):
		t.Fatal("first stream never finished after release")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fx.engine.lockFor("dl1").Lock()
		active := fx.engine.activeStreams["dl1"]
		fx.engine.lockFor("dl1").Unlock()
		if !active {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("stream registry never freed — leak")
}

// hangingWriter blocks writes until released — the deterministic shape
// of a client whose connection is open but not draining. Writes park
// unconditionally; release ends them with the teardown error.
type hangingWriter struct {
	release chan struct{}
}

func (h *hangingWriter) Write(p []byte) (int, error) {
	<-h.release
	return 0, errors.New("client gone")
}
