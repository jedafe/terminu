package db_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/07-file-manager.md — generated-query lifecycle:
// the sqlc surface is the only path the engine will use, so the state
// machine it encodes is what must be proven here.

func openQ(t *testing.T) (*sql.DB, *gen.Queries) {
	t.Helper()
	d, err := db.Open(context.Background(), t.TempDir()+"/test.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d, gen.New(d)
}

func TestFileTransferLifecycleThroughGeneratedQueries(t *testing.T) {
	ctx := context.Background()
	_, q := openQ(t)

	tr, err := q.CreateFileTransfer(ctx, gen.CreateFileTransferParams{
		ID: "t1", Instance: "local", Direction: "upload", Path: "/var/x",
		TotalBytes: sql.NullInt64{Int64: 10000, Valid: true},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if tr.State != "queued" || tr.Generation != 1 || tr.CompletedBytes != 0 {
		t.Fatalf("birth state wrong: %+v", tr)
	}

	// Activate wrong generation must affect zero rows.
	n, err := q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: "t1", Generation: 99})
	if err != nil || n != 0 {
		t.Fatalf("stale-generation activation must no-op honestly: n=%d err=%v", n, err)
	}
	if n, err = q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: "t1", Generation: 1}); err != nil || n != 1 {
		t.Fatalf("activation: n=%d err=%v", n, err)
	}
	// Double activation no-ops — already active, not queued.
	if n, err = q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: "t1", Generation: 1}); err != nil || n != 0 {
		t.Fatalf("re-activation must conflict: n=%d err=%v", n, err)
	}

	if err := q.UpdateFileTransferProgress(ctx, gen.UpdateFileTransferProgressParams{
		CompletedBytes: 4096, TotalBytes: sql.NullInt64{Int64: 10000, Valid: true}, ID: "t1", Generation: 1,
	}); err != nil {
		t.Fatalf("progress: %v", err)
	}
	// Fail the transfer.
	if n, err := q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
		State: "error", Error: "conn reset", CompletedBytes: 4096,
		TotalBytes: sql.NullInt64{Int64: 10000, Valid: true}, ID: "t1", Generation: 1,
	}); err != nil || n != 1 {
		t.Fatalf("finish: n=%d err=%v", n, err)
	}

	// Retry: new generation, cursor carried, error cleared.
	if n, err := q.RetryFileTransfer(ctx, "t1"); err != nil || n != 1 {
		t.Fatalf("retry: n=%d err=%v", n, err)
	}
	got, err := q.GetFileTransfer(ctx, "t1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.State != "queued" || got.Generation != 2 || got.CompletedBytes != 4096 || got.Error != "" {
		t.Fatalf("retry semantics broken: %+v", got)
	}
	// Retry on a live row affects nothing.
	if n, err := q.RetryFileTransfer(ctx, "t1"); err != nil || n != 0 {
		t.Fatalf("retry on live row must no-op: n=%d err=%v", n, err)
	}

	// Cancel the new generation; a stale-generation cancel must not land.
	if _, err := q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: "t1", Generation: 2}); err != nil {
		t.Fatalf("reactivate: %v", err)
	}
	if n, err := q.CancelFileTransfer(ctx, gen.CancelFileTransferParams{ID: "t1", Generation: 1}); err != nil || n != 0 {
		t.Fatalf("stale cancel must not land: n=%d err=%v", n, err)
	}
	if n, err := q.CancelFileTransfer(ctx, gen.CancelFileTransferParams{ID: "t1", Generation: 2}); err != nil || n != 1 {
		t.Fatalf("cancel: n=%d err=%v", n, err)
	}

	// Live-read recovery shape: everything terminal disappears.
	live, err := q.ListLiveFileTransfers(ctx)
	if err != nil || len(live) != 0 {
		t.Fatalf("live list after terminal: len=%d err=%v", len(live), err)
	}
}

func TestFileBookmarkQueriesRoundTrip(t *testing.T) {
	ctx := context.Background()
	_, q := openQ(t)
	if _, err := q.CreateFileBookmark(ctx, gen.CreateFileBookmarkParams{
		ID: "b1", Instance: "local", Path: "/etc", Label: "config", Position: 1,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	list, err := q.ListFileBookmarksByInstance(ctx, "local")
	if err != nil || len(list) != 1 || list[0].Label != "config" {
		t.Fatalf("list: %+v err=%v", list, err)
	}
	if n, err := q.DeleteFileBookmark(ctx, "b1"); err != nil || n != 1 {
		t.Fatalf("delete: n=%d err=%v", n, err)
	}
	// Honest absence: deleting a missing bookmark reports zero rows.
	if n, err := q.DeleteFileBookmark(ctx, "b1"); err != nil || n != 0 {
		t.Fatalf("honest absence broken: n=%d err=%v", n, err)
	}
}
