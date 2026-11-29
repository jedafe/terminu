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
	"sync"
)

var (
	homeOnce sync.Once
	home     string
)

// Home is the home directory of the user sessions run as: TU_HOST_USER
// when configured (host placement), else the daemon user. Cached — the
// placement is fixed for the process lifetime.
func Home() string {
	homeOnce.Do(func() {
		home = resolveHome()
	})
	return home
}

func resolveHome() string {
	tu := strings.TrimSpace(os.Getenv("TU_HOST_USER"))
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

// ExpandUserDirs resolves "~/"-prefixed dir patterns (glob-aware)
// against the session user's home.
func ExpandUserDirs(patterns []string) []string {
	home := Home()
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

// LookupExe resolves a bare binary name: daemon PATH first, then the
// session user's well-known bin dirs (agents installed per-user —
// ~/.local/bin, ~/.bun/bin, nvm — never land on the service account's
// PATH in host placement).
func LookupExe(name string, userBinPatterns []string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range ExpandUserDirs(userBinPatterns) {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}
