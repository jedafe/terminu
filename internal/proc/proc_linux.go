//go:build linux

package proc

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Foreground resolves the process group owning the terminal behind ptmx.
// The pgrp leader is preferred; if it has exited (leaderless group), the
// lowest-numbered live member is used — the fg job outlives its leader
// in patterns like `sh -c 'cmd &'`.
func Foreground(ptmx *os.File) (Info, error) {
	pgid, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPGRP)
	if err != nil {
		return Info{}, fmt.Errorf("tcgetpgrp: %w", err)
	}
	return lookup(pgid)
}

// ForegroundPID resolves a known pgid — gate ticks may cache the pgid
// and re-resolve the member without another ioctl.
func ForegroundPID(pgid int) (Info, error) { return lookup(pgid) }

func lookup(pgid int) (Info, error) {
	if info, err := readProc(pgid); err == nil {
		info.PGID = pgid
		return info, nil
	}
	// Leader gone: scan for a live member of the pgrp.
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return Info{}, err
	}
	best := -1
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		if statPgid(string(stat)) == pgid && (best < 0 || pid < best) {
			best = pid
		}
	}
	if best < 0 {
		return Info{}, ErrNoProcess
	}
	info, err := readProc(best)
	if err != nil {
		return Info{}, err
	}
	info.PGID = pgid
	return info, nil
}

func readProc(pid int) (Info, error) {
	base := "/proc/" + strconv.Itoa(pid)
	comm, err := os.ReadFile(base + "/comm")
	if err != nil {
		return Info{}, err
	}
	info := Info{PID: pid, Comm: strings.TrimSpace(string(comm))}
	// procfs is not atomic across exec: comm can already name the new
	// program while cmdline still reads empty. Adapter routing depends on
	// argv (node-launched CLIs especially), so give the exec a small bounded
	// window to materialize it. Zombies and deliberately empty-argv processes
	// pay only this fixed worst-case cost, and only when read on a gate tick.
	for attempt := 0; ; attempt++ {
		raw, err := os.ReadFile(base + "/cmdline")
		if err != nil {
			break // unreadable cmdline already degrades to comm routing
		}
		fields := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if len(fields) == 1 && fields[0] == "" {
			fields = nil
		}
		info.Argv = fields
		if len(fields) > 0 || attempt == 4 || procState(base) == "Z" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return info, nil
}

// procState extracts the single-letter state field from /proc/<pid>/stat
// using the same post-comm parsing as statPgid.
func procState(base string) string {
	stat, err := os.ReadFile(base + "/stat")
	if err != nil {
		return ""
	}
	text := string(stat)
	i := strings.LastIndex(text, ")")
	if i < 0 {
		return ""
	}
	fields := strings.Fields(text[i+1:])
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// statPgid extracts the pgrp field from /proc/<pid>/stat without choking
// on comm values containing spaces or parens — everything after the last
// ')' is field 3 onward; pgrp is field 5 (index 2 in the tail).
func statPgid(stat string) int {
	i := strings.LastIndex(stat, ")")
	if i < 0 {
		return -1
	}
	fields := strings.Fields(stat[i+1:])
	if len(fields) < 3 {
		return -1
	}
	pgid, _ := strconv.Atoi(fields[2])
	return pgid
}

// ExeIdentity resolves the executable inode identity of one process
// through its proc-exe magic link — device, inode, size, and nanosecond
// mtime. The identity is the pin-verification key for target-correct
// version evidence: the kernel resolves the original inode even when
// the on-disk binary was replaced or deleted underneath the running
// process, size+mtime make accidental inode-number-reuse collisions
// adversarial rather than incidental, and a restarted/upgraded binary
// keys differently so evidence never outlives the binary it measured.
// The returned procExe path is executable in place — the strongest
// probe target form, immune to path substitution.
func ExeIdentity(pid int) (procExe, ident string, ok bool) {
	if pid == 0 {
		return "", "", false
	}
	procExe = "/proc/" + strconv.Itoa(pid) + "/exe"
	fi, err := os.Stat(procExe) // follows the magic link to the inode itself
	if err != nil {
		return "", "", false
	}
	st, ok2 := fi.Sys().(*syscall.Stat_t)
	if !ok2 {
		return "", "", false
	}
	ident = strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(st.Ino, 10) +
		":" + strconv.FormatInt(st.Size, 10) + ":" + strconv.FormatInt(st.Mtim.Sec, 10) +
		":" + strconv.FormatInt(st.Mtim.Nsec, 10)
	return procExe, ident, true
}
