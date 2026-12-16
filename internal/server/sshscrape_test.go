// Ref: .teos/sections/08-infrastructure-view.md — remote detection.
// 6.06 evidence: the bounded ps scrape end-to-end — real probes on the
// wire, real host process tables, audit rows, lifecycle discipline, and
// the conservative-degradation contract. The conntest sshd allocates
// real kernel ptys, so correlation evidence is the actual kernel truth.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// psProbes counts scrape probes the wire actually carried.
func psProbes(rig *sshTestRig) int {
	n := 0
	for _, cmd := range rig.sshd.ExecCmds() {
		if strings.HasPrefix(cmd, "ps -eo") || strings.HasPrefix(cmd, "'ps'") || strings.Contains(cmd, "pid=,pgid=") {
			n++
		}
	}
	return n
}

// uniqueShellPath links the host /bin/sh under a per-test, uniquely
// NAMED path so the iteration's remote argv is unique on the SHARED host
// process table — in exact form AND in basename. Correlation here is
// kernel truth, not a sandbox: shells left lingering by other tests —
// real sshd reaps dead transport connections only after its own timeout,
// so a matrix iteration's interactive shell can outlive it by minutes —
// and parallel packages spawn login shells of their own. Two shells
// matching on basename+tail are correctly unbindable (the conservative-
// correlation contract), so any generic shell identity makes the binding
// assertions environment-dependent rather than evidence: measured live,
// a foreign `/bin/sh -l` root defeats plain unique-path isolation through
// argvMatch's login-shell basename fallback.
func uniqueShellPath(t *testing.T) string {
	t.Helper()
	var randBytes [4]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	link := filepath.Join(t.TempDir(), "sh"+hex.EncodeToString(randBytes[:]))
	if err := os.Symlink("/bin/sh", link); err != nil {
		t.Fatalf("shell link: %v", err)
	}
	return link
}

// The flagship: a live ssh session is scraped on cadence, the remote
// shell binds, and a foreground job change surfaces as the new
// foreground process — remote detection producing the same Info shape
// local tcgetpgrp does, proven against the kernel's own process table.
func TestSSHScrapeEndToEnd(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	shellPath := uniqueShellPath(t)
	status, env := rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":%q,"cols":100,"rows":30}`, id, shellPath))
	if status != 201 {
		t.Fatalf("spawn status %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["id"].(string)

	// Scrape probes hit the wire on cadence — wire truth, not inference.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && psProbes(rig) == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if psProbes(rig) == 0 {
		t.Fatal("no ps probe reached the wire — scrape never ran")
	}

	// The interactive shell binds: foreground resolves to the shell
	// itself, through the manager's public resolution path.
	fgName := func() string {
		info, err := rig.smgr.ForegroundProcess(sessID)
		if err != nil {
			return ""
		}
		return info.Name()
	}
	shellName := filepath.Base(shellPath)
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && fgName() == "" {
		time.Sleep(150 * time.Millisecond)
	}
	if got := fgName(); got != shellName {
		t.Fatalf("foreground = %q, want %q — channel root never bound", got, shellName)
	}

	// Drive a foreground job over the WS byte plane: sleep becomes the
	// terminal's foreground process group, and the NEXT scrape must
	// surface it — remote detection tracking job-control truth.
	c := wsAttach(t, rig, sessID, 0)
	defer c.CloseNow()
	if err := c.Write(context.Background(), websocket.MessageBinary, []byte("sleep 30\n")); err != nil {
		t.Fatalf("input write: %v", err)
	}
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && fgName() != "sleep" {
		time.Sleep(200 * time.Millisecond)
	}
	if got := fgName(); got != "sleep" {
		t.Fatalf("foreground after job start = %q, want sleep — remote fg tracking broken", got)
	}

	// The probe is brokered daemon execution: audit rows exist with the
	// structured argv and the system actor. Table truth, not a route
	// projection — the rows are the audit contract.
	audits, err := rig.q.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatalf("audit read: %v", err)
	}
	scrapeRows := 0
	for _, a := range audits {
		if a.Action != "ssh.ps_scrape" {
			continue
		}
		scrapeRows++
		if a.Actor != "system" {
			t.Errorf("scrape actor = %q, want system — daemon probe identity wrong", a.Actor)
		}
		if !strings.Contains(a.Argv, "ps") || !strings.Contains(a.Argv, "-eo") {
			t.Errorf("scrape audit argv = %q — structured probe argv missing", a.Argv)
		}
	}
	if scrapeRows == 0 {
		t.Fatal("no ssh.ps_scrape audit rows — the probe ran unaudited")
	}
}

// An idle profile is never scraped: no live sessions, no probes — and
// once the last session dies, the cadence stops. The bound is the
// contract's own words, so the test watches the probe count freeze.
func TestSSHScrapeIdleNeverScraped(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)

	// No sessions at all: nothing may probe.
	time.Sleep(2500 * time.Millisecond)
	if n := psProbes(rig); n != 0 {
		t.Fatalf("idle profile scraped %d times — the never-scrape-idle contract is broken", n)
	}

	// Spawn then kill a session: scraping stops with the last death.
	status, env := rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":%q,"cols":100,"rows":30}`, id, uniqueShellPath(t)))
	if status != 201 {
		t.Fatalf("spawn %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && psProbes(rig) == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if psProbes(rig) == 0 {
		t.Fatal("live session never scraped")
	}
	status, _ = rig.do(t, "DELETE", "/api/sessions/"+sessID, "")
	if status != 200 && status != 204 {
		t.Fatalf("kill status %d", status)
	}
	// Wait for the death to settle, then confirm the count freezes.
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_, env := rig.do(t, "GET", "/api/sessions/"+sessID, "")
		st, _ := env["data"].(map[string]any)["state"].(string)
		if st == "ended" || st == "error" || st == "done" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // let any in-flight tick land
	frozen := psProbes(rig)
	time.Sleep(2500 * time.Millisecond) // > one full interval
	if got := psProbes(rig); got != frozen {
		t.Fatalf("scrape continued after last session died: %d → %d probes", frozen, got)
	}
}

// Two identical concurrent shells are unbindable by design — the
// conservative-correlation contract end-to-end: neither guesses, both
// degrade, and detection stays screen-only rather than committing to a
// wrong process.
func TestSSHScrapeAmbiguityDegradesEndToEnd(t *testing.T) {
	rig := newSSHRig(t)
	id := trustedProfile(t, rig)
	spawn := func() string {
		status, env := rig.do(t, "POST", "/api/sessions",
			fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh","cols":100,"rows":30}`, id))
		if status != 201 {
			t.Fatalf("spawn %d: %v", status, env)
		}
		return env["data"].(map[string]any)["id"].(string)
	}
	s1 := spawn()
	s2 := spawn()

	// Let several scrape cycles pass — ambiguity must persist, not
	// flicker into a guessed binding.
	time.Sleep(3500 * time.Millisecond)
	for _, sid := range []string{s1, s2} {
		if info, err := rig.smgr.ForegroundProcess(sid); err == nil {
			t.Errorf("%s bound to %+v despite an identical twin — conservative correlation violated", sid, info)
		}
	}
}
