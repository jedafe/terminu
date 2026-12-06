// Ref: .teos/sections/13-agent-bootstrap-gallery.md
// Agent bootstrap gallery API — declarative catalog status merge, one-tap
// profile launch, and visible-terminal install sessions.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/agentcatalog"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"golang.org/x/sys/unix"
)

const catalogInstallPrefix = "install "

type catalogMethodOut struct {
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	Argv      []string `json:"argv,omitempty"`
	Copy      string   `json:"copy,omitempty"`
	Notes     string   `json:"notes,omitempty"`
	Platforms []string `json:"platforms,omitempty"`
	Mutable   bool     `json:"mutable,omitempty"`
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
}

type catalogEntryOut struct {
	ID               string              `json:"id"`
	Kind             string              `json:"kind"`
	Name             string              `json:"name"`
	Tool             string              `json:"tool,omitempty"`
	Publisher        string              `json:"publisher,omitempty"`
	Description      string              `json:"description,omitempty"`
	Executables      []string            `json:"executables,omitempty"`
	Runtime          string              `json:"runtime,omitempty"`
	Model            string              `json:"model,omitempty"`
	Size             string              `json:"size,omitempty"`
	License          string              `json:"license,omitempty"`
	Requirements     string              `json:"requirements,omitempty"`
	MinFreeGB        int                 `json:"min_free_gb,omitempty"`
	ReviewedAt       string              `json:"reviewed_at,omitempty"`
	DiskFreeGB       float64             `json:"disk_free_gb,omitempty"`
	Logo             agentcatalog.Logo   `json:"logo"`
	Links            agentcatalog.Links  `json:"links"`
	Launch           agentcatalog.Launch `json:"launch"`
	Install          []catalogMethodOut  `json:"install"`
	Source           string              `json:"source"`
	Installed        bool                `json:"installed"`
	Running          bool                `json:"running"`
	RuntimeInstalled bool                `json:"runtime_installed,omitempty"`
	ModelInstalled   bool                `json:"model_installed,omitempty"`
	Unverified       bool                `json:"unverified,omitempty"`
	ProfileID        int64               `json:"profile_id,omitempty"`
}

func (s *Server) loadAgentCatalog() ([]*agentcatalog.Entry, error) {
	// The catalog is small local YAML. Loading per request keeps operator
	// overlay fixes/additions live and prevents a transient invalid file from
	// wedging the gallery until daemon restart.
	path := ""
	if s.cfg != nil {
		path = s.cfg.AgentsCatalog
	}
	return agentcatalog.Load(path)
}

func (s *Server) galleryEnabled() bool {
	return s.cfg != nil && s.cfg.AgentsEnabled
}

func catalogEntryIndex(entries []*agentcatalog.Entry) map[string]*agentcatalog.Entry {
	out := make(map[string]*agentcatalog.Entry, len(entries))
	for _, e := range entries {
		out[e.ID] = e
	}
	return out
}

func liveSessionState(st domain.SessionState) bool {
	switch st {
	case domain.StateStarting, domain.StateWorking, domain.StateWaitingForInput, domain.StateUndetectable, domain.StateDetached:
		return true
	}
	return false
}

func sameArgv(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func profileForEntry(profiles []gen.LaunchProfile, e *agentcatalog.Entry) int64 {
	// Exact launch identity wins. Tool-only fallback is a convenience for
	// user-customized agent profiles, but must not shadow an exact match.
	if len(e.Launch.Argv) > 0 {
		for _, row := range profiles {
			if p := rowToProfile(row); sameArgv(p.Argv, e.Launch.Argv) {
				return p.ID
			}
		}
	}
	if e.Tool != "" {
		for _, row := range profiles {
			if p := rowToProfile(row); p.Tool == e.Tool {
				return p.ID
			}
		}
	}
	return 0
}

func argvHas(argv []string, want string) bool {
	for _, a := range argv {
		if a == want {
			return true
		}
	}
	return false
}

func entryRunning(e *agentcatalog.Entry, sessions []domain.Session, agentTools map[string]bool) bool {
	if e.Tool != "" && agentTools[e.Tool] {
		return true
	}
	for _, sess := range sessions {
		if !liveSessionState(sess.State) {
			continue
		}
		// A catalog install terminal runs the runtime binary with the model
		// token in argv (ollama pull <model>, lms get <model>) — that is a
		// download, not the model running, and must not light up the row.
		if strings.HasPrefix(sess.Name, catalogInstallPrefix) {
			continue
		}
		if e.Tool != "" && sess.Tool == e.Tool {
			return true
		}
		if len(sess.Argv) == 0 {
			continue
		}
		exe := filepath.Base(sess.Argv[0])
		matchExe := false
		for _, x := range e.Executables {
			if exe == x {
				matchExe = true
				break
			}
		}
		if !matchExe && len(e.Launch.Argv) > 0 && exe == filepath.Base(e.Launch.Argv[0]) {
			matchExe = true
		}
		if !matchExe {
			continue
		}
		if e.Kind == "model" && !argvHas(sess.Argv, e.Model) {
			continue
		}
		return true
	}
	return false
}

func platformOK(platforms []string) bool {
	if len(platforms) == 0 {
		return true
	}
	for _, p := range platforms {
		if p == goruntime.GOOS {
			return true
		}
	}
	return false
}

func expandCatalogHome(s *Server, exe string) string {
	if !strings.HasPrefix(exe, "~/") || s.cfg == nil {
		return exe
	}
	home := s.cfg.HostPlacement().Home()
	if home == "" {
		return exe
	}
	return filepath.Join(home, exe[2:])
}

func executableFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

// catalogExecutableAvailable resolves the session-user forms the catalog
// supports: bare PATH/inventory names, absolute paths, and ~/ paths relative
// to the effective session user's home. nsenter remains unknown rather than
// falsely consulting container filesystem truth.
func catalogExecutableAvailable(s *Server, exe string, inventory map[string]string) bool {
	exe = expandCatalogHome(s, exe)
	if strings.ContainsAny(exe, `/\`) {
		if s.cfg != nil && s.cfg.HostPlacement().Nsenter {
			return true
		}
		return executableFile(exe)
	}
	if inventory != nil {
		if _, ok := inventory[exe]; ok {
			return true
		}
	}
	if s.reg != nil && s.reg.ResolveExe(exe) != "" {
		return true
	}
	return s.cfg != nil && s.cfg.HostPlacement().Nsenter
}

func diskFreeGB(path string) (float64, bool) {
	if path == "" {
		return 0, false
	}
	// Model storage dirs often do not exist before the first download —
	// statfs then fails with ENOENT and the space check would silently
	// never fire for exactly the first-time downloads it exists to guard.
	// A not-yet-created directory cannot be a mountpoint, so the nearest
	// existing ancestor is the filesystem the download would write to.
	// Other errors (EACCES crossing a private home) stay unknown rather
	// than reporting a possibly-different ancestor filesystem.
	for {
		var st unix.Statfs_t
		err := unix.Statfs(path, &st)
		if err == nil {
			return float64(st.Bavail) * float64(st.Bsize) / (1 << 30), true
		}
		if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTDIR) {
			return 0, false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, false
		}
		path = parent
	}
}

func methodAvailability(s *Server, e *agentcatalog.Entry, m agentcatalog.InstallMethod, inventory map[string]string, runtimeInstalled bool, freeGB float64) (bool, string) {
	if !platformOK(m.Platforms) {
		return false, "not for this platform"
	}
	if e.Kind == "model" && !runtimeInstalled {
		return false, "runtime missing"
	}
	if len(m.Argv) == 0 {
		return true, "copy-only"
	}
	if e.Kind == "model" && e.MinFreeGB > 0 && freeGB >= 0 && freeGB < float64(e.MinFreeGB) {
		return false, "insufficient disk space"
	}
	exe := m.Argv[0]
	if catalogExecutableAvailable(s, exe, inventory) {
		return true, ""
	}
	return false, exe + " missing"
}

func compactModelToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func ollamaModelInstalled(home, model string) bool {
	if home == "" {
		return false
	}
	name, tag, _ := strings.Cut(model, ":")
	if tag == "" {
		tag = "latest"
	}
	owner := "library"
	if i := strings.LastIndex(name, "/"); i >= 0 {
		owner, name = name[:i], name[i+1:]
	}
	rel := filepath.Join("models", "manifests", "registry.ollama.ai", owner, name, tag)
	roots := []string{}
	if home != "" {
		roots = append(roots, filepath.Join(home, ".ollama"))
	}
	// The common Linux service install stores models under the service
	// account, not the terminal user's home.
	roots = append(roots, "/usr/share/ollama/.ollama", "/var/lib/ollama/.ollama")
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
			return true
		}
	}
	return false
}

func ollamaModelRoot(home string) string {
	for _, root := range []string{filepath.Join(home, ".ollama"), "/usr/share/ollama/.ollama", "/var/lib/ollama/.ollama"} {
		if home == "" && root == filepath.Join(home, ".ollama") {
			continue
		}
		if st, err := os.Stat(filepath.Join(root, "models")); err == nil && st.IsDir() {
			return root
		}
	}
	if home != "" {
		return filepath.Join(home, ".ollama")
	}
	return ""
}

func modelStoragePath(s *Server, e *agentcatalog.Entry) string {
	if s.cfg == nil {
		return ""
	}
	home := s.cfg.HostPlacement().Home()
	if e.Runtime == "ollama" {
		return ollamaModelRoot(home)
	}
	if e.Runtime == "lmstudio" {
		return filepath.Join(home, ".lmstudio", "models")
	}
	return home
}

// lmStudioScanTokens walks the LM Studio model store once within the
// depth/cost budget and collects compacted basenames — one scan then serves
// every lmstudio model recipe in the catalog instead of one walk per model.
func lmStudioScanTokens(root string) []string {
	var out []string
	walked := 0
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return filepath.SkipDir
		}
		walked++
		if walked > 5000 {
			return filepath.SkipAll
		}
		rel, relErr := filepath.Rel(root, path)
		depth := 0
		if relErr == nil && rel != "." {
			depth = strings.Count(rel, string(filepath.Separator)) + 1
		}
		if d.IsDir() && depth >= 3 {
			return filepath.SkipDir
		}
		if tok := compactModelToken(filepath.Base(path)); tok != "" {
			out = append(out, tok)
		}
		return nil
	})
	return out
}

func lmStudioMatchTokens(tokens []string, model string) bool {
	want := compactModelToken(model)
	if want == "" {
		return false
	}
	for _, tok := range tokens {
		if strings.Contains(tok, want) {
			return true
		}
	}
	return false
}

// lmStudioModelInstalled is the uncached one-shot form — tests and probes;
// the server path goes through the shared cached scan.
func lmStudioModelInstalled(home, model string) bool {
	if home == "" {
		return false
	}
	return lmStudioMatchTokens(lmStudioScanTokens(filepath.Join(home, ".lmstudio", "models")), model)
}

// lmScanResult is the shared LM Studio model-store scan. §13: scans are
// depth/cost bounded and briefly cached, invalidated when a catalog install
// terminal exits.
type lmScanResult struct {
	home   string
	tokens []string
	at     time.Time
}

const modelScanTTL = 15 * time.Second

func (s *Server) lmStudioTokensCached(home string) []string {
	now := time.Now()
	s.modelScanMu.Lock()
	if s.lmScan != nil && s.lmScan.home == home && now.Sub(s.lmScan.at) < modelScanTTL {
		tokens := s.lmScan.tokens
		s.modelScanMu.Unlock()
		return tokens
	}
	s.modelScanMu.Unlock()
	tokens := lmStudioScanTokens(filepath.Join(home, ".lmstudio", "models"))
	s.modelScanMu.Lock()
	s.lmScan = &lmScanResult{home: home, tokens: tokens, at: now}
	s.modelScanMu.Unlock()
	return tokens
}

func modelInstalledOnDisk(s *Server, e *agentcatalog.Entry) bool {
	if e.Kind != "model" || s.cfg == nil {
		return false
	}
	// nsenter: detection means scanning the session user's filesystem, but
	// the container's mount namespace is not host truth — unknowable stays
	// not-detected and the unverified flag carries that to the UI, rather
	// than reporting container-local noise as host state.
	if s.cfg.HostPlacement().Nsenter {
		return false
	}
	home := s.cfg.HostPlacement().Home()
	switch e.Runtime {
	case "ollama":
		// Exact manifest-path stats are cheap enough to stay uncached.
		return ollamaModelInstalled(home, e.Model)
	case "lmstudio":
		if home == "" {
			return false
		}
		return lmStudioMatchTokens(s.lmStudioTokensCached(home), e.Model)
	}
	return false
}

func (s *Server) invalidateModelScan() {
	s.modelScanMu.Lock()
	s.lmScan = nil
	s.modelScanMu.Unlock()
}

func (s *Server) catalogView(r *http.Request) ([]catalogEntryOut, error) {
	entries, err := s.loadAgentCatalog()
	if err != nil {
		return nil, err
	}
	s.reg.EnsureApps()
	apps, _ := s.reg.Apps()
	inventory := map[string]string{}
	for _, a := range apps {
		if a.Installed {
			inventory[a.Name] = a.Path
		}
	}
	profiles, err := s.q.ListProfiles(r.Context())
	if err != nil {
		return nil, err
	}
	sessions, err := s.mgr.List(r.Context())
	if err != nil {
		return nil, err
	}
	agentTools := map[string]bool{}
	for _, a := range s.mgr.Agents() {
		if a.Tool != "" {
			agentTools[a.Tool] = true
		}
	}
	byID := catalogEntryIndex(entries)
	freeGB := -1.0
	out := make([]catalogEntryOut, 0, len(entries))
	for _, e := range entries {
		installed := false
		for _, x := range e.Executables {
			if _, ok := inventory[x]; ok {
				installed = true
				break
			}
		}
		runtimeInstalled := false
		if e.Kind == "model" {
			if rt := byID[e.Runtime]; rt != nil {
				for _, x := range rt.Executables {
					if _, ok := inventory[x]; ok {
						runtimeInstalled = true
						break
					}
				}
			}
		}
		entryFreeGB := freeGB
		if e.Kind == "model" && s.cfg != nil && !s.cfg.HostPlacement().Nsenter {
			if free, ok := diskFreeGB(modelStoragePath(s, e)); ok {
				entryFreeGB = free
			}
		}
		row := catalogEntryOut{
			ID: e.ID, Kind: e.Kind, Name: e.Name, Tool: e.Tool,
			Publisher: e.Publisher, Description: e.Description,
			Executables: e.Executables, Runtime: e.Runtime, Model: e.Model,
			Size: e.Size, License: e.License, Requirements: e.Requirements, MinFreeGB: e.MinFreeGB, ReviewedAt: e.ReviewedAt, Logo: e.Logo, Links: e.Links, Launch: e.Launch,
			Source: e.Source, Installed: installed, Running: entryRunning(e, sessions, agentTools),
			RuntimeInstalled: runtimeInstalled, ModelInstalled: modelInstalledOnDisk(s, e), DiskFreeGB: max(entryFreeGB, 0), Unverified: s.cfg != nil && s.cfg.HostPlacement().Nsenter, ProfileID: profileForEntry(profiles, e),
		}
		for _, m := range e.Install {
			avail, reason := methodAvailability(s, e, m, inventory, runtimeInstalled, entryFreeGB)
			row.Install = append(row.Install, catalogMethodOut{
				ID: m.ID, Label: m.Label, Argv: m.Argv, Copy: m.Copy,
				Notes: m.Notes, Platforms: m.Platforms, Mutable: m.Mutable,
				Available: avail, Reason: reason,
			})
		}
		out = append(out, row)
	}
	return out, nil
}

// agentCatalog is GET /api/agent-catalog — status-merged catalog entries.
func (s *Server) agentCatalog(w http.ResponseWriter, r *http.Request) {
	if !s.galleryEnabled() {
		writeJSON(w, 200, map[string]any{"enabled": false, "entries": []any{}})
		return
	}
	if _, err := s.loadAgentCatalog(); err != nil {
		// Operator catalog mistakes must be visible without leaking paths or
		// YAML detail to every authenticated user. Mutations still fail closed.
		slog.Error("agent catalog invalid", "err", err)
		writeJSON(w, 200, map[string]any{"enabled": true, "entries": []any{}, "catalog_error": true})
		return
	}
	entries, err := s.catalogView(r)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"enabled": true, "entries": entries, "count": len(entries)})
}

func catalogEntryByID(entries []*agentcatalog.Entry, id string) *agentcatalog.Entry {
	for _, e := range entries {
		if e.ID == id {
			return e
		}
	}
	return nil
}

func resolveCatalogExecutable(s *Server, argv []string) []string {
	out := append([]string(nil), argv...)
	if len(out) == 0 {
		return out
	}
	out[0] = expandCatalogHome(s, out[0])
	if strings.ContainsAny(out[0], `/\`) || s.reg == nil {
		return out
	}
	if p := s.reg.ResolveExe(out[0]); p != "" {
		out[0] = p
	}
	return out
}

// catalogLaunchExecutableKnown applies the same installed/truth boundary the
// gallery displays before materializing a profile. It prevents direct API
// calls from leaving orphan profiles for executables that cannot launch in
// placements where local truth is meaningful; nsenter remains unknown.
func catalogLaunchExecutableKnown(s *Server, e *agentcatalog.Entry) bool {
	if len(e.Launch.Argv) == 0 || s.cfg != nil && s.cfg.HostPlacement().Nsenter {
		return true
	}
	if s.reg == nil {
		return false
	}
	s.reg.EnsureApps()
	apps, _ := s.reg.Apps()
	inventory := map[string]string{}
	for _, a := range apps {
		if a.Installed {
			inventory[a.Name] = a.Path
		}
	}
	argv := resolveCatalogExecutable(s, e.Launch.Argv)
	if len(argv) == 0 {
		return false
	}
	return catalogExecutableAvailable(s, argv[0], inventory)
}

func createCatalogProfile(ctx context.Context, s *Server, e *agentcatalog.Entry) (gen.LaunchProfile, error) {
	vars := make([]profileVariant, 0, len(e.Launch.Variants))
	for _, v := range e.Launch.Variants {
		vars = append(vars, profileVariant{Name: v.Name, Argv: v.Argv})
	}
	in := profileIn{
		Name: &e.Name, Tool: &e.Tool, Argv: &e.Launch.Argv,
		Env: &e.Launch.Env, Cwd: &e.Launch.Cwd, ResumeCmd: &e.Launch.ResumeCmd,
		Shell: &e.Launch.Shell, Variants: &vars,
	}
	name, argv, envJSON, cwd, resumeJSON, shell, variantsJSON, err := validateProfile(in)
	if err != nil {
		return gen.LaunchProfile{}, err
	}
	if argv == nil {
		argv = []string{}
	}
	ab, _ := json.Marshal(argv)
	tool := e.Tool
	if tool == "" && e.Kind == "agent" {
		tool = toolOf(profileOut{Argv: argv, Variants: vars})
	}
	return s.q.CreateProfile(ctx, gen.CreateProfileParams{
		Name: name, Tool: tool, Argv: string(ab), Env: envJSON,
		Cwd: cwd, ResumeCmd: resumeJSON, Shell: shell, Variants: variantsJSON,
	})
}

func (s *Server) spawnCatalogProfile(w http.ResponseWriter, r *http.Request, prof profileOut, variant string, resume bool, cols, rows int, cwd, name string, createdProfile bool) {
	argv, wrap, err := resolveLaunchArgv(prof, variant, resume)
	if err != nil {
		writeErr(w, 404, "variant_not_found", "no such profile variant")
		return
	}
	if len(argv) == 0 && prof.Shell == "" {
		writeErr(w, 400, "bad_request", "profile has no argv")
		return
	}
	if cwd == "" {
		cwd = prof.Cwd
	}
	if name == "" {
		name = prof.Name
	}
	p := principal(r)
	op := broker.Op{Actor: p, Action: "agent.launch", Target: "local", Risk: broker.RiskControlled}
	if err := s.br.Check(op); err != nil {
		writeErr(w, 403, "action_restricted", "role may not launch agents")
		return
	}
	req := domain.SpawnRequest{
		Name: name, Cwd: cwd, Env: prof.Env, Cols: cols, Rows: rows, Tool: prof.Tool,
	}
	if len(argv) > 0 {
		req.Argv = resolveCatalogExecutable(s, argv)
		req.Wrap = wrap
	} else {
		req.Shell = prof.Shell
	}
	plan, err := s.mgr.PlanSpawn(req)
	if err != nil {
		s.writeSpawnError(w, err)
		return
	}
	op.Target = plan.Target()
	op.Argv = plan.AuditArgv()
	var rec *domain.Session
	err = s.br.Execute(r.Context(), op, func() error {
		var serr error
		rec, serr = s.mgr.SpawnPlanned(r.Context(), plan)
		return serr
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not launch agents")
		return
	}
	if err != nil {
		s.writeSpawnError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"session": rec, "profile_id": prof.ID, "argv": argv, "created_profile": createdProfile})
}

// launchCatalogEntry is POST /api/agent-catalog/{id}/launch — materialize
// the profile when needed, then use the ordinary brokered launch mechanics.
func (s *Server) launchCatalogEntry(w http.ResponseWriter, r *http.Request) {
	if !s.galleryEnabled() {
		writeErr(w, 404, "not_found", "agent gallery disabled")
		return
	}
	var body struct {
		Variant string `json:"variant"`
		Resume  bool   `json:"resume"`
		Force   bool   `json:"force"`
		Cols    int    `json:"cols"`
		Rows    int    `json:"rows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, 400, "bad_request", "invalid JSON")
		return
	}
	entries, err := s.loadAgentCatalog()
	if err != nil {
		s.internalErr(w, err)
		return
	}
	e := catalogEntryByID(entries, r.PathValue("id"))
	if e == nil {
		writeErr(w, 404, "catalog_entry_not_found", "no such catalog entry")
		return
	}
	if len(e.Launch.Argv) == 0 && e.Launch.Shell == "" {
		writeErr(w, 400, "bad_request", "catalog entry has no launch")
		return
	}
	unverified := s.cfg != nil && s.cfg.HostPlacement().Nsenter
	if e.Kind == "model" && !body.Force && !unverified && !modelInstalledOnDisk(s, e) {
		writeErr(w, 409, "model_not_installed", "model is not detected locally — pull/download it first or launch with force")
		return
	}
	// Authorize before any mutation: a role-denied launch must not leave
	// a materialized profile behind — §13's no-orphan-profiles contract
	// covers rejected spawns, not just missing executables.
	p := principal(r)
	if err := s.br.Check(broker.Op{Actor: p, Action: "agent.launch", Target: "local", Risk: broker.RiskControlled}); err != nil {
		writeErr(w, 403, "action_restricted", "role may not launch agents")
		return
	}
	// Match-or-materialize under the mutex: two concurrent first launches
	// of the same entry otherwise both miss the match and both insert a
	// profile row.
	row, created, exeMissing, err := func() (gen.LaunchProfile, bool, bool, error) {
		s.catalogProfileMu.Lock()
		defer s.catalogProfileMu.Unlock()
		profiles, err := s.q.ListProfiles(r.Context())
		if err != nil {
			return gen.LaunchProfile{}, false, false, err
		}
		if profileID := profileForEntry(profiles, e); profileID != 0 {
			row, err := s.q.GetProfile(r.Context(), profileID)
			return row, false, false, err
		}
		if !catalogLaunchExecutableKnown(s, e) {
			return gen.LaunchProfile{}, false, true, nil
		}
		row, err := createCatalogProfile(r.Context(), s, e)
		return row, err == nil, false, err
	}()
	if exeMissing {
		writeErr(w, 400, "bad_request", "launch executable is not installed")
		return
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "profile_not_found", "no such profile")
			return
		}
		s.internalErr(w, err)
		return
	}
	prof := rowToProfile(row)
	s.spawnCatalogProfile(w, r, prof, body.Variant, body.Resume, body.Cols, body.Rows, "", "", created)
}

// installCatalogEntry is POST /api/agent-catalog/{id}/install — visible,
// brokered terminal execution of one curated structured argv recipe.
func (s *Server) installCatalogEntry(w http.ResponseWriter, r *http.Request) {
	if !s.galleryEnabled() {
		writeErr(w, 404, "not_found", "agent gallery disabled")
		return
	}
	var body struct {
		Method string `json:"method"`
		Cols   int    `json:"cols"`
		Rows   int    `json:"rows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, 400, "bad_request", "invalid JSON")
		return
	}
	entries, err := s.loadAgentCatalog()
	if err != nil {
		s.internalErr(w, err)
		return
	}
	e := catalogEntryByID(entries, r.PathValue("id"))
	if e == nil {
		writeErr(w, 404, "catalog_entry_not_found", "no such catalog entry")
		return
	}
	var method *agentcatalog.InstallMethod
	for i := range e.Install {
		if e.Install[i].ID == body.Method {
			method = &e.Install[i]
			break
		}
	}
	if method == nil {
		writeErr(w, 404, "install_method_not_found", "no such install method")
		return
	}
	if len(method.Argv) == 0 || !platformOK(method.Platforms) {
		writeErr(w, 409, "install_method_unavailable", "install method is not executable on this host")
		return
	}
	if e.Kind == "model" {
		runtimeInstalled := false
		if rt := catalogEntryByID(entries, e.Runtime); rt != nil {
			for _, exe := range rt.Executables {
				if s.reg.ResolveExe(exe) != "" {
					runtimeInstalled = true
					break
				}
			}
		}
		if !runtimeInstalled && (s.cfg == nil || !s.cfg.HostPlacement().Nsenter) {
			writeErr(w, 409, "install_method_unavailable", "required runtime is not installed")
			return
		}
	}
	if e.Kind == "model" && e.MinFreeGB > 0 && (s.cfg == nil || !s.cfg.HostPlacement().Nsenter) {
		home := ""
		if s.cfg != nil {
			home = modelStoragePath(s, e)
		}
		if free, ok := diskFreeGB(home); ok && free < float64(e.MinFreeGB) {
			writeErr(w, 409, "install_method_unavailable", "insufficient disk space for model download")
			return
		}
	}
	argv := resolveCatalogExecutable(s, method.Argv)
	if s.cfg == nil || !s.cfg.HostPlacement().Nsenter {
		if !catalogExecutableAvailable(s, argv[0], nil) {
			writeErr(w, 409, "install_method_unavailable", method.Argv[0]+" is not installed")
			return
		}
	}
	p := principal(r)
	op := broker.Op{Actor: p, Action: "agent.install", Target: "local", Risk: broker.RiskControlled}
	if err := s.br.Check(op); err != nil {
		writeErr(w, 403, "action_restricted", "role may not install agents")
		return
	}
	req := domain.SpawnRequest{
		Name: catalogInstallPrefix + e.Name, Argv: argv, Cols: body.Cols, Rows: body.Rows,
	}
	plan, err := s.mgr.PlanSpawn(req)
	if err != nil {
		s.writeSpawnError(w, err)
		return
	}
	op.Target = plan.Target()
	op.Argv = plan.AuditArgv()
	var rec *domain.Session
	err = s.br.Execute(r.Context(), op, func() error {
		var serr error
		rec, serr = s.mgr.SpawnPlanned(r.Context(), plan)
		return serr
	})
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, 403, "action_restricted", "role may not install agents")
		return
	}
	if err != nil {
		s.writeSpawnError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{
		"session": rec, "entry_id": e.ID, "method": method.ID, "argv": argv,
	})
}
