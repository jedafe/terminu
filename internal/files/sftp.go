// Ref: .teos/sections/07-file-manager.md — the sftp provider. Rules that
// bind here:
//
//   - Rides the shared multiplexed transport: the dialer resolves the
//     profile fresh per operation and the conn.Manager's endpoint-
//     mutation invalidation does the rest — a mutated endpoint can never
//     serve bytes across the boundary because Connect itself refuses
//     the old machine.
//   - Paths are the remote user's truth: absolute POSIX paths, passed
//     through verbatim — no confinement beyond the remote account's own
//     permissions, because pretending central adds any would be a lie.
//   - Failures degrade honestly: mutating SFTP ops are not idempotent,
//     and nothing here retries them into duplicates.
package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"strings"

	"github.com/pkg/sftp"
)

// SFTP serves one `sftp:<profile_id>` instance. The dial function is the
// entire transport seam: production wires it to profile resolution plus
// the conn.Manager; tests wire it to an in-process server pipe. Each
// operation dials fresh — per-burst client reuse is a transfer-engine
// optimization the seam admits without changing provider semantics.
type SFTP struct {
	dial func(ctx context.Context) (*sftp.Client, error)
}

func NewSFTP(dial func(ctx context.Context) (*sftp.Client, error)) *SFTP {
	return &SFTP{dial: dial}
}

func (p *SFTP) withClient(ctx context.Context, fn func(c *sftp.Client) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := p.dial(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return fn(c)
}

// mapSFTPError translates the wire vocabulary into the closed provider
// vocabulary. Permission-denied is REAL truth the wire carries — the
// account refused, and degrading that to provider_unavailable would lie
// about both the layer and the remedy. Generic failure passes through:
// SFTPv3 has no finer vocabulary and nothing here invents any.
func mapSFTPError(err error) error {
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return fmt.Errorf("%w: %v", ErrNotExist, err)
	}
	if os.IsPermission(err) {
		return fmt.Errorf("%w: %v", ErrPermission, err)
	}
	var se *sftp.StatusError
	if errors.As(err, &se) {
		switch se.FxCode() {
		case sftp.ErrSSHFxNoSuchFile:
			return fmt.Errorf("%w: %v", ErrNotExist, err)
		case sftp.ErrSSHFxPermissionDenied:
			return fmt.Errorf("%w: %v", ErrPermission, err)
		}
	}
	return err
}

// TransferPath is exact operation truth: the remote sshd resolves ".."
// after symlink substitution, so lexical cleaning is NOT a semantics-
// preserving rewrite. Transfer rows therefore carry the caller's spelling
// verbatim; CanonicalPath remains the conservative dedupe key.
func (p *SFTP) TransferPath(path string) string { return path }

// CanonicalPath is the resolution-aware dedupe key, best-effort by wire
// truth. SSH_FXP_REALPATH is the server's own canonicalization — it
// resolves symlinks with correct remote semantics, including the
// ".."-after-substitution ordering no client-side lexical scheme can
// model. Because most servers answer ENOENT for not-yet-existing
// targets, resolution walks up to the deepest realpath-able ancestor
// and rejoins the tail — exactly the upload-aliasing case, where the
// file does not exist yet but its parent chain does. Any failure
// degrades to the lexical key: unresolvable spellings cannot transfer,
// so degradation never hides a live alias, it only declines to
// disprove one. Keys freeze the remote namespace at computation time —
// a symlink flipped remotely between keying and use is visible to no
// keying scheme, and that residual is priced in the interface contract.
func (p *SFTP) CanonicalPath(ctx context.Context, path string) string {
	lexical := pathCleanPOSIX(path)
	resolved, err := p.realpathDeepest(ctx, path)
	if err != nil || resolved == "" {
		return lexical
	}
	return resolved
}

// realpathDeepest canonicalizes as much of the spelling as the server
// honestly can: the full path first, then progressively shorter parent
// chains, rejoining the unresolved tail. The walk is depth-bounded
// against pathological spellings; root itself always realpaths, so the
// loop terminates truthfully even for wholly-nonexistent trees.
func (p *SFTP) realpathDeepest(ctx context.Context, path string) (string, error) {
	var resolved string
	err := p.withClient(ctx, func(c *sftp.Client) error {
		probe := path
		tail := []string{}
		for depth := 0; depth < 64; depth++ {
			rp, err := c.RealPath(probe)
			if err == nil {
				for i := len(tail) - 1; i >= 0; i-- {
					rp = strings.TrimSuffix(rp, "/") + "/" + tail[i]
				}
				resolved = rp
				return nil
			}
			parent := pathpkg.Dir(probe)
			if parent == probe {
				// Unwalkable — even "/" refused, which no honest server
				// does; treat as unresolvable rather than spinning.
				return err
			}
			tail = append(tail, pathpkg.Base(probe))
			probe = parent
		}
		return fmt.Errorf("realpath walk exhausted")
	})
	return resolved, err
}

// sftpMeta maps wire stat truth. SFTPv3 carries no inode or object-version
// identity, and its mtime granularity is SECONDS — size+mtime is the
// strongest honest mutation evidence the protocol exposes, and it is
// deliberately priced as such: a same-size rewrite inside one wire second
// is undetectable over sftp. The engine treats the evidence as best-effort
// exactly for what it is; operators needing hard mutation proof use local
// or object-storage instances whose evidence is stronger.
func sftpMeta(info os.FileInfo) FileMeta {
	return FileMeta{
		Kind:     kindOf(info.Mode()),
		Size:     info.Size(),
		ModTime:  info.ModTime(),
		Identity: fmt.Sprintf("size:%d:mtime:%d", info.Size(), info.ModTime().UnixNano()),
	}
}

func (p *SFTP) List(ctx context.Context, path string) ([]FileEntry, error) {
	var out []FileEntry
	err := p.withClient(ctx, func(c *sftp.Client) error {
		infos, err := c.ReadDir(path)
		if err != nil {
			return mapSFTPError(err)
		}
		// Priced residual, honestly documented: the sftp client library
		// accumulates the whole directory before returning, so the cap
		// here cannot reclaim that transient memory — it still bounds the
		// response AND the per-symlink target resolution round trips,
		// which are the dominant cost of a hostile-shape listing.
		if len(infos) > ListSoftCap+1 {
			infos = infos[:ListSoftCap+1]
		}
		for _, info := range infos {
			kind := kindOf(info.Mode())
			e := FileEntry{
				Name:    info.Name(),
				Kind:    kind,
				Size:    info.Size(),
				ModTime: info.ModTime(),
			}
			if kind == KindSymlink {
				// Per-entry target resolution is a round trip each, but the
				// contract carries Target as honest data and most listings
				// hold few symlinks — the cost is real and priced, never
				// hidden by omitting the truth.
				if target, err := c.ReadLink(pathJoinRemote(path, info.Name())); err == nil {
					e.Target = target
				}
			}
			out = append(out, e)
		}
		return nil
	})
	return out, err
}

// pathJoinRemote joins POSIX paths — never filepath, which is
// host-OS-shaped and wrong for remote POSIX truth.
func pathJoinRemote(dir, name string) string {
	return pathpkg.Join(dir, name)
}

// Stat is object truth — lstat semantics, consistent with the local
// provider: a symlink is described as a symlink with its target.
func (p *SFTP) Stat(ctx context.Context, path string) (FileMeta, error) {
	var meta FileMeta
	err := p.withClient(ctx, func(c *sftp.Client) error {
		info, err := c.Lstat(path)
		if err != nil {
			return mapSFTPError(err)
		}
		meta = sftpMeta(info)
		if meta.Kind == KindSymlink {
			if target, err := c.ReadLink(path); err == nil {
				meta.Target = target
			}
		}
		return nil
	})
	return meta, err
}

// StatFollow is transfer metadata truth for the object read/write will
// reach after terminal symlink resolution — c.Stat, deliberately distinct
// from the file manager's lstat-shaped object truth.
func (p *SFTP) StatFollow(ctx context.Context, path string) (FileMeta, error) {
	var meta FileMeta
	err := p.withClient(ctx, func(c *sftp.Client) error {
		info, err := c.Stat(path)
		if err != nil {
			return mapSFTPError(err)
		}
		meta = sftpMeta(info)
		return nil
	})
	return meta, err
}

func (p *SFTP) Read(ctx context.Context, path string, off int64) (io.ReadCloser, error) {
	if off < 0 {
		return nil, fmt.Errorf("negative offset %d", off)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Read cannot use withClient: the stream outlives the setup, so the
	// client lifetime must tie to the returned closer rather than the
	// dialing scope. Every failure path below closes what it opened —
	// only the success path hands the pair to the caller.
	c, err := p.dial(ctx)
	if err != nil {
		return nil, err
	}
	info, err := c.Stat(path)
	if err != nil {
		c.Close()
		return nil, mapSFTPError(err)
	}
	if info.IsDir() {
		c.Close()
		return nil, fmt.Errorf("%w: directory is not a byte stream", ErrUnsupported)
	}
	f, err := c.Open(path)
	if err != nil {
		c.Close()
		return nil, mapSFTPError(err)
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		f.Close()
		c.Close()
		return nil, err
	}
	return &sftpReadCloser{File: f, client: c}, nil
}

// sftpReadCloser ties the open file to its client: closing the file
// alone would strand the subsystem channel, and closing the client
// alone would strand the file handle. The pair closes together. This
// is the one place per-op client lifetime extends beyond the op —
// streaming reads are a burst by nature.
type sftpReadCloser struct {
	*sftp.File
	client *sftp.Client
}

func (r *sftpReadCloser) Close() error {
	err := r.File.Close()
	cerr := r.client.Close()
	if err != nil {
		return err
	}
	return cerr
}

func (p *SFTP) Write(ctx context.Context, path string, off int64, r io.Reader) error {
	if off < 0 {
		return fmt.Errorf("negative offset %d", off)
	}
	return p.withClient(ctx, func(c *sftp.Client) error {
		flags := os.O_WRONLY | os.O_CREATE
		if off == 0 {
			flags |= os.O_TRUNC
		}
		f, err := c.OpenFile(path, flags)
		if err != nil {
			return mapSFTPError(err)
		}
		defer f.Close()
		// Positional truth: WriteAt commits each chunk at its exact offset
		// and never moves a shared file position — the same replace-at-zero
		// / append-at-cursor semantics the local provider implements.
		pos := off
		buf := make([]byte, 32*1024)
		for {
			nr, rerr := r.Read(buf)
			if nr > 0 {
				nw, werr := f.WriteAt(buf[:nr], pos)
				pos += int64(nw)
				if werr != nil {
					return werr
				}
				if nw < nr {
					// The contract's no-silent-partial rule binds on remote
					// writes exactly as local ones.
					return io.ErrShortWrite
				}
			}
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				return rerr
			}
		}
	})
}

func (p *SFTP) Mkdir(ctx context.Context, path string) error {
	return p.withClient(ctx, func(c *sftp.Client) error {
		// SFTPv3 cannot distinguish exists-in-the-way from generic failure
		// on the wire — the honest collision answer must be probed.
		if _, err := c.Lstat(path); err == nil {
			return fmt.Errorf("%w: path exists", ErrExist)
		}
		return mapSFTPError(c.Mkdir(path))
	})
}

func (p *SFTP) Rename(ctx context.Context, from, to string) error {
	return p.withClient(ctx, func(c *sftp.Client) error {
		// Contract rename never replaces: probe before the kernel-shaped
		// overwrite semantics most servers implement can run.
		if _, err := c.Lstat(to); err == nil {
			return fmt.Errorf("%w: rename target exists", ErrExist)
		} else if !os.IsNotExist(err) {
			var se *sftp.StatusError
			if !errors.As(err, &se) || se.FxCode() != sftp.ErrSSHFxNoSuchFile {
				return mapSFTPError(err)
			}
		}
		if _, err := c.Lstat(from); err != nil {
			return mapSFTPError(err)
		}
		return mapSFTPError(c.Rename(from, to))
	})
}

func (p *SFTP) Delete(ctx context.Context, path string, recursive bool) error {
	return p.withClient(ctx, func(c *sftp.Client) error {
		info, err := c.Lstat(path)
		if err != nil {
			return mapSFTPError(err)
		}
		if !info.IsDir() {
			return mapSFTPError(c.Remove(path))
		}
		if !recursive {
			// Probe emptiness honestly — SFTPv3 has no ENOTEMPTY on the
			// wire, only generic failure.
			infos, err := c.ReadDir(path)
			if err != nil {
				return mapSFTPError(err)
			}
			if len(infos) > 0 {
				return fmt.Errorf("%w: directory not empty", ErrNotEmpty)
			}
			return mapSFTPError(c.RemoveDirectory(path))
		}
		return mapSFTPError(p.deleteTree(c, path))
	})
}

// deleteTree removes children before their parent — the only correct
// order for a recursive delete walk. Symlinks delete as objects; the
// walk never follows them into their targets.
func (p *SFTP) deleteTree(c *sftp.Client, root string) error {
	info, err := c.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return c.Remove(root)
	}
	infos, err := c.ReadDir(root)
	if err != nil {
		return err
	}
	var failures []string
	for _, child := range infos {
		if err := p.deleteTree(c, pathJoinRemote(root, child.Name())); err != nil {
			failures = append(failures, child.Name())
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("recursive delete incomplete under %s: %d children failed", root, len(failures))
	}
	return c.RemoveDirectory(root)
}
