// Ref: .teos/sections/07-file-manager.md — the file-manager HTTP surface.
// Every byte and every mutation flows through these routes; the feature
// is default-off (TU_FILES_ENABLED) and honest-empty when disabled.
// Broker/risk gating of mutations lands in 10.08 — this task wires the
// surface and the transfer engine; the master switch stays the boundary.
package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/files"
	"github.com/jedafe/terminu/internal/session"
)

// fileSurface is the server-side file-manager wiring: providers for the
// static instances, resolution machinery for sftp, the transfer engine.
type fileSurface struct {
	engine *files.Engine
	local  *files.Local // nil when no roots declared — never implicit /
	s3     *files.S3    // nil when no endpoint configured
	ssh    *conn.Manager
	q      *gen.Queries

	previewMax int64
	writeMax   int64
}

// SetFiles wires the surface's providers. The engine is NOT a parameter:
// it needs the surface's resolver while the surface needs the engine —
// the circularity resolves through EnableFileEngine below.
func (s *Server) SetFiles(local *files.Local, s3p *files.S3, previewMaxKB, writeMaxKB int) {
	s.files = &fileSurface{
		local: local, s3: s3p, ssh: s.sshConn, q: s.q,
		previewMax: int64(previewMaxKB) * 1024, writeMax: int64(writeMaxKB) * 1024,
	}
}

// EnableFileEngine assembles the transfer engine against the wired
// surface, publishes progress through the events bus, and runs boot
// recovery — rows live across the restart become honest interrupted
// truth before the first request lands.
func (s *Server) EnableFileEngine(bus *session.EventBus, chunkKB, maxInFlight, stagedMaxMB int) error {
	if s.files == nil {
		return errors.New("file surface not wired")
	}
	emit := func(f files.ProgressFrame) {
		// Terminal transitions close the spanning audit pair: the outcome
		// row writes with the system principal (this is daemon evidence of
		// a terminal state, not a user action) and correlates to the
		// creator's intent row through the transfer id in argv. Row truth
		// comes from the row itself, never the frame. Retry generations
		// each earn their own outcome — one per terminal transition, an
		// honest chain rather than a overwritten lie.
		if f.State == "done" || f.State == "error" || f.State == "cancelled" {
			ctx := context.WithoutCancel(context.Background())
			if row, err := s.q.GetFileTransfer(ctx, f.TransferID); err == nil {
				action := "file.download"
				if row.Direction == "upload" {
					action = "file.write"
				}
				result := "ok"
				if row.State == "error" {
					result = "error"
				} else if row.State == "cancelled" {
					result = "cancelled"
				}
				// Fire-and-forget is the only shape post-hoc evidence can
				// take, but a failed evidence write must never be silent —
				// the log line is the operator's chance to see the
				// forensic gap itself rather than discover it missing.
				if aerr := s.br.Audit(ctx, broker.Op{
					Actor: auth.SystemPrincipal, Action: action, Target: row.Instance,
					Argv: []string{row.Instance, row.Direction, row.Path,
						strconv.FormatInt(row.CompletedBytes, 10), row.ID},
					Risk: broker.RiskInformational, // outcome rows are evidence — the gate decided at intent
				}, result); aerr != nil {
					fmt.Printf("file transfer audit outcome write FAILED for %s: %v — forensic gap, evidence lost\n", f.TransferID, aerr)
				}
			}
		}
		if bus == nil {
			return
		}
		bus.Pub(session.Event{
			Type: "files.progress", TransferID: f.TransferID, Instance: f.Instance,
			Direction: f.Direction, Done: f.Done, Total: f.Total, State: f.State,
		})
	}
	eng := files.NewEngine(s.q, s.files.resolveProvider, emit, files.EngineConfig{
		ChunkBytes:     int64(chunkKB) * 1024,
		MaxInFlight:    maxInFlight,
		StagingDir:     filepath.Join(s.cfg.DataDir, "file-staging"),
		MaxStagedBytes: int64(stagedMaxMB) * 1024 * 1024,
	})
	s.files.engine = eng
	n, err := eng.RecoverAtBoot(context.Background())
	if err != nil {
		return fmt.Errorf("boot recovery: %w", err)
	}
	// Crash orphans of non-seeker object writes share the boot graveyard
	// with the staging sweep — best-effort, never startup-blocking.
	files.SweepSpoolOrphans()
	if n > 0 {
		fmt.Printf("file transfers: %d live row(s) interrupted by restart — honest error state, retry carries cursors forward\n", n)
	}
	return nil
}

// resolveProvider implements the engine's ProviderResolver shape against
// the instance vocabulary: local / s3 / sftp:<profile_id>.
func (fs *fileSurface) resolveProvider(ctx context.Context, instance string) (files.StorageProvider, error) {
	switch {
	case instance == "local":
		if fs.local == nil {
			return nil, errInstanceUnknown
		}
		return fs.local, nil
	case instance == "s3":
		if fs.s3 == nil {
			return nil, errInstanceUnknown
		}
		return fs.s3, nil
	default:
		profileID, ok := files.ParseSFTPInstance(instance)
		if !ok {
			return nil, errInstanceUnknown
		}
		if fs.ssh == nil {
			return nil, errInstanceUnknown
		}
		resolve := func(ctx context.Context, id string) (conn.Profile, error) {
			numeric, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return conn.Profile{}, fmt.Errorf("profile id %q is not numeric", id)
			}
			row, err := fs.q.GetSSHProfile(ctx, numeric)
			if err != nil {
				return conn.Profile{}, err
			}
			return conn.Profile{
				ID:        fmt.Sprintf("%d", row.ID),
				Host:      row.Host,
				Port:      int(row.Port),
				User:      row.User,
				AuthKind:  row.AuthKind,
				SecretRef: row.SecretRef.String,
			}, nil
		}
		dial := files.SFTPDialerForProfile(fs.ssh, resolve, profileID)
		return files.NewSFTP(dial), nil
	}
}

var errInstanceUnknown = errors.New("instance unknown")

// requireFiles gates every file route on the master switch — off means
// honest not-found, per the env catalog contract.
func (s *Server) requireFiles(w http.ResponseWriter) bool {
	if s.files == nil || s.files.engine == nil {
		writeErr(w, http.StatusNotFound, "not_found", "file manager is not enabled")
		return false
	}
	return true
}

// providerError maps the closed sentinel vocabulary onto the registered
// API error codes exactly — never a sentence-shaped leak.
// classifyProviderError maps provider failures onto the catalog's fixed
// response shapes — never the provider's own string, which can carry host
// paths, endpoint topology, or network detail across the response boundary.
func classifyProviderError(err error) (status int, code, msg string, ok bool) {
	switch {
	case errors.Is(err, errInstanceUnknown):
		return http.StatusNotFound, "not_found", "unknown file instance", true
	case errors.Is(err, files.ErrNotExist):
		return http.StatusNotFound, "file_not_found", "path does not exist in the provider", true
	case errors.Is(err, files.ErrExist):
		return http.StatusConflict, "file_exists", "target exists", true
	case errors.Is(err, files.ErrNotEmpty):
		return http.StatusConflict, "file_not_empty", "directory is not empty", true
	case errors.Is(err, files.ErrEscapesRoot):
		return http.StatusForbidden, "path_escapes_root", "path escapes the declared root", true
	case errors.Is(err, files.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, "file_too_large", "payload exceeds the catalogued cap", true
	case errors.Is(err, files.ErrUnsupported):
		return http.StatusConflict, "provider_unsupported_op", "operation unsupported by provider", true
	case errors.Is(err, files.ErrPermission):
		return http.StatusForbidden, "file_permission_denied", "the backing account refused the operation", true
	case errors.Is(err, files.ErrTransferConflict):
		slog.Warn("transfer conflict", "err", err)
		return http.StatusConflict, "transfer_conflict", "the transfer's state or cursor does not admit this operation", true
	}
	return 0, "", "", false
}

func providerError(w http.ResponseWriter, err error) bool {
	status, code, msg, ok := classifyProviderError(err)
	if !ok {
		return false
	}
	writeErr(w, status, code, msg)
	return true
}

// providerUnavailable answers transport/backend failure with the generic
// registered shape — never the provider's own string, which can carry
// host paths, endpoint topology, or network detail across the response
// boundary. The detail is operator-facing through the server log, where
// it belongs.
func providerUnavailable(w http.ResponseWriter, err error) {
	slog.Warn("file provider failure", "err", err)
	writeErr(w, http.StatusBadGateway, "provider_unavailable", "the storage provider failed the operation")
}

// fileInternal answers the truly unexpected with the same opacity: stable
// category text outside, detail inside the deployment's own log.
func fileInternal(w http.ResponseWriter, op string, err error) {
	slog.Error("file route internal failure", "op", op, "err", err)
	writeErr(w, http.StatusInternalServerError, "internal", "internal error")
}

// fileEntryJSON is the wire shape — entries are name-only (the caller
// knows the directory it listed), kind is the closed vocabulary string,
// target carries symlink truth.
type fileEntryJSON struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time,omitempty"`
	Target  string `json:"target,omitempty"`
}

func entryJSON(e files.FileEntry) fileEntryJSON {
	j := fileEntryJSON{Name: e.Name, Kind: e.Kind, Size: e.Size, Target: e.Target}
	if !e.ModTime.IsZero() {
		j.ModTime = e.ModTime.UTC().Format(time.RFC3339)
	}
	return j
}

func (s *Server) filesProvider(w http.ResponseWriter, r *http.Request) (files.StorageProvider, string, bool) {
	instance := r.PathValue("instance")
	prov, err := s.files.resolveProvider(r.Context(), instance)
	if err != nil {
		providerError(w, err)
		return nil, "", false
	}
	return prov, instance, true
}

// --- instances -------------------------------------------------------

func (s *Server) listFileInstances(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	type instanceJSON struct {
		ID    string `json:"id"`
		Kind  string `json:"kind"`
		Label string `json:"label"`
	}
	out := []instanceJSON{}
	if s.files.local != nil {
		out = append(out, instanceJSON{ID: "local", Kind: "local", Label: "Local filesystem"})
	}
	if s.files.s3 != nil {
		out = append(out, instanceJSON{ID: "s3", Kind: "s3", Label: "S3 object storage"})
	}
	if s.files.ssh != nil {
		profiles, err := s.q.ListSSHProfiles(r.Context())
		if err == nil {
			for _, p := range profiles {
				out = append(out, instanceJSON{
					ID:    files.SFTPInstanceID(fmt.Sprintf("%d", p.ID)),
					Kind:  "sftp",
					Label: fmt.Sprintf("%s@%s:%d", p.User, p.Host, p.Port),
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": out})
}

// --- browse / read ---------------------------------------------------

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	ents, err := prov.List(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		if providerError(w, err) {
			return
		}
		providerUnavailable(w, err)
		return
	}
	// Providers enumerate at most cap+1 — the plus-one is truncation
	// evidence, never silently exact. A truncated listing must SAY so:
	// rendering a partial directory as complete would be false namespace
	// truth.
	truncated := false
	if len(ents) > files.ListSoftCap {
		ents = ents[:files.ListSoftCap]
		truncated = true
	}
	out := []fileEntryJSON{}
	for _, e := range ents {
		out = append(out, entryJSON(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out, "truncated": truncated})
}

func (s *Server) statFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	meta, err := prov.Stat(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		if providerError(w, err) {
			return
		}
		providerUnavailable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entryJSON(files.FileEntry{
		Name: pathBase(r.URL.Query().Get("path")),
		Kind: meta.Kind, Size: meta.Size, ModTime: meta.ModTime, Target: meta.Target,
	}))
}

// readFile is the preview/read surface — bounded by the catalogued cap.
// Full-file download is transfer work by contract; this shape is the
// quick-look primitive.
func (s *Server) readFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	var off int64
	if raw := r.URL.Query().Get("off"); raw != "" {
		// A malformed offset silently coerced to zero answers a question
		// the client did not ask — byte-truth surfaces never reinterpret
		// input, they reject it.
		parsed, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "malformed offset")
			return
		}
		off = parsed
	}
	if off < 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "negative offset")
		return
	}
	rc, err := prov.Read(r.Context(), path, off)
	if err != nil {
		if providerError(w, err) {
			return
		}
		providerUnavailable(w, err)
		return
	}
	defer rc.Close()
	// Cap plus one byte of truth: the truncated flag must be honest.
	buf, err := io.ReadAll(io.LimitReader(rc, s.files.previewMax+1))
	if err != nil {
		providerUnavailable(w, err)
		return
	}
	truncated := int64(len(buf)) > s.files.previewMax
	if truncated {
		buf = buf[:s.files.previewMax]
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if truncated {
		w.Header().Set("X-Truncated", "true")
	}
	w.WriteHeader(http.StatusOK)
	w.Write(buf)
}

// --- mutations (broker gating lands in 10.08) -------------------------

func (s *Server) writeFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	// Bounded direct write — larger payloads are transfers by contract.
	body, err := io.ReadAll(io.LimitReader(r.Body, s.files.writeMax+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	if int64(len(body)) > s.files.writeMax {
		writeErr(w, http.StatusRequestEntityTooLarge, "file_too_large", "payload exceeds the direct-write cap — use a transfer")
		return
	}
	// Replace semantics: write-at-zero is replacement across every provider.
	// Brokered controlled — argv carries the byte count, never content.
	instance := r.PathValue("instance")
	if !s.guardTransferInterleaving(w, r, prov, instance, path) {
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "file.write", Target: instance,
		Argv: []string{instance, path, strconv.Itoa(len(body))},
		Risk: broker.RiskControlled,
	}
	execErr := s.br.Execute(r.Context(), op, func() error {
		return prov.Write(r.Context(), path, 0, bytes.NewReader(body))
	})
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "file writes require operator role")
			return
		}
		if providerError(w, execErr) {
			return
		}
		providerUnavailable(w, execErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"written": len(body)})
}

func (s *Server) mkdirFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := decodeControl(r, &req); err != nil || req.Path == "" {
		writeDecodeErr(w, err, "path required")
		return
	}
	instance := r.PathValue("instance")
	op := broker.Op{
		Actor: principal(r), Action: "file.mkdir", Target: instance,
		Argv: []string{instance, req.Path},
		Risk: broker.RiskControlled,
	}
	execErr := s.br.Execute(r.Context(), op, func() error {
		return prov.Mkdir(r.Context(), req.Path)
	})
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "mkdir requires operator role")
			return
		}
		if providerError(w, execErr) {
			return
		}
		providerUnavailable(w, execErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) renameFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decodeControl(r, &req); err != nil || req.From == "" || req.To == "" {
		writeDecodeErr(w, err, "from and to required")
		return
	}
	instance := r.PathValue("instance")
	// Both spellings guard: the source resurrects chunk-by-chunk when an
	// upload keeps writing after the move; the target collides with
	// bytes already in flight toward it.
	if !s.guardTransferInterleaving(w, r, prov, instance, req.From) || !s.guardTransferInterleaving(w, r, prov, instance, req.To) {
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "file.rename", Target: instance,
		Argv: []string{instance, req.From, req.To},
		Risk: broker.RiskControlled,
	}
	execErr := s.br.Execute(r.Context(), op, func() error {
		return prov.Rename(r.Context(), req.From, req.To)
	})
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "rename requires operator role")
			return
		}
		if providerError(w, execErr) {
			return
		}
		providerUnavailable(w, execErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	prov, _, ok := s.filesProvider(w, r)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "path required")
		return
	}
	recursive := r.URL.Query().Get("recursive") == "true"
	// Confirmed risk: the browser renders the confirmation surface before
	// posting; this audit row is the confirmed intent record — the same
	// shape as node revocation.
	instance := r.PathValue("instance")
	if !s.guardTransferInterleaving(w, r, prov, instance, path) {
		return
	}
	op := broker.Op{
		Actor: principal(r), Action: "file.delete", Target: instance,
		Argv: []string{instance, path, strconv.FormatBool(recursive)},
		Risk: broker.RiskConfirmed,
	}
	execErr := s.br.Execute(r.Context(), op, func() error {
		return prov.Delete(r.Context(), path, recursive)
	})
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "delete requires operator role")
			return
		}
		if providerError(w, execErr) {
			return
		}
		providerUnavailable(w, execErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- bookmarks ---------------------------------------------------------

func (s *Server) listFileBookmarks(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	rows, err := s.q.ListFileBookmarks(r.Context())
	if err != nil {
		fileInternal(w, "list bookmarks", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bookmarks": rows})
}

func (s *Server) createFileBookmark(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	var req struct {
		Instance string `json:"instance"`
		Path     string `json:"path"`
		Label    string `json:"label"`
	}
	if err := decodeControl(r, &req); err != nil || req.Instance == "" || req.Path == "" {
		writeDecodeErr(w, err, "instance and path required")
		return
	}
	// Bookmarking a path in an unknown instance would be a lie the UI
	// cannot ever resolve — validate the instance exists.
	if _, err := s.files.resolveProvider(r.Context(), req.Instance); err != nil {
		providerError(w, err)
		return
	}
	row, err := s.q.CreateFileBookmark(r.Context(), gen.CreateFileBookmarkParams{
		ID: uuid.NewString(), Instance: req.Instance, Path: req.Path, Label: req.Label,
	})
	if err != nil {
		fileInternal(w, "create bookmark", err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) deleteFileBookmark(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	n, err := s.q.DeleteFileBookmark(r.Context(), r.PathValue("id"))
	if err != nil {
		fileInternal(w, "delete bookmark", err)
		return
	}
	if n == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "unknown bookmark")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- transfers ---------------------------------------------------------

func (s *Server) listFileTransfers(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	rows, err := s.q.ListFileTransfers(r.Context())
	if err != nil {
		fileInternal(w, "list transfers", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"transfers": rows})
}

func (s *Server) createFileTransfer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	var req struct {
		Instance  string `json:"instance"`
		Direction string `json:"direction"`
		Path      string `json:"path"`
		Total     *int64 `json:"total,omitempty"`
	}
	if err := decodeControl(r, &req); err != nil || req.Instance == "" || req.Path == "" {
		writeDecodeErr(w, err, "instance and path required")
		return
	}
	id := uuid.NewString()
	// Every transfer is one brokered logical operation whose audit pair
	// spans its lifecycle: intent here at creation, outcome at terminal
	// transition (written by the engine-emission seam in EnableFileEngine,
	// correlated through the transfer id in argv). Uploads broker as the
	// spec'd file.write controlled op; downloads as file.download
	// informational — read-tier observation with forensic evidence, the
	// broker gates mutation not observation. Byte counts ride argv,
	// content never does.
	var action string
	var risk broker.Risk
	switch req.Direction {
	case "upload":
		action = "file.write"
		risk = broker.RiskControlled
	case "download":
		action = "file.download"
		risk = broker.RiskInformational
	default:
		writeErr(w, http.StatusBadRequest, "bad_request", "direction must be upload or download")
		return
	}
	if req.Direction == "upload" && req.Total == nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "uploads require declared total — the client's own file truth")
		return
	}
	totalHint := int64(0)
	if req.Total != nil {
		totalHint = *req.Total
	}
	op := broker.Op{
		Actor: principal(r), Action: action, Target: req.Instance,
		Argv: []string{req.Instance, req.Direction, req.Path, strconv.FormatInt(totalHint, 10), id},
		Risk: risk,
	}
	if err := s.br.Check(op); err != nil {
		writeErr(w, http.StatusForbidden, "action_restricted", "transfers require operator role")
		return
	}
	// Intent before mechanics — the broker's integrity rule applied to the
	// spanning shape: if the intent row cannot be written, no transfer
	// ever exists. Audit uses the detached context internally.
	if err := s.br.Audit(context.WithoutCancel(r.Context()), op, "started"); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "audit write failed — transfer not created")
		return
	}

	var row gen.FileTransfer
	var err error
	if req.Direction == "upload" {
		row, err = s.files.engine.CreateUpload(r.Context(), id, req.Instance, req.Path, totalHint, principal(r).Username)
	} else {
		row, err = s.files.engine.CreateDownload(r.Context(), id, req.Instance, req.Path, principal(r).Username)
	}
	if err != nil {
		// Creation failed after intent: the outcome writes NOW rather than
		// never — a started row without outcome must mean in-flight, never
		// died-at-birth.
		s.br.Audit(context.WithoutCancel(r.Context()), op, "error")
		if providerError(w, err) {
			return
		}
		// The live-target unique index surfaces as a sqlite constraint
		// error — that shape IS the registered conflict, never an
		// opaque internal.
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			writeErr(w, http.StatusConflict, "transfer_conflict", "a live transfer already targets this path")
			return
		}
		fileInternal(w, "create transfer", err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

// checkTransferAct enforces the transfer control plane through the same
// broker chokepoint as creation (Rule 2). Control acts are CONTROLLED
// risk for both directions — the deliberate policy decision: cancel and
// retry mutate shared deployment state (another user's queue row), and
// the broker's role policy is viewers get no mutations, of anything.
// The byte stream itself remains read-tier because a download is a large
// read and direct reads are viewer-legal — but the row lifecycle is
// operator territory. The row load doubles the engine's own read at
// trivial cost; byte truth never depends on it.
// guardTransferInterleaving refuses a direct mutation when a live
// chunked transfer targets the same path. The byte-salad shape the
// live-target index prevents transfer-vs-transfer applies identically
// transfer-vs-direct: a write-at-zero truncation under an advanced
// upload cursor holes the file; a delete's target reappears chunk by
// chunk; a rename's source resurrects as the upload keeps writing.
// Priced TOCTOU: the inverse race (transfer created microseconds after
// the check) is a milliseconds-wide window against hours-long dominant
// shapes, and the consequence is the same incoherence the operator
// could equally well create by hand — the guard exists for the
// realistic case, not the adversarial microsecond.
func (s *Server) guardTransferInterleaving(w http.ResponseWriter, r *http.Request, prov files.StorageProvider, instance, path string) bool {
	// The probe spelling canonicalizes through the same provider truth
	// the rows were written with — a /a/./b mutation probing for a
	// /a/b transfer is the same file or the invariant means nothing.
	n, err := s.q.CountLiveFileTransfersByTarget(r.Context(), gen.CountLiveFileTransfersByTargetParams{
		Instance: instance, KeyPath: prov.CanonicalPath(r.Context(), path),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "live-transfer probe failed")
		return false
	}
	if n > 0 {
		writeErr(w, http.StatusConflict, "transfer_conflict", "a live transfer targets this path — cancel or finish it before mutating directly")
		return false
	}
	return true
}

func (s *Server) checkTransferAct(w http.ResponseWriter, r *http.Request, verb string) (gen.FileTransfer, bool) {
	row, err := s.q.GetFileTransfer(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "transfer_not_found", "unknown transfer")
		return row, false
	}
	action, risk := transferControlRisk(row.Direction)
	op := broker.Op{
		Actor: principal(r), Action: action, Target: row.Instance,
		Argv: []string{row.Instance, row.Direction, row.Path, verb, row.ID},
		Risk: risk,
	}
	if err := s.br.Check(op); err != nil {
		writeErr(w, http.StatusForbidden, "action_restricted", "transfer control requires operator role")
		return row, false
	}
	// Ownership refines control eligibility within the roles that hold it:
	// the creator — or an admin, whose role is the documented override —
	// controls the transfer. The role gate runs first deliberately: a
	// viewer's denial is about their tier, never about whose transfer this
	// happens to be, and ownership facts do not leak across the role
	// boundary. Rows predating the binding carry an empty creator and stay
	// operator-shared deliberately: inventing ownership retroactively
	// would be a lie about evidence that never existed, and their
	// population is bounded by terminal pruning.
	actor := principal(r)
	if row.CreatedBy != "" && actor != nil && row.CreatedBy != actor.Username && actor.Role != "admin" {
		writeErr(w, http.StatusForbidden, "transfer_not_owner", "transfer control is creator-or-admin")
		return row, false
	}
	return row, true
}

// transferActOp rebuilds the control op for the brokered execution —
// the control act is user-initiated and the forensic record must carry
// WHO, not just the daemon's terminal-state evidence. Without this row
// a cancel is forensically anonymous: the outcome seam attributes every
// terminal state to the system principal by design, so the operator who
// clicked cancel would be invisible in their own audit log.
// transferControlRisk is the control-plane risk truth, shared by the
// pre-check and the audit rebuild so they can never diverge: every
// control act is controlled-tier, labeled by what it moves.
func transferControlRisk(direction string) (string, broker.Risk) {
	if direction == "upload" {
		return "file.write", broker.RiskControlled
	}
	return "file.download", broker.RiskControlled
}

func (s *Server) transferActOp(r *http.Request, row gen.FileTransfer, verb string) broker.Op {
	action, risk := transferControlRisk(row.Direction)
	return broker.Op{
		Actor: principal(r), Action: action, Target: row.Instance,
		Argv: []string{row.Instance, row.Direction, row.Path, verb, row.ID},
		Risk: risk,
	}
}

// transferTSFormat matches the file_transfers.updated_at column shape
// ('%Y-%m-%dT%H:%M:%fZ') — the cutoff comparison is textual, and only
// consistent-width ISO compares correctly as a string.
const transferTSFormat = "2006-01-02T15:04:05.000Z"

// PruneTerminalTransfersOnce applies one transfer-queue retention pass:
// terminal rows older than the window delete, their staging spools
// sweep in-step (never leaked-until-boot), and the pass writes one
// self-auditing evidence row — including a zero-count pass, because
// the evidence that retention ran is itself the contract, same shape
// as the probe-audit janitor. Live rows are untouchable: a live row is
// resumable truth, and the permanent evidence is the audit log — the
// queue row is operational convenience.
func (s *Server) PruneTerminalTransfersOnce(ctx context.Context, retentionDays int) error {
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays).Format(transferTSFormat)
	n, err := s.q.PruneTerminalFileTransfers(ctx, cutoff)
	if err != nil {
		return fmt.Errorf("prune terminal transfers: %w", err)
	}
	// Rows die first, spools follow in the same pass — nothing resumes
	// into a row that no longer exists, so the spool is leaked disk the
	// moment its row goes.
	if s.files != nil && s.files.engine != nil {
		s.files.engine.SweepOrphanSpools(ctx)
	}
	return s.br.Audit(ctx, broker.Op{
		Actor:  auth.SystemPrincipal,
		Action: "audit.prune",
		Target: "file_transfers",
		Argv:   []string{"terminal_transfers", "before", cutoff, "deleted", strconv.FormatInt(n, 10)},
		Risk:   broker.RiskControlled,
	}, "ok")
}

// StartTransferRetention runs the retention cadence: one pass at
// startup, then daily — the exact probe-retention shape. Zero days is
// strict append-only and the loop never starts.
func (s *Server) StartTransferRetention(ctx context.Context, retentionDays int, logf func(string, ...any)) {
	if retentionDays == 0 {
		logf("transfer-queue retention disabled — strict append-only")
		return
	}
	go func() {
		if err := s.PruneTerminalTransfersOnce(ctx, retentionDays); err != nil {
			logf("transfer retention pass failed: %v", err)
		}
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.PruneTerminalTransfersOnce(ctx, retentionDays); err != nil {
					logf("transfer retention pass failed: %v", err)
				}
			}
		}
	}()
}

func (s *Server) getFileTransfer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	row, err := s.q.GetFileTransfer(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "transfer_not_found", "unknown transfer")
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) admitFileChunk(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	// The catalogued shape: offset in the X-Chunk-Offset header, body is
	// pure binary — no envelope parsing cost on the byte path.
	off, err := strconv.ParseInt(r.Header.Get("X-Chunk-Offset"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "X-Chunk-Offset header required")
		return
	}
	if off < 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "negative chunk offset")
		return
	}
	if _, ok := s.checkTransferAct(w, r, "chunk"); !ok {
		return
	}
	out, err := s.files.engine.AdmitChunk(r.Context(), r.PathValue("id"), off, r.Body)
	if err != nil {
		if providerError(w, err) {
			return
		}
		fileInternal(w, "admit chunk", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// downloadByteWriter tracks whether any file bytes have been committed to
// the response. The distinction decides what an engine failure may become:
// before the first byte the response is still uncommitted, so a structured
// error is honest; after the first byte the response is a success-shaped
// 200 carrying partial file content, and appending a JSON error envelope
// would corrupt the stream while still looking like success to naive
// clients.
type downloadByteWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *downloadByteWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.wrote = true
	}
	return n, err
}

func (s *Server) downloadFileTransfer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	var off int64
	if raw := r.URL.Query().Get("off"); raw != "" {
		// Same contract as the chunk surface: a malformed offset is a
		// bad request, never a silent restart from zero — a resume client
		// reassembling bytes it believes start at X must never receive
		// bytes that start at 0.
		parsed, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "malformed download offset")
			return
		}
		off = parsed
	}
	if off < 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "negative download offset")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	bw := &downloadByteWriter{ResponseWriter: w}
	if err := s.files.engine.StreamDownload(r.Context(), r.PathValue("id"), off, bw); err != nil {
		if bw.wrote {
			// Post-byte failure: the only honest signal left is a
			// truncated stream. Hijacking and closing the connection
			// outright is the strongest form — it cannot be softened by
			// any middleware's panic recovery into a clean-EOF body the
			// client would mistake for success. Where hijacking is
			// unsupported (HTTP/2, test recorders) the abort panic is
			// the fallback: net/http closes the connection without a
			// terminating chunk. Either way the client's read fails
			// loudly instead of consuming a success-shaped corrupted
			// body. The transfer row carries the structured error
			// truth; the byte stream must not.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, herr := hj.Hijack(); herr == nil {
					conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		}
		if providerError(w, err) {
			return
		}
		// Unclassified failures must never fall through into silence:
		// an empty 200 body is success-shaped byte truth for a download
		// that never happened. Unknown rows are the registered
		// not-found shape; anything else is internal truth.
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "transfer_not_found", "unknown transfer")
			return
		}
		fileInternal(w, "download transfer", err)
	}
}

func (s *Server) cancelFileTransfer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	row, ok := s.checkTransferAct(w, r, "cancel")
	if !ok {
		return
	}
	op := s.transferActOp(r, row, "cancel")
	execErr := s.br.Execute(r.Context(), op, func() error {
		return s.files.engine.Cancel(r.Context(), r.PathValue("id"))
	})
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "transfer control requires operator role")
			return
		}
		if providerError(w, execErr) {
			return
		}
		writeErr(w, http.StatusNotFound, "transfer_not_found", "unknown transfer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) retryFileTransfer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFiles(w) {
		return
	}
	row, ok := s.checkTransferAct(w, r, "retry")
	if !ok {
		return
	}
	op := s.transferActOp(r, row, "retry")
	execErr := s.br.Execute(r.Context(), op, func() error {
		return s.files.engine.Retry(r.Context(), r.PathValue("id"))
	})
	if execErr != nil {
		if errors.Is(execErr, broker.ErrRestricted) {
			writeErr(w, http.StatusForbidden, "action_restricted", "transfer control requires operator role")
			return
		}
		if providerError(w, execErr) {
			return
		}
		writeErr(w, http.StatusNotFound, "transfer_not_found", "unknown transfer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
