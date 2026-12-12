// Ref: .teos/sections/08-infrastructure-view.md — remote detection.
// Parsing for the bounded remote `ps` scrape. The scrape is the only
// window into a remote target's process table; everything here is a
// pure function over its text so fixtures can pin real-world noise
// (kernel threads, bracketed args, comm truncation, missing ttys).
//
// Correlation honesty (§08): a channel binds only when exactly one
// candidate root matches it and no other channel claims that root —
// anything ambiguous degrades the session to screen-only detection,
// the same false-negative-over-false-positive rule as every adapter
// input. ps output can never carry perfect correlation; the design
// does not pretend otherwise.
package proc

import (
	"strconv"
	"strings"
)

// PSArgv is the exact probe argv — structured, brokered, audited. The
// columns are POSIX-portable; args must be last because it is the
// greedy remainder. Output parsing tolerates targets whose ps lacks
// a column by failing honestly, not guessing.
var PSArgv = []string{"ps", "-eo", "pid=,pgid=,ppid=,tty=,stat=,comm=,args="}

// PSRow is one parsed process-table row.
type PSRow struct {
	PID  int
	PGID int
	PPID int
	TTY  string // "?" when the process has no controlling terminal
	Stat string // includes "+" for foreground-group members (procps/BSD)
	Comm string // kernel comm — exact but truncated at 15 chars
	Args string // raw command line remainder — quoting already lost
}

// IsForeground reports membership in the terminal's foreground process
// group — the remote tcgetpgrp equivalent the scrape can actually see.
func (r PSRow) IsForeground() bool { return strings.Contains(r.Stat, "+") }

// HasTTY reports a real controlling terminal, not the "?" null.
func (r PSRow) HasTTY() bool { return r.TTY != "" && r.TTY != "?" }

// ParsePS parses the PSArgv output. Malformed lines are skipped, not
// fatal — real tables carry transient half-lived processes and kernel
// noise; dropping one line is the conservative failure, dropping the
// whole scrape is not.
func ParsePS(out string) []PSRow {
	var rows []PSRow
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Six fixed columns then the greedy args remainder. Fields can't
		// use a index-limited split because comm itself may theoretically
		// contain spaces — the conservative answer is requiring exactly
		// the fixed prefix to parse numerically and skipping failures.
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		pgid, err2 := strconv.Atoi(fields[1])
		ppid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		row := PSRow{
			PID: pid, PGID: pgid, PPID: ppid,
			TTY: fields[3], Stat: fields[4], Comm: fields[5],
		}
		// args is everything after comm in the ORIGINAL line — located
		// by comm position rather than field count so whitespace inside
		// the command line survives intact.
		idx := strings.Index(line, row.Comm)
		if idx >= 0 {
			row.Args = strings.TrimSpace(line[idx+len(row.Comm):])
		}
		rows = append(rows, row)
	}
	return rows
}

// ChannelDescriptor is what the server provably knows about one remote
// channel: its session id and the exact structured argv it spawned.
// Nothing else about the remote side is knowable without a scrape.
type ChannelDescriptor struct {
	SessionID string
	Argv      []string
}

// Correlate binds channels to foreground process information. The
// matching chain is deliberately narrow:
//
//  1. candidate roots are processes on a real terminal whose parent is
//     not on the same terminal — the structural signature of a session
//     leader spawned by sshd rather than a nested shell;
//  2. a root matches a channel when its command line equals the joined
//     spawn argv exactly, or carries the login-shell normalization of
//     it (leading-dash argv0, basename compare);
//  3. binding happens only when the match is globally unique — one
//     root, one channel, no other claimant.
//
// Everything else — identical concurrent shells, exec-optimized
// wrappers whose args mutated, pipelines — binds nothing, and the
// session degrades to screen-only detection until the ambiguity clears.
func Correlate(table []PSRow, chans []ChannelDescriptor) map[string]Info {
	out := map[string]Info{}
	byPID := map[int]PSRow{}
	for _, r := range table {
		byPID[r.PID] = r
	}
	var roots []PSRow
	for _, r := range table {
		if !r.HasTTY() {
			continue
		}
		parent, ok := byPID[r.PPID]
		if !ok || parent.TTY != r.TTY {
			roots = append(roots, r)
		}
	}
	// claimant count per root pid — global uniqueness is the gate.
	matches := map[int][]string{}    // root pid → session ids claiming it
	candidates := map[string]PSRow{} // session id → its unique root when singular
	for _, ch := range chans {
		var mine []PSRow
		for _, root := range roots {
			if argvMatch(root, ch.Argv) {
				mine = append(mine, root)
			}
		}
		if len(mine) == 1 {
			candidates[ch.SessionID] = mine[0]
			matches[mine[0].PID] = append(matches[mine[0].PID], ch.SessionID)
		}
	}
	for sid, root := range candidates {
		if len(matches[root.PID]) != 1 {
			continue // another channel claims the same root — ambiguous
		}
		if fg, ok := foregroundOf(table, root.TTY); ok {
			out[sid] = fg
		}
	}
	return out
}

// argvMatch is the conservative root↔argv comparison. ps has already
// destroyed quoting, so equality is computed on the whitespace-joined
// form both sides — anything fancier would be guessing.
func argvMatch(root PSRow, argv []string) bool {
	argv = execThrough(argv)
	if len(argv) == 0 {
		return false
	}
	joined := strings.Join(argv, " ")
	if root.Args == joined {
		return true
	}
	// Login-shell normalization: `exec sh -l` surfaces as `sh -l`, and a
	// conventional login argv0 carries a leading dash. Compare basename
	// of the first token plus the flag tail.
	fields := strings.Fields(root.Args)
	if len(fields) == 0 {
		return false
	}
	rootExe := strings.TrimPrefix(fields[0], "-")
	wantExe := strings.TrimPrefix(argv[0], "-")
	if base(rootExe) != base(wantExe) {
		return false
	}
	// The tail must match exactly — `sh -l` never binds a bare `sh`
	// spawn and vice versa; tails are where operator intent lives.
	wantTail := strings.Join(argv[1:], " ")
	gotTail := strings.Join(fields[1:], " ")
	if wantTail == gotTail {
		return true
	}
	// Conventional login shells carry the marker in argv0 instead of
	// the flag: `-bash` is the same fact as `bash -l` (POSIX login-shell
	// convention), so the dash form binds a `-l` spawn exactly.
	if strings.HasPrefix(fields[0], "-") && len(fields) == 1 && wantTail == "-l" {
		return true
	}
	return false
}

// execThrough strips wrapper prefixes that exec away before the ps
// snapshot can ever see them: a leading `env K=V …` chain always
// replaces itself with the wrapped program, so the scrape only ever
// shows the inner argv. Mirrors withEnvPairs in the session layer —
// the two are inverse views of the same composition.
func execThrough(argv []string) []string {
	if len(argv) == 0 || argv[0] != "env" {
		return argv
	}
	i := 1
	for i < len(argv) && strings.Contains(argv[i], "=") && !strings.HasPrefix(argv[i], "/") {
		i++
	}
	if i >= len(argv) {
		return argv // bare env with no program — degenerate, match literally
	}
	return argv[i:]
}

func base(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// foregroundOf resolves the foreground process group on a terminal:
// the "+"-flagged rows on that tty, preferring the group leader
// (pid == pgid), falling back to the lowest-numbered live member —
// the same leaderless-group semantics as the local procfs binder.
func foregroundOf(table []PSRow, tty string) (Info, bool) {
	var members []PSRow
	for _, r := range table {
		if r.TTY == tty && r.IsForeground() {
			members = append(members, r)
		}
	}
	if len(members) == 0 {
		return Info{}, false
	}
	best := members[0]
	for _, m := range members[1:] {
		if m.PID == m.PGID {
			best = m
			break
		}
		if m.PID < best.PID {
			best = m
		}
	}
	return Info{
		PID: best.PID, PGID: best.PGID, Comm: best.Comm,
		Argv: strings.Fields(best.Args),
	}, true
}
