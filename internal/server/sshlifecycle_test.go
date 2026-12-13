// Ref: .teos/sections/08-infrastructure-view.md, ADR-012 — deliberate
// termination is operator truth, never transport-death evidence.
package server

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func waitSessionTerminal(t *testing.T, rig *sshTestRig, sessionID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, env := rig.do(t, "GET", "/api/sessions/"+sessionID, "")
		data := env["data"].(map[string]any)
		switch data["state"] {
		case "done", "error", "ended":
			return data
		}
		time.Sleep(80 * time.Millisecond)
	}
	t.Fatalf("session %s never reached a terminal state", sessionID)
	return nil
}

// TestSSHOperatorTerminateIsEndedNotTransportLoss is the regression proof
// for the channel-close classification bug: remote Terminate/Kill is the
// close mechanism, but x/crypto reports it as a wait error. The lifecycle
// must use the initiation bit to write operator truth — ended, no honest
// exit code, no transport-loss evidence, no error alert.
func TestSSHOperatorTerminateIsEndedNotTransportLoss(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	status, env := rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh","cols":100,"rows":30}`, id))
	if status != 201 {
		t.Fatalf("spawn %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["id"].(string)

	status, env = rig.do(t, "DELETE", "/api/sessions/"+sessID, "")
	if status != 200 && status != 204 {
		t.Fatalf("terminate %d: %v", status, env)
	}
	data := waitSessionTerminal(t, rig, sessID)
	if data["state"] != "ended" {
		t.Fatalf("operator terminate state = %v, want ended (row %v)", data["state"], data)
	}
	if data["exit_code"] != nil {
		code, ok := data["exit_code"].(float64)
		if !ok || code == 0 {
			t.Fatalf("operator terminate carried implausible exit code %v — only a real remote status may be recorded", data["exit_code"])
		}
	}
	if data["ended_at"] == nil || data["ended_at"] == "" {
		t.Fatalf("operator terminate left ended_at empty: %v", data)
	}
	if ev := waitStateLogEvidence(t, rig, sessID, "terminated by operator"); ev != "terminated by operator" {
		t.Fatalf("state-log evidence = %q, want terminated by operator", ev)
	}
	if strings.Contains(stateLogEvidence(t, rig, sessID), "ssh transport lost") {
		t.Fatal("operator termination contaminated with transport-loss evidence")
	}
	var errorAlerts int
	if err := rig.db.QueryRow(
		"SELECT COUNT(*) FROM alerts WHERE session_id = ? AND transition LIKE '%error'", sessID,
	).Scan(&errorAlerts); err != nil {
		t.Fatalf("alert query: %v", err)
	}
	if errorAlerts != 0 {
		t.Fatalf("operator termination emitted %d error alerts", errorAlerts)
	}
}

// TestLocalOperatorTerminateHasSignalDerivedTruth pins the same lifecycle
// honesty on the local half of the termio seam: a signal is not exit code
// zero, and Go's internal -1 sentinel is not operator-facing truth. When
// the OS says the child died by signal, the recorded status is the
// conventional signal-derived value (128+signal) rather than a negative
// implementation detail.
func TestLocalOperatorTerminateHasSignalDerivedTruth(t *testing.T) {
	rig := newSSHRig(t)
	status, env := rig.do(t, "POST", "/api/sessions", `{"shell":"/bin/sh","cols":80,"rows":24}`)
	if status != 201 {
		t.Fatalf("local spawn %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["id"].(string)
	status, env = rig.do(t, "DELETE", "/api/sessions/"+sessID, "")
	if status != 200 && status != 204 {
		t.Fatalf("local terminate %d: %v", status, env)
	}
	data := waitSessionTerminal(t, rig, sessID)
	if data["state"] != "ended" {
		t.Fatalf("local operator terminate state = %v, want ended", data["state"])
	}
	code, ok := data["exit_code"].(float64)
	if !ok || code < 128 || code > 192 {
		t.Fatalf("local signal termination exit_code = %v, want conventional 128+signal status", data["exit_code"])
	}
	if ev := waitStateLogEvidence(t, rig, sessID, "terminated by operator"); ev != "terminated by operator" {
		t.Fatalf("local state-log evidence = %q, want terminated by operator", ev)
	}
}
