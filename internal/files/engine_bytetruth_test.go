package files

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/07-file-manager.md — adversarial byte-truth matrix.
// These tests encode the review's corruption shapes: external mutation of
// an upload destination or download source must NEVER produce a row that
// claims done. Every test fails against the pre-remediation engine, where
// a sparse recreation masqueraded as the uploaded image and a grown
// download completed with completed > total.

// admit is the matrix's shorthand: one exact chunk at the cursor.
func admit(t *testing.T, fx *engineFixture, id string, off int64, body []byte) ChunkOutcome {
	t.Helper()
	out, err := fx.engine.AdmitChunk(context.Background(), id, off, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("admit at %d: %v", off, err)
	}
	return out
}

func TestUploadExternalDeleteMidTransferFailsHonestly(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	if _, err := fx.engine.CreateUpload(ctx, "t1", "local", "/proj/victim", 2048, "tester"); err != nil {
		t.Fatal(err)
	}
	admit(t, fx, "t1", 0, bytes.Repeat([]byte("a"), 1024))

	// The adversarial shape from the review: delete the destination
	// between chunks. The old engine's next positional write recreated a
	// sparse file and completed done — byte salad wearing a success row.
	if err := os.Remove(filepath.Join(fx.root, "victim")); err != nil {
		t.Fatal(err)
	}
	_, err := fx.engine.AdmitChunk(ctx, "t1", 1024, bytes.NewReader(bytes.Repeat([]byte("b"), 1024)))
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("post-delete admission must conflict, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "t1")
	if row.State == "done" {
		t.Fatal("the corruption shape completed as done — the regression is back")
	}
	if row.State != "error" {
		t.Fatalf("row must be honest error, got %q", row.State)
	}
}

func TestUploadExternalTruncateMidTransferFailsHonestly(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/victim", 2048, "tester")
	admit(t, fx, "t1", 0, bytes.Repeat([]byte("a"), 1024))

	// Truncate to a shorter length: the file exists, so existence-only
	// detection would miss it — the cursor-length equality is the shape.
	if err := os.Truncate(filepath.Join(fx.root, "victim"), 512); err != nil {
		t.Fatal(err)
	}
	_, err := fx.engine.AdmitChunk(ctx, "t1", 1024, bytes.NewReader(bytes.Repeat([]byte("b"), 1024)))
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("post-truncate admission must conflict, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "t1")
	if row.State != "error" {
		t.Fatalf("row state = %q — truncation masqueraded", row.State)
	}
}

func TestUploadExternalAppendMidTransferFailsHonestly(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/victim", 2048, "tester")
	admit(t, fx, "t1", 0, bytes.Repeat([]byte("a"), 1024))

	f, err := os.OpenFile(filepath.Join(fx.root, "victim"), os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("X"))
	f.Close()

	_, err = fx.engine.AdmitChunk(ctx, "t1", 1024, bytes.NewReader(bytes.Repeat([]byte("b"), 1024)))
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("post-append admission must conflict, got %v", err)
	}
}

func TestUploadSameSizeInPlaceMutationCaughtAtCompletion(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/victim", 2048, "tester")
	first := bytes.Repeat([]byte("a"), 1024)
	second := bytes.Repeat([]byte("b"), 1024)
	admit(t, fx, "t1", 0, first)

	// Same-length in-place rewrite: preflight's length equality cannot
	// see it — this is precisely the shape completion verification
	// exists for. The write preserves the file's size exactly.
	f, err := os.OpenFile(filepath.Join(fx.root, "victim"), os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte("Z"), 1024), 0); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// The second chunk admits (preflight honestly cannot detect the
	// same-size shape) — but completion must REFUSE to certify.
	_, err = fx.engine.AdmitChunk(ctx, "t1", 1024, bytes.NewReader(second))
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("completion verification must refuse the mutated image, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "t1")
	if row.State == "done" {
		t.Fatal("in-place mutation certified as done — byte truth is broken")
	}
	if row.State != "error" {
		t.Fatalf("row state = %q", row.State)
	}
}

func TestUploadCleanImageStillCompletesAfterVerification(t *testing.T) {
	// The verification gate must not break the honest path: untouched
	// destinations still complete done with byte-exact content.
	fx := newEngineFixture(t)
	ctx := context.Background()
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/clean", 2048, "tester")
	first := bytes.Repeat([]byte("a"), 1024)
	second := bytes.Repeat([]byte("b"), 1024)
	admit(t, fx, "t1", 0, first)
	out := admit(t, fx, "t1", 1024, second)
	if !out.Done {
		t.Fatalf("clean upload must complete: %+v", out)
	}
	got, _ := os.ReadFile(filepath.Join(fx.root, "clean"))
	if !bytes.Equal(got, append(first, second...)) {
		t.Fatal("clean image corrupted by verification path")
	}
}

// mutatingWriter performs a source mutation on its first Write — the
// mid-stream interleaving the download matrix needs without hooks in the
// engine itself.
type mutatingWriter struct {
	mutate func()
	done   bool
	buf    bytes.Buffer
}

func (m *mutatingWriter) Write(p []byte) (int, error) {
	if !m.done {
		m.done = true
		m.mutate()
	}
	return m.buf.Write(p)
}

func TestDownloadSourceGrowthMidStreamFailsHonestly(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "src", "abcd")
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/src", "tester"); err != nil {
		t.Fatal(err)
	}

	// Growth mid-stream: the open FD sees the appended byte past the
	// creation-time EOF, served overshoots total, and the row must error
	// rather than completing with completed > total — the exact false
	// queue truth the review reproduced.
	w := &mutatingWriter{mutate: func() {
		f, err := os.OpenFile(filepath.Join(fx.root, "src"), os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte("X"))
		f.Close()
	}}
	err := fx.engine.StreamDownload(ctx, "d1", 0, w)
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("grown source must fail the stream, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "d1")
	if row.State == "done" {
		t.Fatal("grown-source download completed done — the review's exact regression")
	}
}

func TestDownloadSourceReplacedBeforeStreamFailsHonestly(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "src", "abcd")
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/src", "tester"); err != nil {
		t.Fatal(err)
	}
	// Replacement before the first byte: identity evidence (inode/mtime)
	// differs from creation-time truth even though the length matches.
	// Same-length replacement is the adversarial minimum-detection case.
	// The swap is a genuine rename replacement — a new inode — never an
	// in-place rewrite, which would ride detection on nanosecond mtime
	// coincidence and flake exactly when the two writes share a clock
	// tick.
	tmp := filepath.Join(fx.root, "src.replacement")
	if err := os.WriteFile(tmp, []byte("wxyz"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(fx.root, "src")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := fx.engine.StreamDownload(ctx, "d1", 0, &buf)
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("replaced source must fail, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "d1")
	if row.State == "done" {
		t.Fatal("replaced-source download reported done")
	}
}

func TestDownloadSourceInPlaceMutationMidStreamDetected(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "src", string(bytes.Repeat([]byte("a"), 8192)))
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/src", "tester"); err != nil {
		t.Fatal(err)
	}
	// Same-length in-place rewrite mid-stream: length evidence is blind
	// to it, but mtime moves and the post-stream revalidation catches the
	// version change. Bytes already served are not recalled — the row's
	// failure is the honest answer.
	w := &mutatingWriter{mutate: func() {
		f, err := os.OpenFile(filepath.Join(fx.root, "src"), os.O_WRONLY, 0644)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteAt([]byte("Z"), 4096)
		f.Close()
	}}
	err := fx.engine.StreamDownload(ctx, "d1", 0, w)
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("in-place mutation must fail the transfer, got %v", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "d1")
	if row.State == "done" {
		t.Fatal("mutated-source download reported done")
	}
}

func TestDownloadSymlinkedRegularFileFollowsTerminal(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "real", "payload-bytes")
	if err := os.Symlink("real", filepath.Join(fx.root, "link")); err != nil {
		t.Fatal(err)
	}
	// Download is a large read: reads follow terminal symlinks, so the
	// transfer must serve the target's bytes. Object-truth Stat would
	// refuse the link as KindSymlink — follow-metadata is what makes the
	// transfer contract coherent with the read contract.
	row, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/link", "tester")
	if err != nil {
		t.Fatalf("symlinked regular file must transfer: %v", err)
	}
	if row.TotalBytes.Int64 != int64(len("payload-bytes")) {
		t.Fatalf("total = %d, want target length", row.TotalBytes.Int64)
	}
	var buf bytes.Buffer
	if err := fx.engine.StreamDownload(ctx, "d1", 0, &buf); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if buf.String() != "payload-bytes" {
		t.Fatalf("served %q — not the target's bytes", buf.String())
	}
}

func TestUploadChainSurvivesIrregularReslicingAcrossRetry(t *testing.T) {
	// The hash chain is boundary-independent by construction: a resume
	// whose chunk slicing differs from the original generation's must
	// verify identically, because chunk boundaries are transport
	// mechanics, never content truth.
	fx := newEngineFixture(t)
	ctx := context.Background()
	total := int64(2048)
	fx.engine.CreateUpload(ctx, "t1", "local", "/proj/blob", total, "tester")
	payload := bytes.Repeat([]byte("ab"), 1024)
	// Original generation slices 1024+512.
	admit(t, fx, "t1", 0, payload[:1024])
	admit(t, fx, "t1", 1024, payload[1024:1536])
	// Force an interruption and retry.
	fx.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
		State: "error", Error: "conn reset", CompletedBytes: 1536,
		TotalBytes: genNullTotal(total), ID: "t1", Generation: 1,
	})
	if err := fx.engine.Retry(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	// The new generation re-slices 256+256 — different boundaries, same
	// byte stream.
	admit(t, fx, "t1", 1536, payload[1536:1792])
	out := admit(t, fx, "t1", 1792, payload[1792:])
	if !out.Done {
		t.Fatalf("re-sliced resume must verify and complete: %+v", out)
	}
	got, _ := os.ReadFile(filepath.Join(fx.root, "blob"))
	if !bytes.Equal(got, payload) {
		t.Fatal("re-sliced assembly diverges")
	}
}

// TestDownloadWithoutSourceEvidenceRefuses — post-migration invariant:
// migration 000027 terminal-errored every unverifiable pre-migration
// row, so a live row reaching the stream path without evidence is an
// invariant violation and must refuse rather than serve unverifiable
// bytes. The pre-fix shape skipped validation silently.
func TestDownloadWithoutSourceEvidenceRefuses(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "src", "abcd")
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/src", "tester"); err != nil {
		t.Fatal(err)
	}
	// Simulate the pre-migration shape directly: strip the evidence.
	if _, err := fx.db.ExecContext(ctx, `UPDATE file_transfers SET source_identity = '' WHERE id = 'd1'`); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := fx.engine.StreamDownload(ctx, "d1", 0, &buf)
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("evidence-free live row must refuse, got %v", err)
	}
	if buf.Len() != 0 {
		t.Fatal("unverifiable bytes must never stream")
	}
}

// TestPreMigrationDownloadRetryRefuses — the migration verdict's
// enforcement at the control plane: retry carries the cursor forward,
// and a row without version evidence can never resume coherently, so
// the retry itself refuses with direction toward the honest path.
func TestPreMigrationDownloadRetryRefuses(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	seedFile(t, fx.root, "src", "abcd")
	if _, err := fx.engine.CreateDownload(ctx, "d1", "local", "/proj/src", "tester"); err != nil {
		t.Fatal(err)
	}
	// pre-migration shape: no evidence, terminal error (the migration's
	// own verdict shape)
	if _, err := fx.db.ExecContext(ctx, `UPDATE file_transfers SET source_identity = '', state = 'error' WHERE id = 'd1'`); err != nil {
		t.Fatal(err)
	}
	err := fx.engine.Retry(ctx, "d1")
	if !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("evidence-free download retry = %v, want conflict refusal", err)
	}
	row, _ := fx.q.GetFileTransfer(ctx, "d1")
	if row.State != "error" {
		t.Fatalf("row must stay terminal, got %q", row.State)
	}
}
