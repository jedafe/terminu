// Retention carve-out evidence: exactly the aged ok/started rows of the
// probe class are deletable — errors, operator actions, recent probes,
// other probe classes, and the prune evidence rows themselves all
// survive, and every pass leaves its own auditable footprint.
package broker

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

func seedAuditAt(t *testing.T, d *sql.DB, action, result string, age time.Duration) {
	t.Helper()
	// WriteAudit pins `at` to insertion time, so aged rows are inserted
	// raw — the test needs controlled timestamps, not the audit API.
	at := time.Now().UTC().Add(-age).Format(auditTSFormat)
	_, err := d.Exec(
		"INSERT INTO audit_log (actor, action, target, argv, result, at) VALUES (?,?,?,?,?,?)",
		"system", action, "ssh:1", `["ps","-eo","pid,tty,pgid,args"]`, result, at)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func TestProbeRetentionExactlyCarvesOut(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	q := gen.New(d)
	b := New(q)

	day := 24 * time.Hour
	seedAuditAt(t, d, "ssh.ps_scrape", "started", 100*day) // aged started → DELETED
	seedAuditAt(t, d, "ssh.ps_scrape", "ok", 100*day)      // aged ok → DELETED
	// The boundary-straddle invariant: one shared cutoff, and the started
	// row is always the older one — so when a pair DOES straddle the
	// line, the started row prunes and the self-describing outcome
	// survives. The harmful direction — a lone started row reading as a
	// hung probe — is structurally impossible. The margins here are wide
	// of the cutoff so wall-clock drift cannot flip them; real pairs
	// straddle within milliseconds, which is why splitting is a
	// near-never event rather than a per-pair window.
	seedAuditAt(t, d, "ssh.ps_scrape", "started", 90*day+time.Hour) // just-beyond started → DELETED
	seedAuditAt(t, d, "ssh.ps_scrape", "ok", 90*day-time.Hour)      // just-inside outcome → KEPT (benign survivor)
	seedAuditAt(t, d, "ssh.ps_scrape", "ok", 10*day)                // inside window → kept
	seedAuditAt(t, d, "ssh.ps_scrape", "started", 10*day)           // inside window → kept
	seedAuditAt(t, d, "ssh.ps_scrape", "error", 100*day)            // errors are forensic → kept
	seedAuditAt(t, d, "terminal.spawn", "ok", 100*day)              // operator class → kept
	seedAuditAt(t, d, "ssh.connect", "ok", 200*day)                 // other action → kept

	if err := PruneProbeAuditOnce(ctx, q, b, "ssh.ps_scrape", 90); err != nil {
		t.Fatalf("prune: %v", err)
	}

	rows, err := q.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	pruneRows := 0
	for _, r := range rows {
		counts[r.Action+"|"+r.Result]++
		if r.Action == "audit.prune" {
			pruneRows++
			if r.Result != "ok" {
				t.Errorf("prune evidence row result = %q, want ok", r.Result)
			}
			// The count and cutoff travel in argv as structured data.
			if len(r.Argv) < 10 {
				t.Errorf("prune evidence argv missing detail: %q", r.Argv)
			}
		}
	}
	if counts["ssh.ps_scrape|ok"] != 2 {
		t.Errorf("ok scrape rows = %d, want the in-window one plus the straddled boundary survivor — the benign split direction", counts["ssh.ps_scrape|ok"])
	}
	if counts["ssh.ps_scrape|started"] != 1 {
		t.Errorf("started scrape rows = %d, want exactly the in-window one — a lone surviving started row must never appear", counts["ssh.ps_scrape|started"])
	}
	if counts["ssh.ps_scrape|error"] != 1 {
		t.Errorf("error scrape rows = %d, want 1 — errors are never pruned", counts["ssh.ps_scrape|error"])
	}
	if counts["terminal.spawn|ok"] != 1 || counts["ssh.connect|ok"] != 1 {
		t.Errorf("non-probe actions pruned — counts %v", counts)
	}
	if pruneRows != 1 {
		t.Fatalf("prune evidence rows = %d, want 1 — every pass must audit itself", pruneRows)
	}

	// Second pass: the evidence rows from pass one must survive —
	// audit.prune is not in the pruned class, ever.
	if err := PruneProbeAuditOnce(ctx, q, b, "ssh.ps_scrape", 90); err != nil {
		t.Fatalf("second prune: %v", err)
	}
	rows, _ = q.ListAudit(ctx, 100)
	pruneRows = 0
	for _, r := range rows {
		if r.Action == "audit.prune" {
			pruneRows++
		}
	}
	if pruneRows != 2 {
		t.Fatalf("prune evidence rows = %d after two passes, want 2 — evidence never self-deletes", pruneRows)
	}
}
