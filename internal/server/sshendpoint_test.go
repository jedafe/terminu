// Ref: .teos/sections/08-infrastructure-view.md — endpoint mutation is
// transport invalidation, unlike credential rotation.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/conn/conntest"
)

// TestSSHEndpointMutationDropsTransportAndReGates is the regression proof
// for the highest-risk profile-edit failure: after host/port mutation the
// old multiplexed pipe must never satisfy operations against the edited
// profile, and the new endpoint must pass through its own trust decision.
// Metadata mutation is the contrasting case — it does not impugn transport
// identity and must not kill live channels.
func TestSSHEndpointMutationDropsTransportAndReGates(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	status, env := rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("initial connect %d: %v", status, env)
	}

	other := conntest.NewServer(t)
	other.Start(t)
	t.Cleanup(other.Close)
	other.SetPassword("correct-pw")
	otherHost, otherPort := other.Addr()
	otherHostPort := conn.NormalizeHostPort(otherHost, otherPort)

	patch := fmt.Sprintf(`{"host":%s,"port":%d}`, jsonString(otherHost), otherPort)
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id), patch)
	if status != 200 {
		t.Fatalf("endpoint patch %d: %v", status, env)
	}
	data := env["data"].(map[string]any)
	if data["conn_state"] != "disconnected" {
		t.Fatalf("endpoint mutation response conn_state = %v, want disconnected — stale transport survived or state lied", data)
	}

	// The sharpest proof: the edited endpoint is untrusted, so connect must
	// stop at the new host's gate. Had the old pipe been reused this would
	// have been a silent 200 against the original server.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("connect after endpoint mutation = %d, want new endpoint trust gate 409: %v", status, env)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "host_key_unknown" {
		t.Fatalf("post-mutation code = %v, want host_key_unknown", errObj)
	}
	detail := errObj["detail"].(map[string]any)
	if detail["host_port"] != otherHostPort {
		t.Fatalf("trust detail endpoint = %v, want %v", detail["host_port"], otherHostPort)
	}

	// Trust and connect the endpoint the profile now actually names.
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), sshTrustBodyFromDetail(detail))
	if status != 200 {
		t.Fatalf("trust mutated endpoint %d: %v", status, env)
	}
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("connect mutated endpoint after trust %d: %v", status, env)
	}

	// Metadata-only mutation must not invalidate the transport: endpoint
	// identity did not move, and dropping live channels would be needless
	// operational damage.
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id), `{"shell":"/bin/bash"}`)
	if status != 200 {
		t.Fatalf("metadata patch %d: %v", status, env)
	}
	if env["data"].(map[string]any)["conn_state"] != "connected" {
		t.Fatalf("metadata mutation conn_state = %v, want connected — metadata must not drop transport identity", env["data"])
	}

	// Credential rotation is the deliberate contrast: the authenticated pipe
	// is still to the same endpoint, so it survives and rotation governs the
	// next dial only (the conntest password intentionally remains the old one
	// here — live-channel continuity is exactly what is being pinned).
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id), `{"password":"rotated-pw"}`)
	if status != 200 {
		t.Fatalf("rotation patch %d: %v", status, env)
	}
	if env["data"].(map[string]any)["conn_state"] != "connected" {
		t.Fatalf("credential rotation conn_state = %v, want connected — rotation must not kill live channels", env["data"])
	}

	rows, err := rig.q.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	seenMutation, seenUnchanged, sawEndpoint := false, false, false
	wantEndpoint := fmt.Sprintf("operator@%s:%d", otherHost, otherPort)
	for _, row := range rows {
		if row.Action != "ssh.profile.update" {
			continue
		}
		if strings.Contains(row.Argv, "endpoint-mutation") {
			seenMutation = true
			sawEndpoint = sawEndpoint || strings.Contains(row.Argv, wantEndpoint)
		}
		if strings.Contains(row.Argv, "endpoint-unchanged") {
			seenUnchanged = true
		}
	}
	if !seenMutation || !seenUnchanged {
		t.Fatalf("endpoint audit tokens incomplete: mutation=%v unchanged=%v", seenMutation, seenUnchanged)
	}
	if !sawEndpoint {
		t.Fatalf("endpoint mutation audit did not record the new user@host:port %q", wantEndpoint)
	}
}

// TestSSHEndpointMutationDuringDialCannotExecuteOldMachine closes the
// narrower race the conn-layer proof cannot close by itself: the spawn
// reads the profile, starts a dial, and only then the operator commits an
// endpoint mutation. The post-connect row re-read must stop the operation
// before OpenExec — a successful handshake to the old machine is overlap,
// but remote execution across the committed mutation boundary is not.
func TestSSHEndpointMutationDuringDialCannotExecuteOldMachine(t *testing.T) {
	rig := newSSHRig(t)
	rig.sshd.SetPassword("correct-pw")
	backendHost, backendPort := rig.sshd.Addr()
	proxy := startPausingTCPProxy(t, fmt.Sprintf("%s:%d", backendHost, backendPort))
	proxyHost, proxyPort := proxy.addr()

	body := fmt.Sprintf(`{"name":"race-target","host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"correct-pw"}`, proxyHost, proxyPort)
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create race profile %d: %v", status, env)
	}
	id := rig.profileID(t, env)
	if err := rig.connMgr.TrustStore().Trust(conn.NormalizeHostPort(proxyHost, proxyPort), rig.sshd.HostKey(), false); err != nil {
		t.Fatalf("seed proxy trust: %v", err)
	}

	type spawnResult struct {
		status int
		env    map[string]any
		err    error
	}
	spawnCh := make(chan spawnResult, 1)
	go func() {
		req, err := http.NewRequest("POST", rig.srv.URL+"/api/sessions",
			strings.NewReader(fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh"}`, id)))
		if err == nil {
			req.Header.Set("Cookie", rig.cookie)
			req.Header.Set("Content-Type", "application/json")
			var res *http.Response
			res, err = http.DefaultClient.Do(req)
			if err == nil {
				defer res.Body.Close()
				var env map[string]any
				_ = json.NewDecoder(res.Body).Decode(&env)
				spawnCh <- spawnResult{status: res.StatusCode, env: env}
				return
			}
		}
		spawnCh <- spawnResult{err: err}
	}()
	awaitTCPProxyAccept(t, proxy, "spawn-endpoint-race")

	other := conntest.NewServer(t)
	other.Start(t)
	t.Cleanup(other.Close)
	otherHost, otherPort := other.Addr()
	patch := fmt.Sprintf(`{"host":%s,"port":%d}`, jsonString(otherHost), otherPort)
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id), patch)
	if status != 200 {
		t.Fatalf("endpoint mutation during dial %d: %v", status, env)
	}
	proxy.open()

	var got spawnResult
	select {
	case got = <-spawnCh:
	case <-time.After(4 * time.Second):
		t.Fatal("raced spawn never returned")
	}
	if got.err != nil {
		t.Fatalf("raced spawn request: %v", got.err)
	}
	if got.status != 400 {
		t.Fatalf("raced spawn status = %d, want endpoint-changed 400: %v", got.status, got.env)
	}
	errObj, _ := got.env["error"].(map[string]any)
	if errObj["code"] != "bad_request" {
		t.Fatalf("raced spawn error code = %v, want bad_request: %v", errObj["code"], got.env)
	}
	if execs := rig.sshd.ExecCmds(); len(execs) != 0 {
		t.Fatalf("old endpoint received exec across mutation boundary: %q", execs)
	}
}

// TestSSHTrustRevocationDoesNotDropOtherPort pins the revocation boundary:
// host-key trust is endpoint-scoped, so revoking host:portA must not drop a
// live transport to host:portB merely because the hostname matches.
func TestSSHTrustRevocationDoesNotDropOtherPort(t *testing.T) {
	rig := newSSHRig(t)
	other := conntest.NewServer(t)
	other.Start(t)
	t.Cleanup(other.Close)
	rig.sshd.SetPassword("pw")
	other.SetPassword("pw")

	createAndTrust := func(name string, srv *conntest.Server) int64 {
		t.Helper()
		host, port := srv.Addr()
		body := fmt.Sprintf(`{"name":%s,"host":"%s","port":%d,"user":"operator","auth_kind":"password","password":"pw"}`,
			jsonString(name), host, port)
		status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
		if status != 201 {
			t.Fatalf("create %s %d: %v", name, status, env)
		}
		id := rig.profileID(t, env)
		status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
		if status != 409 {
			t.Fatalf("%s first connect %d, want trust gate 409: %v", name, status, env)
		}
		detail := env["error"].(map[string]any)["detail"].(map[string]any)
		status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), sshTrustBodyFromDetail(detail))
		if status != 200 {
			t.Fatalf("%s trust %d: %v", name, status, env)
		}
		status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
		if status != 200 {
			t.Fatalf("%s connect %d: %v", name, status, env)
		}
		return id
	}

	first := createAndTrust("revoke-me", rig.sshd)
	second := createAndTrust("same-host-other-port", other)
	host, port := rig.sshd.Addr()
	hostPort := conn.NormalizeHostPort(host, port)
	status, env := rig.do(t, "DELETE", "/api/ssh/trust/"+hostPort, "")
	if status != 200 {
		t.Fatalf("revoke %d: %v", status, env)
	}
	dropped := env["data"].(map[string]any)["transports_dropped"].([]any)
	if len(dropped) != 1 || dropped[0] != "revoke-me" {
		t.Fatalf("transports_dropped = %v, want only revoke-me", dropped)
	}
	state, reason := rig.connMgr.State(fmt.Sprint(first))
	if state != conn.StateDisconnected {
		t.Fatalf("revoked transport state = %s/%s, want disconnected", state, reason)
	}
	state, reason = rig.connMgr.State(fmt.Sprint(second))
	if state != conn.StateConnected {
		t.Fatalf("other-port transport state = %s/%s after revocation — exact host_port boundary failed", state, reason)
	}
}

// TestSSHEndpointMutationDropsTransportDespiteAuditOutcomeFailure pins the
// ordering rule for the hardest partial-failure case: once the endpoint row
// commits, transport invalidation is not conditional on the later audit
// outcome write succeeding. The audit failure remains loud to the caller —
// but loudness must never mean the stale machine stays reachable.
func TestSSHEndpointMutationDropsTransportDespiteAuditOutcomeFailure(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	status, env := rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("initial connect %d: %v", status, env)
	}

	other := conntest.NewServer(t)
	other.Start(t)
	t.Cleanup(other.Close)
	otherHost, otherPort := other.Addr()

	// Force only this operation's successful outcome row to fail. The intent
	// row and the profile mutation both commit; the post-mechanics audit write
	// is the partial failure under test.
	if _, err := rig.db.Exec(`CREATE TRIGGER fail_ssh_update_outcome
		BEFORE INSERT ON audit_log
		WHEN NEW.action = 'ssh.profile.update' AND NEW.result = 'ok'
		BEGIN SELECT RAISE(ABORT, 'forced audit outcome failure'); END`); err != nil {
		t.Fatalf("install audit failure trigger: %v", err)
	}
	patch := fmt.Sprintf(`{"host":%s,"port":%d}`, jsonString(otherHost), otherPort)
	status, env = rig.do(t, "PATCH", fmt.Sprintf("/api/ssh/profiles/%d", id), patch)
	if status != 500 || env["error"].(map[string]any)["code"] != "audit_write_failed" {
		t.Fatalf("patch with forced audit failure = %d %v, want audit_write_failed", status, env)
	}
	state, reason := rig.connMgr.State(fmt.Sprint(id))
	if state != conn.StateDisconnected {
		t.Fatalf("committed endpoint mutation left transport state %s/%s despite audit failure", state, reason)
	}
	row, err := rig.q.GetSSHProfile(context.Background(), id)
	if err != nil {
		t.Fatalf("read mutated profile: %v", err)
	}
	if row.Host != otherHost || int(row.Port) != otherPort {
		t.Fatalf("mutation itself did not commit under forced audit failure: %s:%d", row.Host, row.Port)
	}
}

// TestSSHProfileDeletionDropsTransportDespiteAuditOutcomeFailure applies the
// same committed-mutation ordering rule to deletion: a secret-cleanup or
// audit-outcome failure may make the response loud, but it cannot leave a
// live pipe authenticated as a profile row that no longer exists.
func TestSSHProfileDeletionDropsTransportDespiteAuditOutcomeFailure(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	status, env := rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Fatalf("initial connect %d: %v", status, env)
	}
	if _, err := rig.db.Exec(`CREATE TRIGGER fail_ssh_delete_outcome
		BEFORE INSERT ON audit_log
		WHEN NEW.action = 'ssh.profile.delete' AND NEW.result = 'ok'
		BEGIN SELECT RAISE(ABORT, 'forced audit outcome failure'); END`); err != nil {
		t.Fatalf("install audit failure trigger: %v", err)
	}
	status, env = rig.do(t, "DELETE", fmt.Sprintf("/api/ssh/profiles/%d", id), "")
	if status != 500 || env["error"].(map[string]any)["code"] != "audit_write_failed" {
		t.Fatalf("delete with forced audit failure = %d %v, want audit_write_failed", status, env)
	}
	state, reason := rig.connMgr.State(fmt.Sprint(id))
	if state != conn.StateDisconnected {
		t.Fatalf("committed profile deletion left transport state %s/%s despite audit failure", state, reason)
	}
	_, err := rig.q.GetSSHProfile(context.Background(), id)
	if err != sql.ErrNoRows {
		t.Fatalf("profile row after forced audit failure err = %v, want sql.ErrNoRows", err)
	}
}
