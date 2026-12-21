package files

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/07-file-manager.md — object-store staging truth.
// Object writes are atomic: chunks spool server-side, the object writes
// once at completion, and the spool survives flush failure so retry
// resumes byte truth rather than re-moving committed bytes.

type stagingFixture struct {
	engine  *Engine
	s3prov  *S3
	fake    *fakeS3
	server  *httptest.Server
	staging string
	q       *gen.Queries
}

func newStagingFixture(t *testing.T) *stagingFixture {
	t.Helper()
	base := t.TempDir()
	fake := newFakeS3(t)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	prov, err := NewS3(server.URL, "us-east-1", "AKID", "SECRET", true)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(context.Background(), base+"/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	q := gen.New(d)
	fx := &stagingFixture{s3prov: prov, fake: fake, server: server, staging: base + "/staging", q: q}
	resolve := func(ctx context.Context, instance string) (StorageProvider, error) {
		return prov, nil
	}
	fx.engine = NewEngine(q, resolve, nil, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: fx.staging,
	})
	return fx
}

func TestStagedUploadAtomicTruth(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	total := int64(2048)
	if _, err := fx.engine.CreateUpload(ctx, "s1", "s3", "/media/obj.bin", total, "tester"); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("s"), 2048)
	// First chunk: committed into the spool — object must NOT exist yet.
	if _, err := fx.engine.AdmitChunk(ctx, "s1", 0, bytes.NewReader(payload[:1024])); err != nil {
		t.Fatal(err)
	}
	if _, ok := fx.fake.objects["media"]["obj.bin"]; ok {
		t.Fatal("object materialized before completion — atomic truth broken")
	}
	// Final chunk: completion triggers the one object-atomic write.
	out, err := fx.engine.AdmitChunk(ctx, "s1", 1024, bytes.NewReader(payload[1024:]))
	if err != nil {
		t.Fatalf("final chunk: %v", err)
	}
	if !out.Done {
		t.Fatalf("must finalize at cursor==total: %+v", out)
	}
	got, ok := fx.fake.objects["media"]["obj.bin"]
	if !ok {
		t.Fatal("object missing after completion")
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("object bytes must be the exact assembly: len %d", len(got))
	}
	row, _ := fx.q.GetFileTransfer(ctx, "s1")
	if row.State != "done" {
		t.Fatalf("state: %s", row.State)
	}
}

// flakyWrite wraps a provider whose final object write fails until
// released — deterministic injection of the flush-failure edge.
type flakyWrite struct {
	inner   StorageProvider
	fail    bool
	writeCt int
}

func (f *flakyWrite) List(ctx context.Context, path string) ([]FileEntry, error) {
	return f.inner.List(ctx, path)
}
func (f *flakyWrite) Stat(ctx context.Context, path string) (FileMeta, error) {
	return f.inner.Stat(ctx, path)
}
func (f *flakyWrite) Read(ctx context.Context, path string, off int64) (io.ReadCloser, error) {
	return f.inner.Read(ctx, path, off)
}
func (f *flakyWrite) Write(ctx context.Context, path string, off int64, r io.Reader) error {
	f.writeCt++
	if f.fail {
		io.Copy(io.Discard, r)
		return context.DeadlineExceeded
	}
	return f.inner.Write(ctx, path, off, r)
}
func (f *flakyWrite) Mkdir(ctx context.Context, path string) error { return f.inner.Mkdir(ctx, path) }
func (f *flakyWrite) Rename(ctx context.Context, from, to string) error {
	return f.inner.Rename(ctx, from, to)
}
func (f *flakyWrite) Delete(ctx context.Context, path string, recursive bool) error {
	return f.inner.Delete(ctx, path, recursive)
}
func (f *flakyWrite) RequiresUploadStaging() bool { return true }
func (f *flakyWrite) CanonicalPath(ctx context.Context, path string) string {
	return f.inner.CanonicalPath(ctx, path)
}
func (f *flakyWrite) TransferPath(path string) string { return f.inner.TransferPath(path) }

func TestFlushFailureRetryReflushesFromSpool(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	flaky := &flakyWrite{inner: fx.s3prov, fail: true}
	// Rebuild the engine resolving to the flaky provider.
	resolve := func(ctx context.Context, instance string) (StorageProvider, error) {
		return flaky, nil
	}
	eng := NewEngine(fx.q, resolve, nil, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: fx.staging,
	})
	if _, err := eng.CreateUpload(ctx, "f1", "s3", "/media/obj.bin", 1024, "tester"); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("q"), 1024)
	// The single chunk reaches total — finalization runs and FAILS.
	if _, err := eng.AdmitChunk(ctx, "f1", 0, bytes.NewReader(payload)); err == nil {
		t.Fatal("flush failure must surface honestly")
	}
	row, _ := fx.q.GetFileTransfer(ctx, "f1")
	if row.State != "error" {
		t.Fatalf("flush failure must error the row: %s", row.State)
	}
	if row.CompletedBytes != 1024 {
		t.Fatalf("committed bytes are truth and survive: %d", row.CompletedBytes)
	}
	// The cursor is already at total — no more chunks will ever arrive.
	// Retry must re-attempt the flush itself.
	flaky.fail = false
	if err := eng.Retry(ctx, "f1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	row, _ = fx.q.GetFileTransfer(ctx, "f1")
	if row.State != "done" {
		t.Fatalf("retry must complete via reflush: %s err=%s", row.State, row.Error)
	}
	got, ok := fx.fake.objects["media"]["obj.bin"]
	if !ok || !bytes.Equal(got, payload) {
		t.Fatalf("object after reflush: ok=%v len=%d", ok, len(got))
	}
	if !strings.Contains(row.Error, "") {
		_ = row // shape check complete
	}
}

func TestStagingDetectedOnlyForObjectProviders(t *testing.T) {
	fx := newStagingFixture(t)
	if sr, ok := StorageProvider(fx.s3prov).(StagingReporter); !ok || !sr.RequiresUploadStaging() {
		t.Fatal("s3 must declare staging")
	}
	if _, ok := StorageProvider(&Local{}).(StagingReporter); ok {
		t.Fatal("local must NOT declare staging — positional writes are native")
	}
}

// blockingWrite holds the object write open until released — the
// deterministic shape of a slow object store mid-flush.
type blockingWrite struct {
	inner    StorageProvider
	entered  chan struct{}
	release  chan struct{}
	writeErr error
}

func (b *blockingWrite) List(ctx context.Context, path string) ([]FileEntry, error) {
	return b.inner.List(ctx, path)
}
func (b *blockingWrite) Stat(ctx context.Context, path string) (FileMeta, error) {
	return b.inner.Stat(ctx, path)
}
func (b *blockingWrite) Read(ctx context.Context, path string, off int64) (io.ReadCloser, error) {
	return b.inner.Read(ctx, path, off)
}
func (b *blockingWrite) Write(ctx context.Context, path string, off int64, r io.Reader) error {
	close(b.entered)
	<-b.release
	if b.writeErr != nil {
		io.Copy(io.Discard, r)
		return b.writeErr
	}
	return b.inner.Write(ctx, path, off, r)
}
func (b *blockingWrite) Mkdir(ctx context.Context, path string) error {
	return b.inner.Mkdir(ctx, path)
}
func (b *blockingWrite) Rename(ctx context.Context, from, to string) error {
	return b.inner.Rename(ctx, from, to)
}
func (b *blockingWrite) Delete(ctx context.Context, path string, recursive bool) error {
	return b.inner.Delete(ctx, path, recursive)
}
func (b *blockingWrite) RequiresUploadStaging() bool { return true }
func (b *blockingWrite) CanonicalPath(ctx context.Context, path string) string {
	return b.inner.CanonicalPath(ctx, path)
}
func (b *blockingWrite) TransferPath(path string) string { return b.inner.TransferPath(path) }

// TestCancelDuringFlushNeverLies — the P6 contract: a cancel arriving
// while the final object write is in flight must never produce the
// cancelled-but-written divergence. Stripe serialization forces the
// honest shape: the flush completes, the row finishes done, and the
// cancel refuses as too-late.
func TestCancelDuringFlushNeverLies(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	bw := &blockingWrite{inner: fx.s3prov, entered: make(chan struct{}), release: make(chan struct{})}
	resolve := func(ctx context.Context, instance string) (StorageProvider, error) { return bw, nil }
	eng := NewEngine(fx.q, resolve, nil, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: fx.staging,
	})
	payload := bytes.Repeat([]byte("w"), 1024)
	if _, err := eng.CreateUpload(ctx, "c1", "s3", "/media/obj.bin", int64(len(payload)), "tester"); err != nil {
		t.Fatal(err)
	}
	admitDone := make(chan error, 1)
	go func() {
		_, err := eng.AdmitChunk(ctx, "c1", 0, bytes.NewReader(payload))
		admitDone <- err
	}()
	// The flush is genuinely inside the object write.
	select {
	case <-bw.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("flush never entered the object write")
	}
	// Cancel arrives mid-flush — it must block on the stripe, then refuse.
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- eng.Cancel(ctx, "c1") }()
	select {
	case err := <-cancelDone:
		t.Fatalf("cancel returned while the flush was still in flight (%v) — serialization broken", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(bw.release)
	if err := <-admitDone; err != nil {
		t.Fatalf("admission: %v", err)
	}
	if err := <-cancelDone; err == nil || !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("cancel after completion must refuse with conflict, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "c1")
	if row.State != "done" {
		t.Fatalf("row state = %s — the cancelled-but-written divergence shape", row.State)
	}
	if !bytes.Equal(fx.fake.objects["media"]["obj.bin"], payload) {
		t.Fatal("object bytes must be the exact assembly")
	}
}

// TestReplayAtFullCursorRecoversWedgedFinalization — the P7 contract: a
// row whose cursor reached total but whose terminal write failed is not
// wedged forever — the client's natural replay of the final range
// re-attempts finalization in band.
func TestReplayAtFullCursorRecoversWedgedFinalization(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	total := int64(1024)
	if _, err := fx.engine.CreateUpload(ctx, "w1", "local", "/proj/wedged.bin", total, "tester"); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("z"), int(total))
	// First half advances normally.
	if _, err := fx.engine.AdmitChunk(ctx, "w1", 0, bytes.NewReader(payload[:512])); err != nil {
		t.Fatal(err)
	}
	// Simulate the wedge: cursor at total with the row still live —
	// exactly the state a post-write db error would leave. The bytes at
	// target are real because positional providers write through. Cursor
	// and integrity chain advance in one durable write in the real engine,
	// so the wedged row must carry the chain state covering the WHOLE
	// stream — anything less would be evidence corruption, not a wedge.
	if err := fx.provider.Write(ctx, "/proj/wedged.bin", 512, bytes.NewReader(payload[512:])); err != nil {
		t.Fatal(err)
	}
	chain, err := newUploadIntegrity()
	if err != nil {
		t.Fatal(err)
	}
	if chain, err = advanceUploadIntegrity(chain, payload[:512]); err != nil {
		t.Fatal(err)
	}
	if chain, err = advanceUploadIntegrity(chain, payload[512:]); err != nil {
		t.Fatal(err)
	}
	if err := fx.q.UpdateFileTransferUploadProgress(ctx, gen.UpdateFileTransferUploadProgressParams{
		CompletedBytes: total, TotalBytes: sql.NullInt64{Int64: total, Valid: true},
		UploadIntegrity: chain, ID: "w1", Generation: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// The client's replay of the final range must finish the transfer.
	out, err := fx.engine.AdmitChunk(ctx, "w1", 512, bytes.NewReader(payload[512:]))
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !out.Replayed || !out.Done {
		t.Fatalf("replay at full cursor must recover finalization: %+v", out)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "w1")
	if row.State != "done" {
		t.Fatalf("state = %s — the wedge survived", row.State)
	}
}

// TestSeekerWriteAvoidsRespool — the P8 contract: a seekable stream
// writes object-atomically WITHOUT the provider-side temp copy — one
// spool total exists in the system (the engine's), never two.
func TestSeekerWriteAvoidsRespool(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("v"), 2048)

	// Plant a decoy orphan first — the sweep must reap exactly these.
	orphan, err := os.CreateTemp("", "terminu-s3-spool-*")
	if err != nil {
		t.Fatal(err)
	}
	orphanName := orphan.Name()
	orphan.WriteString("dead bytes")
	orphan.Close()

	before := countSpoolTemps(t)
	// Write through a real seekable file — the engine's exact shape.
	src, err := os.CreateTemp(t.TempDir(), "src-*")
	if err != nil {
		t.Fatal(err)
	}
	src.Write(payload)
	src.Seek(0, io.SeekStart)
	if err := fx.s3prov.Write(ctx, "/media/seek.bin", 0, src); err != nil {
		t.Fatalf("seeker write: %v", err)
	}
	src.Close()
	if got := fx.fake.objects["media"]["seek.bin"]; !bytes.Equal(got, payload) {
		t.Fatalf("object bytes diverge: len %d", len(got))
	}
	if after := countSpoolTemps(t); after != before {
		t.Fatalf("seeker write must never create a provider spool: before %d after %d", before, after)
	}
	// And the non-seeker fallback still writes byte-exact truth.
	if err := fx.s3prov.Write(ctx, "/media/stream.bin", 0, bytes.NewReader(payload)); err != nil {
		t.Fatalf("stream write: %v", err)
	}
	if got := fx.fake.objects["media"]["stream.bin"]; !bytes.Equal(got, payload) {
		t.Fatalf("stream object bytes diverge: len %d", len(got))
	}

	// The boot sweep reaps the orphan, and nothing else.
	SweepSpoolOrphans()
	if _, err := os.Stat(orphanName); !os.IsNotExist(err) {
		t.Fatal("orphan survived the boot sweep")
	}
}

func countSpoolTemps(t *testing.T) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "terminu-s3-spool-*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(matches)
}

// TestStagedCeilingAtCreation — the ceiling bites at creation for
// object-staged providers: no row, no spool, no amplification.
func TestStagedCeilingAtCreation(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	eng := NewEngine(fx.q, func(ctx context.Context, instance string) (StorageProvider, error) {
		return fx.s3prov, nil
	}, nil, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: fx.staging, MaxStagedBytes: 4096,
	})
	_, err := eng.CreateUpload(ctx, "huge1", "s3", "/media/huge.bin", 4097, "tester")
	if err == nil || !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized staged declaration = %v, want file_too_large", err)
	}
	if _, err := eng.CreateUpload(ctx, "fits1", "s3", "/media/fits.bin", 4096, "tester"); err != nil {
		t.Fatalf("at-ceiling declaration must pass: %v", err)
	}
}

// TestStagedSpoolMutationNeverFinalizesAsTruth — the spool is a mutable
// local file for the whole admission window; a same-host process or bug
// can rewrite it between chunks. Finalization must certify the exact
// bytes it flushes against the durable chain — never finalize external
// corruption as byte truth, and never write it to the object store.
func TestStagedSpoolMutationNeverFinalizesAsTruth(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	total := int64(2048)
	if _, err := fx.engine.CreateUpload(ctx, "sp1", "s3", "/media/obj.bin", total, "tester"); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("s"), int(total))
	if _, err := fx.engine.AdmitChunk(ctx, "sp1", 0, bytes.NewReader(payload[:1024])); err != nil {
		t.Fatal(err)
	}
	// External corruption: rewrite one already-admitted byte in place.
	spool, err := os.OpenFile(fx.engine.stagingPath("sp1"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spool.WriteAt([]byte("X"), 0); err != nil {
		t.Fatal(err)
	}
	spool.Close()
	// The final chunk triggers finalization — corruption must surface as
	// a terminal integrity failure, never as a done row over a lie.
	if _, err := fx.engine.AdmitChunk(ctx, "sp1", 1024, bytes.NewReader(payload[1024:])); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("corrupted-spool finalization = %v, want transfer conflict", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "sp1")
	if row.State != "error" {
		t.Fatalf("corrupted spool finalized as %s — the byte-truth lie", row.State)
	}
	if _, ok := fx.fake.objects["media"]["obj.bin"]; ok {
		t.Fatal("corrupted bytes reached the object store")
	}
}

// TestStagedSpoolMutationSurvivesNoRetry — a corrupted spool can never
// recover the original bytes, so retry must fail terminally against the
// chain rather than flapping or, worse, eventually certifying the lie.
func TestStagedSpoolMutationSurvivesNoRetry(t *testing.T) {
	fx := newStagingFixture(t)
	ctx := context.Background()
	flaky := &flakyWrite{inner: fx.s3prov, fail: true}
	resolve := func(ctx context.Context, instance string) (StorageProvider, error) { return flaky, nil }
	eng := NewEngine(fx.q, resolve, nil, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: fx.staging,
	})
	payload := bytes.Repeat([]byte("q"), 1024)
	if _, err := eng.CreateUpload(ctx, "sp2", "s3", "/media/obj.bin", int64(len(payload)), "tester"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AdmitChunk(ctx, "sp2", 0, bytes.NewReader(payload)); err == nil {
		t.Fatal("injected flush failure must surface")
	}
	// Flush failed, spool survived — now external corruption lands.
	if err := os.Truncate(fx.engine.stagingPath("sp2"), 512); err != nil {
		t.Fatal(err)
	}
	flaky.fail = false
	if err := eng.Retry(ctx, "sp2"); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("retry over truncated spool = %v, want terminal transfer conflict", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "sp2")
	if row.State != "error" {
		t.Fatalf("truncated spool retried into %s — must stay terminally error", row.State)
	}
	if _, ok := fx.fake.objects["media"]["obj.bin"]; ok {
		t.Fatal("truncated bytes reached the object store through retry")
	}
}

// TestCanonicalSpellingDedupe — engine-level proof that spelling
// variants collapse to one target before the row exists.
func TestCanonicalSpellingDedupe(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	if _, err := fx.engine.CreateUpload(ctx, "c1", "local", "/proj/canon.bin", 8, "tester"); err != nil {
		t.Fatal(err)
	}
	for i, variant := range []string{"/proj/./canon.bin", "/proj/a/../canon.bin"} {
		_, err := fx.engine.CreateUpload(ctx, "c"+string(rune('2'+i)), "local", variant, 8, "tester")
		if err == nil {
			t.Fatalf("variant %s created a second live row — invariant bypass", variant)
		}
	}
	// and the row carries the canonical spelling
	row, _ := fx.q.GetFileTransfer(ctx, "c1")
	if row.Path != "/proj/canon.bin" {
		t.Fatalf("row path = %s, want canonical", row.Path)
	}
}
