package hostctx

import (
	"os"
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
