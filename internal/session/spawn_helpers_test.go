package session

import (
	"reflect"
	"testing"
)

// withEnvPairs: env must merge into an existing env-wrapper (zsh managed
// env) rather than nest, and never reorder the command itself.
func TestWithEnvPairs(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		env  []string
		want []string
	}{
		{"no pairs passthrough", []string{"zsh", "-l"}, nil, []string{"zsh", "-l"}},
		{"direct command wraps", []string{"claude", "--continue"}, []string{"FOO=1"},
			[]string{"env", "FOO=1", "claude", "--continue"}},
		{"merges existing env prefix", []string{"env", "ZDOTDIR=/x", "zsh", "-l"}, []string{"FOO=1"},
			[]string{"env", "ZDOTDIR=/x", "FOO=1", "zsh", "-l"}},
		{"empty argv safe", nil, []string{"FOO=1"}, nil},
	} {
		if got := withEnvPairs(tc.argv, tc.env); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// argvJSON/argvParse round-trip: exact structured argv on the row —
// spaces inside elements must survive (no lossy join).
func TestArgvRoundTrip(t *testing.T) {
	in := []string{"env", "MSG=hello world", "zsh", "-l"}
	if got := argvParse(argvJSON(in)); !reflect.DeepEqual(got, in) {
		t.Fatalf("round trip: got %v want %v", got, in)
	}
	if got := argvParse("[]"); got != nil {
		t.Fatalf("empty: got %v", got)
	}
	if got := argvParse("not json"); got != nil {
		t.Fatalf("corrupt: got %v", got)
	}
}

func TestHostChdirArgvUsesConstantProgramAndPositionalArgs(t *testing.T) {
	got := hostChdirArgv("/home/op dir", []string{"env", "MSG=hello world", "zsh", "-l"})
	want := []string{"/bin/sh", "-c", `cd "$1" || exit 126; shift; exec "$@"`, "terminu-host-exec", "/home/op dir", "env", "MSG=hello world", "zsh", "-l"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}
