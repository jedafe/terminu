// Ref: .teos/sections/07-file-manager.md — local provider, declared-roots
// confinement. The security model is root confinement enforced server-
// side on every operation, in two cooperating layers:
//
//   - Evaluation (this file) resolves every symlink of the deepest
//     existing chain with correct host-absolute semantics and produces
//     honest ErrEscapesRoot rejections. It is the truth source: it emits
//     the root-relative EVALUATED spelling — symlink-free in the stable
//     state — that the enforcement layers consume.
//   - Enforcement (local_fdops/local_fdwalk) makes resolution and use
//     inseparable: openat2 RESOLVE_BENEATH atomically on Linux,
//     fd-anchored component walking on the other posix platforms. The
//     evaluation/use race is closed on all of them; only platforms
//     outside the posix at-syscall family (windows et al) still run
//     evaluate-then-use, documented in §07.
//   - Escape is rejection, never correction — no clamping, ever.
//   - Operations that FOLLOW the terminal symlink (read/write/list/
//     mkdir) evaluate the full chain and act on the evaluated spelling;
//     operations ON the object as an object (delete/rename/stat)
//     evaluate the parent chain only and act on the terminal object by
//     name — deleting /root/link removes the link, never the target
//     tree it points at, and an escaping symlink must remain deletable
//     or it becomes permanent litter.
//   - Lexical cleaning is load-bearing for correctness, not just
//     hygiene: kernel resolution of x/.. when x is a symlink pops
//     inside the target, which plain posix cleaning cannot model.
//     Because the cleaned path is what reaches the OS, resolution and
//     evaluation describe the same path-shape. The residual is
//     semantic, not security: x/.. through an inside-root symlink
//     serves the root instead of the symlink target's parent —
//     inside-confined either way.

package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

var aliasShape = regexp.MustCompile(`^[a-z0-9-]+$`)

// ParseLocalRoots validates the TU_FILE_LOCAL_ROOTS declaration shape:
// comma-separated alias=/absolute/path pairs. Invalid aliases,
// non-absolute paths, empty values, and duplicate aliases are boot-time
// configuration failures — honest errors, never silent drops.
func ParseLocalRoots(decl string) (map[string]string, error) {
	roots := map[string]string{}
	decl = strings.TrimSpace(decl)
	if decl == "" {
		return roots, nil
	}
	for _, pair := range strings.Split(decl, ",") {
		alias, path, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || alias == "" || path == "" {
			return nil, fmt.Errorf("local root %q is not alias=/absolute/path", pair)
		}
		if !aliasShape.MatchString(alias) {
			return nil, fmt.Errorf("local root alias %q must match [a-z0-9-]", alias)
		}
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("local root %q path %q is not absolute", alias, path)
		}
		if _, dup := roots[alias]; dup {
			return nil, fmt.Errorf("duplicate local root alias %q", alias)
		}
		roots[alias] = filepath.Clean(path)
	}
	return roots, nil
}

// Local serves the `local` instance confined to declared roots. roots is
// alias → absolute path as declared; construction evaluates each root
// once so prefix comparison is meaningful, and a missing/non-directory
// root is a boot-time failure, not a runtime surprise.
type Local struct {
	roots map[string]string // alias → evaluated absolute root
}

func NewLocal(declared map[string]string) (*Local, error) {
	roots := make(map[string]string, len(declared))
	aliases := make([]string, 0, len(declared))
	for alias := range declared {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		path := declared[alias]
		evaluated, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, fmt.Errorf("local root %q: %w", alias, err)
		}
		st, err := os.Stat(evaluated)
		if err != nil {
			return nil, fmt.Errorf("local root %q: %w", alias, err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("local root %q is not a directory", alias)
		}
		for _, otherAlias := range aliases {
			if otherAlias == alias {
				break // aliases are sorted: each unordered pair checked once
			}
			other := roots[otherAlias]
			if other == "" {
				continue
			}
			if pathsOverlap(evaluated, other) {
				return nil, fmt.Errorf("local roots %q and %q overlap after symlink evaluation — one filesystem object would have two transfer spellings", alias, otherAlias)
			}
		}
		roots[alias] = evaluated
	}
	return &Local{roots: roots}, nil
}

// pathsOverlap answers whether either evaluated root contains the other.
// Exact duplicates are the degenerate overlap. This is a namespace-integrity
// rule, not a convenience preference: transfer dedupe keys are spellings,
// and overlapping roots give one inode two spellings even before symlinks
// or hardlinks enter the picture.
func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	inside := func(child, parent string) bool {
		if parent == string(os.PathSeparator) {
			return true
		}
		return strings.HasPrefix(child, parent+string(os.PathSeparator))
	}
	return inside(a, b) || inside(b, a)
}

// evalDeepest resolves every symlink that exists anywhere in the chain,
// including a symlink whose target is dangling. The non-existent remainder
// is then re-joined lexically. The distinction matters at the security
// boundary: a terminal link to a not-yet-existing outside file cannot be
// resolved by filepath.EvalSymlinks, but the kernel still follows it when
// a write creates the target. The link target itself is knowable, so the
// honest confinement check resolves it rather than treating "dangling" as
// absence.
func evalDeepest(path string) (string, error) {
	return evalDeepestDepth(path, 0)
}

func evalDeepestDepth(path string, linkDepth int) (string, error) {
	if linkDepth > 40 {
		return "", fmt.Errorf("too many symlinks resolving %q", path)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("path %q is not absolute", path)
	}
	rest := strings.TrimPrefix(clean, string(os.PathSeparator))
	if rest == "" {
		return clean, nil
	}
	parts := strings.Split(rest, string(os.PathSeparator))
	cur := string(os.PathSeparator)
	for i, seg := range parts {
		next := filepath.Join(cur, seg)
		st, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				// Nothing beyond this component exists right now, so no later
				// symlink can participate in this resolution instant. Rejoin
				// the remainder lexically — creation racing this evaluation is
				// the enforcement layers' problem, and they close it: a symlink
				// appearing here before use dies at the anchored walk or the
				// kernel re-resolution, never redirects anything.
				tail := append([]string{cur}, parts[i:]...)
				return filepath.Join(tail...), nil
			}
			return "", err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				// Relative targets are interpreted from the directory holding
				// the link. cur is already fully resolved, so lexical joining
				// here does not hide another symlink transition.
				target = filepath.Join(cur, target)
			}
			tail := append([]string{target}, parts[i+1:]...)
			return evalDeepestDepth(filepath.Join(tail...), linkDepth+1)
		}
		cur = next
	}
	return cur, nil
}

// confinedPath is one resolved instance path in every form the two
// confinement layers need. lexical is the host-absolute cleaned path the
// portable fallback operates on; root is the evaluated root it is confined
// to. evalRel is the root-relative symlink-EVALUATED target spelling —
// the form the kernel layer resolves atomically beneath the root
// descriptor. evalParentRel and base split the object-level form: parent
// chain evaluated and pinned, terminal component acted on as an object.
type confinedPath struct {
	lexical       string
	root          string
	evalRel       string
	evalParentRel string
	base          string
}

// resolve maps an instance-relative path to its confined lexical form.
// followTerminal selects object-level (false: delete/rename/stat) versus
// chain-level (true: read/write/list/mkdir) confinement per the rules
// above. lexical is the non-Linux fallback's operating form. evalRel,
// evalParentRel, and base are the kernel enforcement layer's forms:
// root-relative EVALUATED spellings (symlink-free in the stable state,
// because userspace already resolved the chain with correct
// host-absolute semantics) that openat2 RESOLVE_BENEATH re-resolves
// atomically from the root descriptor. BENEATH — never IN_ROOT: IN_ROOT
// would clamp escaping resolution into silent wrong-path service, the
// exact lie the contract forbids, and would break legitimate
// inside-pointing absolute symlinks the evaluation layer already
// resolved honestly. Resolution and use are inseparable on every posix
// platform — one syscall on Linux, an fd-anchored walk elsewhere; only
// platforms without the at-syscall family keep the documented priced
// race.
func (p *Local) resolve(path string, followTerminal bool) (confinedPath, error) {
	var zero confinedPath
	if !strings.HasPrefix(path, "/") {
		return zero, fmt.Errorf("path %q is not rooted", path)
	}
	rest := strings.TrimPrefix(path, "/")
	alias, rel, _ := strings.Cut(rest, "/")
	root, ok := p.roots[alias]
	if !ok {
		return zero, fmt.Errorf("%w: no such root %q", ErrNotExist, alias)
	}
	// Lexical traversal is rejection, never correction: a ".." pop above
	// the declared root is an escape ATTEMPT, and cleaning it away would
	// silently serve a different path than the caller named — exactly
	// the clamping lie the contract forbids. Pops that stay inside the
	// root are ordinary posix normalization and remain legal.
	depth := 0
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return zero, fmt.Errorf("%w: %s", ErrEscapesRoot, path)
			}
		default:
			depth++
		}
	}
	cleaned := filepath.Clean("/" + rel)
	lexical := filepath.Join(root, cleaned)
	cp := confinedPath{lexical: lexical, root: root}
	atRoot := rel == "" || filepath.Clean(rel) == "."
	if atRoot {
		// The boundary itself: the relative forms are the root's own "." —
		// object mutations of it are refused upstream; List/Stat resolve
		// the root object directly.
		cp.evalRel = "."
		cp.evalParentRel = "."
		cp.base = "."
		if !followTerminal {
			return cp, nil
		}
	} else {
		cp.base = filepath.Base(lexical)
	}
	checkTarget := lexical
	if !followTerminal {
		checkTarget = filepath.Dir(lexical)
	}
	evaluated, err := evalDeepest(checkTarget)
	if err != nil {
		return zero, fmt.Errorf("%w: %v", ErrNotExist, err)
	}
	// The prefix shape breaks at the filesystem root: "/" + separator is
	// "//", which nothing starts with — every path would fail-closed and
	// a root-/ declaration would be dead configuration. Root-confinement
	// at / is trivially total: every evaluated absolute path is inside.
	rooted := root == string(os.PathSeparator)
	if !rooted && evaluated != root && !strings.HasPrefix(evaluated, root+string(os.PathSeparator)) {
		return zero, fmt.Errorf("%w: %s", ErrEscapesRoot, path)
	}
	// The kernel enforcement layer consumes root-relative EVALUATED forms:
	// userspace has already resolved every symlink with correct
	// host-absolute semantics, so the kernel never has to choose a meaning
	// for them — RESOLVE_BENEATH then atomically proves nothing escaped
	// between evaluation and use. evalRel is the full evaluated target for
	// chain-following operations; evalParentRel + base are the confined
	// parent and the terminal object name for object-level operations,
	// which must act on the terminal object itself, never through its link.
	strip := func(abs string) string {
		if rooted {
			r := strings.TrimPrefix(abs, "/")
			if r == "" {
				return "."
			}
			return r
		}
		if abs == root {
			return "."
		}
		return strings.TrimPrefix(strings.TrimPrefix(abs, root), "/")
	}
	if followTerminal {
		cp.evalRel = strip(evaluated)
	} else if !atRoot {
		// For object-level operations checkTarget was the parent already:
		// evaluation pinned the chain the object lives in, and the object
		// itself is acted on by name — never through its terminal link.
		cp.evalParentRel = strip(evaluated)
	}
	return cp, nil
}

// HostPath resolves an instance path to the evaluated host-absolute path
// the confined chain currently names. Project OS uses this only internally
// when materializing local launch profiles; filesystem reads/writes still
// go through provider operations, never through the returned path.
func (p *Local) HostPath(path string) (string, error) {
	cp, err := p.resolve(path, true)
	if err != nil {
		return "", err
	}
	if cp.evalRel == "." {
		return cp.root, nil
	}
	return filepath.Join(cp.root, cp.evalRel), nil
}

// TransferPath is the confined operation spelling: local resolution
// itself validates and acts on the cleaned form, so transfer rows carry
// that same form. Unlike remote posix, no semantic information is lost —
// the provider never passes a raw x/../ spelling through to the kernel.
func (p *Local) TransferPath(path string) string {
	key, _ := canonicalLocalLexicalKey(path)
	return key
}

// CanonicalPath — the instance spelling is posix-shaped regardless of
// host OS. The cleaning must mirror RESOLUTION semantics, not plain
// posix: the alias is a virtual first segment, so a ".." pop at the
// alias boundary is an escape rejection in resolution — cleaning the
// full spelling posix-style would collapse /proj/../proj2/x onto the
// legitimate key /proj2/x and let invalid spellings squat on valid keys.
// Alias-aware cleaning keys the escape corner into the inside-alias
// namespace instead: consistent, never squats, and exact for every
// spelling that can actually transfer. Symlink aliasing is resolved,
// not priced: keys flow through the evaluation layer below, so aliased
// spellings of one object collide exactly as the dedupe invariant
// requires.
func (p *Local) CanonicalPath(_ context.Context, path string) string {
	lexicalKey, escapeShaped := canonicalLocalLexicalKey(path)
	if escapeShaped {
		// Escape-shaped spelling keyed as its raw self — it can never
		// transfer, so no semantic resolution is owed.
		return lexicalKey
	}
	if !strings.HasPrefix(path, "/") {
		return lexicalKey
	}
	rest := strings.TrimPrefix(path, "/")
	alias, rel, _ := strings.Cut(rest, "/")
	root, ok := p.roots[alias]
	if !ok || rel == "" {
		// Unknown aliases and boundary spellings carry no resolvable
		// chain — the lexical key is all the truth there is.
		return lexicalKey
	}
	// Semantic layer: the same evaluation machinery resolution enforces,
	// run over the cleaned confined spelling. Two spellings whose bytes
	// flow to one object resolve to one evaluated path and therefore
	// share a key — the aliasing the lexical scheme was blind to.
	cleaned := filepath.Clean("/" + rel)
	evaluated, err := evalDeepest(filepath.Join(root, cleaned))
	if err != nil {
		return lexicalKey
	}
	sep := string(os.PathSeparator)
	if root != sep && evaluated != root && !strings.HasPrefix(evaluated, root+sep) {
		// Resolves outside the root — an escape-shaped-through-symlinks
		// spelling can never transfer, so it keys lexically: distinct,
		// consistent, harmless.
		return lexicalKey
	}
	var evalRel string
	if root == sep {
		evalRel = strings.TrimPrefix(evaluated, sep)
	} else {
		evalRel = strings.TrimPrefix(strings.TrimPrefix(evaluated, root), sep)
	}
	if evalRel == "" {
		return "/" + alias
	}
	return "/" + alias + "/" + filepath.ToSlash(evalRel)
}

// canonicalLocalLexicalKey is the pre-semantic dedupe truth: posix
// cleaning over the instance spelling, with escape-shaped spellings
// keyed as their raw selves so a dead row can never squat on a live
// target's key. It survives as the degradation shape whenever semantic
// resolution cannot answer.
func canonicalLocalLexicalKey(path string) (string, bool) {
	if !strings.HasPrefix(path, "/") {
		return path, false
	}
	rest := strings.TrimPrefix(path, "/")
	alias, rel, _ := strings.Cut(rest, "/")
	if rel == "" {
		return "/" + alias, false
	}
	// Escape-shaped spellings (a ".." pop above the boundary) are escape
	// rejections in resolution — they can never transfer. Cleaning them
	// anyway would collapse /proj/a/../../x onto the legitimate key
	// /proj/x and let a dead row squat on a live target. They key as
	// their raw selves: distinct from every valid key, consistent per
	// spelling, and harmless because invalid rows hold no real target.
	depth := 0
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return path, true
			}
		default:
			depth++
		}
	}
	cleaned := pathCleanPOSIX("/" + rel)
	if cleaned == "/" {
		return "/" + alias, false
	}
	return "/" + alias + cleaned, false
}

// atInstanceRoot reports whether the path names a declared root's
// boundary itself (/alias). Mutating the confinement boundary is not a
// file operation — delete/rename/write of the root are rejected
// unconditionally, whatever the operator's host permissions are.
func (p *Local) atInstanceRoot(path string) bool {
	if splitInstancePath(path) {
		return false
	}
	rest := strings.TrimPrefix(path, "/")
	_, rel, _ := strings.Cut(rest, "/")
	return rel == "" || filepath.Clean(rel) == "."
}

// splitInstancePath separates the synthetic-root shape (bare "/") from
// aliased paths; only List may operate on the synthetic root.
func splitInstancePath(path string) (isRoot bool) {
	return path == "" || path == "/"
}

func kindOf(mode os.FileMode) string {
	switch {
	case mode.IsRegular():
		return KindFile
	case mode.IsDir():
		return KindDir
	case mode&os.ModeSymlink != 0:
		return KindSymlink
	default:
		return KindOther
	}
}

func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case os.IsNotExist(err):
		return fmt.Errorf("%w: %v", ErrNotExist, err)
	case errors.Is(err, syscall.ENOTEMPTY):
		// Ordered before IsExist deliberately: Go's os.IsExist matches
		// ENOTEMPTY (a non-empty directory exists), but the contract's
		// honest answer for a non-recursive delete is ErrNotEmpty.
		return fmt.Errorf("%w: %v", ErrNotEmpty, err)
	case os.IsPermission(err):
		// The deployment host refused — the root is reachable, the
		// daemon's own account is the boundary. Never degrade this to
		// unavailability: the remedy (host permissions) lives at a
		// different layer than the remedy for a downed provider.
		return fmt.Errorf("%w: %v", ErrPermission, err)
	case os.IsExist(err):
		return fmt.Errorf("%w: %v", ErrExist, err)
	case errors.Is(err, syscall.EISDIR):
		return fmt.Errorf("%w: directory is not a byte stream", ErrUnsupported)
	case errors.Is(err, syscall.EXDEV):
		return fmt.Errorf("%w: cross-device rename", ErrUnsupported)
	default:
		return err
	}
}

// fallbackLocalIdentity is the portable weakest honest version evidence:
// size plus the finest mtime the host filesystem exposes. Linux builds
// strengthen it with device+inode in localFileIdentity.
func fallbackLocalIdentity(info os.FileInfo) string {
	return fmt.Sprintf("size:%d:mtime:%d", info.Size(), info.ModTime().UnixNano())
}

func entryOf(name string, info os.FileInfo, dir string) FileEntry {
	kind := kindOf(info.Mode())
	e := FileEntry{
		Name:    name,
		Kind:    kind,
		Size:    info.Size(),
		ModTime: info.ModTime(),
	}
	if kind == KindSymlink {
		if target, err := os.Readlink(filepath.Join(dir, name)); err == nil {
			e.Target = target
		}
	}
	return e
}

func (p *Local) List(ctx context.Context, path string) ([]FileEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The synthetic instance root lists the declared roots themselves —
	// the only coherent browsing shape, and the same one s3 bucket
	// listing takes. These entries are namespace truth, not filesystem
	// objects.
	if splitInstancePath(path) {
		var out []FileEntry
		for alias := range p.roots {
			out = append(out, FileEntry{Name: alias, Kind: KindDir, Size: -1})
		}
		return out, nil
	}
	cp, err := p.resolve(path, true)
	if err != nil {
		return nil, err
	}
	// Enumeration is chunked, never whole-directory: os.ReadDir would
	// materialize every dirent before the cap can apply, which is exactly
	// the memory shape the cap exists to bound. ReadDir batches stream.
	dir, err := openDirFd(cp)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var out []FileEntry
	for len(out) <= ListSoftCap {
		batch, rerr := dir.ReadDir(512)
		for _, de := range batch {
			info, err := de.Info()
			if err != nil {
				// A child racing deletion mid-listing is honest absence, not
				// a failed listing. Anything else — a dying disk, an I/O
				// error — is a PARTIAL listing wearing a complete one:
				// dropping the entry would report the child as absent when
				// it may exist, and absence truth downstream (the project
				// scanner's enumeration contract) would fabricate against
				// it. The honest shape for an observation that failed is a
				// failed listing.
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, mapErr(err)
			}
			out = append(out, entryOf(de.Name(), info, cp.lexical))
			if len(out) > ListSoftCap {
				break
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, mapErr(rerr)
		}
	}
	return out, nil
}

// Stat is object truth — lstat semantics. A symlink is described as a
// symlink with its target exactly as listings report it; visibility of
// filesystem truth is not a confinement escape. Parent-chain confinement
// still applies: an object whose parent chain exits the root is outside,
// whatever its own terminal component is.
func (p *Local) Stat(ctx context.Context, path string) (FileMeta, error) {
	if err := ctx.Err(); err != nil {
		return FileMeta{}, err
	}
	if splitInstancePath(path) {
		return FileMeta{}, fmt.Errorf("%w: synthetic root has no metadata", ErrUnsupported)
	}
	cp, err := p.resolve(path, false)
	if err != nil {
		return FileMeta{}, err
	}
	info, err := statObjectFd(cp)
	if err != nil {
		return FileMeta{}, mapErr(err)
	}
	e := entryOf(filepath.Base(cp.lexical), info, filepath.Dir(cp.lexical))
	return FileMeta{Kind: e.Kind, Size: e.Size, ModTime: e.ModTime, Target: e.Target, Identity: localFileIdentity(info)}, nil
}

// StatFollow is transfer metadata truth: metadata for the object the
// positional read/write path will actually reach after terminal symlink
// resolution. It never replaces Stat's object truth on the file-manager
// surface; it exists because transfer byte truth must describe the bytes,
// not the link object.
func (p *Local) StatFollow(ctx context.Context, path string) (FileMeta, error) {
	if err := ctx.Err(); err != nil {
		return FileMeta{}, err
	}
	if splitInstancePath(path) {
		return FileMeta{}, fmt.Errorf("%w: synthetic root has no metadata", ErrUnsupported)
	}
	cp, err := p.resolve(path, true)
	if err != nil {
		return FileMeta{}, err
	}
	info, err := statFollowFd(cp)
	if err != nil {
		return FileMeta{}, mapErr(err)
	}
	return FileMeta{Kind: kindOf(info.Mode()), Size: info.Size(), ModTime: info.ModTime(), Identity: localFileIdentity(info)}, nil
}

func (p *Local) Read(ctx context.Context, path string, off int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if splitInstancePath(path) {
		return nil, fmt.Errorf("%w: synthetic root is not a byte stream", ErrUnsupported)
	}
	if off < 0 {
		return nil, fmt.Errorf("negative offset %d", off)
	}
	cp, err := p.resolve(path, true)
	if err != nil {
		return nil, err
	}
	return openReadFd(cp, off)
}

// Write is positional. A write at offset 0 replaces content (O_TRUNC
// first) — every in-system writer at offset 0 is a content replacement:
// fresh upload staging, transfer restart, buffer-save. Writes at nonzero
// offsets never truncate — they are transfer-resume chunk truth. The
// contract's no-silent-partial rule binds: a short write is an error,
// never a quiet success.
func (p *Local) Write(ctx context.Context, path string, off int64, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if splitInstancePath(path) {
		return fmt.Errorf("%w: synthetic root is not writable", ErrUnsupported)
	}
	if off < 0 {
		return fmt.Errorf("negative offset %d", off)
	}
	if p.atInstanceRoot(path) {
		return fmt.Errorf("%w: the confinement boundary is not writable", ErrUnsupported)
	}
	cp, err := p.resolve(path, true)
	if err != nil {
		return err
	}
	f, err := openWriteFd(cp, off)
	if err != nil {
		return err
	}
	defer f.Close()
	if off > 0 {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return err
		}
	}
	_, err = io.Copy(f, r)
	return err
}

func (p *Local) Mkdir(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if splitInstancePath(path) {
		return fmt.Errorf("%w: synthetic root is not creatable", ErrUnsupported)
	}
	cp, err := p.resolve(path, true)
	if err != nil {
		return err
	}
	return mkdirFd(cp)
}

func (p *Local) Rename(ctx context.Context, from, to string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if splitInstancePath(from) || splitInstancePath(to) {
		return fmt.Errorf("%w: synthetic root is not renamable", ErrUnsupported)
	}
	if p.atInstanceRoot(from) || p.atInstanceRoot(to) {
		return fmt.Errorf("%w: the confinement boundary is not renamable", ErrUnsupported)
	}
	cpFrom, err := p.resolve(from, false)
	if err != nil {
		return err
	}
	cpTo, err := p.resolve(to, false)
	if err != nil {
		return err
	}
	// Contract rename never replaces: a target collision is ErrExist,
	// checked before the kernel's silently-replacing rename semantics
	// can run. The check/act gap is operator-facing honesty, not a
	// security boundary — confinement is already proven for both halves.
	return renameFd(cpFrom, cpTo)
}

// Delete removes the object AT the path, never what it points at —
// os.Remove/RemoveAll do not follow terminal symlinks, which is exactly
// the object-level semantics the confinement check established. An
// escaping symlink is deletable litter, not a protected escape.
func (p *Local) Delete(ctx context.Context, path string, recursive bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if splitInstancePath(path) {
		return fmt.Errorf("%w: synthetic root is not deletable", ErrUnsupported)
	}
	if p.atInstanceRoot(path) {
		return fmt.Errorf("%w: the confinement boundary is not deletable", ErrUnsupported)
	}
	cp, err := p.resolve(path, false)
	if err != nil {
		return err
	}
	return deleteFd(cp, recursive)
}
