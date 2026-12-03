// Ref: .teos/sections/12-deployment-distribution.md — host placement.
// Sessions run as TU_HOST_USER when set (host mode), not as the daemon
// user. Anything that resolves per-user state for a session — command
// dirs, skill docs, user bin dirs, tool binaries — must resolve against
// the SESSION user's home, not os.UserHomeDir() (the service account).
package hostctx

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

// HomeFor resolves the home directory of the user sessions run as. The
// username must come from the daemon's parsed Config — reading TU_HOST_USER
// here would diverge when host.user comes from terminu.toml. An empty
// username means the daemon user (container placement or same-user host).
func HomeFor(hostUser string) string {
	tu := strings.TrimSpace(hostUser)
	if tu == "" {
		h, _ := os.UserHomeDir()
		return h
	}
	if u, err := user.Lookup(tu); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	// user.Lookup can fail inside minimal containers whose /etc/passwd
	// lacks the entry — the conventional path is still the best guess.
	if h := "/home/" + tu; isDir(h) {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// ExpandUserDirsFor resolves "~/"-prefixed dir patterns (glob-aware)
// against the session user's home.
func ExpandUserDirsFor(hostUser string, patterns []string) []string {
	home := HomeFor(hostUser)
	var out []string
	for _, e := range patterns {
		if strings.HasPrefix(e, "~/") {
			if home == "" {
				continue
			}
			e = filepath.Join(home, e[2:])
		}
		if strings.Contains(e, "*") {
			if g, err := filepath.Glob(e); err == nil {
				out = append(out, g...)
			}
			continue
		}
		out = append(out, e)
	}
	return out
}

// LookupExeFor resolves a bare binary name: daemon PATH first, then the
// session user's well-known bin dirs (agents installed per-user —
// ~/.local/bin, ~/.bun/bin, nvm — never land on the service account's
// PATH in host placement).
func LookupExeFor(hostUser, name string, userBinPatterns []string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range ExpandUserDirsFor(hostUser, userBinPatterns) {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}
