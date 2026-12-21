// Ref: .teos/sections/07-file-manager.md — the transfer engine. The
// engine moves large payloads in offset-ordered chunks with durable
// resume cursors; file_transfers rows are the queue truth. Byte movement
// is request-driven — upload chunks arrive through the chunk route,
// download bytes stream through the read surface — and the engine is
// the machinery that keeps every byte honest:
//
//   - The cursor is server-side truth. A chunk writes at exactly the
//     cursor or it is idempotently already-committed or it is a conflict
//     — there is no fourth shape. The client never re-sends committed
//     bytes and never invents uncommitted ones.
//   - Cursor advances only after the write commits. A crash mid-chunk
//     loses at most the in-flight chunk, never committed truth.
//   - Object-store uploads stage server-side because object writes are
//     atomic: chunks spool to disk positionally and the final write
//     streams the complete spool through Write(off=0) exactly once.
//   - Completion is derived, never declared: cursor reaching total is
//     the only path to done. Total for uploads is client-declared at
//     creation (the client's own file truth); for downloads it is
//     provider-stat'd (never invented).
//   - Terminal states are terminal for their generation; retry opens a
//     new generation with the cursor carried forward as resume truth.
package files

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jedafe/terminu/internal/db/gen"
)

// EngineConfig carries the catalogued knobs.
type EngineConfig struct {
	ChunkBytes int64 // TU_FILE_TRANSFER_CHUNK_KB
	// MaxStagedBytes bounds declared totals for object-staged uploads
	// (TU_FILE_TRANSFER_STAGED_MAX_MB) — the spool amplifies server-side
	// disk per in-flight object, and an unbounded client-declared total
	// is a disk-exhaustion vector on the deployment itself. Positional
	// providers write where the operator pointed; the amplification
	// argument does not apply.
	MaxStagedBytes int64
	MaxInFlight    int // TU_FILE_TRANSFER_MAX_IN_FLIGHT — deployment-wide
	StagingDir     string
}

// ProviderResolver resolves an instance id to its provider. The server
// layer owns instance construction; the engine never assumes a kind.
type ProviderResolver func(ctx context.Context, instance string) (StorageProvider, error)

// StagingReporter is the optional capability a provider declares when
// its writes are object-atomic: chunks must spool server-side and the
// object writes once at completion. Detected by type assertion so the
// fixed provider contract stays untouched.
type StagingReporter interface {
	RequiresUploadStaging() bool
}

// ProgressFrame is the files.progress wire shape: total null until
// honestly known, state on every terminal transition, byte counters
// server-side truth.
type ProgressFrame struct {
	TransferID string
	Instance   string
	Direction  string
	Done       int64
	Total      *int64
	State      string
}

// Engine is the transfer machinery. Concurrent use is safe: admissions
// serialize per transfer row, and the deployment-wide in-flight bound
// is a counting semaphore over byte-moving operations.
type Engine struct {
	q       *gen.Queries
	resolve ProviderResolver
	emit    func(ProgressFrame)
	cfg     EngineConfig
	sem     chan struct{}

	// Admission serialization is striped, not per-row-allocated: a
	// transfer-keyed map would grow without bound over the deployment's
	// life, and the stripe collision cost is nil because sqlite's single
	// writer serializes cursor truth underneath anyway.
	stripes [64]sync.Mutex

	// Active download streamers, guarded by the row's stripe: two
	// concurrent streams of one row duplicate byte movement and race
	// their cursor writes for nothing — the second is refused honestly
	// at admission rather than dying mid-stream after partial bytes.
	// In-memory is honest here: streams only live inside request
	// lifecycles, so a restart empties the registry with the requests.
	activeStreams map[string]bool
}

func NewEngine(q *gen.Queries, resolve ProviderResolver, emit func(ProgressFrame), cfg EngineConfig) *Engine {
	if cfg.ChunkBytes <= 0 {
		cfg.ChunkBytes = 1 << 20
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 2
	}
	if emit == nil {
		emit = func(ProgressFrame) {}
	}
	return &Engine{
		q: q, resolve: resolve, emit: emit, cfg: cfg,
		sem:           make(chan struct{}, cfg.MaxInFlight),
		activeStreams: map[string]bool{},
	}
}

// ChunkBytes exposes the chunk ceiling for client discovery — the
// upload protocol's client-visible half is boot-published through
// /api/auth/me so a tuned deployment never silently breaks uploads.
func (e *Engine) ChunkBytes() int64 { return e.cfg.ChunkBytes }

func (e *Engine) lockFor(id string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(id))
	return &e.stripes[h.Sum32()%uint32(len(e.stripes))]
}

func (e *Engine) acquire(ctx context.Context) error {
	select {
	case e.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) release() { <-e.sem }

func frameFor(row gen.FileTransfer) ProgressFrame {
	f := ProgressFrame{
		TransferID: row.ID, Instance: row.Instance, Direction: row.Direction,
		Done: row.CompletedBytes, State: row.State,
	}
	if row.TotalBytes.Valid {
		f.Total = &row.TotalBytes.Int64
	}
	return f
}

// CreateUpload opens a transfer row for a client-driven upload. total is
// the client's own file truth, declared up front — completion derives
// from it, so uploads without a declared size cannot exist.
func (e *Engine) CreateUpload(ctx context.Context, id, instance, path string, total int64, creator string) (gen.FileTransfer, error) {
	if total < 0 {
		return gen.FileTransfer{}, fmt.Errorf("negative total %d", total)
	}
	prov, err := e.resolve(ctx, instance)
	if err != nil {
		return gen.FileTransfer{}, err
	}
	// Rows carry two path truths deliberately: key_path is the conservative
	// dedupe key the live-target invariant indexes on, while path is the
	// operation spelling bytes actually move through. They differ exactly
	// where the provider's operation semantics differ from lexical cleaning
	// — remote posix ".." resolves AFTER symlink substitution, so rewriting
	// the spelling would route bytes to a different file than the operator
	// named.
	keyPath := prov.CanonicalPath(ctx, path)
	path = prov.TransferPath(path)
	if e.cfg.MaxStagedBytes > 0 && total > 0 {
		if staging, serr := e.providerNeedsStaging(prov); serr == nil && staging && total > e.cfg.MaxStagedBytes {
			return gen.FileTransfer{}, fmt.Errorf("%w: declared total exceeds the catalogued staged-transfer ceiling", ErrTooLarge)
		}
	}
	integrity, err := newUploadIntegrity()
	if err != nil {
		return gen.FileTransfer{}, err
	}
	row, err := e.q.CreateFileTransfer(ctx, gen.CreateFileTransferParams{
		ID: id, Instance: instance, Direction: "upload", Path: path, KeyPath: keyPath,
		TotalBytes:      sql.NullInt64{Int64: total, Valid: true},
		UploadIntegrity: integrity,
		CreatedBy:       creator,
	})
	if err != nil {
		return gen.FileTransfer{}, err
	}
	// The empty-file edge: cursor 0 == total 0 at birth, and no chunk
	// will ever arrive to derive completion — creation must finalize
	// inline. For staged providers this still writes the empty object
	// through the one atomic write; an upload of nothing is still a
	// real object truth.
	if total == 0 {
		lock := e.lockFor(id)
		lock.Lock()
		defer lock.Unlock()
		staging, prov, err := e.requiresStaging(ctx, instance)
		if err != nil {
			return gen.FileTransfer{}, err
		}
		n, err := e.q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: id, Generation: row.Generation})
		if err != nil {
			return gen.FileTransfer{}, err
		}
		if n == 0 {
			return gen.FileTransfer{}, fmt.Errorf("%w: concurrent transition won activation", ErrTransferConflict)
		}
		row.State = "active"
		e.emit(frameFor(row))
		if staging {
			if err := os.MkdirAll(e.cfg.StagingDir, 0700); err != nil {
				return gen.FileTransfer{}, err
			}
			if err := os.WriteFile(e.stagingPath(id), nil, 0600); err != nil {
				return gen.FileTransfer{}, err
			}
		} else {
			// Positional providers write nothing at finalization — the
			// bytes normally arrive through chunks. The empty file has
			// no chunks, so it materializes here through the same
			// write-at-zero replacement semantics chunk zero would use.
			if err := prov.Write(ctx, row.Path, 0, bytes.NewReader(nil)); err != nil {
				e.failTransfer(ctx, &row, "empty object write failed")
				return row, err
			}
		}
		if err := e.finalizeUpload(ctx, &row, staging, prov); err != nil {
			return row, err
		}
	}
	return row, nil
}

// CreateDownload opens a transfer row for a server-read download. The
// total is provider-stat'd truth — never invented.
func (e *Engine) CreateDownload(ctx context.Context, id, instance, path, creator string) (gen.FileTransfer, error) {
	prov, err := e.resolve(ctx, instance)
	if err != nil {
		return gen.FileTransfer{}, err
	}
	keyPath := prov.CanonicalPath(ctx, path)
	path = prov.TransferPath(path)
	// Transfers describe the bytes the read path will actually move, so
	// metadata follows terminal symlinks — a symlink-to-regular-file
	// downloads its target's bytes, with the object-truth Stat reserved
	// for the file-manager surface.
	meta, err := statFollow(ctx, prov, path)
	if err != nil {
		return gen.FileTransfer{}, err
	}
	if meta.Kind != KindFile {
		return gen.FileTransfer{}, fmt.Errorf("%w: only regular files transfer", ErrUnsupported)
	}
	return e.q.CreateFileTransfer(ctx, gen.CreateFileTransferParams{
		ID: id, Instance: instance, Direction: "download", Path: path, KeyPath: keyPath,
		TotalBytes:     sql.NullInt64{Int64: meta.Size, Valid: true},
		SourceIdentity: sourceIdentityOf(meta),
		CreatedBy:      creator,
	})
}

// sourceIdentityOf is the download row's version evidence. Providers
// without a stronger answer still carry size+mtime — weak evidence is
// honestly weak, but absent evidence would be no check at all.
func sourceIdentityOf(meta FileMeta) string {
	if meta.Identity != "" {
		return meta.Identity
	}
	return fmt.Sprintf("size:%d:mtime:%d", meta.Size, meta.ModTime.UnixNano())
}

// checkDownloadSource compares the source's current version evidence
// against the row's creation-time truth. Any difference is source change
// — never silently absorbed into a transfer whose bytes would then be a
// splice of two different versions of the file.
func (e *Engine) checkDownloadSource(ctx context.Context, row *gen.FileTransfer, prov StorageProvider) error {
	if row.SourceIdentity == "" {
		// Migration 000027 terminal-errored every pre-migration row that
		// lacked evidence, and post-migration creation captures it
		// unconditionally — a live row reaching this check without
		// evidence is an invariant violation, not a priced skip, and
		// streaming it would be unverifiable byte service.
		return fmt.Errorf("%w: source evidence absent on a live row", ErrTransferConflict)
	}
	meta, err := statFollow(ctx, prov, row.Path)
	if err != nil {
		return fmt.Errorf("%w: source evidence unavailable", ErrTransferConflict)
	}
	if meta.Kind != KindFile || sourceIdentityOf(meta) != row.SourceIdentity {
		e.failTransfer(ctx, row, "source changed during transfer")
		return fmt.Errorf("%w: source changed during transfer", ErrTransferConflict)
	}
	return nil
}

// requiresStaging reports whether the instance's provider writes
// object-atomically.
func (e *Engine) requiresStaging(ctx context.Context, instance string) (bool, StorageProvider, error) {
	prov, err := e.resolve(ctx, instance)
	if err != nil {
		return false, nil, err
	}
	if sr, ok := prov.(StagingReporter); ok {
		return sr.RequiresUploadStaging(), prov, nil
	}
	return false, prov, nil
}

// providerNeedsStaging is the resolution-free half — creation already
// holds the provider and must not re-resolve through the instance
// vocabulary just to ask the same question.
func (e *Engine) providerNeedsStaging(prov StorageProvider) (bool, error) {
	if sr, ok := prov.(StagingReporter); ok {
		return sr.RequiresUploadStaging(), nil
	}
	return false, nil
}

// stagingPath is deterministic per row id — retry generations share it
// deliberately, because the cursor they carry forward describes exactly
// the bytes already committed inside it.
func (e *Engine) stagingPath(id string) string {
	return filepath.Join(e.cfg.StagingDir, "upload-"+id)
}

// Download telemetry cadence bounds: the stride adapts to total size
// (total/64 — enough frames to animate, never a flood) clamped to
// [64KB, 1MB]. A gigabyte streams ~64 frames instead of ~16 thousand;
// a small file still shows movement. Not operator-tunable: cost-model
// constants, not behavioral knobs (Rule 3 governs configurables).
const (
	downloadProgressStrideMin = 64 * 1024
	downloadProgressStrideMax = 1 << 20
)

// downloadStride computes the emission cadence for one stream.
func downloadStride(total sql.NullInt64) int64 {
	if !total.Valid || total.Int64 <= 0 {
		return 256 * 1024 // unknown length — middle of the clamp band
	}
	stride := total.Int64 / 64
	if stride < downloadProgressStrideMin {
		return downloadProgressStrideMin
	}
	if stride > downloadProgressStrideMax {
		return downloadProgressStrideMax
	}
	return stride
}

// ChunkOutcome is the admission answer shape.
type ChunkOutcome struct {
	Committed int64 // cursor after this admission
	Done      bool  // transfer finalized by this chunk
	Replayed  bool  // chunk was already committed — idempotent success
}

// AdmitChunk is the upload admission path — the heart of the engine.
// The three-shape protocol: exact-cursor writes commit, behind-cursor
// ranges are idempotent replays, everything else conflicts honestly.
func (e *Engine) AdmitChunk(ctx context.Context, id string, off int64, r io.Reader) (ChunkOutcome, error) {
	if off < 0 {
		return ChunkOutcome{}, fmt.Errorf("negative offset %d", off)
	}
	if err := e.acquire(ctx); err != nil {
		return ChunkOutcome{}, err
	}
	defer e.release()

	lock := e.lockFor(id)
	lock.Lock()
	defer lock.Unlock()

	row, err := e.q.GetFileTransfer(ctx, id)
	if err != nil {
		return ChunkOutcome{}, err
	}
	if row.Direction != "upload" {
		return ChunkOutcome{}, fmt.Errorf("%w: chunks only write uploads", ErrUnsupported)
	}
	if row.State != "queued" && row.State != "active" {
		return ChunkOutcome{}, fmt.Errorf("%w: state %s is terminal for generation %d", ErrTransferConflict, row.State, row.Generation)
	}

	// Activation edge: the first byte moves the row queued → active.
	if row.State == "queued" {
		n, err := e.q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: id, Generation: row.Generation})
		if err != nil {
			return ChunkOutcome{}, err
		}
		if n == 0 {
			return ChunkOutcome{}, fmt.Errorf("%w: concurrent transition won activation", ErrTransferConflict)
		}
		row.State = "active"
		e.emit(frameFor(row))
	}

	// Read the chunk into memory — bounded by the catalogued chunk size
	// plus one byte of overshoot detection. Streaming straight into the
	// provider would smear a client disconnect into a partial commit.
	body, err := io.ReadAll(io.LimitReader(r, e.cfg.ChunkBytes+1))
	if err != nil {
		return ChunkOutcome{}, err
	}
	if int64(len(body)) > e.cfg.ChunkBytes {
		return ChunkOutcome{}, fmt.Errorf("%w: chunk exceeds the catalogued chunk size", ErrTooLarge)
	}
	if len(body) == 0 {
		return ChunkOutcome{}, fmt.Errorf("empty chunk carries no truth")
	}

	cursor := row.CompletedBytes
	end := off + int64(len(body))

	// Idempotent replay: the range is entirely behind the cursor — the
	// bytes are committed truth already. A lost response is the normal
	// cause; re-writing would be harmless for positional providers but
	// corrupting for nothing, and answering honestly costs nothing.
	if end <= cursor {
		out := ChunkOutcome{Committed: cursor, Replayed: true}
		// In-band finalization recovery: the cursor can only equal total
		// inside a live row when a previous admission advanced it and the
		// terminal write then failed (the wedge shape — no further chunk
		// can ever advance the cursor, so without this path the transfer
		// would never complete). A replay of the final range is the
		// client's natural retry, and it re-attempts exactly the missing
		// finalization. The re-flush is safe: object writes of identical
		// bytes are idempotent, positional providers have nothing to
		// re-move, and the spool still exists because cleanup only runs
		// after a successful finish.
		if row.TotalBytes.Valid && cursor == row.TotalBytes.Int64 {
			staging, prov, err := e.requiresStaging(ctx, row.Instance)
			if err != nil {
				return out, err
			}
			if err := e.finalizeUpload(ctx, &row, staging, prov); err != nil {
				return out, err
			}
			out.Done = true
		}
		return out, nil
	}
	if off != cursor {
		return ChunkOutcome{}, fmt.Errorf("%w: chunk at %d does not continue cursor %d", ErrTransferConflict, off, cursor)
	}
	if row.TotalBytes.Valid && end > row.TotalBytes.Int64 {
		return ChunkOutcome{}, fmt.Errorf("%w: chunk overruns declared total %d", ErrTransferConflict, row.TotalBytes.Int64)
	}

	staging, prov, err := e.requiresStaging(ctx, row.Instance)
	if err != nil {
		return ChunkOutcome{}, err
	}

	// The durable hash chain folds the chunk BEFORE any byte moves: a
	// state that cannot represent the admitted stream must never write.
	// Chunk boundaries are irrelevant to the hash — the checkpoint is
	// the standard library hash's own marshaled state — so retry and
	// resume never depend on how the client happened to slice the body.
	// Empty state at cursor zero is the pre-migration shape: migration
	// 000026 reset those rows because their partial bytes were unprovable,
	// and a zero cursor means the chain legitimately starts empty here.
	// Empty state at a nonzero cursor is corruption — bytes exist that
	// no evidence describes.
	baseIntegrity := row.UploadIntegrity
	if baseIntegrity == "" {
		if cursor != 0 {
			e.failTransfer(ctx, &row, "upload integrity evidence missing for committed bytes — the byte stream can no longer be proven")
			return ChunkOutcome{}, fmt.Errorf("%w: upload integrity evidence missing", ErrTransferConflict)
		}
		if baseIntegrity, err = newUploadIntegrity(); err != nil {
			return ChunkOutcome{}, err
		}
	}
	nextIntegrity, err := advanceUploadIntegrity(baseIntegrity, body)
	if err != nil {
		e.failTransfer(ctx, &row, "upload integrity evidence corrupt — the admitted byte stream can no longer be proven")
		return ChunkOutcome{}, fmt.Errorf("%w: upload integrity evidence corrupt", ErrTransferConflict)
	}

	if staging {
		if err := e.writeStaging(id, off, body); err != nil {
			return ChunkOutcome{}, err
		}
	} else {
		// Positional preflight: before writing past offset zero, the
		// destination must still be exactly the cursor-shaped file the
		// earlier chunks committed. This is best-effort detection — the
		// hard gate is completion verification — because mutation can
		// always race the write itself. What preflight buys is that the
		// COMMON shapes (deleted, truncated, replaced-obviously) fail at
		// the next admission instead of after the final chunk.
		if off > 0 {
			if err := e.checkPositionalDestination(ctx, &row, prov, cursor); err != nil {
				return ChunkOutcome{}, err
			}
		}
		if err := prov.Write(ctx, row.Path, off, bytesReader(body)); err != nil {
			return ChunkOutcome{}, err
		}
	}

	// Cursor advances only after the write commits, and the integrity
	// checkpoint advances in the same durable write — cursor and chain
	// can never describe different byte streams.
	row.CompletedBytes = end
	row.UploadIntegrity = nextIntegrity
	if err := e.q.UpdateFileTransferUploadProgress(ctx, gen.UpdateFileTransferUploadProgressParams{
		CompletedBytes: end, TotalBytes: row.TotalBytes, UploadIntegrity: nextIntegrity,
		ID: id, Generation: row.Generation,
	}); err != nil {
		return ChunkOutcome{}, err
	}
	e.emit(frameFor(row))

	out := ChunkOutcome{Committed: end}
	if row.TotalBytes.Valid && end == row.TotalBytes.Int64 {
		if err := e.finalizeUpload(ctx, &row, staging, prov); err != nil {
			return out, err
		}
		out.Done = true
	}
	return out, nil
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// writeStaging commits chunk bytes positionally into the server-side
// spool. Sparse-safe: uploads are in-order so gaps never occur, but the
// spool format is plain bytes-at-offsets regardless.
func (e *Engine) writeStaging(id string, off int64, body []byte) error {
	if err := os.MkdirAll(e.cfg.StagingDir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(e.stagingPath(id), os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteAt(body, off); err != nil {
		return err
	}
	return nil
}

// checkPositionalDestination is the admission-time mutation tripwire:
// before chunk N>0 writes, the destination must be a regular file of
// exactly the committed cursor length. The cursor-length equality is the
// detectable shape of delete-and-recreate, truncation, and append —
// same-size in-place rewrites are completion-verification territory.
func (e *Engine) checkPositionalDestination(ctx context.Context, row *gen.FileTransfer, prov StorageProvider, cursor int64) error {
	meta, err := statFollow(ctx, prov, row.Path)
	if err != nil {
		e.failTransfer(ctx, row, "destination became unreadable mid-transfer — external mutation cannot be ruled out")
		return fmt.Errorf("%w: destination evidence unavailable mid-transfer", ErrTransferConflict)
	}
	if meta.Kind != KindFile || meta.Size != cursor {
		e.failTransfer(ctx, row, "destination changed externally mid-transfer — refusing to splice bytes across versions")
		return fmt.Errorf("%w: destination changed externally mid-transfer", ErrTransferConflict)
	}
	return nil
}

// verifyPositionalUpload is the completion gate: the bytes now present
// at the destination must hash to exactly the admitted upload stream —
// not a truncation of it, not an extension of it, not a same-length
// rewrite of any region. Without this gate an external delete between
// chunks would let a sparse recreation masquerade as the uploaded image
// while the row reports byte-exact success.
func (e *Engine) verifyPositionalUpload(ctx context.Context, row *gen.FileTransfer, prov StorageProvider) error {
	fail := func(msg string) error {
		e.failTransfer(ctx, row, msg)
		return fmt.Errorf("%w: %s", ErrTransferConflict, msg)
	}
	meta, err := statFollow(ctx, prov, row.Path)
	if err != nil {
		return fail("destination verification failed — upload cannot be proven byte-exact")
	}
	if meta.Kind != KindFile {
		return fail("destination is no longer a regular file — upload cannot be proven byte-exact")
	}
	total := int64(0)
	if row.TotalBytes.Valid {
		total = row.TotalBytes.Int64
	}
	if meta.Size != total {
		return fail("destination length diverges from the uploaded byte count — external mutation detected")
	}
	rc, err := prov.Read(ctx, row.Path, 0)
	if err != nil {
		return fail("destination verification read failed — upload cannot be proven byte-exact")
	}
	defer rc.Close()
	if err := verifyUploadDigest(row.UploadIntegrity, rc, total); err != nil {
		return fail("destination bytes diverge from the admitted upload — external mutation detected")
	}
	return nil
}

// finalizeUpload completes the transfer at cursor == total. For staged
// providers this is the one object-atomic write; for positional
// providers the bytes are already committed and only the state moves.
func (e *Engine) finalizeUpload(ctx context.Context, row *gen.FileTransfer, staging bool, prov StorageProvider) error {
	// The final object write commits server-side truth: a client
	// disconnect after the last byte must not abort it. Cancellation
	// cannot interleave with this flush — Cancel serializes on the same
	// stripe the finalizing admission holds — so the row state and the
	// object truth can never diverge into the cancelled-but-written lie.
	ctx = context.WithoutCancel(ctx)
	if staging {
		spool, err := os.Open(e.stagingPath(row.ID))
		if err != nil {
			e.failTransfer(ctx, row, "staging spool missing at finalization")
			return fmt.Errorf("staging spool: %w", err)
		}
		defer spool.Close()
		// The spool is a mutable local file for the entire admission
		// window — the staged object write being atomic only covers the
		// object-store side. The flush must therefore certify the exact
		// bytes it consumes against the durable chain: the truth reader
		// hashes the very stream the provider pulls, rejects truncation
		// and growth, and never lets a corrupted spool finalize as byte
		// truth. Corruption is terminal for this transfer — retrying the
		// same spool cannot recover bytes that are already gone, so the
		// honest recovery is a fresh upload.
		total := int64(0)
		if row.TotalBytes.Valid {
			total = row.TotalBytes.Int64
		}
		truth, err := newStagedUploadTruthReader(spool, row.UploadIntegrity, total)
		if err != nil {
			e.failTransfer(ctx, row, "upload integrity evidence unreadable — refusing to finalize")
			return err
		}
		if err := prov.Write(ctx, row.Path, 0, truth); err != nil {
			// The spool survives deliberately: retry carries the cursor
			// (already == total) into a new generation and re-attempts
			// exactly this flush — the committed bytes are never re-moved.
			// Integrity conflicts are the exception: they are terminal,
			// because no retry of this spool can restore the original
			// bytes.
			if errors.Is(err, ErrTransferConflict) {
				e.failTransfer(ctx, row, "staging spool diverges from the admitted upload bytes — create a fresh transfer")
			} else {
				e.failTransfer(ctx, row, "final object write failed")
			}
			return err
		}
		if err := truth.requireComplete(); err != nil {
			e.failTransfer(ctx, row, "provider did not consume the admitted upload stream — refusing to certify finalization")
			return err
		}
	} else {
		// Positional completion is a VERDICT, not a formality: the row
		// may only report done when the bytes present at the destination
		// hash to the admitted upload stream exactly. Staged providers
		// verify inside the flush instead — see the truth reader above.
		if err := e.verifyPositionalUpload(ctx, row, prov); err != nil {
			return err
		}
	}
	n, err := e.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
		State: "done", Error: "", CompletedBytes: row.CompletedBytes,
		TotalBytes: row.TotalBytes, ID: row.ID, Generation: row.Generation,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: terminal transition superseded", ErrTransferConflict)
	}
	if staging {
		os.Remove(e.stagingPath(row.ID))
	}
	row.State = "done"
	e.emit(frameFor(*row))
	return nil
}

// failTransfer moves the row to terminal error honestly. The emission is
// guarded on the transition actually happening: the finish query no-ops
// when a concurrent terminal state won the generation, and emitting
// anyway would write false progress truth — and with the brokered
// lifecycle, false audit evidence for an outcome that never occurred.
func (e *Engine) failTransfer(ctx context.Context, row *gen.FileTransfer, msg string) {
	n, err := e.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
		State: "error", Error: msg, CompletedBytes: row.CompletedBytes,
		TotalBytes: row.TotalBytes, ID: row.ID, Generation: row.Generation,
	})
	if err != nil || n == 0 {
		return // superseded honestly — the winner's terminal truth stands
	}
	row.State = "error"
	row.Error = msg
	e.emit(frameFor(*row))
}

// StreamDownload serves download bytes through the read surface. off is
// the client's own byte truth (its file size) — resume is a new ranged
// request, never a protocol dance. The copy loop checks terminal state
// at chunk boundaries, so a cancel lands within one chunk of latency
// rather than at the end of a multi-gigabyte copy.
func (e *Engine) StreamDownload(ctx context.Context, id string, off int64, w io.Writer) error {
	if off < 0 {
		return fmt.Errorf("negative offset %d", off)
	}
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()

	// Single-streamer admission under the stripe: the registry check and
	// the registration are one atomic decision per row.
	lock := e.lockFor(id)
	lock.Lock()
	if e.activeStreams[id] {
		lock.Unlock()
		return fmt.Errorf("%w: another stream of this transfer is already in flight — wait for it or cancel it", ErrTransferConflict)
	}
	e.activeStreams[id] = true
	lock.Unlock()
	defer func() {
		lock.Lock()
		delete(e.activeStreams, id)
		lock.Unlock()
	}()

	row, err := e.q.GetFileTransfer(ctx, id)
	if err != nil {
		return err
	}
	if row.Direction != "download" {
		return fmt.Errorf("%w: only downloads stream", ErrUnsupported)
	}
	if row.State != "queued" && row.State != "active" {
		return fmt.Errorf("%w: state %s is terminal for generation %d", ErrTransferConflict, row.State, row.Generation)
	}
	if row.State == "queued" {
		n, err := e.q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: id, Generation: row.Generation})
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: concurrent transition won activation", ErrTransferConflict)
		}
		row.State = "active"
		e.emit(frameFor(row))
	}

	prov, err := e.resolve(ctx, row.Instance)
	if err != nil {
		return err
	}
	// A resume offset beyond the declared end is not a coherent byte
	// truth: zero bytes would stream yet the cursor would mark done at
	// a position past total — a lying cursor. Refuse before the first
	// byte moves. Equality is legal (the final resume shape — EOF
	// completes immediately at exactly total).
	if row.TotalBytes.Valid && off > row.TotalBytes.Int64 {
		return fmt.Errorf("%w: resume offset %d beyond declared total %d", ErrTransferConflict, off, row.TotalBytes.Int64)
	}
	// Source-version validation before the first byte moves: the row
	// carries creation-time identity evidence, and a download whose
	// source changed since creation can never produce one coherent
	// version of anything. Resumed ranged requests re-validate because
	// bytes across separate ranges would otherwise splice versions.
	if err := e.checkDownloadSource(ctx, &row, prov); err != nil {
		return err
	}
	rc, err := prov.Read(ctx, row.Path, off)
	if err != nil {
		return err
	}
	defer rc.Close()

	served := off
	// Progress telemetry is throttled: an unthrottled stream writes the
	// cursor journal and fans a bus frame out per 64KB — ~16k fsyncs and
	// 16k frames per gigabyte to every WS subscriber. Byte truth loses
	// nothing: downloads resume from the CLIENT's byte count (the server
	// cursor is informational), and the terminal write always carries the
	// exact final cursor. The cancel-visibility read stays per-chunk —
	// it is the responsiveness contract and a point read is cheap.
	lastPersisted := row.CompletedBytes
	stride := downloadStride(row.TotalBytes)
	buf := make([]byte, 64*1024)
	for {
		// Terminal-state check at chunk boundaries: cancel/retry lands
		// within one chunk of latency.
		fresh, err := e.q.GetFileTransfer(ctx, id)
		if err != nil {
			return err
		}
		if fresh.State != "active" || fresh.Generation != row.Generation {
			return fmt.Errorf("%w: interrupted mid-stream at state %s", ErrTransferConflict, fresh.State)
		}
		nr, rerr := rc.Read(buf)
		if nr > 0 {
			nw, werr := w.Write(buf[:nr])
			served += int64(nw)
			if werr != nil {
				return werr
			}
			if nw < nr {
				return io.ErrShortWrite
			}
			if served > row.CompletedBytes && served-lastPersisted >= stride {
				row.CompletedBytes = served
				e.q.UpdateFileTransferProgress(ctx, gen.UpdateFileTransferProgressParams{
					CompletedBytes: served, TotalBytes: row.TotalBytes, ID: id, Generation: row.Generation,
				})
				e.emit(frameFor(row))
				lastPersisted = served
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}

	// Completion is derived: the stream reached EOF at EXACTLY total.
	// Both directions are mutation evidence — a short EOF is truncation,
	// an overlong stream is growth, and neither may report done: a row
	// claiming completion with completed != total is false queue truth
	// even when every byte it served was real.
	if row.TotalBytes.Valid && served != row.TotalBytes.Int64 {
		e.failTransfer(ctx, &row, "source length diverged from declared total — source changed mid-transfer")
		return fmt.Errorf("%w: source changed mid-transfer", ErrTransferConflict)
	}
	// Post-stream revalidation: in-place same-length mutation, replace-
	// and-rewrite, and every shape length cannot see are caught by the
	// identity evidence changing under the transfer.
	if err := e.checkDownloadSource(ctx, &row, prov); err != nil {
		return err
	}
	if !row.TotalBytes.Valid {
		// Total could not be honestly known at creation; EOF defines it now.
		row.TotalBytes = sql.NullInt64{Int64: served, Valid: true}
	}
	n, err := e.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
		State: "done", Error: "", CompletedBytes: served,
		TotalBytes: row.TotalBytes, ID: id, Generation: row.Generation,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: terminal transition superseded", ErrTransferConflict)
	}
	row.State = "done"
	e.emit(frameFor(row))
	return nil
}

// Cancel flips the row terminal-cancelled for its generation. In-flight
// streams/chunks notice at their next boundary and die honestly.
func (e *Engine) Cancel(ctx context.Context, id string) error {
	// The stripe serializes cancel against chunk admission — critically,
	// against FINALIZATION. Without it a cancel could land between the
	// object flush and the terminal state write, leaving a fully-written
	// object whose row says cancelled: a forensic lie about byte truth.
	// With the stripe there are exactly two honest shapes: cancel wins
	// before the final chunk (nothing flushes), or the final chunk wins
	// (row done, cancel refuses) — never the interleaving.
	lock := e.lockFor(id)
	lock.Lock()
	defer lock.Unlock()

	row, err := e.q.GetFileTransfer(ctx, id)
	if err != nil {
		return err
	}
	n, err := e.q.CancelFileTransfer(ctx, gen.CancelFileTransferParams{ID: id, Generation: row.Generation})
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: cancel arrived after terminal state", ErrTransferConflict)
	}
	row.State = "cancelled"
	e.emit(frameFor(row))
	return nil
}

// Retry opens a new generation with the cursor carried forward. The
// finalization edge is handled here deliberately: an upload whose cursor
// already reached total but whose final flush failed has no further
// chunks coming — retry must re-attempt the flush itself or the row
// would wait forever for bytes that already committed.
func (e *Engine) Retry(ctx context.Context, id string) error {
	lock := e.lockFor(id)
	lock.Lock()
	defer lock.Unlock()

	row, err := e.q.GetFileTransfer(ctx, id)
	if err != nil {
		return err
	}
	// Retry carries the byte cursor forward as resume truth, and download
	// resume is coherent only against the creation-time version baseline
	// the bytes were originally served from. A row without source evidence
	// — the pre-migration shape migration 000027 terminal-errored — has no
	// baseline: its client-side partial bytes can never be version-proven,
	// so reviving it would splice unverifiable content exactly as the
	// migration verdict forbids. The honest path is a fresh transfer,
	// which starts at zero with evidence captured at creation.
	if row.Direction == "download" && row.SourceIdentity == "" {
		return fmt.Errorf("%w: this download predates byte-truth evidence and cannot resume — create a fresh transfer", ErrTransferConflict)
	}
	n, err := e.q.RetryFileTransfer(ctx, id)
	if err != nil {
		// The retry UPDATE can collide with the live-target unique index
		// when a NEWER live row already holds the target — the constraint
		// shape IS the registered conflict, never an opaque internal and
		// never the lying 404 the route fallthrough would produce.
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return fmt.Errorf("%w: a live transfer already targets this path — cancel or finish it before retrying this one", ErrTransferConflict)
		}
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: only terminal error/cancelled rows retry", ErrTransferConflict)
	}
	row.State = "queued"
	row.Generation++
	row.Error = ""
	e.emit(frameFor(row))

	if row.Direction == "upload" && row.TotalBytes.Valid && row.CompletedBytes == row.TotalBytes.Int64 {
		staging, prov, err := e.requiresStaging(ctx, row.Instance)
		if err != nil {
			return err
		}
		// Re-activation for the flush: the flush is byte movement, so the
		// row is active while it runs.
		an, err := e.q.ActivateFileTransfer(ctx, gen.ActivateFileTransferParams{ID: id, Generation: row.Generation})
		if err != nil {
			return err
		}
		if an == 0 {
			return fmt.Errorf("%w: concurrent transition won retry activation", ErrTransferConflict)
		}
		row.State = "active"
		return e.finalizeUpload(ctx, &row, staging, prov)
	}
	return nil
}

// RecoverAtBoot turns rows that were live across a restart into honest
// interrupted truth. Bytes only ever move inside request lifecycles, so
// nothing resumes silently: error state with restart as the cause, and
// the operator's retry carries the cursor forward. Staging spools of
// done rows are swept — their bytes committed and the row proves it.
func (e *Engine) RecoverAtBoot(ctx context.Context) (int, error) {
	live, err := e.q.ListLiveFileTransfers(ctx)
	if err != nil {
		return 0, err
	}
	recovered := 0
	for _, row := range live {
		n, err := e.q.FinishFileTransfer(ctx, gen.FinishFileTransferParams{
			State: "error", Error: "interrupted by server restart",
			CompletedBytes: row.CompletedBytes, TotalBytes: row.TotalBytes,
			ID: row.ID, Generation: row.Generation,
		})
		if err == nil && n > 0 {
			recovered++
			row.State = "error"
			row.Error = "interrupted by server restart"
			e.emit(frameFor(row))
		}
	}
	e.SweepOrphanSpools(ctx)
	return recovered, nil
}

// SweepOrphanSpools removes staging spools that nothing can resume
// into: rows that reached done, and rows that no longer exist (pruned).
// Spools of error/cancelled rows survive deliberately — retry resumes
// into them. Best-effort throughout: a sweep failure strands disk, never
// byte truth. Exported so retention passes sweep in-step with their
// pruning instead of leaking spools until the next boot.
func (e *Engine) SweepOrphanSpools(ctx context.Context) {
	entries, err := os.ReadDir(e.cfg.StagingDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		id := strings.TrimPrefix(ent.Name(), "upload-")
		if id == ent.Name() {
			continue
		}
		row, err := e.q.GetFileTransfer(ctx, id)
		if err == nil && row.State == "done" {
			os.Remove(filepath.Join(e.cfg.StagingDir, ent.Name()))
		}
		// Pruned rows leave nothing to resume into — the spool is
		// leaked disk, not byte truth.
		if errors.Is(err, sql.ErrNoRows) {
			os.Remove(filepath.Join(e.cfg.StagingDir, ent.Name()))
		}
	}
}
