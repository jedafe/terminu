// Ref: .teos/sections/04 — the ⌘ apps modal needs an inventory of
// installed CLIs: every executable visible on $PATH, merged with the
// registry's applications. Refreshed at boot and periodically — an
// install between ticks surfaces on the next pass.
package registry

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// appsScanInterval is the periodic inventory refresh — same class of
// constant as discoveryTimeout: a tune, not deployment config.
const appsScanInterval = 10 * time.Minute

// extraBinDirs are the usual per-user install spots outside $PATH —
// ~/ expands against the service user's home, a `*` glob segment
// expands versioned toolchains (nvm/volta keep binaries under
// versioned dirs PATH may not carry). Per-user toolchains (cargo,
// go, bun, nix profiles) install here.
var extraBinDirs = []string{
	"~/.local/bin", "~/bin", "~/go/bin", "~/.cargo/bin",
	"~/.bun/bin", "~/.deno/bin", "~/.npm-global/bin",
	"~/.nix-profile/bin", "/nix/var/nix/profiles/default/bin",
	"/opt/homebrew/bin", "/home/linuxbrew/.linuxbrew/bin",
	"~/.nvm/versions/node/*/bin", "~/.volta/bin", "~/.asdf/shims",
	"~/.local/share/mise/shims", "~/.local/share/pnpm", "~/.lmstudio/bin",
	"~/snap/bin", "/snap/bin",
}

// UserBinDirs are the per-user install spots scanned outside $PATH —
// exported so exec-resolution callers (pin probes, slash probes) search
// the same set the inventory does.
func UserBinDirs() []string { return append([]string(nil), extraBinDirs...) }

// AppEntry is one row of the apps inventory. Path is the first $PATH
// dir that provides the binary (empty for registry-only applications);
// Sources are the manifest sources backing it — empty Sources with
// Installed means "on PATH, no manifests" (discoverable on demand).
type AppEntry struct {
	Name      string   `json:"name"`
	Path      string   `json:"path,omitempty"`
	Installed bool     `json:"installed"`
	Manifests int      `json:"manifests"`
	Sources   []string `json:"sources,omitempty"`
}

// ScanLoop refreshes the PATH inventory immediately and then on an
// interval until ctx ends. Callers run it in a goroutine: the scan is
// useful inventory work, not part of the daemon's cold-start critical path.
func (r *Registry) ScanLoop(ctx context.Context) {
	r.RefreshApps()
	t := time.NewTicker(appsScanInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.RefreshApps()
		}
	}
}

// RefreshApps rebuilds the inventory: executables on $PATH + the
// well-known per-user dirs, merged with every application the registry
// knows. Scans are serialized — a first-demand route and the background
// scanner must not multiply a slow filesystem walk.
func (r *Registry) RefreshApps() {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	home := r.placement.Home()
	seenDir := map[string]bool{}
	var dirs []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if !seenDir[d] {
			seenDir[d] = true
			dirs = append(dirs, d)
		}
	}
	for _, e := range extraBinDirs {
		if strings.HasPrefix(e, "~/") {
			if home == "" {
				continue
			}
			e = filepath.Join(home, e[2:])
		}
		var expanded []string
		if strings.Contains(e, "*") {
			if g, gerr := filepath.Glob(e); gerr == nil {
				expanded = g
			}
		} else {
			expanded = []string{e}
		}
		for _, d := range expanded {
			d = filepath.Clean(d)
			if !seenDir[d] {
				seenDir[d] = true
				dirs = append(dirs, d)
			}
		}
	}
	onPath := map[string]string{} // name → its dir (first wins: PATH order)
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue // a dead dir (unmounted share) can't stall the scan
		}
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") {
				continue
			}
			if _, seen := onPath[name]; seen {
				continue
			}
			// os.Stat follows symlinks — a /usr/bin symlink to a
			// real binary reports the target's mode, not the link's.
			fi, err := os.Stat(filepath.Join(dir, name))
			if err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
				continue // regular executables only — scripts/libs skipped
			}
			onPath[name] = dir
		}
	}
	// Manifest applications get a row even when not installed — the
	// modal shows curated docs regardless of the host's PATH.
	byApp := map[string]*AppEntry{}
	for name, dir := range onPath {
		byApp[name] = &AppEntry{Name: name, Path: dir, Installed: true}
	}
	srcSeen := map[string]map[string]bool{}
	for _, m := range r.List() {
		e, ok := byApp[m.Application]
		if !ok {
			e = &AppEntry{Name: m.Application}
			byApp[m.Application] = e
		}
		e.Manifests++
		if srcSeen[m.Application] == nil {
			srcSeen[m.Application] = map[string]bool{}
		}
		if !srcSeen[m.Application][m.Source] {
			srcSeen[m.Application][m.Source] = true
			e.Sources = append(e.Sources, m.Source)
		}
	}
	out := make([]AppEntry, 0, len(byApp))
	for _, e := range byApp {
		sort.Strings(e.Sources)
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		// documented first, then alphabetical — the modal's default
		// order groups apps-that-have-commands above bare names.
		if (out[i].Manifests > 0) != (out[j].Manifests > 0) {
			return out[i].Manifests > 0
		}
		return out[i].Name < out[j].Name
	})
	r.appsMu.Lock()
	r.apps, r.appsAt, r.exePath = out, time.Now(), onPath
	r.appsMu.Unlock()
}

// ResolveExe maps a bare exe name to an absolute path — LookPath
// first (respects PATH order), then the inventory's dir map so
// binaries living in extraBinDirs (outside the daemon's PATH) still
// scrape. Returns "" when unresolvable.
func (r *Registry) ResolveExe(exe string) string {
	if r.placement.Nsenter {
		return "" // container PATH is not host truth; unknown is safer than a false probe
	}
	if p, err := exec.LookPath(exe); err == nil {
		return p
	}
	r.appsMu.RLock()
	defer r.appsMu.RUnlock()
	if dir, ok := r.exePath[exe]; ok {
		return filepath.Join(dir, exe)
	}
	return ""
}

// EnsureApps blocks only the inventory consumer until the first scan has
// completed. Boot does not call it; the apps modal does. That keeps cold
// start stable while preventing the route from presenting an empty cache
// as though the host had no executables.
func (r *Registry) EnsureApps() {
	r.appsMu.RLock()
	scanned := !r.appsAt.IsZero()
	r.appsMu.RUnlock()
	if !scanned {
		r.RefreshApps()
	}
}

// Apps returns the cached inventory + when it was built.
func (r *Registry) Apps() ([]AppEntry, time.Time) {
	r.appsMu.RLock()
	defer r.appsMu.RUnlock()
	return r.apps, r.appsAt
}

// ForApplication lists one app's manifests sorted by name — the
// ?application= route's backing call.
func (r *Registry) ForApplication(app string) []*Manifest {
	var out []*Manifest
	for _, m := range r.List() {
		if m.Application == app {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
