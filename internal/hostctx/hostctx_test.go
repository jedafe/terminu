package hostctx

import (
	"os"
	"strings"
	"testing"
)

// Placement configuration is parsed once into Config. hostctx must not
// re-read TU_HOST_USER directly — a TOML-only host.user otherwise makes
// spawning and per-user detection resolve different accounts.
func TestHomeForDoesNotReadTUHostUserEnv(t *testing.T) {
	t.Setenv("TU_HOST_USER", "definitely-not-the-daemon-user")
	want, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no daemon home: %v", err)
	}
	if got := HomeFor(""); got != want {
		t.Fatalf("HomeFor(empty) = %q, want daemon home %q", got, want)
	}
}

func TestNsenterHomeDoesNotUseContainerPasswdOrDaemonFallback(t *testing.T) {
	p := Placement{User: "host-user-that-cannot-exist-here", Nsenter: true}
	if got := p.Home(); got != "/home/host-user-that-cannot-exist-here" {
		t.Fatalf("nsenter home = %q", got)
	}
	p.HomeDir = "/srv/custom"
	if got := p.Home(); got != "/srv/custom" {
		t.Fatalf("override home = %q", got)
	}
}

func TestProbeArgvNsenterWrapsHostExecution(t *testing.T) {
	got := ProbeArgv(Placement{User: "operator", Nsenter: true}, "/work dir", []string{"devin", "--version"})
	if len(got) == 0 || got[0] != "nsenter" {
		t.Fatalf("nsenter probe argv = %#v", got)
	}
	inner := got[len(got)-1]
	for _, want := range []string{"cd '/work dir'", "exec 'devin' '--version'"} {
		if !strings.Contains(inner, want) {
			t.Fatalf("inner %q missing %q (argv %#v)", inner, want, got)
		}
	}
	if got := ProbeArgv(Placement{}, "", []string{"devin"}); len(got) != 1 || got[0] != "devin" {
		t.Fatalf("direct probe argv = %#v", got)
	}
}
