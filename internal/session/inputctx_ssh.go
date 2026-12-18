// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — SSH input
// context evidence. The v1 deferral priced the periodic scrape's
// staleness; the amendment eliminates staleness by not using cached
// evidence at all: every invocation synchronously probes the endpoint —
// a fresh ps capture resolving the foreground process and controlling
// terminal, then a line-discipline read of that exact terminal. The
// central screen mirror (SSH sessions are detected centrally by design)
// carries alt-screen state exactly as the local path's does. Probe
// failure, foreign termios shape, permission failure, or transport
// death all deny — evidence absence never positive-classifies.
//
// Composer evidence is deliberately absent here though the screen
// mirror could feed the same re-detection as local: the pin constraint
// is a pure function of the tool version, but the version OBSERVED is
// host-specific, and target-correct remote version probing is the
// subsystem-scale evidence work the node licensed-probe machinery
// exists for. Shell/canonical insertion is the SSH matrix entry; the
// composer class arrives when target-correct version evidence does —
// the taxonomy admits it without redesign.
package session

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/proc"
)

// errSttyShape is the honest negative for foreign/malformed `stty -g`
// output — a non-Linux endpoint's differing bit layout would make a
// confident parse a lie.
var errSttyShape = errors.New("stty -g output shape not the Linux hex form")

// execCapturer is the narrow slice of the SSH transport the evidence
// probes need — an interface so unit tests can pin the probe flow
// without a live endpoint.
type execCapturer interface {
	ExecCapture(ctx context.Context, argv []string, maxBytes int) ([]byte, error)
}

// inputContextSSH gathers invocation-time evidence through two brokered
// probes against the endpoint. The probes are sequential because the
// second needs the first's answer: the ps capture resolves which
// terminal the session owns, and the termios read then targets exactly
// it. Total cost is two round trips inside the catalogued per-probe
// timeout — bounded, rare (insert is a deliberate operator act), and
// surfaced through the client's busy affordance.
func (s *ptySession) inputContextSSH(ctx context.Context) (inserttext.Class, inserttext.Denial) {
	var ev inserttext.Evidence
	ev.AltScreen = s.scr.AltScreen()
	// Composer evidence is target-incorrect without remote version
	// truth — see this file's header. The field stays unset honestly.
	fgOK, termiosOK := s.sshEvidence(ctx, &ev)
	// evidence failure is absence, never a positive class — the
	// taxonomy prices every gap toward denial already (canonical input
	// needs no foreground at all, so the pieces degrade independently)
	if !fgOK {
		ev.FgErr = true
	}
	if !termiosOK {
		ev.TermiosErr = true
	}
	return inserttext.Classify(ev)
}

// sshEvidence runs the probe pair, filling fg/termios evidence. Any
// failure is partial — the caller degrades each missing piece
// independently because the taxonomy prices them separately (canonical
// input needs no foreground at all).
func (s *ptySession) sshEvidence(ctx context.Context, ev *inserttext.Evidence) (fgOK, termiosOK bool) {
	m := s.mgr
	if m.sshConn == nil || m.br == nil || m.scrape == nil {
		return false, false
	}
	profileID, err := strconv.ParseInt(s.rec.Target.ID, 10, 64)
	if err != nil {
		return false, false
	}
	row, err := m.q.GetSSHProfile(ctx, profileID)
	if err != nil {
		return false, false
	}
	cp := scrapeConnProfile(row)
	conn, err := m.sshConn.Connect(ctx, cp)
	if err != nil {
		return false, false
	}
	if !m.scrape.revalidateEndpoint(ctx, cp, profileID) {
		return false, false
	}
	timeout := time.Duration(m.cfg.SSHInsertProbeTimeoutMS) * time.Millisecond

	// Probe 1: the fresh process table — the registered scrape argv,
	// reused verbatim because the evidence need is identical, only the
	// cadence differs (invocation-time, not periodic).
	out, err := m.probeSSH(ctx, conn, profileID, proc.PSArgv, timeout)
	if err != nil {
		return false, false
	}
	table := proc.ParsePS(string(out))
	bound := proc.Correlate(table, []proc.ChannelDescriptor{{SessionID: s.rec.ID, Argv: s.rec.Argv}})
	fg, ok := bound[s.rec.ID]
	if !ok {
		return false, false // ambiguous/absent binding — fg evidence absent honestly
	}
	ev.FgName, ev.FgArgv = fg.Name(), fg.Argv
	fgOK = true

	// The session's controlling terminal is the foreground row's tty —
	// correlation guarantees they share it. Absent a tty there is no
	// termios target and the second probe has nothing to read.
	tty := ""
	for _, r := range table {
		if r.PID == fg.PID && r.HasTTY() {
			tty = r.TTY
			break
		}
	}
	if tty == "" {
		return fgOK, false
	}

	// Probe 2: the exact terminal's line discipline. The slave-side
	// termios is the same object the master reflects — the read is as
	// exact as the local path's master-side read.
	sttyArgv := []string{"stty", "-F", "/dev/" + tty, "-g"}
	out, err = m.probeSSH(ctx, conn, profileID, sttyArgv, timeout)
	if err != nil {
		return fgOK, false
	}
	icanon, echo, err := parseSttyG(strings.TrimSpace(string(out)))
	if err != nil {
		return fgOK, false
	}
	ev.ICANON, ev.ECHO = icanon, echo
	return fgOK, true
}

// probeSSH executes one brokered evidence probe — daemon-originated,
// structured argv, audit row per probe exactly like the periodic scrape.
func (m *Manager) probeSSH(ctx context.Context, conn execCapturer, profileID int64, argv []string, timeout time.Duration) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	op := broker.Op{
		Actor:  auth.SystemPrincipal,
		Action: "ssh.insert_evidence",
		Target: "ssh:" + strconv.FormatInt(profileID, 10),
		Argv:   append([]string(nil), argv...),
		Risk:   broker.RiskInformational,
	}
	var out []byte
	err := m.br.Execute(probeCtx, op, func() error {
		var cerr error
		out, cerr = conn.ExecCapture(probeCtx, argv, psScrapeMaxBytes)
		return cerr
	})
	return out, err
}

// parseSttyG decodes Linux `stty -g` output — colon-separated hex
// fields iflag:oflag:cflag:lflag then the cc bytes (field ordering
// verified numerically against tcgetattr on a live PTY). Foreign or
// malformed shapes are errors, never guesses: a non-Linux endpoint's
// differing bit layout would make a confident parse a lie.
func parseSttyG(out string) (icanon, echo bool, err error) {
	fields := strings.Split(out, ":")
	if len(fields) < 5 {
		return false, false, errSttyShape
	}
	lflag, perr := strconv.ParseUint(fields[3], 16, 32)
	if perr != nil {
		return false, false, perr
	}
	// Linux asm-generic termios bits — ICANON 0x2, ECHO 0x8 — the same
	// constants the local path reads through TCGETS.
	return lflag&0x2 != 0, lflag&0x8 != 0, nil
}
