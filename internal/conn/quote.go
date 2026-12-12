// Ref: .teos/sections/08-infrastructure-view.md — argv honesty.
// SSH exec channels carry one command string; there is no discrete-argv
// mechanism in the protocol. Rule 4's structured-argv discipline becomes
// a quoting discipline: mechanical POSIX single-quote escaping, a pure
// function with fixture tests. No code path concatenates raw input.
package conn

import "strings"

// QuoteArg escapes one argument for POSIX shells: wrap in single quotes,
// replace every embedded single quote with the end-quote/escaped-quote/
// reopen sequence '\” — so don't becomes 'don'\”t'. Inside single
// quotes no expansion, globbing, or metacharacter interpretation happens;
// the byte sequence arrives as literally as the executing shell allows.
// The empty string becomes ” — a present-but-empty argument — never
// nothing at all.
func QuoteArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// QuoteArgv joins a structured argv into the single command string an
// SSH exec channel requires, each argument independently quoted. The
// result is exactly what a posix shell re-splits into the original argv
// — round-trip identity is the fixture contract.
func QuoteArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = QuoteArg(a)
	}
	return strings.Join(quoted, " ")
}

// QuoteCwdExec builds the remote working-directory prefix plus exec
// replacement for a command: `cd <dir> && exec <argv>`. The exec is
// load-bearing, not cosmetic — it replaces the shell process so the
// remote process tree honestly IS the requested command rather than a
// shell wrapping it (process-group correlation in §08's ps scrape
// depends on that honesty). An empty cwd yields the bare exec.
func QuoteCwdExec(cwd string, argv []string) string {
	cmd := "exec " + QuoteArgv(argv)
	if cwd == "" {
		return cmd
	}
	return "cd " + QuoteArg(cwd) + " && " + cmd
}
