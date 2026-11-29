package broker

import (
	"reflect"
	"testing"
)

// redactArgv: credential values never reach the audit row — not in
// --flag value form, not in KEY=value form; the structure survives.
func TestRedactArgv(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{[]string{"claude", "--continue"}, []string{"claude", "--continue"}},
		{[]string{"tool", "--token", "sk-abc123"}, []string{"tool", "--token", "[redacted]"}},
		{[]string{"env", "ANTHROPIC_API_KEY=sk-x", "claude"}, []string{"env", "ANTHROPIC_API_KEY=[redacted]", "claude"}},
		{[]string{"tool", "--password=hunter2"}, []string{"tool", "--password=[redacted]"}},
		{[]string{"git", "commit", "-m", "token refresh"}, []string{"git", "commit", "-m", "token refresh"}}, // positional prose is not a flag value
	} {
		if got := redactArgv(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("in %v: got %v want %v", tc.in, got, tc.want)
		}
	}
}
