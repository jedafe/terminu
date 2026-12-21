// Ref: .teos/sections/16-project-os.md — Project OS registry/routes.
// Operational grouping and scan state only: repository canon stays in the
// project root, and no route in this file schedules, locks, or controls agents.
package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	pathpkg "path"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/files"
	"github.com/jedafe/terminu/internal/projectos"
	"github.com/jedafe/terminu/internal/session"
)

type projectSurface struct {
	local         *files.Local
	scanLimits    projectos.ScanLimits
	corpusMaxByte int64
}

// SetProjects wires Project OS against the same confined local provider as
// the file manager. nil local is honest empty-registry operation: existing
// rows remain readable, but root-dependent mutation/scanning refuses.
func (s *Server) SetProjects(local *files.Local, scanMaxFiles, scanMaxFileKB, scanMaxTotalKB, corpusMaxKB int) {
	s.projects = &projectSurface{
		local: local,
		scanLimits: projectos.ScanLimits{
			MaxFiles: int64(scanMaxFiles), MaxFileBytes: int64(scanMaxFileKB) * 1024,
			MaxTotalBytes: int64(scanMaxTotalKB) * 1024,
		},
		corpusMaxByte: int64(corpusMaxKB) * 1024,
	}
}

func (s *Server) projectsEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.ProjectsEnabled && s.projects != nil
}

func (s *Server) requireProjects(w http.ResponseWriter) bool {
	if !s.projectsEnabled() {
		writeErr(w, http.StatusNotFound, "project_not_found", "project OS is not enabled")
		return false
	}
	return true
}

func (s *Server) requireProjectLocal(w http.ResponseWriter) bool {
	if !s.requireProjects(w) {
		return false
	}
	if s.projects.local == nil {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", "no local file roots are declared")
		return false
	}
	return true
}

// checkProjectMutation applies the broker's role gate before validating or
// executing a mutation. Execute still performs the authoritative check and
// audit pair; this early half merely keeps viewers from receiving input-
// validation truth on operations they can never perform.
func (s *Server) checkProjectMutation(w http.ResponseWriter, r *http.Request, action string, risk broker.Risk, message string) bool {
	if err := s.br.Check(broker.Op{Actor: principal(r), Action: action, Risk: risk}); err != nil {
		writeErr(w, http.StatusForbidden, "action_restricted", message)
		return false
	}
	return true
}

func newProjectID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func jsonStringList(v string) []string {
	var out []string
	if json.Valid([]byte(v)) {
		_ = json.Unmarshal([]byte(v), &out)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func jsonStringMap(v string) map[string]string {
	out := map[string]string{}
	if json.Valid([]byte(v)) {
		_ = json.Unmarshal([]byte(v), &out)
	}
	return out
}

func mustJSON(v any) string {
	rv := reflect.ValueOf(v)
	if rv.IsValid() {
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			if rv.Kind() == reflect.Slice && rv.IsNil() {
				return "[]"
			}
		case reflect.Map:
			if rv.IsNil() {
				return "{}"
			}
		}
	}
	body, _ := json.Marshal(v)
	return string(body)
}

func projectInputFromRow(row gen.Project) projectos.Input {
	return projectos.Input{
		Name: row.Name, Purpose: row.Purpose, Stage: row.Stage, RepoState: row.RepoState,
		Rigor: row.Rigor, CorpusDir: row.CorpusDir, RootPath: row.RootPath,
		Stack: jsonStringMap(row.StackJson), Agents: jsonStringList(row.AgentsJson),
		Surfaces: jsonStringList(row.SurfacesJson), Bridges: jsonStringList(row.BridgesJson),
		Evidence: jsonStringList(row.EvidenceJson), OpenQuestions: jsonStringList(row.OpenQuestionsJson),
	}
}

type projectOut struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Purpose          string            `json:"purpose"`
	Stage            string            `json:"stage"`
	RepoState        string            `json:"repo_state"`
	Rigor            string            `json:"rigor"`
	CorpusDir        string            `json:"corpus_dir"`
	Instance         string            `json:"instance"`
	RootPath         string            `json:"root_path"`
	RootKey          string            `json:"root_key"`
	Stack            map[string]string `json:"stack"`
	Agents           []string          `json:"agents"`
	Surfaces         []string          `json:"surfaces"`
	Bridges          []string          `json:"bridges"`
	Evidence         []string          `json:"evidence"`
	OpenQuestions    []string          `json:"open_questions"`
	CreatedBy        string            `json:"created_by"`
	CreatedAt        string            `json:"created_at"`
	UpdatedAt        string            `json:"updated_at"`
	SessionCount     int64             `json:"session_count,omitempty"`
	NeedsYouCount    int64             `json:"needs_you_count,omitempty"`
	ActiveScopeCount int64             `json:"active_scope_count,omitempty"`
	OverlapCount     int64             `json:"overlap_count,omitempty"`
	HealthState      string            `json:"health_state,omitempty"`
	HealthCapped     bool              `json:"health_capped,omitempty"`
	HealthHigh       int64             `json:"health_high_count,omitempty"`
	HealthMedium     int64             `json:"health_medium_count,omitempty"`
	HealthLow        int64             `json:"health_low_count,omitempty"`
	HealthInfo       int64             `json:"health_info_count,omitempty"`
	HealthAt         string            `json:"health_at,omitempty"`
}

func projectRowOut(row gen.Project) projectOut {
	return projectOut{
		ID: row.ID, Name: row.Name, Purpose: row.Purpose, Stage: row.Stage,
		RepoState: row.RepoState, Rigor: row.Rigor, CorpusDir: row.CorpusDir,
		Instance: row.Instance, RootPath: row.RootPath, RootKey: row.RootKey,
		Stack: jsonStringMap(row.StackJson), Agents: jsonStringList(row.AgentsJson),
		Surfaces: jsonStringList(row.SurfacesJson), Bridges: jsonStringList(row.BridgesJson),
		Evidence: jsonStringList(row.EvidenceJson), OpenQuestions: jsonStringList(row.OpenQuestionsJson),
		CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

type scopeOut struct {
	ID          string   `json:"id"`
	ProjectID   string   `json:"project_id"`
	SessionID   string   `json:"session_id"`
	TaskRef     string   `json:"task_ref"`
	ScopeText   string   `json:"scope_text"`
	Paths       []string `json:"paths"`
	Status      string   `json:"status"`
	DeclaredBy  string   `json:"declared_by"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	CompletedAt string   `json:"completed_at,omitempty"`
}

func scopeRowOut(row gen.ProjectScope) scopeOut {
	out := scopeOut{
		ID: row.ID, ProjectID: row.ProjectID, SessionID: row.SessionID,
		TaskRef: row.TaskRef, ScopeText: row.ScopeText, Paths: jsonStringList(row.PathsJson),
		Status: row.Status, DeclaredBy: row.DeclaredBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if row.CompletedAt.Valid {
		out.CompletedAt = row.CompletedAt.String
	}
	return out
}

type healthOut struct {
	ID           string              `json:"id"`
	ProjectID    string              `json:"project_id"`
	TriggerKind  string              `json:"trigger_kind"`
	State        string              `json:"state"`
	FileCount    int64               `json:"file_count"`
	ByteCount    int64               `json:"byte_count"`
	Capped       bool                `json:"capped"`
	Findings     []projectos.Finding `json:"findings"`
	RepairPrompt string              `json:"repair_prompt"`
	Error        string              `json:"error,omitempty"`
	StartedAt    string              `json:"started_at"`
	FinishedAt   string              `json:"finished_at"`
}

func healthRowOut(row gen.ProjectHealthRun) healthOut {
	findings := []projectos.Finding{}
	if json.Valid([]byte(row.FindingsJson)) {
		_ = json.Unmarshal([]byte(row.FindingsJson), &findings)
	}
	return healthOut{
		ID: row.ID, ProjectID: row.ProjectID, TriggerKind: row.TriggerKind, State: row.State,
		FileCount: row.FileCount, ByteCount: row.ByteCount, Capped: row.Capped != 0,
		Findings: findings, RepairPrompt: row.RepairPrompt, Error: row.Error,
		StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
	}
}

type overlapOut struct {
	ScopeA   string `json:"scope_a"`
	ScopeB   string `json:"scope_b"`
	SessionA string `json:"session_a"`
	SessionB string `json:"session_b"`
	PathA    string `json:"path_a"`
	PathB    string `json:"path_b"`
}

func projectOverlapWarnings(rows []gen.ProjectScope) []overlapOut {
	type one struct {
		row  gen.ProjectScope
		path string
	}
	active := []one{}
	for _, row := range rows {
		for _, p := range projectos.NormalizeScopePaths(jsonStringList(row.PathsJson)) {
			active = append(active, one{row: row, path: p})
		}
	}
	out := []overlapOut{}
	for i := 0; i < len(active); i++ {
		for j := i + 1; j < len(active); j++ {
			a, b := active[i], active[j]
			if a.row.SessionID == b.row.SessionID {
				continue
			}
			if projectos.PathsOverlap(a.path, b.path) {
				out = append(out, overlapOut{
					ScopeA: a.row.ID, ScopeB: b.row.ID, SessionA: a.row.SessionID,
					SessionB: b.row.SessionID, PathA: a.path, PathB: b.path,
				})
			}
		}
	}
	return out
}

func (s *Server) getProjectRow(w http.ResponseWriter, r *http.Request) (gen.Project, bool) {
	row, err := s.q.GetProject(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "project_not_found", "no such project")
		} else {
			s.internalErr(w, err)
		}
		return gen.Project{}, false
	}
	return row, true
}

func normalizeProjectRoot(root string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" || len(root) > 4096 || !strings.HasPrefix(root, "/") || strings.Contains(root, "\\") {
		return "", fmt.Errorf("root must be a provider-relative absolute POSIX path")
	}
	clean := pathpkg.Clean(root)
	if clean != root {
		return "", fmt.Errorf("root must be normalized POSIX spelling")
	}
	rest := strings.TrimPrefix(root, "/")
	alias, rel, _ := strings.Cut(rest, "/")
	if alias == "" || alias == "." || alias == ".." {
		return "", fmt.Errorf("root has no valid local alias")
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("project root may not contain traversal")
		}
	}
	return root, nil
}

func (s *Server) validateProjectRoot(r *http.Request, root string) (string, error) {
	root, err := normalizeProjectRoot(root)
	if err != nil {
		return "", err
	}
	alias, _, _ := strings.Cut(strings.TrimPrefix(root, "/"), "/")
	if _, err := s.projects.local.Stat(r.Context(), "/"+alias); err != nil {
		return "", fmt.Errorf("project root uses an undeclared or unavailable local alias")
	}
	return root, nil
}

func healthSeverityCounts(findings []projectos.Finding) (high, medium, low, info int64) {
	for _, f := range findings {
		switch f.Severity {
		case "high":
			high++
		case "medium":
			medium++
		case "low":
			low++
		case "info":
			info++
		}
	}
	return high, medium, low, info
}

// fillProjectSummary keeps list and detail summaries query-derived and
// identical. The full findings stay detail-only; list rows carry compact
// severity counts so the registry does not ship corpus evidence wholesale.
func (s *Server) fillProjectSummary(ctx context.Context, po *projectOut, projectID string) error {
	nullID := sql.NullString{String: projectID, Valid: true}
	var err error
	if po.SessionCount, err = s.q.CountProjectSessions(ctx, nullID); err != nil {
		return err
	}
	if po.NeedsYouCount, err = s.q.CountProjectNeedsYou(ctx, nullID); err != nil {
		return err
	}
	if po.ActiveScopeCount, err = s.q.CountProjectActiveScopes(ctx, projectID); err != nil {
		return err
	}
	active, err := s.q.ListActiveProjectScopes(ctx, projectID)
	if err != nil {
		return err
	}
	po.OverlapCount = int64(len(projectOverlapWarnings(active)))
	if hr, err := s.q.GetLatestProjectHealthRun(ctx, projectID); err == nil {
		ho := healthRowOut(hr)
		po.HealthState = ho.State
		po.HealthCapped = ho.Capped
		po.HealthAt = ho.FinishedAt
		po.HealthHigh, po.HealthMedium, po.HealthLow, po.HealthInfo = healthSeverityCounts(ho.Findings)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// listProjects is the operational registry summary. Counts are server-side
// query truth; no project metadata is ever hardcoded into the client.
func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	if !s.projectsEnabled() {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "projects": []any{}})
		return
	}
	rows, err := s.q.ListProjects(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]projectOut, 0, len(rows))
	for _, row := range rows {
		po := projectRowOut(row)
		if err := s.fillProjectSummary(r.Context(), &po, row.ID); err != nil {
			s.internalErr(w, err)
			return
		}
		out = append(out, po)
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "projects": out})
}

func (s *Server) listProjectProfiles(w http.ResponseWriter, r *http.Request) {
	if !s.projectsEnabled() {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "profiles": []any{}})
		return
	}
	profiles, err := projectos.ProfileInfos()
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "profiles": profiles})
}

type projectMetadataIn struct {
	Name          string            `json:"name"`
	Purpose       string            `json:"purpose"`
	Stage         string            `json:"stage"`
	RepoState     string            `json:"repo_state"`
	Rigor         string            `json:"rigor"`
	CorpusDir     string            `json:"corpus_dir"`
	RootPath      string            `json:"root_path"`
	Stack         map[string]string `json:"stack"`
	Agents        []string          `json:"agents"`
	Surfaces      []string          `json:"surfaces"`
	Bridges       []string          `json:"bridges"`
	Evidence      []string          `json:"evidence"`
	OpenQuestions []string          `json:"open_questions"`
}

func (in projectMetadataIn) input() projectos.Input {
	return projectos.NormalizeInput(projectos.Input{
		Name: in.Name, Purpose: in.Purpose, Stage: in.Stage, RepoState: in.RepoState,
		Rigor: in.Rigor, CorpusDir: in.CorpusDir, RootPath: in.RootPath,
		Stack: in.Stack, Agents: in.Agents, Surfaces: in.Surfaces, Bridges: in.Bridges,
		Evidence: in.Evidence, OpenQuestions: in.OpenQuestions,
	})
}

func metadataDefaults(in projectMetadataIn) projectMetadataIn {
	if strings.TrimSpace(in.Stage) == "" {
		in.Stage = "uncertain"
	}
	if strings.TrimSpace(in.RepoState) == "" {
		in.RepoState = "uncertain"
	}
	if strings.TrimSpace(in.Rigor) == "" {
		in.Rigor = projectos.RigorStandard
	}
	if strings.TrimSpace(in.CorpusDir) == "" {
		in.CorpusDir = ".project-os"
	}
	if in.Stack == nil {
		in.Stack = map[string]string{}
	}
	return in
}

func projectCreateParams(id string, in projectMetadataIn, rootKey, actor string) gen.CreateProjectParams {
	input := metadataDefaults(in).input()
	return gen.CreateProjectParams{
		ID: id, Name: input.Name, Purpose: input.Purpose,
		Stage: input.Stage, RepoState: input.RepoState, Rigor: input.Rigor, CorpusDir: input.CorpusDir,
		Instance: "local", RootPath: in.RootPath, RootKey: rootKey,
		StackJson: mustJSON(input.Stack), AgentsJson: mustJSON(input.Agents),
		SurfacesJson: mustJSON(input.Surfaces), BridgesJson: mustJSON(input.Bridges),
		EvidenceJson: mustJSON(input.Evidence), OpenQuestionsJson: mustJSON(input.OpenQuestions),
		CreatedBy: actor,
	}
}

type projectMetadataPatch struct {
	Name          *string            `json:"name"`
	Purpose       *string            `json:"purpose"`
	Stage         *string            `json:"stage"`
	RepoState     *string            `json:"repo_state"`
	Rigor         *string            `json:"rigor"`
	CorpusDir     *string            `json:"corpus_dir"`
	RootPath      *string            `json:"root_path"`
	Stack         *map[string]string `json:"stack"`
	Agents        *[]string          `json:"agents"`
	Surfaces      *[]string          `json:"surfaces"`
	Bridges       *[]string          `json:"bridges"`
	Evidence      *[]string          `json:"evidence"`
	OpenQuestions *[]string          `json:"open_questions"`
}

// metadataFromPatch merges PATCH presence exactly. In particular purpose
// may be cleared back to the honest empty/unresolved state; an omitted
// field and an explicitly empty field are different operational intents.
func metadataFromPatch(in projectMetadataPatch, row gen.Project) projectMetadataIn {
	out := projectMetadataIn{
		Name: row.Name, Purpose: row.Purpose, Stage: row.Stage, RepoState: row.RepoState,
		Rigor: row.Rigor, CorpusDir: row.CorpusDir, RootPath: row.RootPath,
		Stack: jsonStringMap(row.StackJson), Agents: jsonStringList(row.AgentsJson),
		Surfaces: jsonStringList(row.SurfacesJson), Bridges: jsonStringList(row.BridgesJson),
		Evidence: jsonStringList(row.EvidenceJson), OpenQuestions: jsonStringList(row.OpenQuestionsJson),
	}
	if in.Name != nil {
		out.Name = *in.Name
	}
	if in.Purpose != nil {
		out.Purpose = *in.Purpose
	}
	if in.Stage != nil {
		out.Stage = *in.Stage
	}
	if in.RepoState != nil {
		out.RepoState = *in.RepoState
	}
	if in.Rigor != nil {
		out.Rigor = *in.Rigor
	}
	if in.Stack != nil {
		out.Stack = *in.Stack
	}
	if in.Agents != nil {
		out.Agents = *in.Agents
	}
	if in.Surfaces != nil {
		out.Surfaces = *in.Surfaces
	}
	if in.Bridges != nil {
		out.Bridges = *in.Bridges
	}
	if in.Evidence != nil {
		out.Evidence = *in.Evidence
	}
	if in.OpenQuestions != nil {
		out.OpenQuestions = *in.OpenQuestions
	}
	return metadataDefaults(out)
}

func (s *Server) rootTargetState(r *http.Request, root string, createDirectory bool) (rootKey string, err error) {
	meta, statErr := s.projects.local.Stat(r.Context(), root)
	if statErr == nil {
		if createDirectory {
			return "", fmt.Errorf("path already exists")
		}
		if meta.Kind != files.KindDir {
			return "", fmt.Errorf("path exists but is not a directory")
		}
	} else if errors.Is(statErr, files.ErrNotExist) {
		if !createDirectory {
			return "", fmt.Errorf("directory does not exist")
		}
		parent := pathpkg.Dir(root)
		pm, pmErr := s.projects.local.Stat(r.Context(), parent)
		if pmErr != nil || pm.Kind != files.KindDir {
			return "", fmt.Errorf("parent directory must exist for project root creation")
		}
	} else {
		return "", statErr
	}
	return s.projects.local.CanonicalPath(r.Context(), root), nil
}

func (s *Server) inspectProject(w http.ResponseWriter, r *http.Request) {
	if !s.projectsEnabled() {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false, "valid": false, "existing": map[string]any{},
			"stack_evidence": []any{}, "agents": []any{}, "open_questions": []any{},
		})
		return
	}
	if s.projects.local == nil {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", "no local file roots are declared")
		return
	}
	var body struct {
		Path     string `json:"path"`
		Create   bool   `json:"create"`
		Metadata struct {
			Purpose string `json:"purpose"`
		} `json:"metadata"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	root, err := s.validateProjectRoot(r, body.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", err.Error())
		return
	}
	agents := []string{}
	if s.reg != nil {
		s.reg.EnsureApps()
		apps, _ := s.reg.Apps()
		for _, app := range apps {
			if app.Installed {
				agents = append(agents, app.Name)
			}
		}
	}
	out := projectos.Inspect(r.Context(), s.projects.local, root, body.Create, agents)
	if body.Metadata.Purpose == "" && out.Valid {
		out.OpenQuestions = append([]string{"what is the project's purpose?"}, out.OpenQuestions...)
	}
	writeJSON(w, http.StatusOK, out)
}

// createProject validates root identity before the broker, then performs the
// optional directory/workspace/profile setup inside one audited controlled op.
// Repository content is never created by this route; corpus writes are the
// separate confirmed exact-plan path.
func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjectLocal(w) {
		return
	}
	var body struct {
		projectMetadataIn
		CreateDirectory bool `json:"create_directory"`
		SetupWorkspace  bool `json:"setup_workspace"`
		SetupProfiles   bool `json:"setup_profiles"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	if !s.checkProjectMutation(w, r, "project.create", broker.RiskControlled, "role may not create projects") {
		return
	}
	meta := metadataDefaults(body.projectMetadataIn)
	root, err := s.validateProjectRoot(r, meta.RootPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", err.Error())
		return
	}
	meta.RootPath = root
	input := meta.input()
	if err := projectos.ValidateMetadata(input); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	rootKey, err := s.rootTargetState(r, root, body.CreateDirectory)
	if err != nil {
		if providerError(w, err) {
			return
		}
		writeErr(w, http.StatusBadRequest, "project_root_invalid", err.Error())
		return
	}
	if existing, err := s.q.ProjectRootExists(r.Context(), rootKey); err == nil {
		writeErr(w, http.StatusConflict, "project_conflict", "canonical project root is already registered as "+existing)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.internalErr(w, err)
		return
	}
	p := principal(r)
	id := newProjectID("prj")
	op := broker.Op{
		Actor: p, Action: "project.create", Target: "project:" + id,
		Argv: []string{root, meta.Name, strconv.FormatBool(body.CreateDirectory), strconv.FormatBool(body.SetupWorkspace), strconv.Itoa(len(meta.Agents))},
		Risk: broker.RiskControlled,
	}
	var row gen.Project
	var workspaceID int64
	profilesCreated, profilesExisting := []string{}, []string{}
	execErr := s.br.Execute(r.Context(), op, func() error {
		if body.CreateDirectory {
			if err := s.projects.local.Mkdir(r.Context(), root); err != nil {
				return err
			}
		}
		var err error
		row, err = s.q.CreateProject(r.Context(), projectCreateParams(id, meta, rootKey, p.Username))
		if err != nil {
			return err
		}
		if body.SetupWorkspace {
			if existing, err := s.q.GetWorkspaceByProject(r.Context(), sql.NullString{String: id, Valid: true}); err == nil {
				workspaceID = existing.ID
			} else {
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				name := meta.Name
				ws, cerr := s.q.CreateWorkspaceForProject(r.Context(), gen.CreateWorkspaceForProjectParams{
					Name: name, Layout: "{}", ProjectID: sql.NullString{String: id, Valid: true},
				})
				if cerr != nil && strings.Contains(cerr.Error(), "UNIQUE") {
					ws, cerr = s.q.CreateWorkspaceForProject(r.Context(), gen.CreateWorkspaceForProjectParams{
						Name: meta.Name + " project " + id[len(id)-4:], Layout: "{}", ProjectID: sql.NullString{String: id, Valid: true},
					})
				}
				if cerr != nil {
					return cerr
				}
				workspaceID = ws.ID
			}
		}
		if body.SetupProfiles {
			hostCwd, err := s.projects.local.HostPath(root)
			if err != nil {
				return err
			}
			for _, agent := range meta.Agents {
				agent = strings.TrimSpace(agent)
				if agent == "" || len(agent) > 128 {
					continue
				}
				if _, err := s.q.GetProfileByProjectTool(r.Context(), gen.GetProfileByProjectToolParams{ProjectID: sql.NullString{String: id, Valid: true}, Tool: agent}); err == nil {
					profilesExisting = append(profilesExisting, agent)
					continue
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				argv, _ := json.Marshal([]string{agent})
				if _, err := s.q.CreateProfile(r.Context(), gen.CreateProfileParams{
					Name: meta.Name + " - " + agent, Tool: agent, Argv: string(argv), Env: "{}",
					Cwd: hostCwd, ResumeCmd: "", Shell: "", Variants: "[]",
					ProjectID: sql.NullString{String: id, Valid: true},
				}); err != nil {
					return err
				}
				profilesCreated = append(profilesCreated, agent)
			}
		}
		return nil
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not create projects")
			return
		}
		if strings.Contains(execErr.Error(), "UNIQUE") {
			writeErr(w, http.StatusConflict, "project_conflict", "canonical project root is already registered")
			return
		}
		if providerError(w, execErr) {
			return
		}
		s.internalErr(w, execErr)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"project": projectRowOut(row), "workspace_id": workspaceID,
		"profiles_created": profilesCreated, "profiles_existing": profilesExisting,
	})
}

type projectSessionOut struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Tool      string `json:"tool,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (s *Server) projectDetail(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	po := projectRowOut(row)
	if err := s.fillProjectSummary(r.Context(), &po, row.ID); err != nil {
		s.internalErr(w, err)
		return
	}
	nullID := sql.NullString{String: row.ID, Valid: true}
	sessionsOut := []projectSessionOut{}
	sessionRows, err := s.q.ListSessionsByProject(r.Context(), nullID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	for _, sr := range sessionRows {
		sessionsOut = append(sessionsOut, projectSessionOut{ID: sr.ID, Name: sr.Name, State: sr.State, Tool: sr.Tool, Cwd: sr.Cwd, CreatedAt: sr.CreatedAt})
	}
	workspaceRows, err := s.q.ListWorkspacesByProject(r.Context(), nullID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	workspaces := make([]domain.Workspace, 0, len(workspaceRows))
	for _, ws := range workspaceRows {
		workspaces = append(workspaces, domain.Workspace{
			ID: ws.ID, Name: ws.Name, Layout: ws.Layout,
			LastSession: ws.LastOpenSession.String, UpdatedAt: parseT(ws.UpdatedAt), ProjectID: ws.ProjectID.String,
		})
	}
	profiles, err := s.q.ListProfilesByProject(r.Context(), nullID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	profileOuts := make([]profileOut, 0, len(profiles))
	for _, prof := range profiles {
		profileOuts = append(profileOuts, rowToProfile(prof))
	}
	scopeRows, err := s.q.ListProjectScopes(r.Context(), row.ID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	scopes := make([]scopeOut, 0, len(scopeRows))
	for _, sc := range scopeRows {
		scopes = append(scopes, scopeRowOut(sc))
	}
	var health *healthOut
	if hr, err := s.q.GetLatestProjectHealthRun(r.Context(), row.ID); err == nil {
		ho := healthRowOut(hr)
		health = &ho
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.internalErr(w, err)
		return
	}
	activeRows, err := s.q.ListActiveProjectScopes(r.Context(), row.ID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": po, "sessions": sessionsOut, "workspaces": workspaces,
		"launch_profiles": profileOuts, "scopes": scopes, "health": health,
		"overlap_warnings": projectOverlapWarnings(activeRows),
	})
}

func (s *Server) patchProject(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	if !s.checkProjectMutation(w, r, "project.update", broker.RiskControlled, "role may not update projects") {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	var in projectMetadataPatch
	if err := decodeControl(r, &in); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	if in.RootPath != nil && *in.RootPath != row.RootPath {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", "project root is immutable; create a corrected project")
		return
	}
	if in.CorpusDir != nil && *in.CorpusDir != row.CorpusDir {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", "corpus_dir is immutable; create a corrected project")
		return
	}
	merged := metadataFromPatch(in, row)
	input := merged.input()
	if err := projectos.ValidateMetadata(input); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	p := principal(r)
	op := broker.Op{Actor: p, Action: "project.update", Target: "project:" + row.ID, Argv: []string{row.ID, merged.Name}, Risk: broker.RiskControlled}
	var updated gen.Project
	execErr := s.br.Execute(r.Context(), op, func() error {
		var err error
		updated, err = s.q.UpdateProjectMetadata(r.Context(), gen.UpdateProjectMetadataParams{
			Name: input.Name, Purpose: input.Purpose,
			Stage: input.Stage, RepoState: input.RepoState, Rigor: input.Rigor,
			StackJson: mustJSON(input.Stack), AgentsJson: mustJSON(input.Agents),
			SurfacesJson: mustJSON(input.Surfaces), BridgesJson: mustJSON(input.Bridges),
			EvidenceJson: mustJSON(input.Evidence), OpenQuestionsJson: mustJSON(input.OpenQuestions),
			ID: row.ID,
		})
		return err
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not update projects")
			return
		}
		s.internalErr(w, execErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": projectRowOut(updated)})
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	if !s.checkProjectMutation(w, r, "project.delete", broker.RiskControlled, "role may not delete projects") {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "project.delete", Target: "project:" + row.ID,
		Argv: []string{row.ID, row.RootPath}, Risk: broker.RiskControlled,
	}
	execErr := s.br.Execute(r.Context(), op, func() error {
		return s.q.DeleteProject(r.Context(), row.ID)
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not delete projects")
			return
		}
		s.internalErr(w, execErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "files_untouched": true})
}

func projectPlanResponseErr(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, projectos.ErrInvalidPlan) {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return true
	}
	if errors.Is(err, projectos.ErrWriteForbidden) {
		writeErr(w, http.StatusForbidden, "project_write_forbidden", err.Error())
		return true
	}
	if providerError(w, err) {
		return true
	}
	return false
}

// planProject is pre-create dry-run machinery. It is deliberately read-tier:
// the response's exact hash plus unified diffs are the operator's review
// evidence, and no mutation capability hides behind this route.
func (s *Server) planProject(w http.ResponseWriter, r *http.Request) {
	if !s.projectsEnabled() {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "plan": nil})
		return
	}
	if s.projects.local == nil {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", "no local file roots are declared")
		return
	}
	var body struct {
		projectMetadataIn
		Overrides map[string]string `json:"overrides"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	meta := metadataDefaults(body.projectMetadataIn)
	root, err := s.validateProjectRoot(r, meta.RootPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", err.Error())
		return
	}
	meta.RootPath = root
	stat, err := s.projects.local.Stat(r.Context(), root)
	if err != nil {
		if !errors.Is(err, files.ErrNotExist) {
			if providerError(w, err) {
				return
			}
			writeErr(w, http.StatusBadRequest, "project_root_invalid", err.Error())
			return
		}
		// Pre-create planning is the greenfield review path: the not-yet-created
		// root is an empty tree only when its parent already exists as a confined
		// directory. The route still performs no mutation; if anything appears
		// before the confirmed write, server-side hash regeneration turns the
		// reviewed plan into loud stale truth.
		parent := pathpkg.Dir(root)
		pm, pmErr := s.projects.local.Stat(r.Context(), parent)
		if pmErr != nil {
			if errors.Is(pmErr, files.ErrNotExist) {
				writeErr(w, http.StatusBadRequest, "project_root_invalid", "project root parent does not exist")
				return
			}
			if providerError(w, pmErr) {
				return
			}
			writeErr(w, http.StatusBadRequest, "project_root_invalid", "project root parent is unavailable")
			return
		}
		if pm.Kind != files.KindDir {
			writeErr(w, http.StatusBadRequest, "project_root_invalid", "project root parent is not a directory")
			return
		}
	} else if stat.Kind != files.KindDir {
		writeErr(w, http.StatusBadRequest, "project_root_invalid", "project root is not a directory")
		return
	}
	plan, err := projectos.BuildPlan(r.Context(), s.projects.local, root, meta.input(), projectos.NormalizeOverrides(body.Overrides), s.projects.corpusMaxByte)
	if projectPlanResponseErr(w, err) {
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plan": plan})
}

func (s *Server) planProjectCorpus(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjectLocal(w) {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	var body struct {
		Overrides map[string]string `json:"overrides"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	plan, err := projectos.BuildPlan(r.Context(), s.projects.local, row.RootPath, projectInputFromRow(row), projectos.NormalizeOverrides(body.Overrides), s.projects.corpusMaxByte)
	if projectPlanResponseErr(w, err) {
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plan": plan})
}

// projectWriteArgv carries the spec-mandated forensic counts (§16:
// id/root/count/bytes, never content). The counters are labeled with a
// colon rather than KEY=value: the audit layer rightfully redacts every
// env-shaped assignment because spawn argv passes real environment
// through env(1) and no heuristic can prove such a value nonsensitive.
// These integers are server-generated metadata — they were never env
// assignments, so they must not wear the shape or the redactor destroys
// the exact forensic evidence the spec requires.
func projectWriteArgv(projectID, rootPath, hash string, writeCount int, bytes int64) []string {
	return []string{projectID, rootPath, hash, "files:" + strconv.Itoa(writeCount), "bytes:" + strconv.FormatInt(bytes, 10)}
}

func partialWriteDetail(err error) map[string]any {
	var partial *projectos.PartialWriteError
	if !errors.As(err, &partial) {
		return nil
	}
	return map[string]any{
		"partial_written":     partial.Written,
		"partial_write_count": len(partial.Written),
	}
}

// writeProjectCorpus is the only repository-writing Project OS route. The
// client returns only the hash of the exact diff it reviewed plus the same
// override decisions; the server regenerates against fresh filesystem truth.
// A hash mismatch is never corrected silently — it is loud stale-plan truth.
func (s *Server) writeProjectCorpus(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjectLocal(w) {
		return
	}
	if !s.checkProjectMutation(w, r, "project.corpus_write", broker.RiskConfirmed, "role may not write project corpus files") {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	var body struct {
		PlanHash  string            `json:"plan_hash"`
		Overrides map[string]string `json:"overrides"`
		Confirm   bool              `json:"confirm"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	if !body.Confirm {
		writeErr(w, http.StatusBadRequest, "bad_request", "confirm:true is required after reviewing the exact diff")
		return
	}
	body.PlanHash = strings.TrimSpace(body.PlanHash)
	if len(body.PlanHash) != 64 {
		writeErr(w, http.StatusBadRequest, "bad_request", "exact 64-character plan_hash required")
		return
	}
	input := projectInputFromRow(row)
	plan, err := projectos.BuildPlan(r.Context(), s.projects.local, row.RootPath, input, projectos.NormalizeOverrides(body.Overrides), s.projects.corpusMaxByte)
	if projectPlanResponseErr(w, err) {
		return
	}
	if err != nil {
		s.internalErr(w, err)
		return
	}
	if plan.PlanHash != body.PlanHash {
		writeErr(w, http.StatusConflict, "project_plan_stale", "repository or metadata changed after the reviewed dry-run; review a fresh plan")
		return
	}
	actions := projectos.WriteActions(plan)
	var byteCount int64
	for _, op := range actions {
		byteCount += op.Bytes
	}
	op := broker.Op{
		Actor: principal(r), Action: "project.corpus_write", Target: "project:" + row.ID,
		Argv: projectWriteArgv(row.ID, row.RootPath, plan.PlanHash, len(actions), byteCount), Risk: broker.RiskConfirmed,
	}
	var result projectos.ApplyResult
	execErr := s.br.Execute(r.Context(), op, func() error {
		var err error
		result, err = projectos.ApplyPlan(r.Context(), s.projects.local, row.RootPath, input, plan, s.projects.corpusMaxByte)
		return err
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not write project corpus files")
			return
		}
		// §16: failure after one or more verified writes always carries the
		// partial truth — regardless of which failure class ended the apply —
		// because the operator must reconcile repository state, never assume
		// either success or clean rollback.
		detail := partialWriteDetail(execErr)
		if errors.Is(execErr, projectos.ErrPlanStale) {
			writeErrDetail(w, http.StatusConflict, "project_plan_stale", "base bytes changed during application; partial write truth is in detail and a fresh plan is required", detail)
			return
		}
		if errors.Is(execErr, projectos.ErrWriteForbidden) {
			writeErrDetail(w, http.StatusForbidden, "project_write_forbidden", execErr.Error(), detail)
			return
		}
		if status, code, msg, ok := classifyProviderError(execErr); ok {
			writeErrDetail(w, status, code, msg, detail)
			return
		}
		slog.Error("corpus write failed", "err", execErr)
		writeErrDetail(w, http.StatusInternalServerError, "internal", "internal error", detail)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "result": result, "plan_hash": plan.PlanHash})
}

func utcNowString() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func scanErrorText(err error) string {
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return "scan was canceled before completion; no partial findings were persisted"
	case errors.Is(err, files.ErrNotExist):
		return "project root does not exist in the declared local provider"
	case errors.Is(err, files.ErrEscapesRoot):
		return "project root escapes the declared local-provider boundary"
	case errors.Is(err, files.ErrPermission):
		return "the backing account refused access to the project root"
	default:
		return "scan failed before deterministic checks completed"
	}
}

func scanProjectScopes(rows []gen.ProjectScope) []projectos.ScopeDeclaration {
	out := make([]projectos.ScopeDeclaration, 0, len(rows))
	for _, row := range rows {
		out = append(out, projectos.ScopeDeclaration{
			ID: row.ID, SessionID: row.SessionID, TaskRef: row.TaskRef,
			Paths: projectos.NormalizeScopePaths(jsonStringList(row.PathsJson)),
		})
	}
	return out
}

func (s *Server) projectHealth(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	hr, err := s.q.GetLatestProjectHealthRun(r.Context(), row.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusOK, map[string]any{"health": nil, "message": "no health scan has run"})
			return
		}
		s.internalErr(w, err)
		return
	}
	h := healthRowOut(hr)
	writeJSON(w, http.StatusOK, map[string]any{"health": h})
}

// scanProject is synchronous and bounded by catalogued budgets. It persists
// exactly one terminal row per invocation and prunes history deterministically;
// there is no background poller and no LLM anywhere in the path.
func (s *Server) scanProject(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjectLocal(w) {
		return
	}
	var body struct {
		TriggerKind string `json:"trigger_kind"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	// Commitment boundary: the request is now fully received and parsed,
	// so the scan exists as a unit of server-side work — and §16 binds
	// cancellation at ANY point before the walk completes to terminate
	// in the error state, never in absence. Everything from here to the
	// walk itself therefore reads on the cancellation-detached context:
	// a client disconnecting in the gap between request and walk start
	// must still leave its terminal error row. The walk itself stays on
	// the request context — a dead client must not keep a multi-second
	// scan alive — and the immediate cancellation error is exactly what
	// the persisted row then records.
	detached := context.WithoutCancel(r.Context())
	row, err := s.q.GetProject(detached, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "project_not_found", "no such project")
		} else {
			s.internalErr(w, err)
		}
		return
	}
	trigger := strings.TrimSpace(body.TriggerKind)
	if trigger != "manual" && trigger != "view_open" {
		writeErr(w, http.StatusBadRequest, "bad_request", "trigger_kind must be manual or view_open")
		return
	}
	started := utcNowString()
	scopeRows, err := s.q.ListActiveProjectScopes(detached, row.ID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	res, scanErr := projectos.Scan(r.Context(), s.projects.local, row.RootPath, projectInputFromRow(row), scanProjectScopes(scopeRows), s.projects.scanLimits)
	hr, err := s.persistScanOutcome(r.Context(), row.ID, trigger, started, res, scanErr)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := healthRowOut(hr)
	s.bus.Pub(session.Event{Type: "project.health", ProjectID: row.ID, RunID: hr.ID, State: hr.State})
	writeJSON(w, http.StatusOK, map[string]any{"health": out})
}

// persistScanOutcome writes the terminal health-run row and prunes
// retention. The scan itself stays cancelable — a disconnected client
// must not keep a multi-second walk alive — but the terminal row is the
// spec's integrity evidence (§16: a canceled scan terminates in the
// error state), so persistence runs on a cancellation-detached context
// exactly as broker audit writes do: SQLite carries its own busy
// timeout, and a dead request context must never erase the outcome of
// work that already happened. Without this a client disconnect mid-scan
// would leave no row at all — the scan's truth simply gone.
func (s *Server) persistScanOutcome(ctx context.Context, projectID, trigger, started string, res projectos.ScanResult, scanErr error) (gen.ProjectHealthRun, error) {
	finished := utcNowString()
	state, errText := "done", ""
	findings := []projectos.Finding{}
	repair := ""
	var fileCount, byteCount, capped int64
	if scanErr != nil {
		state = "error"
		errText = scanErrorText(scanErr)
	} else {
		findings = res.Findings
		repair = res.RepairPrompt
		fileCount, byteCount = res.FileCount, res.ByteCount
		if res.Capped {
			capped = 1
		}
	}
	persistCtx := context.WithoutCancel(ctx)
	hr, err := s.q.CreateProjectHealthRun(persistCtx, gen.CreateProjectHealthRunParams{
		ID: newProjectID("hea"), ProjectID: projectID, TriggerKind: trigger, State: state,
		FileCount: fileCount, ByteCount: byteCount, Capped: capped,
		FindingsJson: mustJSON(findings), RepairPrompt: repair, Error: errText,
		StartedAt: started, FinishedAt: finished,
	})
	if err != nil {
		return hr, err
	}
	// Retention pruning is housekeeping, never scan truth: the run above
	// really happened and must stay visible even when a prune delete fails.
	// A failed prune self-heals on the next scan rather than erasing the
	// operator's scan result behind a 500.
	if ids, err := s.q.ListProjectHealthRunIDs(persistCtx, projectID); err != nil {
		slog.Warn("project health retention listing failed", "project", projectID, "error", err)
	} else if len(ids) > 20 {
		for _, stale := range ids[20:] {
			if _, err := s.q.DeleteProjectHealthRun(persistCtx, gen.DeleteProjectHealthRunParams{ID: stale, ProjectID: projectID}); err != nil {
				slog.Warn("project health retention prune failed", "project", projectID, "run", stale, "error", err)
			}
		}
	}
	return hr, nil
}

func validateScopePathInputs(paths []string) error {
	if len(paths) > 128 {
		return fmt.Errorf("too many scope paths")
	}
	for _, raw := range paths {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("scope paths may not be empty; omit the array for unscoped work")
		}
		if len(projectos.NormalizeScopePaths([]string{raw})) == 0 {
			return fmt.Errorf("scope paths must be project-relative POSIX prefixes without traversal")
		}
	}
	return nil
}

func validateScopeFields(sessionID, taskRef, scopeText string, paths []string) error {
	if strings.TrimSpace(sessionID) == "" || len(sessionID) > 128 {
		return fmt.Errorf("session_id required")
	}
	if len(taskRef) > 256 {
		return fmt.Errorf("task_ref too long")
	}
	if len(scopeText) > 2048 {
		return fmt.Errorf("scope_text too long")
	}
	if len(paths) > 128 {
		return fmt.Errorf("too many scope paths")
	}
	for _, p := range paths {
		if len(p) > 1024 {
			return fmt.Errorf("scope path too long")
		}
	}
	return nil
}

func (s *Server) validateScopeSession(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	_, err := s.q.GetSession(r.Context(), sessionID)
	if err == nil {
		return true
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusBadRequest, "bad_request", "session does not exist")
	} else {
		s.internalErr(w, err)
	}
	return false
}

func (s *Server) listProjectScopes(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	rows, err := s.q.ListProjectScopes(r.Context(), row.ID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]scopeOut, 0, len(rows))
	for _, sc := range rows {
		out = append(out, scopeRowOut(sc))
	}
	active, err := s.q.ListActiveProjectScopes(r.Context(), row.ID)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scopes": out, "overlap_warnings": projectOverlapWarnings(active)})
}

func (s *Server) createProjectScope(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	if !s.checkProjectMutation(w, r, "project.scope_save", broker.RiskControlled, "role may not declare project scopes") {
		return
	}
	row, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	var body struct {
		SessionID string   `json:"session_id"`
		TaskRef   string   `json:"task_ref"`
		ScopeText string   `json:"scope_text"`
		Paths     []string `json:"paths"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	body.SessionID = strings.TrimSpace(body.SessionID)
	body.TaskRef = strings.TrimSpace(body.TaskRef)
	body.ScopeText = strings.TrimSpace(body.ScopeText)
	if err := validateScopePathInputs(body.Paths); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	paths := projectos.NormalizeScopePaths(body.Paths)
	if err := validateScopeFields(body.SessionID, body.TaskRef, body.ScopeText, paths); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !s.validateScopeSession(w, r, body.SessionID) {
		return
	}
	p := principal(r)
	id := newProjectID("sco")
	op := broker.Op{
		Actor: p, Action: "project.scope_save", Target: "project:" + row.ID,
		Argv: []string{row.ID, body.SessionID, id, body.TaskRef}, Risk: broker.RiskControlled,
	}
	var created gen.ProjectScope
	execErr := s.br.Execute(r.Context(), op, func() error {
		var err error
		created, err = s.q.CreateProjectScope(r.Context(), gen.CreateProjectScopeParams{
			ID: id, ProjectID: row.ID, SessionID: body.SessionID, TaskRef: body.TaskRef,
			ScopeText: body.ScopeText, PathsJson: mustJSON(paths), Status: "active",
			DeclaredBy: p.Username, CompletedAt: sql.NullString{},
		})
		return err
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not declare project scopes")
			return
		}
		if strings.Contains(execErr.Error(), "UNIQUE") {
			writeErr(w, http.StatusConflict, "project_conflict", "session already has an active scope declaration for this project")
			return
		}
		s.internalErr(w, execErr)
		return
	}
	s.bus.Pub(session.Event{Type: "project.scope", ProjectID: row.ID, ScopeID: created.ID, SessionID: created.SessionID})
	writeJSON(w, http.StatusCreated, map[string]any{"scope": scopeRowOut(created)})
}

func (s *Server) getScopeRow(w http.ResponseWriter, r *http.Request, projectID string) (gen.ProjectScope, bool) {
	row, err := s.q.GetProjectScope(r.Context(), gen.GetProjectScopeParams{ID: r.PathValue("scope_id"), ProjectID: projectID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "project_scope_not_found", "no such project scope")
		} else {
			s.internalErr(w, err)
		}
		return gen.ProjectScope{}, false
	}
	return row, true
}

func (s *Server) patchProjectScope(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	if !s.checkProjectMutation(w, r, "project.scope_save", broker.RiskControlled, "role may not correct project scopes") {
		return
	}
	project, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	row, ok := s.getScopeRow(w, r, project.ID)
	if !ok {
		return
	}
	var body struct {
		TaskRef   *string   `json:"task_ref"`
		ScopeText *string   `json:"scope_text"`
		Paths     *[]string `json:"paths"`
		Status    *string   `json:"status"`
	}
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	taskRef, scopeText, status := row.TaskRef, row.ScopeText, row.Status
	paths := projectos.NormalizeScopePaths(jsonStringList(row.PathsJson))
	if body.TaskRef != nil {
		taskRef = strings.TrimSpace(*body.TaskRef)
	}
	if body.ScopeText != nil {
		scopeText = strings.TrimSpace(*body.ScopeText)
	}
	if body.Paths != nil {
		if err := validateScopePathInputs(*body.Paths); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		paths = projectos.NormalizeScopePaths(*body.Paths)
	}
	if body.Status != nil {
		status = strings.TrimSpace(*body.Status)
	}
	if status != "active" && status != "completed" && status != "cancelled" {
		writeErr(w, http.StatusBadRequest, "bad_request", "status must be active, completed, or cancelled")
		return
	}
	if err := validateScopeFields(row.SessionID, taskRef, scopeText, paths); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	completedAt := row.CompletedAt
	if status == "active" {
		completedAt = sql.NullString{}
	} else if !completedAt.Valid {
		completedAt = sql.NullString{String: utcNowString(), Valid: true}
	}
	op := broker.Op{
		Actor: principal(r), Action: "project.scope_save", Target: "project:" + project.ID,
		Argv: []string{project.ID, row.SessionID, row.ID, taskRef}, Risk: broker.RiskControlled,
	}
	var updated gen.ProjectScope
	execErr := s.br.Execute(r.Context(), op, func() error {
		var err error
		updated, err = s.q.UpdateProjectScope(r.Context(), gen.UpdateProjectScopeParams{
			TaskRef: taskRef, ScopeText: scopeText, PathsJson: mustJSON(paths),
			Status: status, CompletedAt: completedAt, ID: row.ID, ProjectID: project.ID,
		})
		return err
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not correct project scopes")
			return
		}
		if strings.Contains(execErr.Error(), "UNIQUE") {
			writeErr(w, http.StatusConflict, "project_conflict", "session already has an active scope declaration for this project")
			return
		}
		s.internalErr(w, execErr)
		return
	}
	s.bus.Pub(session.Event{Type: "project.scope", ProjectID: project.ID, ScopeID: updated.ID, SessionID: updated.SessionID})
	writeJSON(w, http.StatusOK, map[string]any{"scope": scopeRowOut(updated)})
}

func (s *Server) deleteProjectScope(w http.ResponseWriter, r *http.Request) {
	if !s.requireProjects(w) {
		return
	}
	if !s.checkProjectMutation(w, r, "project.scope_delete", broker.RiskControlled, "role may not delete project scopes") {
		return
	}
	project, ok := s.getProjectRow(w, r)
	if !ok {
		return
	}
	row, ok := s.getScopeRow(w, r, project.ID)
	if !ok {
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "project.scope_delete", Target: "project:" + project.ID,
		Argv: []string{project.ID, row.SessionID, row.ID, row.TaskRef}, Risk: broker.RiskControlled,
	}
	execErr := s.br.Execute(r.Context(), op, func() error {
		n, err := s.q.DeleteProjectScope(r.Context(), gen.DeleteProjectScopeParams{ID: row.ID, ProjectID: project.ID})
		if err == nil && n == 0 {
			return sql.ErrNoRows
		}
		return err
	})
	if broker.IsAuditError(execErr) {
		writeAuditErr(w)
		return
	}
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "role may not delete project scopes")
			return
		}
		if errors.Is(execErr, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "project_scope_not_found", "scope declaration no longer exists")
			return
		}
		s.internalErr(w, execErr)
		return
	}
	s.bus.Pub(session.Event{Type: "project.scope", ProjectID: project.ID, ScopeID: row.ID, SessionID: row.SessionID})
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

var errProjectAssociationInvalid = errors.New("invalid project association")

// validateProjectAssociation enforces one consistent boundary for every
// association-carrying route: null/empty is ordinary ungrouped truth, but a
// non-empty id must name a visible enabled project row. It performs no write.
func (s *Server) validateProjectAssociation(ctx context.Context, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", nil
	}
	if len(id) > 128 || !s.projectsEnabled() {
		return "", errProjectAssociationInvalid
	}
	if _, err := s.q.GetProject(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", errProjectAssociationInvalid
		}
		return "", err
	}
	return id, nil
}

func writeProjectAssociationErr(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errProjectAssociationInvalid) {
		writeErr(w, http.StatusNotFound, "project_not_found", "no such enabled project")
		return true
	}
	return false
}
