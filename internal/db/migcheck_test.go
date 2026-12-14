package db

import (
	"context"
	"os"
	"testing"
)

func TestMigrationAppliesNodeSchema(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(context.Background(), dir+"/test.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	for _, tbl := range []string{"node_enrollments", "nodes", "node_ops"} {
		var n int
		if err := d.QueryRow(`SELECT COUNT(1) FROM sqlite_master WHERE name=?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("missing table %s: %v count %d", tbl, err, n)
		}
	}
	// projection columns exist on sessions
	if _, err := d.Exec(`INSERT INTO sessions (id, generation_key, input_epoch, input_evicted_through)
		VALUES ('s_test', 'g_x', 1, 2)`); err != nil {
		t.Fatalf("projection insert: %v", err)
	}
	os.RemoveAll(dir)
}
