// Ref: .teos/sections/09-security-execution-broker.md — the retention
// carve-out. High-frequency daemon-probe audit rows (the ssh.ps_scrape
// class) are the one retention-managed class: their forensic content is
// byte-identical every time, so deletion loses nothing reconstructible.
// Everything else is untouchable — operator actions, errors, and the
// prune evidence rows themselves. Every pruning writes its own audit
// row with cutoff and count, so the log always shows what retention did.
package broker

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/db/gen"
)

// auditTSFormat matches the audit_log.at column's strftime shape exactly
// ('%Y-%m-%dT%H:%M:%fZ' — ISO-8601 UTC milliseconds), because the
// cutoff comparison is textual and only consistent-width ISO compares
// correctly as a string.
const auditTSFormat = "2006-01-02T15:04:05.000Z"

// PruneProbeAuditOnce applies one retention pass for the named probe
// class and writes the evidence row — including a zero-count pass,
// because the evidence that retention ran is itself the contract. The
// count travels in the audit argv as structured data, never the message.
func PruneProbeAuditOnce(ctx context.Context, q *gen.Queries, b *Broker, action string, retentionDays int) error {
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays).Format(auditTSFormat)
	n, err := q.PruneProbeAudit(ctx, gen.PruneProbeAuditParams{Action: action, At: cutoff})
	if err != nil {
		return fmt.Errorf("prune %s audit rows: %w", action, err)
	}
	return b.Audit(ctx, Op{
		Actor:  auth.SystemPrincipal,
		Action: "audit.prune",
		Target: "audit_log",
		Argv:   []string{action, "before", cutoff, "deleted", strconv.FormatInt(n, 10)},
		Risk:   RiskControlled,
	}, "ok")
}

// StartProbeRetention runs the retention cadence: one pass at startup —
// a long-down daemon should not carry a backlog — then daily. Zero days
// is strict append-only: the janitor never starts, which the boot log
// says honestly. The loop dies with ctx (daemon shutdown).
func StartProbeRetention(ctx context.Context, q *gen.Queries, b *Broker, action string, retentionDays int, logf func(string, ...any)) {
	if retentionDays == 0 {
		logf("audit probe retention disabled — strict append-only")
		return
	}
	go func() {
		if err := PruneProbeAuditOnce(ctx, q, b, action, retentionDays); err != nil {
			logf("audit probe retention pass failed: %v", err)
		}
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := PruneProbeAuditOnce(ctx, q, b, action, retentionDays); err != nil {
					logf("audit probe retention pass failed: %v", err)
				}
			}
		}
	}()
}
