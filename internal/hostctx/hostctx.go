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

// Placement is the effective session-user placement parsed once from
// Config. Home is the optional operator override (TU_HOST_HOME); Nsenter
// means passwd/home data visible inside the daemon container cannot be
// trusted as host-account data.
type Placement struct {
	User    string
	HomeDir string
	Nsenter bool
}

// Home resolves the session user's home. An explicit operator override
// always wins. In nsenter mode the daemon cannot reliably inspect the
// host account database from inside the container, so the conventional
// host path is the honest automatic default; nonstandard homes require
// the explicit TU_HOST_HOME override rather than a silent daemon-home
// fallback. In host/container mode passwd lookup is authoritative.
func (p Placement) Home() string {
	if h := strings.TrimSpace(p.HomeDir); h != "" {
		return h
	}
	tu := strings.TrimSpace(p.User)
	if tu == "" {
		h, _ := os.UserHomeDir()
		return h
	}
	if p.Nsenter {
		return "/home/" + tu
	}
	if u, err := user.Lookup(tu); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	// user.Lookup can fail in a minimal host image whose /etc/passwd is
	// unavailable to the service account; the conventional path is still
	// a better guess than silently switching users' homes.
	if h := "/home/" + tu; isDir(h) {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// HomeFor resolves the home directory of the user sessions run as. New
// callers should carry a full Placement; this compatibility helper is
// host/container-mode lookup with no operator override.
func HomeFor(hostUser string) string {
	return Placement{User: hostUser}.Home()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// ExpandUserDirsFor resolves "~/"-prefixed dir patterns (glob-aware)
// against the session user's home.
func ExpandUserDirsFor(p Placement, patterns []string) []string {
	home := p.Home()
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
func LookupExeFor(pl Placement, name string, userBinPatterns []string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range ExpandUserDirsFor(pl, userBinPatterns) {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}
