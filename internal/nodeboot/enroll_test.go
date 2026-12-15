package nodeboot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// seedSSHProfile inserts the profile row the rig's connection resolves
// to — endpoint verification compares against exactly this.
func seedSSHProfile(t *testing.T, o *Orchestrator, rig *sshRig) int64 {
	t.Helper()
	host, port := rig.srv.Addr()
	row, err := o.q.CreateSSHProfile(context.Background(), genCreateProfile(host, port))
	if err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func TestStageEnrollFreshEnrollment(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "")
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_test1", enrollID: "enr_test1", bundle: "bundle-bytes"}
	if err := o.stageEnroll(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("fresh enroll: %v", err)
	}
	// the fake consumed the bundle on stdin — exec evidence is in the
	// server's received command log
	cmds := rig.srv.ExecCmds()
	var sawEnroll bool
	for _, c := range cmds {
		if containsStr(c, "enroll") && containsStr(c, "bundle-stdin") {
			sawEnroll = true
		}
	}
	if !sawEnroll {
		t.Fatalf("enroll invocation missing: %v", cmds)
	}
}

func TestStageEnrollMatchingBindingReused(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "node_id=n_test2")
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_test2", enrollID: "enr_x", bundle: "bundle"}
	before := len(rig.srv.ExecCmds())
	if err := o.stageEnroll(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("matching reuse: %v", err)
	}
	// no enroll invocation — identity inspection only
	for _, c := range rig.srv.ExecCmds()[before:] {
		if containsStr(c, "enroll --bundle") {
			t.Fatalf("matching binding must never re-enroll: %s", c)
		}
	}
}

func TestStageEnrollMismatchedBindingConflicts(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "node_id=n_other")
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_test3", enrollID: "enr_x", bundle: "bundle"}
	err := o.stageEnroll(context.Background(), st, rig.conn)
	if err == nil {
		t.Fatal("mismatched active identity must conflict")
	}
	if !containsStr(err.Error(), "conflict") {
		t.Fatalf("conflict evidence missing: %v", err)
	}
	// and enrollment never executed
	for _, c := range rig.srv.ExecCmds() {
		if containsStr(c, "enroll --bundle") {
			t.Fatalf("conflict must not enroll: %s", c)
		}
	}
}

func TestStageEnrollForeignLiveCandidateConflicts(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "candidate_enrollment=enr_foreign\ncandidate_node=n_c\ncandidate_fingerprint=ab")
	o := testOrchestrator(t)
	// the foreign enrollment exists but is live — never provably dead
	seedEnrollment(t, o, "enr_foreign", false, false)
	st := &opState{nodeID: "n_test4", enrollID: "enr_mine", bundle: "bundle"}
	err := o.stageEnroll(context.Background(), st, rig.conn)
	if err == nil {
		t.Fatal("live foreign candidate must conflict — discard requires proof of death")
	}
}

func TestStageEnrollForeignDeadCandidateReplaced(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "candidate_enrollment=enr_dead\ncandidate_node=n_c\ncandidate_fingerprint=ab")
	o := testOrchestrator(t)
	seedEnrollment(t, o, "enr_dead", true, false) // revoked — provably dead
	st := &opState{nodeID: "n_test5", enrollID: "enr_mine", bundle: "bundle"}
	if err := o.stageEnroll(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("proven-dead replacement must proceed: %v", err)
	}
	// replacement uses --re-enroll explicitly
	var saw bool
	for _, c := range rig.srv.ExecCmds() {
		if containsStr(c, "re-enroll") {
			saw = true
		}
	}
	if !saw {
		t.Fatal("proven-dead replacement must carry explicit --re-enroll")
	}
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// fakebin writes stub systemctl/loginctl into a scratch bin dir and
// points the test process PATH at it — real shell resolution, honest
// outputs, no system mutation.
func fakebin(t *testing.T, lingering string) {
	t.Helper()
	dir := t.TempDir()
	systemctl := "#!/bin/sh\n" +
		"if [ \"$1\" = --user ]; then echo running; exit 0; fi\n" +
		"echo running\nexit 0\n"
	loginctl := "#!/bin/sh\necho " + lingering + "\nexit 0\n"
	for name, body := range map[string]string{"systemctl": systemctl, "loginctl": loginctl} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	old := os.Getenv("PATH")
	t.Cleanup(func() { os.Setenv("PATH", old) })
	os.Setenv("PATH", dir+string(os.PathListSeparator)+old)
	fmt.Println()
}
