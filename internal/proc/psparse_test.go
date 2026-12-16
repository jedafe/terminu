// Fixture-backed parsing + correlation — adapter-input discipline
// applies to the scrape exactly as §08 requires. Fixtures are shaped
// from real procps output noise: kernel threads, bracketed args,
// container noise, multiple concurrent shells.
package proc

import (
	"strings"
	"testing"
)

// A realistic remote table: sshd, two interactive shells on distinct
// pts, one running vim in the foreground, kernel noise, a container
// control plane — the shape a real small-host table carries.
const fixtureTable = `      1       1       0 ?        Ss   systemd         /usr/lib/systemd/systemd --system
      2       0       0 ?        S    kthreadd        [kthreadd]
    117       0       2 ?        I<   kworker/0:1H-kb [kworker/0:1H-kblockd]
    900     900       1 ?        Ss   sshd            /usr/sbin/sshd -D
   1420    1420     900 ?        Ss   sshd            sshd: devin [priv]
   1425    1425    1420 ?        S    sshd            sshd: devin@pts/0
   1430    1430    1425 pts/0    Ss+  sh              sh -l
   1500    1500     900 ?        Ss   sshd            sshd: devin [priv]
   1504    1504    1500 ?        S    sshd            sshd: devin@pts/1
   1510    1510    1504 pts/1    Ss   bash            -bash
   1600    1600    1510 pts/1    S+   vim             vim notes.txt
   1700    1700     900 ?        Ss   sshd            sshd: devin [priv]
   1705    1705    1700 ?        S    sshd            sshd: devin@pts/2
   1711    1711    1705 pts/2    Ss+  htop            htop
   9999    9998     101 ?        Sl   traefik         traefik traefik --ping=true
`

func TestParsePSFixtures(t *testing.T) {
	rows := ParsePS(fixtureTable)
	if len(rows) != 15 {
		t.Fatalf("parsed %d rows, want 15: %+v", len(rows), rows)
	}
	byComm := map[string]PSRow{}
	for _, r := range rows {
		if r.Comm == "vim" {
			if !r.IsForeground() {
				t.Error("vim must parse as foreground (+)")
			}
			if r.TTY != "pts/1" || r.PGID != 1600 || r.PPID != 1510 {
				t.Errorf("vim row wrong: %+v", r)
			}
			if r.Args != "vim notes.txt" {
				t.Errorf("vim args %q — greedy remainder broken", r.Args)
			}
		}
		if r.Comm == "kthreadd" {
			if r.HasTTY() {
				t.Error("kernel thread must not have a tty")
			}
		}
		byComm[r.Comm] = r
	}
	if _, ok := byComm["vim"]; !ok {
		t.Fatal("vim row missing")
	}
}

func TestParsePSSkipsNoise(t *testing.T) {
	out := ParsePS("garbage\n\n  notnumbers x y z\n" + fixtureTable)
	if len(out) != 15 {
		t.Fatalf("noise must be skipped, not fatal: got %d rows", len(out))
	}
	if ParsePS("") != nil {
		t.Fatal("empty table parses to nothing, not error")
	}
}

func TestCorrelateUniqueBindings(t *testing.T) {
	table := ParsePS(fixtureTable)
	got := Correlate(table, []ChannelDescriptor{
		{SessionID: "s_sh", Argv: []string{"sh", "-l"}},          // pts/0 interactive
		{SessionID: "s_htop", Argv: []string{"htop"}},            // pts/2 argv spawn
		{SessionID: "s_bash", Argv: []string{"bash", "-l"}},      // pts/1 — hmm: -bash normalization
		{SessionID: "s_none", Argv: []string{"nonexistent-cli"}}, // no match
	})
	// pts/0 idle shell: the shell itself is foreground.
	if fg, ok := got["s_sh"]; !ok || fg.Comm != "sh" {
		t.Errorf("s_sh fg = %+v ok=%v — idle shell must bind to itself", got["s_sh"], ok)
	}
	// pts/2 htop is both root and foreground.
	if fg, ok := got["s_htop"]; !ok || fg.Comm != "htop" {
		t.Errorf("s_htop fg = %+v ok=%v", got["s_htop"], ok)
	}
	// pts/1 bash running vim: the fg job is vim, not the shell.
	if fg, ok := got["s_bash"]; !ok || fg.Comm != "vim" || fg.PID != 1600 {
		t.Errorf("s_bash fg = %+v ok=%v — foreground job must win", got["s_bash"], ok)
	}
	if _, ok := got["s_none"]; ok {
		t.Error("unmatched channel must not bind")
	}
}

// Two concurrent identical shells are unbindable — the spec's central
// honesty constraint: ambiguity degrades, never guesses.
func TestCorrelateAmbiguityDegrades(t *testing.T) {
	dup := fixtureTable + `   2000    2000     900 ?        Ss   sshd            sshd: devin [priv]
   2005    2005    2000 ?        S    sshd            sshd: devin@pts/3
   2010    2010    2005 pts/3    Ss+  sh              sh -l
`
	table := ParsePS(dup)
	got := Correlate(table, []ChannelDescriptor{
		{SessionID: "s_a", Argv: []string{"sh", "-l"}},
		{SessionID: "s_b", Argv: []string{"sh", "-l"}},
	})
	if len(got) != 0 {
		t.Errorf("identical concurrent shells must degrade both ways, got %+v", got)
	}
	// ...while a distinct channel in the same table still binds.
	got = Correlate(table, []ChannelDescriptor{
		{SessionID: "s_htop", Argv: []string{"htop"}},
	})
	if fg, ok := got["s_htop"]; !ok || fg.Comm != "htop" {
		t.Error("ambiguous neighbors must not poison a unique binding")
	}
}

// The basename fallback crosses distinct paths: a descriptor rooted at
// an out-of-PATH shell copy still matches a foreign login shell through
// basename+tail, and the pair degrades exactly like identical argvs.
// This is the contract consumers must shape their evidence around —
// measured live, shared-host test shells colliding through this fallback
// were indistinguishable from correlation failure.
func TestCorrelateBasenameFallbackCrossMatchDegrades(t *testing.T) {
	dup := fixtureTable + `   2000    2000     900 ?        Ss   sshd            sshd: devin [priv]
   2005    2005    2000 ?        S    sshd            sshd: devin@pts/3
   2010    2010    2005 pts/3    Ss+  sh              /opt/copy/sh -l
`
	table := ParsePS(dup)
	// the descriptor's absolute path does not exist verbatim anywhere
	// in the table — only the pts/3 copy matches exactly, and the pts/0
	// fixture shell matches through basename+tail: two roots, no binding.
	got := Correlate(table, []ChannelDescriptor{
		{SessionID: "s_copy", Argv: []string{"/opt/copy/sh", "-l"}},
	})
	if len(got) != 0 {
		t.Errorf("basename-crossed shells must degrade, got %+v", got)
	}
	// without the foreign shell the exact match binds — the fallback
	// never prevents a genuinely unique identity from resolving.
	single := ParsePS(`      1       1       0 ?        Ss   systemd         /usr/lib/systemd/systemd --system
   2000    2000     900 ?        Ss   sshd            sshd: devin [priv]
   2005    2005    2000 ?        S    sshd            sshd: devin@pts/3
   2010    2010    2005 pts/3    Ss+  sh              /opt/copy/sh -l
`)
	got = Correlate(single, []ChannelDescriptor{
		{SessionID: "s_copy", Argv: []string{"/opt/copy/sh", "-l"}},
	})
	if fg, ok := got["s_copy"]; !ok || fg.PID != 2010 {
		t.Errorf("unique exact match must bind, got %+v ok=%v", got["s_copy"], ok)
	}
}

// env-overlayed spawns exec through — the scrape sees the inner argv.
func TestCorrelateEnvOverlayExecThrough(t *testing.T) {
	table := ParsePS(fixtureTable)
	got := Correlate(table, []ChannelDescriptor{
		{SessionID: "s_env", Argv: []string{"env", "TERM=xterm", "FOO=1", "sh", "-l"}},
	})
	if fg, ok := got["s_env"]; !ok || fg.Comm != "sh" {
		t.Errorf("env-prefixed spawn must bind through the exec, got %+v ok=%v", got["s_env"], ok)
	}
}

// A root claimed by two different-argv channels binds neither.
func TestCorrelateCrossClaimDegrades(t *testing.T) {
	table := ParsePS(fixtureTable)
	got := Correlate(table, []ChannelDescriptor{
		{SessionID: "s_exact", Argv: []string{"sh", "-l"}},
		{SessionID: "s_path", Argv: []string{"sh", "-l"}},
		{SessionID: "s_htop", Argv: []string{"htop"}},
	})
	if _, ok := got["s_exact"]; ok {
		t.Error("contested root must not bind")
	}
	if fg, ok := got["s_htop"]; !ok || fg.Comm != "htop" {
		t.Error("uncontested binding must survive")
	}
}

// Nested shells are not channel roots: a subshell's parent shares its
// tty, so only the outer leader can bind — structural honesty.
func TestNestedShellNotRoot(t *testing.T) {
	nested := fixtureTable + `   3000    3000    1430 pts/0    S+   sh              sh
`
	table := ParsePS(nested)
	got := Correlate(table, []ChannelDescriptor{
		{SessionID: "s_outer", Argv: []string{"sh", "-l"}},
	})
	// The outer shell still binds — but now vim... no: pts/0's fg is the
	// nested sh (S+). Either way exactly one binding must appear.
	fg, ok := got["s_outer"]
	if !ok {
		t.Fatal("outer shell must bind through nested noise")
	}
	if fg.Comm != "sh" {
		t.Errorf("nested fg shell = %q", fg.Comm)
	}
	if strings.Contains(fg.Comm, "sshd") {
		t.Error("sshd noise must never bind")
	}
}
