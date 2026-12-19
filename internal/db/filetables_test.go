package db

import (
	"context"
	"testing"
)

// Ref: .teos/sections/07-file-manager.md — migration shape + the
// integrity invariants the file tables exist to enforce.

func TestMigrationAppliesFileTables(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(context.Background(), dir+"/test.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	for _, tbl := range []string{"file_bookmarks", "file_transfers"} {
		var n int
		if err := d.QueryRow(`SELECT COUNT(1) FROM sqlite_master WHERE name=?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("missing table %s: %v count %d", tbl, err, n)
		}
	}
}

func TestFileTransferLiveTargetUniqueness(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(context.Background(), dir+"/test.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	ins := `INSERT INTO file_transfers (id, instance, direction, path) VALUES (?, 'local', 'upload', '/tmp/x')`
	if _, err := d.Exec(ins, "t1"); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	// A second live transfer against the same target must be impossible.
	if _, err := d.Exec(ins, "t2"); err == nil {
		t.Fatal("duplicate live target accepted — corruption guard missing")
	}
	// A terminal row frees the target: finishing t1 lets t2 queue.
	if _, err := d.Exec(`UPDATE file_transfers SET state='done' WHERE id='t1'`); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if _, err := d.Exec(ins, "t2"); err != nil {
		t.Fatalf("target reuse after terminal state must be legal: %v", err)
	}
}

func TestFileTransferRetryIsNewGenerationNotRegression(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(context.Background(), dir+"/test.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO file_transfers (id, instance, direction, path, completed_bytes)
		VALUES ('t1', 'local', 'download', '/a', 4096)`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// queued is not retryable — retry requires a terminal error/cancelled.
	n, err := d.Exec(`UPDATE file_transfers SET state='queued', generation=generation+1
		WHERE id='t1' AND state IN ('error','cancelled')`)
	if err != nil {
		t.Fatalf("retry exec: %v", err)
	}
	if rows, _ := n.RowsAffected(); rows != 0 {
		t.Fatal("retry on live row must affect zero rows")
	}
	// Error the row, then retry: generation increments, cursor carries.
	if _, err := d.Exec(`UPDATE file_transfers SET state='error', error='conn reset' WHERE id='t1'`); err != nil {
		t.Fatalf("error: %v", err)
	}
	if _, err := d.Exec(`UPDATE file_transfers SET state='queued', generation=generation+1, error=''
		WHERE id='t1' AND state IN ('error','cancelled')`); err != nil {
		t.Fatalf("retry: %v", err)
	}
	var gen, done int64
	var state, errtext string
	if err := d.QueryRow(`SELECT generation, completed_bytes, state, error FROM file_transfers WHERE id='t1'`).
		Scan(&gen, &done, &state, &errtext); err != nil {
		t.Fatalf("read: %v", err)
	}
	if gen != 2 || state != "queued" || done != 4096 || errtext != "" {
		t.Fatalf("retry semantics broken: gen=%d state=%s done=%d err=%q", gen, state, done, errtext)
	}
	// Bookmark dedupe: same instance+path cannot duplicate.
	if _, err := d.Exec(`INSERT INTO file_bookmarks (id, instance, path) VALUES ('b1','local','/etc')`); err != nil {
		t.Fatalf("bookmark: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO file_bookmarks (id, instance, path) VALUES ('b2','local','/etc')`); err == nil {
		t.Fatal("duplicate bookmark accepted")
	}
}
