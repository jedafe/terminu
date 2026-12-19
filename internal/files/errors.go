// Ref: .teos/sections/07-file-manager.md — the closed provider-error
// vocabulary. Providers return sentinel-wrapped errors in exactly this
// vocabulary; the server layer translates them to registered API codes.
// No provider-invented strings cross into client responses.
package files

import "errors"

var (
	// ErrNotExist — path does not exist → file_not_found (404).
	ErrNotExist = errors.New("file does not exist")
	// ErrExist — mkdir/rename target collision → file_exists (409).
	ErrExist = errors.New("file already exists")
	// ErrNotEmpty — non-recursive delete of a non-empty directory
	// → file_not_empty (409).
	ErrNotEmpty = errors.New("directory not empty")
	// ErrEscapesRoot — traversal or symlink resolution exits the
	// declared root → path_escapes_root (403). Never a
	// resolved-then-rejected-silently shape: the rejection is the
	// answer, there is no clamping.
	ErrEscapesRoot = errors.New("path escapes declared root")
	// ErrTooLarge — payload exceeds the catalogued cap for the
	// operation shape → file_too_large (413).
	ErrTooLarge = errors.New("file too large")
	// ErrUnsupported — operation the backend cannot honor honestly
	// (e.g. offset write on object storage) → provider_unsupported_op (409).
	ErrUnsupported = errors.New("operation unsupported by provider")
	// ErrTransferConflict — transfer state/cursor conflict: stale
	// generation, terminal state, or a chunk that does not continue the
	// cursor → transfer_conflict (409).
	ErrTransferConflict = errors.New("transfer conflict")
	// ErrPermission — the backing account refused the operation. The
	// provider is UP; permission is the account's own truth — degrading
	// it to provider_unavailable would lie twice (wrong layer, wrong
	// remedy) → file_permission_denied (403).
	ErrPermission = errors.New("permission denied by backing account")
)
