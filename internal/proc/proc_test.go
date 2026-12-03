//go:build linux

package proc

import (
	"os/exec"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestForegroundDirectChild(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	ptmx, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("pty start: %v", err)
	}
	defer func() { _ = ptmx.Close(); _ = cmd.Process.Kill() }()

	// fork/exec is not atomic: immediately after pty.Start the child can
	// still carry the test binary's comm/argv. That is a correct foreground
	// snapshot of the pre-exec image, so wait for the exec to land. The
	// implementation itself handles the narrower post-exec window where
	// comm is already new but cmdline has not materialized yet.
	var info Info
	waitFor(t, func() bool {
		info, err = Foreground(ptmx)
		return err == nil && info.Comm == "sleep"
	})
	if info.PID != cmd.Process.Pid {
		t.Fatalf("pid = %d want %d", info.PID, cmd.Process.Pid)
	}
	if info.Name() != "sleep" || len(info.Argv) != 2 || info.Argv[1] != "30" {
		t.Fatalf("argv = %v name = %q", info.Argv, info.Name())
	}
}

func TestForegroundJobChange(t *testing.T) {
	// An interactive bash on a PTY: fg pgrp is the shell, then becomes
	// the job — the binder must report each transition, which is what
	// the gate's process-change trigger watches.
	cmd := exec.Command("bash", "--norc", "-i")
	ptmx, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("pty start: %v", err)
	}
	defer func() { _ = ptmx.Close(); _ = cmd.Process.Kill() }()

	var info Info
	waitFor(t, func() bool {
		info, err = Foreground(ptmx)
		return err == nil && info.Comm == "bash"
	})
	if info.Name() != "bash" {
		t.Fatalf("shell name = %q", info.Name())
	}

	if _, err := ptmx.WriteString("sleep 30\n"); err != nil {
		t.Fatalf("pty write: %v", err)
	}
	waitFor(t, func() bool {
		info, err = Foreground(ptmx)
		return err == nil && info.Comm == "sleep"
	})
	if info.PGID == info.PID && info.Name() != "sleep" {
		t.Fatalf("fg job resolution = %+v", info)
	}
}

func TestForegroundPIDMatches(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	ptmx, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("pty start: %v", err)
	}
	defer func() { _ = ptmx.Close(); _ = cmd.Process.Kill() }()

	var a Info
	waitFor(t, func() bool {
		a, err = Foreground(ptmx)
		return err == nil && a.Comm == "sleep"
	})
	b, err := ForegroundPID(a.PGID)
	if err != nil {
		t.Fatalf("foregroundPID: %v", err)
	}
	if a.PID != b.PID || a.Comm != b.Comm {
		t.Fatalf("a=%+v b=%+v", a, b)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 1s")
}
