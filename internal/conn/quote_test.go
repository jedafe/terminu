package conn

import "testing"

// The fixtures are the contract: each case states argv in, command
// string out, byte-exactly. Round-trip cases additionally assert the
// identity a posix shell would reconstruct — verified against a real
// shell in the integration test; here the shapes are fixed exactly.
func TestQuoteArgvFixtures(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"simple", []string{"ls", "-la"}, `'ls' '-la'`},
		{"empty argv", []string{}, ""},
		{"empty argument preserved", []string{"echo", ""}, `'echo' ''`},
		{"space in argument", []string{"echo", "hello world"}, `'echo' 'hello world'`},
		{"single quote", []string{"echo", "don't"}, `'echo' 'don'\''t'`},
		{"adjacent single quotes", []string{"a''b"}, `'a'\'''\''b'`},
		{"only a quote", []string{"'"}, `''\'''`},
		{"shell metacharacters inert", []string{"sh", "-c", "echo $HOME; rm -rf /tmp/x"}, `'sh' '-c' 'echo $HOME; rm -rf /tmp/x'`},
		{"glob inert", []string{"ls", "*.go"}, `'ls' '*.go'`},
		{"dollar inert", []string{"echo", "$PATH"}, `'echo' '$PATH'`},
		{"backticks inert", []string{"echo", "`id`"}, "'echo' '`id`'"},
		{"newline in argument", []string{"echo", "line1\nline2"}, "'echo' 'line1\nline2'"},
		{"unicode", []string{"echo", "héllo ✓"}, `'echo' 'héllo ✓'`},
		{"double quotes inert", []string{"echo", `say "hi"`}, `'echo' 'say "hi"'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := QuoteArgv(tc.argv); got != tc.want {
				t.Fatalf("QuoteArgv(%q)\n got: %q\nwant: %q", tc.argv, got, tc.want)
			}
		})
	}
}

func TestQuoteCwdExec(t *testing.T) {
	cases := []struct {
		name string
		cwd  string
		argv []string
		want string
	}{
		{"no cwd", "", []string{"ls"}, `exec 'ls'`},
		{"plain cwd", "/work", []string{"ls"}, `cd '/work' && exec 'ls'`},
		{"cwd with spaces", "/work/my project", []string{"git", "status"}, `cd '/work/my project' && exec 'git' 'status'`},
		{"hostile cwd", "/work/$(rm -rf x)", []string{"ls"}, `cd '/work/$(rm -rf x)' && exec 'ls'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := QuoteCwdExec(tc.cwd, tc.argv); got != tc.want {
				t.Fatalf("QuoteCwdExec(%q, %q)\n got: %q\nwant: %q", tc.cwd, tc.argv, got, tc.want)
			}
		})
	}
}
