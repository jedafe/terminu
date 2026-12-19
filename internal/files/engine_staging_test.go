package files

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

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
	if _, err := fx.engine.CreateUpload(ctx, "s1", "s3", "/media/obj.bin", total); err != nil {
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
	if _, err := eng.CreateUpload(ctx, "f1", "s3", "/media/obj.bin", 1024); err != nil {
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
