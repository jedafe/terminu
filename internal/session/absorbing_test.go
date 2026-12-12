package session

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
)

// The absorbing-terminal invariant: once a row is terminal, a detected
// (in-flight scan) write is refused — no state overwrite, no phantom
// log entry. Deterministic proof of the mechanism the resurrection
// race exploited; the race itself is timing-dependent by nature.
func TestTerminalStatesAbsorbDetectedWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer d.Close()
	q := gen.New(d)
	m := NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 4,
	}, q, NewEventBus())
	defer m.CloseAll()

	rec, err := m.Spawn(ctx, domain.SpawnRequest{
		Target: "local", Shell: "/bin/sh",
		Argv: []string{"sh", "-c", "exit 0"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	// Wait for real process exit — the row becomes terminal (done).
	deadline := int64(0)
	for deadline < 200 {
		row, err := q.GetSession(ctx, rec.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if domain.SessionState(row.State) == domain.StateDone {
			break
		}
		deadline++
		if deadline == 200 {
			t.Fatalf("session never terminal: %s", row.State)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// A detected write now must absorb: state untouched, nothing logged.
	if m.setStateDetected(ctx, rec.ID, domain.StateWorking, "", "", "phantom scan") {
		t.Fatal("detected write landed on a terminal row — resurrection possible")
	}
	row, err := q.GetSession(ctx, rec.ID)
	if err != nil {
		t.Fatalf("get after absorb: %v", err)
	}
	if row.State != string(domain.StateDone) {
		t.Fatalf("state = %s — terminal row was overwritten", row.State)
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM session_state_log WHERE session_id = ? AND evidence = 'phantom scan'`,
		rec.ID).Scan(&n); err != nil {
		t.Fatalf("count log: %v", err)
	}
	if n > 0 {
		t.Fatalf("phantom log entries exist: %d", n)
	}
	// And terminal writes themselves remain unconditional — the exit
	// path must never be blocked by its own invariant.
	if err := q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State: string(domain.StateError), ExitCode: sql.NullInt64{Int64: 1, Valid: true}, ID: rec.ID,
	}); err != nil {
		t.Fatalf("terminal write blocked: %v", err)
	}
}
