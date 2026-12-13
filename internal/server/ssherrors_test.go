// Ref: .teos/conventions/api-response-format.md — actionable SSH
// auth/configuration failure is catalogued, never opaque internal error.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/secrets"
)

// Local authentication setup failure is deployment truth, not an internal
// crash and not remote sshd credential rejection. The shared transport
// mapper must surface the catalogued actionable class.
func TestWriteConnErrAuthUnavailable(t *testing.T) {
	rec := httptest.NewRecorder()
	err := fmt.Errorf("%w: agent auth needs SSH_AUTH_SOCK — absent in most container placements", conn.ErrAuthUnavailable)
	if !writeConnErr(rec, err) {
		t.Fatal("writeConnErr did not classify ErrAuthUnavailable")
	}
	if rec.Code != 409 {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	var env map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("response json: %v", err)
	}
	errObj := env["error"].(map[string]any)
	if errObj["code"] != "ssh_auth_unavailable" {
		t.Fatalf("code = %v, want ssh_auth_unavailable", errObj)
	}
	msg, _ := errObj["message"].(string)
	if msg == "" || msg == "internal error" {
		t.Fatalf("opaque auth-unavailable message %q", msg)
	}
}

// Saving key/password material without TU_SECRETS_KEY is the same class
// of operator-actionable configuration failure at the profile write path.
func TestWriteSSHOpErrMissingSecretsKey(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Server{}).writeSSHOpErr(rec, fmt.Errorf("wrap: %w", secrets.ErrNoKey))
	if rec.Code != 409 {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	var env map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("response json: %v", err)
	}
	if env["error"].(map[string]any)["code"] != "ssh_auth_unavailable" {
		t.Fatalf("code = %v, want ssh_auth_unavailable", env)
	}
	if msg := env["error"].(map[string]any)["message"]; msg == "" || msg == "internal error" {
		t.Fatalf("missing secrets key surfaced opaque message %v", msg)
	}
}

// storeSSHSecret must propagate the store's sentinel rather than hiding it
// behind a write-path internal error; writeSSHOpErr then carries the
// catalogued ssh_auth_unavailable shape proven above.
func TestStoreSSHSecretMissingKeyPropagatesErrNoKey(t *testing.T) {
	dir := t.TempDir()
	store, err := secrets.Open(filepath.Join(dir, "secrets.json"), "")
	if err != nil {
		t.Fatalf("open disabled secrets store: %v", err)
	}
	mgr := conn.NewManager(store, conn.NewTrustStore(filepath.Join(dir, "known_hosts")), conn.Config{}, nil)
	srv := &Server{sshConn: mgr}
	password := "correct-pw"
	if _, err := srv.storeSSHSecret(sshProfileIn{Password: &password}); !errors.Is(err, secrets.ErrNoKey) {
		t.Fatalf("store password without TU_SECRETS_KEY = %v, want ErrNoKey", err)
	}
}

// TestSSHAgentUnavailableRoutesThroughSpawnAndConnect reproduces the
// original container-placement failure end to end: the first/default auth
// kind cannot degrade into a 500 merely because the daemon has no agent
// socket. Connect-test and spawn share the same trust/error gate.
func TestSSHAgentUnavailableRoutesThroughSpawnAndConnect(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	rig := newSSHRig(t)
	host, port := rig.sshd.Addr()
	body := fmt.Sprintf(`{"name":"agentless","host":"%s","port":%d,"user":"operator","auth_kind":"agent"}`, host, port)
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create agent profile %d: %v", status, env)
	}
	id := rig.profileID(t, env)

	assertUnavailable := func(path, body, label string) {
		t.Helper()
		status, env := rig.do(t, "POST", path, body)
		if status != 409 {
			t.Fatalf("%s status %d, want 409: %v", label, status, env)
		}
		errObj := env["error"].(map[string]any)
		if errObj["code"] != "ssh_auth_unavailable" {
			t.Fatalf("%s code = %v, want ssh_auth_unavailable", label, errObj)
		}
		msg, _ := errObj["message"].(string)
		if msg == "" || msg == "internal error" {
			t.Fatalf("%s opaque message %q", label, msg)
		}
	}
	assertUnavailable(fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "", "connect")
	assertUnavailable("/api/sessions", fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh"}`, id), "spawn")
}
