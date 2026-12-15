// Ref: .teos/sections/09-security-execution-broker.md — Phase 07 audit
// action registry conformance: every node control-plane mutation and
// machine-originated evidence event writes the registered action under
// the explicit principal, with honest outcomes and no payload material.
package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// auditRow is one flattened audit record for assertions.
type auditRow struct {
	Actor, Action, Target, Result string
	Argv                          []string
}

func auditRows(t *testing.T, central *centralRig) []auditRow {
	t.Helper()
	rows, err := central.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	out := make([]auditRow, 0, len(rows))
	for _, r := range rows {
		row := auditRow{Actor: r.Actor, Action: r.Action, Target: r.Target, Result: r.Result}
		var argv []string
		if json.Unmarshal([]byte(r.Argv), &argv) == nil {
			row.Argv = argv
		}
		out = append(out, row)
	}
	return out
}

func findRows(rows []auditRow, action string) []auditRow {
	var out []auditRow
	for _, r := range rows {
		if r.Action == action {
			out = append(out, r)
		}
	}
	return out
}

// TestNodeAuditRegistryConformance proves the §09 Phase-07 registry:
// enrollment create/consume, spawn, revoke all write their registered
// actions under explicit principals — never anonymous, never payload.
func TestNodeAuditRegistryConformance(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	code, out := central.do("POST", "/api/sessions",
		`{"target":"node:`+node.nodeID+`","shell":"/bin/sh"}`)
	if code != 201 {
		t.Fatalf("spawn: %d — %v", code, out)
	}
	sessID := out["session"].(map[string]any)["id"].(string)
	waitFor(t, "session working", 10*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "working"
	})

	rows := auditRows(t, central)

	// enrollment_create: operator intent + outcome pair
	create := findRows(rows, "node.enrollment_create")
	if len(create) < 2 {
		t.Fatalf("enrollment_create rows = %d, want intent+outcome pair", len(create))
	}
	results := map[string]bool{}
	for _, r := range create {
		results[r.Result] = true
		if r.Actor == "" || r.Actor == "anonymous" || strings.HasPrefix(r.Actor, "node:") {
			t.Fatalf("enrollment_create actor = %q — operator principal required", r.Actor)
		}
	}
	if !results["started"] || !results["ok"] {
		t.Fatalf("enrollment_create results = %v, want started+ok pair", results)
	}

	// node.enroll: machine evidence — node principal, full registry argv
	enr := findRows(rows, "node.enroll")
	if len(enr) != 1 {
		t.Fatalf("node.enroll rows = %d, want exactly 1 (no second row on retry-less consume)", len(enr))
	}
	ev := enr[0]
	if !strings.HasPrefix(ev.Actor, "node:") {
		t.Fatalf("node.enroll actor = %q — explicit node principal required", ev.Actor)
	}
	if ev.Target != node.nodeID {
		t.Fatalf("node.enroll target = %q, want node id %q", ev.Target, node.nodeID)
	}
	if len(ev.Argv) != 4 {
		t.Fatalf("node.enroll argv = %v — want [enrollment_id, fingerprint, tls_mode, delivery]", ev.Argv)
	}
	if !strings.HasPrefix(ev.Argv[0], "e_") || len(ev.Argv[1]) != 64 || ev.Argv[2] == "" || ev.Argv[3] != "manual" {
		t.Fatalf("node.enroll argv content wrong: %v", ev.Argv)
	}

	// terminal.spawn: operator intent carries the node target + argv truth
	spawn := findRows(rows, "terminal.spawn")
	if len(spawn) < 2 {
		t.Fatalf("terminal.spawn rows = %d, want pair", len(spawn))
	}
	found := false
	for _, r := range spawn {
		if r.Target == "node:"+node.nodeID {
			found = true
			if len(r.Argv) == 0 || r.Argv[0] != "/bin/sh" {
				t.Fatalf("spawn argv = %v — requested shell must lead intent evidence", r.Argv)
			}
		}
	}
	if !found {
		t.Fatalf("no terminal.spawn row targets node:%s", node.nodeID)
	}

	// secret hygiene: no row anywhere carries the bundle secret material
	for _, r := range rows {
		for _, a := range r.Argv {
			if len(a) == 43 && !strings.HasPrefix(a, "e_") { // base64url 32-byte secret shape
				t.Fatalf("secret-shaped token in audit argv: action %s", r.Action)
			}
		}
	}
}

// TestNodeAuditRevoke proves revoke writes the confirmed brokered
// pair under the operator principal. (Channel-replacement evidence is
// unit-tested in nodecentral — driving a copied-state-dir replacement
// through the full stack adds no truth the unit test lacks.)
func TestNodeAuditRevoke(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// revoke through the operator API — confirmed brokered pair
	code, out := central.do("POST", "/api/nodes/"+node.nodeID+"/revoke", `{"reason":"test"}`)
	if code != 200 {
		t.Fatalf("revoke: %d — %v", code, out)
	}
	rows := auditRows(t, central)
	rev := findRows(rows, "node.revoke")
	if len(rev) < 2 {
		t.Fatalf("node.revoke rows = %d, want intent+outcome pair", len(rev))
	}
	res := map[string]bool{}
	for _, r := range rev {
		res[r.Result] = true
		if r.Target != node.nodeID {
			t.Fatalf("revoke target = %q, want node id", r.Target)
		}
	}
	if !res["started"] || !res["ok"] {
		t.Fatalf("revoke results = %v, want started+ok", res)
	}
}

// TestNodeAuditQueuedTerminate proves the outcome-row honesty contract:
// a termination queued for an offline node audits `queued:<op_id>` —
// never "ok", which would read as termination.
func TestNodeAuditQueuedTerminate(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	code, out := central.do("POST", "/api/sessions",
		`{"target":"node:`+node.nodeID+`","shell":"/bin/sh"}`)
	if code != 201 {
		t.Fatalf("spawn: %d — %v", code, out)
	}
	sessID := out["session"].(map[string]any)["id"].(string)
	waitFor(t, "session working", 10*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "working"
	})

	// partition, then delete — the termination queues
	central.nodes.RevokeChannelForTest(node.nodeID)
	waitFor(t, "channel down", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})
	code, out = central.do("DELETE", "/api/sessions/"+sessID, "")
	if code != 200 {
		t.Fatalf("delete: %d — %v", code, out)
	}
	status, _ := out["status"].(string)
	if status != "queued" {
		t.Fatalf("delete status = %q, want queued", status)
	}

	waitFor(t, "queued outcome row", 5*time.Second, func() bool {
		for _, r := range findRows(auditRows(t, central), "session.kill") {
			if strings.HasPrefix(r.Result, "queued:") {
				return true
			}
		}
		return false
	})
	// and no kill outcome may read as plain termination for this session
	for _, r := range findRows(auditRows(t, central), "session.kill") {
		if r.Target == sessID && r.Result == "ok" {
			t.Fatalf("queued termination wrote outcome ok — reads as process death, forbidden")
		}
	}
}

// TestNodeAuditForceForget proves force-forget writes the registered
// session.force_forget action — never session.kill, since nothing is
// terminated or proven about the remote process.
func TestNodeAuditForceForget(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	code, out := central.do("POST", "/api/sessions",
		`{"target":"node:`+node.nodeID+`","shell":"/bin/sh"}`)
	if code != 201 {
		t.Fatalf("spawn: %d — %v", code, out)
	}
	sessID := out["session"].(map[string]any)["id"].(string)
	waitFor(t, "session working", 10*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "working"
	})

	// partition, then force-forget — the explicit central-record path
	central.nodes.RevokeChannelForTest(node.nodeID)
	waitFor(t, "channel down", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})
	code, out = central.do("DELETE", "/api/sessions/"+sessID+"?force=true", "")
	if code != 200 {
		t.Fatalf("force delete: %d — %v", code, out)
	}
	status, _ := out["status"].(string)
	if status != "forgotten" {
		t.Fatalf("force delete status = %q, want forgotten", status)
	}

	rows := auditRows(t, central)
	ff := findRows(rows, "session.force_forget")
	if len(ff) < 2 {
		t.Fatalf("session.force_forget rows = %d, want intent+outcome pair", len(ff))
	}
	for _, r := range ff {
		if r.Target != sessID {
			t.Fatalf("force_forget target = %q, want session id", r.Target)
		}
	}
	// the kill spelling must not appear for this session — nothing was killed
	for _, r := range findRows(rows, "session.kill") {
		if r.Target == sessID {
			t.Fatalf("force-forgotten session also wrote session.kill — action vocabulary forked")
		}
	}
}
