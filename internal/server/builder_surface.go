// Ref: .teos/sections/14-prompt-builder.md — redacted awareness surface.
package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

type builderSurfaceEntry struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	Detail     string `json:"detail,omitempty"`
	Scope      string `json:"scope,omitempty"`
	Transport  string `json:"transport,omitempty"`
	Executable string `json:"executable,omitempty"`
}

type builderSurfaceOut struct {
	Enabled   bool                  `json:"enabled"`
	SessionID string                `json:"session_id"`
	Tool      string                `json:"tool"`
	Entries   []builderSurfaceEntry `json:"entries"`
	Partial   bool                  `json:"partial"`
}

type mcpServerDocument struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
	Projects   map[string]struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	} `json:"projects"`
}

func validSurfaceName(name string) bool {
	if name == "" || len(name) > 128 || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// Transport and executable metadata are typed redactions, not echoed config
// strings: malformed values are omitted and make the enclosing entry partial
// rather than becoming a covert channel for raw config content.
func validTransportName(v string) bool {
	// MCP transport names are a small typed vocabulary. Unknown/custom strings
	// are omitted and marked partial instead of being reflected verbatim.
	switch v {
	case "stdio", "sse", "http", "streamable-http", "streamable_http", "websocket", "ws":
		return true
	default:
		return false
	}
}

func executableBasename(command string) (string, bool) {
	if command == "" || len(command) > 256 || strings.ContainsAny(command, " \t\r\n\\") {
		return "", false
	}
	base := filepath.Base(command)
	if base == "." || base == ".." || base == string(filepath.Separator) || len(base) > 128 {
		return "", false
	}
	for _, r := range base {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '+' && r != '-' {
			return "", false
		}
	}
	return base, utf8.ValidString(base)
}

func mcpServerShape(raw json.RawMessage) (transport, executable string, ok, partial bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return "", "", false, true
	}
	transportDeclared := false
	for _, key := range []string{"type", "transport"} {
		rawValue, exists := obj[key]
		if !exists {
			continue
		}
		transportDeclared = true
		var v string
		if json.Unmarshal(rawValue, &v) == nil && validTransportName(v) {
			transport = v
			break
		}
		partial = true
	}
	_, hasURL := obj["url"]
	_, hasCommand := obj["command"]
	if transport == "" {
		if hasURL && !transportDeclared {
			// Claude-shaped MCP config treats a url entry with no explicit type
			// as invalid and skips it. Inferring http here would overstate the
			// awareness surface; omit the entry and mark the file partial.
			return "", "", false, true
		}
		if !transportDeclared && hasCommand {
			transport = "stdio"
		}
	}
	if rawValue, exists := obj["command"]; exists {
		var command string
		if json.Unmarshal(rawValue, &command) != nil {
			partial = true
		} else if base, valid := executableBasename(command); valid {
			executable = base
		} else {
			partial = true
		}
	}
	return transport, executable, true, partial
}

func mcpEntriesFromServers(servers map[string]json.RawMessage, source, detail, scope string) ([]builderSurfaceEntry, bool) {
	entries := make([]builderSurfaceEntry, 0, len(servers))
	partial := false
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		transport, executable, valid, shapePartial := mcpServerShape(servers[name])
		if !validSurfaceName(name) || !valid {
			partial = true
			continue
		}
		partial = partial || shapePartial
		entries = append(entries, builderSurfaceEntry{Kind: "mcp_server", Name: name, Source: source, Detail: detail, Scope: scope, Transport: transport, Executable: executable})
	}
	return entries, partial
}

// parseMCPConfigDocument extracts server names, conservative typed transport
// metadata, executable basenames, and source classes. It deliberately never
// returns command argv, env values, credentials, raw file bytes, or unknown
// nested documents.
func parseMCPConfigDocument(body []byte, source, detail, cwd string) ([]builderSurfaceEntry, bool, error) {
	var doc mcpServerDocument
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, true, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, true, errors.New("trailing JSON data")
	}
	entries, partial := mcpEntriesFromServers(doc.MCPServers, source, detail, source)
	if source == "user" && cwd != "" {
		if project, ok := doc.Projects[cwd]; ok {
			projectEntries, projectPartial := mcpEntriesFromServers(project.MCPServers, source, detail, "local")
			entries = append(projectEntries, entries...)
			partial = partial || projectPartial
		}
	}
	return entries, partial, nil
}

func readMCPSurfaceConfig(path, source, detail, cwd string, maxBytes int64) ([]builderSurfaceEntry, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, !os.IsNotExist(err)
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(body)) > maxBytes {
		return nil, true
	}
	entries, partial, err := parseMCPConfigDocument(body, source, detail, cwd)
	if err != nil {
		return nil, true
	}
	return entries, partial
}

const builderMaxSurfaceDetailRunes = 160

// redactedSlashSurfaceDetail keeps operator-authored command descriptions but
// drops implementation paths and control bytes. Slash evidence is shared with
// §04 command discovery, where absolute paths can be useful; the builder
// surface only needs a compact label/basis.
func redactedSlashSurfaceDetail(detail string) string {
	detail = strings.TrimSpace(detail)
	if strings.HasPrefix(detail, "user command — ") {
		return ""
	}
	var out strings.Builder
	runes := 0
	truncated := false
	for _, r := range detail {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if runes == builderMaxSurfaceDetailRunes {
			truncated = true
			break
		}
		out.WriteRune(r)
		runes++
	}
	if truncated {
		out.WriteRune('…')
	}
	return out.String()
}

func surfaceScopeRank(scope string) int {
	switch scope {
	case "local":
		return 3
	case "project":
		return 2
	case "user":
		return 1
	default:
		return 0
	}
}

// resolveEffectiveSurfaceEntries applies the MCP scope shadowing rule for
// entries that describe one effective agent configuration: local beats project,
// project beats user. It deliberately does not merge fields across scopes.
// Slash entries are independent evidence and pass through unchanged.
func resolveEffectiveSurfaceEntries(entries []builderSurfaceEntry) []builderSurfaceEntry {
	out := make([]builderSurfaceEntry, 0, len(entries))
	bestMCP := map[string]int{}
	for _, entry := range entries {
		if entry.Kind != "mcp_server" {
			out = append(out, entry)
			continue
		}
		idx, exists := bestMCP[entry.Name]
		if !exists {
			bestMCP[entry.Name] = len(out)
			out = append(out, entry)
			continue
		}
		if surfaceScopeRank(entry.Scope) > surfaceScopeRank(out[idx].Scope) {
			out[idx] = entry
		}
	}
	return out
}

func dedupeSurfaceEntries(entries []builderSurfaceEntry) []builderSurfaceEntry {
	seen := map[string]bool{}
	out := make([]builderSurfaceEntry, 0, len(entries))
	for _, entry := range entries {
		key := entry.Kind + "\x00" + entry.Name + "\x00" + entry.Source + "\x00" + entry.Detail
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Source < out[j].Source
	})
	return out
}

func (s *Server) builderSurface(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	id := r.PathValue("session_id")
	row, err := s.q.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "session_not_found", "no such session")
			return
		}
		s.internalErr(w, err)
		return
	}
	// Awareness is local-filesystem inference only. A non-local target's cwd
	// and home live on another machine, so reading the daemon's filesystem at
	// the same paths would fabricate remote truth. Until a deliberate remote
	// awareness design exists, non-local targets get honest empty/partial
	// awareness — no entries, no tool claim, and no local config reads at all.
	if row.TargetKind != "" && row.TargetKind != "local" {
		writeJSON(w, http.StatusOK, builderSurfaceOut{
			Enabled: true, SessionID: id, Entries: []builderSurfaceEntry{}, Partial: true,
		})
		return
	}
	cwd := row.Cwd
	tool := row.Tool
	if s.mgr != nil {
		if procs, managerCwd, managerTool, _, err := s.mgr.SessionContext(id); err == nil {
			if managerCwd != "" {
				cwd = managerCwd
			}
			if managerTool != "" {
				tool = managerTool
			} else if tool == "" && len(procs) > 0 {
				tool = procs[0]
			}
		}
	}
	entries := []builderSurfaceEntry{}
	partial := false
	if tool != "" {
		for name, detail := range slashEvidence(tool, cwd, s.sessionHome(), nil) {
			name = "/" + strings.TrimLeft(name, "/")
			entries = append(entries, builderSurfaceEntry{Kind: "slash_command", Name: name, Source: "skills", Detail: redactedSlashSurfaceDetail(detail)})
		}
	}
	maxBytes := int64(256 * 1024)
	if s.cfg != nil && s.cfg.PromptBuilderMCPConfigMaxKB > 0 {
		maxBytes = int64(s.cfg.PromptBuilderMCPConfigMaxKB) * 1024
	}
	if cwd != "" {
		projectEntries, projectPartial := readMCPSurfaceConfig(filepath.Join(cwd, ".mcp.json"), "project", ".mcp.json", cwd, maxBytes)
		entries = append(projectEntries, entries...)
		partial = partial || projectPartial
	}
	home := s.sessionHome()
	// ~/.claude.json is Claude-specific. Other agents must not inherit
	// Claude's surface merely because the same operator account uses both tools.
	if home != "" && tool == "claude" {
		userEntries, userPartial := readMCPSurfaceConfig(filepath.Join(home, ".claude.json"), "user", "~/.claude.json", cwd, maxBytes)
		entries = append(entries, userEntries...)
		partial = partial || userPartial
	}
	entries = dedupeSurfaceEntries(resolveEffectiveSurfaceEntries(entries))
	writeJSON(w, http.StatusOK, builderSurfaceOut{
		Enabled: true, SessionID: id, Tool: tool, Entries: entries, Partial: partial,
	})
}
