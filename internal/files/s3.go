// Ref: .teos/sections/07-file-manager.md — the s3 provider. Object-store
// honesty rules bind throughout:
//
//   - Directories are a prefix ILLUSION — listed synthetically from key
//     prefixes with Size=-1. mkdir writes the conventional zero-byte
//     slash-terminated marker key, honestly implemented.
//   - Offset write is impossible: object storage writes are object-atomic.
//     Write at nonzero offset is ErrUnsupported, never emulated.
//   - Write is two-pass by necessity: SigV4 commits to the payload hash
//     before transmission, so the stream spools to a temp file (bounded
//     memory, honest length) and PUTs with the real hash.
//   - Rename is copy+delete as a pair — failure reports the halfway
//     state honestly. Directory rename walks the prefix.
//   - Listings are complete: pagination is followed to exhaustion —
//     a truncated listing is a lie about what the bucket holds.
package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// S3 serves the `s3` instance against one configured endpoint.
type S3 struct {
	endpoint  string // scheme://host[:port], no trailing slash
	creds     sigv4Credentials
	pathStyle bool
	http      *http.Client
}

func NewS3(endpoint, region, accessKey, secretKey string, pathStyle bool) (*S3, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("s3 endpoint is empty")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("s3 endpoint %q is not a valid URL", endpoint)
	}
	if accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("s3 credentials are incomplete")
	}
	return &S3{
		endpoint:  strings.TrimSuffix(endpoint, "/"),
		creds:     sigv4Credentials{accessKey: accessKey, secretKey: secretKey, region: region},
		pathStyle: pathStyle,
		http:      &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

// splitKey maps an instance-relative path to bucket + key. Object keys
// use '/' separators natively; the mapping is mechanical.
func splitKey(path string) (bucket, key string, err error) {
	if !strings.HasPrefix(path, "/") {
		return "", "", fmt.Errorf("path %q is not rooted", path)
	}
	rest := strings.TrimPrefix(path, "/")
	bucket, key, _ = strings.Cut(rest, "/")
	if bucket == "" {
		return "", "", fmt.Errorf("%w: no bucket in path", ErrNotExist)
	}
	return bucket, key, nil
}

func splitInstanceRootish(path string) (isRoot bool) { return path == "" || path == "/" }

// request builds and signs one call. bodyHash commits the signature to
// the exact payload; bodyLen sets Content-Length explicitly because the
// services reject chunked unknown-length PUTs outside the streaming
// signature shapes v1 does not implement.
func (s *S3) request(ctx context.Context, method, bucket, key string, query url.Values, headers http.Header, body io.Reader, bodyLen int64, bodyHash string) (*http.Response, error) {
	var u url.URL
	u.Scheme = strings.SplitN(s.endpoint, "://", 2)[0]
	u.Host = strings.SplitN(s.endpoint, "://", 2)[1]
	if s.pathStyle {
		u.Path = "/" + bucket
		if key != "" {
			u.Path += "/" + key
		}
	} else if bucket != "" {
		u.Host = bucket + "." + u.Host
		u.Path = "/" + key
	} else {
		u.Path = "/"
	}
	// Wire coherence is the signature's meaning: the bytes on the wire
	// must BE the bytes the signature commits to, because the server
	// reconstructs the canonical request from what it receives. Go's
	// default escaping is lenient (sub-delims pass literally, query
	// spaces ride '+' form-encoding) while SigV4 canonicalization is
	// strict — keys named report+final.txt would sign one path and
	// transmit another, and every operation on them would 403. RawPath
	// and a hand-built strict RawQuery close the gap by construction:
	// the wire form is the canonical form, no server normalization
	// behavior is ever depended on.
	strict := uriEncode(u.Path, true)
	if strict != u.EscapedPath() {
		u.RawPath = strict
	}
	var pairs []string
	for key, values := range query {
		for _, v := range values {
			pairs = append(pairs, uriEncode(key, false)+"="+uriEncode(v, false))
		}
	}
	u.RawQuery = strings.Join(pairs, "&")

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	// The parse inside NewRequest is lenient-shaped again — overwrite
	// with the strict fields directly so nothing reinterprets them.
	req.URL = &u
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if bodyLen >= 0 {
		req.ContentLength = bodyLen
	}
	s.creds.sign(req, bodyHash, time.Now())
	return s.http.Do(req)
}

var emptyHash = sha256Hex(nil)

// s3Error maps the response status into the closed vocabulary. Detail
// bodies are consumed for transport hygiene but never surface — they
// can carry endpoint internals.
func s3Error(resp *http.Response) error {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch resp.StatusCode {
	case 404:
		return fmt.Errorf("%w: object not found", ErrNotExist)
	case 409:
		return fmt.Errorf("%w: conflict", ErrExist)
	default:
		return fmt.Errorf("s3 status %d", resp.StatusCode)
	}
}

type listBucketResult struct {
	XMLName  xml.Name `xml:"ListBucketResult"`
	Contents []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

type listBucketsResult struct {
	Buckets struct {
		Bucket []struct {
			Name         string `xml:"Name"`
			CreationDate string `xml:"CreationDate"`
		} `xml:"Bucket"`
	} `xml:"Buckets"`
}

func parseS3Time(s string) time.Time {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func (s *S3) listBuckets(ctx context.Context) ([]FileEntry, error) {
	resp, err := s.request(ctx, "GET", "", "", nil, nil, nil, 0, emptyHash)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, s3Error(resp)
	}
	var result listBucketsResult
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("bucket list decode: %w", err)
	}
	var out []FileEntry
	for _, b := range result.Buckets.Bucket {
		out = append(out, FileEntry{Name: b.Name, Kind: KindDir, Size: -1, ModTime: parseS3Time(b.CreationDate)})
	}
	return out, nil
}

// listPage is one delimiter-collapsed page; callers loop continuation
// tokens so listings are always complete. delimiter is "/" for browsing
// and "" for recursive walks — a collapsed prefix listing literally
// cannot see the keys a recursive copy/delete must move.
func (s *S3) listPage(ctx context.Context, bucket, prefix, token, delimiter string) (*listBucketResult, error) {
	q := url.Values{}
	q.Set("list-type", "2")
	if delimiter != "" {
		q.Set("delimiter", delimiter)
	}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if token != "" {
		q.Set("continuation-token", token)
	}
	resp, err := s.request(ctx, "GET", bucket, "", q, nil, nil, 0, emptyHash)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, s3Error(resp)
	}
	var result listBucketResult
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("list decode: %w", err)
	}
	return &result, nil
}

func (s *S3) headObject(ctx context.Context, bucket, key string) (size int64, mod time.Time, identity string, err error) {
	resp, err := s.request(ctx, "HEAD", bucket, key, nil, nil, nil, 0, emptyHash)
	if err != nil {
		return 0, time.Time{}, "", err
	}
	if resp.StatusCode != 200 {
		return 0, time.Time{}, "", s3Error(resp)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	mod = time.Time{}
	if h := resp.Header.Get("Last-Modified"); h != "" {
		if t, terr := time.Parse("Mon, 02 Jan 2006 15:04:05 GMT", h); terr == nil {
			mod = t
		}
	}
	// ETag is opaque version evidence — not assumed to be a content hash,
	// only required by the S3 model to change across object replacement.
	// Long-tail implementations that omit it degrade honestly to the wire's
	// size+mtime evidence rather than inventing strength they do not carry.
	if etag := resp.Header.Get("ETag"); etag != "" {
		identity = "etag:" + etag
	} else {
		identity = fmt.Sprintf("size:%d:mtime:%d", resp.ContentLength, mod.UnixNano())
	}
	return resp.ContentLength, mod, identity, nil
}

// prefixExists answers whether any key lives under the prefix — the
// directory illusion's existence test.
func (s *S3) prefixExists(ctx context.Context, bucket, prefix string) (bool, error) {
	q := url.Values{}
	q.Set("list-type", "2")
	q.Set("prefix", prefix)
	q.Set("max-keys", "1")
	resp, err := s.request(ctx, "GET", bucket, "", q, nil, nil, 0, emptyHash)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false, s3Error(resp)
	}
	var result listBucketResult
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}
	return len(result.Contents) > 0 || len(result.CommonPrefixes) > 0, nil
}

// RequiresUploadStaging declares the object-atomic truth: chunks cannot
// append in place, so the transfer engine spools server-side and writes
// the object once at completion.
func (s *S3) RequiresUploadStaging() bool { return true }

func (s *S3) List(ctx context.Context, path string) ([]FileEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if splitInstanceRootish(path) {
		return s.listBuckets(ctx)
	}
	bucket, key, err := splitKey(path)
	if err != nil {
		return nil, err
	}
	prefix := key
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	// A bare bucket path lists the bucket root; anything deeper lists the
	// prefix's immediate children through the delimiter illusion.
	var out []FileEntry
	token := ""
	seen := 0
	for {
		page, err := s.listPage(ctx, bucket, prefix, token, "/")
		if err != nil {
			return nil, err
		}
		for _, cp := range page.CommonPrefixes {
			name := strings.TrimSuffix(strings.TrimPrefix(cp.Prefix, prefix), "/")
			if name == "" {
				continue
			}
			out = append(out, FileEntry{Name: name, Kind: KindDir, Size: -1})
		}
		for _, obj := range page.Contents {
			name := strings.TrimPrefix(obj.Key, prefix)
			if name == "" {
				continue // the prefix marker key itself is not a child
			}
			if strings.HasSuffix(obj.Key, "/") {
				// Slash-terminated marker keys ARE the directory illusion's
				// filesystem truth — render as dirs, never as empty files.
				out = append(out, FileEntry{Name: strings.TrimSuffix(name, "/"), Kind: KindDir, Size: -1, ModTime: parseS3Time(obj.LastModified)})
				continue
			}
			out = append(out, FileEntry{Name: name, Kind: KindFile, Size: obj.Size, ModTime: parseS3Time(obj.LastModified)})
		}
		seen++
		if !page.IsTruncated {
			break
		}
		if len(out) > ListSoftCap {
			// The cap is the listing contract — stop paging rather than
			// accumulating unbounded object truth. The plus-one page's
			// partial entries are truncation evidence, exactly as with
			// posix providers.
			break
		}
		token = page.NextContinuationToken
		if token == "" {
			return nil, fmt.Errorf("s3 listing truncated without continuation token")
		}
		if seen > 10000 {
			return nil, fmt.Errorf("s3 listing pagination runaway")
		}
	}
	return out, nil
}

func (s *S3) Stat(ctx context.Context, path string) (FileMeta, error) {
	if err := ctx.Err(); err != nil {
		return FileMeta{}, err
	}
	if splitInstanceRootish(path) {
		return FileMeta{}, fmt.Errorf("%w: synthetic root has no metadata", ErrUnsupported)
	}
	bucket, key, err := splitKey(path)
	if err != nil {
		return FileMeta{}, err
	}
	if key == "" || strings.HasSuffix(key, "/") {
		// Bucket root or a prefix illusion: existence is the listing test.
		// Zero-byte marker keys stat as the dir they mark, not as files.
		prefix := key
		if prefix != "" && !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		exists, err := s.prefixExists(ctx, bucket, prefix)
		if err != nil {
			return FileMeta{}, err
		}
		if !exists && key != "" {
			// A trailing-slash path may still be an object named exactly so
			// — but the marker read already covers it; absence is honest.
			return FileMeta{}, fmt.Errorf("%w: %s", ErrNotExist, path)
		}
		return FileMeta{Kind: KindDir, Size: -1}, nil
	}
	size, mod, identity, err := s.headObject(ctx, bucket, key)
	if err == nil {
		return FileMeta{Kind: KindFile, Size: size, ModTime: mod, Identity: identity}, nil
	}
	if !errors.Is(err, ErrNotExist) {
		return FileMeta{}, err
	}
	// Object storage ambiguity: the path may name a prefix illusion whose
	// spelling lacks the trailing slash. Probe before declaring absence.
	exists, perr := s.prefixExists(ctx, bucket, key+"/")
	if perr == nil && exists {
		return FileMeta{Kind: KindDir, Size: -1}, nil
	}
	return FileMeta{}, err
}

func (s *S3) Read(ctx context.Context, path string, off int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if off < 0 {
		return nil, fmt.Errorf("negative offset %d", off)
	}
	bucket, key, err := splitKey(path)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, fmt.Errorf("%w: bucket root is not a byte stream", ErrUnsupported)
	}
	headers := http.Header{}
	if off > 0 {
		headers.Set("Range", fmt.Sprintf("bytes=%d-", off))
	}
	resp, err := s.request(ctx, "GET", bucket, key, nil, headers, nil, 0, emptyHash)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 416 && off > 0 {
		// The only range shape this provider ever sends is bytes=N- — an
		// unsatisfiable answer to it means exactly one thing: the offset
		// is at or past end-of-object. EOF is the honest empty stream.
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return io.NopCloser(strings.NewReader("")), nil
	}
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		return nil, s3Error(resp)
	}
	if resp.StatusCode == 200 && off > 0 {
		// The server ignored Range entirely (out-of-spec but real in the
		// SeaweedFS-class long tail). Serving the whole object as the
		// range would be byte-dishonest, and serving empty is data loss —
		// the only honest answer is to discard the prefix the caller
		// already has. Cost honesty: this re-reads committed bytes, which
		// is exactly why ranged GETs matter.
		if _, err := io.CopyN(io.Discard, resp.Body, off); err != nil {
			resp.Body.Close()
			if err == io.EOF {
				// Object shorter than the offset — EOF, honestly empty.
				return io.NopCloser(strings.NewReader("")), nil
			}
			return nil, err
		}
		return resp.Body, nil
	}
	return resp.Body, nil
}

func (s *S3) Write(ctx context.Context, path string, off int64, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if off < 0 {
		return fmt.Errorf("negative offset %d", off)
	}
	if off != 0 {
		// Object storage writes are object-atomic. The transfer engine
		// restages server-side rather than appending in place — there is
		// no honest emulation of a mid-object write.
		return fmt.Errorf("%w: object storage writes are object-atomic; nonzero offset", ErrUnsupported)
	}
	bucket, key, err := splitKey(path)
	if err != nil {
		return err
	}
	if key == "" {
		return fmt.Errorf("%w: bucket root is not writable", ErrUnsupported)
	}
	// Two-pass necessity: the signature commits to the payload hash before
	// transmission. A seekable stream (the transfer engine's spool file is
	// exactly one) hashes in place and rewinds — no second copy of the
	// object ever exists. Non-seekable streams spool to disk as the
	// bounded-memory fallback.
	var body io.Reader
	var n int64
	var hash string
	if sk, ok := r.(io.Seeker); ok {
		start, err := sk.Seek(0, io.SeekCurrent)
		if err != nil {
			return fmt.Errorf("seek position: %w", err)
		}
		h := sha256.New()
		n, err = io.Copy(h, r)
		if err != nil {
			return fmt.Errorf("hash pass: %w", err)
		}
		hash = hex.EncodeToString(h.Sum(nil))
		if _, err := sk.Seek(start, io.SeekStart); err != nil {
			return fmt.Errorf("rewind: %w", err)
		}
		// Limit to exactly the hashed length — a concurrently-truncated
		// file must fail the send, never silently sign one length and
		// transmit another.
		body = io.LimitReader(r, n)
	} else {
		spool, err := os.CreateTemp("", "terminu-s3-spool-*")
		if err != nil {
			return err
		}
		defer os.Remove(spool.Name())
		defer spool.Close()
		h := sha256.New()
		n, err = io.Copy(io.MultiWriter(spool, h), r)
		if err != nil {
			return fmt.Errorf("spool: %w", err)
		}
		hash = hex.EncodeToString(h.Sum(nil))
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			return err
		}
		body = spool
	}
	resp, err := s.request(ctx, "PUT", bucket, key, nil, nil, body, n, hash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return s3Error(resp)
	}
	return nil
}

// SweepSpoolOrphans removes crash-orphaned non-seeker write spools from
// the system temp dir. The Write path defers removal, so orphans only
// exist when the process died mid-write — boot recovery is their honest
// graveyard. Best-effort: a sweeping failure never blocks startup.
func SweepSpoolOrphans() {
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "terminu-s3-spool-*"))
	if err != nil {
		return
	}
	for _, m := range matches {
		os.Remove(m)
	}
}

// TransferPath is exact key truth — object storage has no posix path
// normalization to preserve or correct.
func (s *S3) TransferPath(path string) string { return path }

// CanonicalPath is identity by namespace truth: object keys are literal
// byte strings, so /b/./x and /b/x are genuinely different objects —
// collapsing them would dedupe apart keys that share no bytes. The
// invariant this feeds is per-key-exact here, which is exact per object.
func (s *S3) CanonicalPath(_ context.Context, path string) string {
	return path
}

func (s *S3) Mkdir(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bucket, key, err := splitKey(path)
	if err != nil {
		return err
	}
	if key == "" {
		return fmt.Errorf("%w: bucket creation is not a file operation", ErrUnsupported)
	}
	marker := key
	if !strings.HasSuffix(marker, "/") {
		marker += "/"
	}
	// Honest collision: anything already living at or under the prefix
	// means the directory exists in every sense object storage has one.
	exists, err := s.prefixExists(ctx, bucket, marker)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: prefix already exists", ErrExist)
	}
	// A FILE at the exact spelling is the posix-impossible ambiguity:
	// file and directory cannot share a name in any coherent namespace.
	// Object storage would physically allow both; the provider refuses
	// because no client could ever render the truth of the collision.
	fileExists, err := s.objectExists(ctx, bucket, key)
	if err != nil {
		return err
	}
	if fileExists {
		return fmt.Errorf("%w: a file already holds this exact name", ErrExist)
	}
	// The no-op-shaped key write, honestly implemented: a real zero-byte
	// slash-terminated marker object.
	resp, err := s.request(ctx, "PUT", bucket, marker, nil, nil, strings.NewReader(""), 0, emptyHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return s3Error(resp)
	}
	return nil
}

func (s *S3) copyObject(ctx context.Context, bucket, fromKey, toKey string) error {
	headers := http.Header{}
	headers.Set("X-Amz-Copy-Source", uriEncode(bucket+"/"+fromKey, true))
	resp, err := s.request(ctx, "PUT", bucket, toKey, nil, headers, nil, 0, emptyHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return s3Error(resp)
	}
	return nil
}

func (s *S3) deleteObject(ctx context.Context, bucket, key string) error {
	resp, err := s.request(ctx, "DELETE", bucket, key, nil, nil, nil, 0, emptyHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 && resp.StatusCode != 200 {
		return s3Error(resp)
	}
	return nil
}

// objectExists distinguishes presence honestly: s3 DELETE is
// idempotent-success even for missing keys, so absence must be proven
// before claiming anything was deleted.
func (s *S3) objectExists(ctx context.Context, bucket, key string) (bool, error) {
	_, _, _, err := s.headObject(ctx, bucket, key)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrNotExist) {
		return false, nil
	}
	return false, err
}

// renameTargetOccupied probes every namespace shape the rename could
// overwrite or render ambiguous. Object storage's flat namespace admits
// three coexisting shapes at one spelling — the exact file object, the
// slash-terminated marker object, and children beneath the prefix — while
// the file manager's coherence contract is posix's one-name-one-type.
// A rename that materializes target keys while ANY shape exists either
// silently overwrites live objects (the data-loss shape the review
// reproduced) or creates a file+dir ambiguity the posix surface cannot
// represent. Two probes cover all three shapes: the exact slashless
// object, then the prefix listing — which matches the marker object too,
// because the marker key itself carries the prefix spelling.
func (s *S3) renameTargetOccupied(ctx context.Context, bucket, toKey string) (bool, error) {
	trimmed := strings.TrimSuffix(toKey, "/")
	if trimmed != "" {
		exists, err := s.objectExists(ctx, bucket, trimmed)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return s.prefixExists(ctx, bucket, ensureSlash(trimmed))
}

func (s *S3) Rename(ctx context.Context, from, to string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fromBucket, fromKey, err := splitKey(from)
	if err != nil {
		return err
	}
	toBucket, toKey, err := splitKey(to)
	if err != nil {
		return err
	}
	if fromBucket != toBucket {
		return fmt.Errorf("%w: cross-bucket rename", ErrUnsupported)
	}
	if fromKey == "" || toKey == "" {
		return fmt.Errorf("%w: bucket root is not renamable", ErrUnsupported)
	}
	// Target collision is ErrExist, and collision means EVERY namespace
	// shape — not just the one the spelling suggests. The probe runs
	// before any source-shape logic because every rename shape
	// materializes keys at this namespace position. Priced honestly:
	// probe-then-act is not atomic — object storage exposes no multi-key
	// conditional move — but the window is the operator's own concurrency,
	// never a silent overwrite of what was already there at probe time.
	occupied, err := s.renameTargetOccupied(ctx, toBucket, toKey)
	if err != nil {
		return err
	}
	if occupied {
		return fmt.Errorf("%w: rename target exists", ErrExist)
	}
	isDir := strings.HasSuffix(fromKey, "/")
	if isDir {
		// Rename into one's own child is the flat-namespace destruction
		// shape posix forbids: copies land UNDER the source prefix, and
		// the delete pass then reaps them with the originals — the tree
		// does not move, it vanishes. Refusal is the only honest answer.
		if strings.HasPrefix(ensureSlash(toKey), ensureSlash(fromKey)) {
			return fmt.Errorf("%w: cannot rename a prefix into its own child", ErrUnsupported)
		}
		return s.renamePrefix(ctx, fromBucket, ensureSlash(fromKey), ensureSlash(toKey))
	}
	src, err := s.objectExists(ctx, fromBucket, fromKey)
	if err != nil {
		return err
	}
	if !src {
		// Perhaps a prefix spelled without its slash — same ambiguity Stat
		// resolves. Probe the dir shape before declaring absence.
		dirExists, derr := s.prefixExists(ctx, fromBucket, fromKey+"/")
		if derr == nil && dirExists {
			if strings.HasPrefix(ensureSlash(toKey), fromKey+"/") {
				return fmt.Errorf("%w: cannot rename a prefix into its own child", ErrUnsupported)
			}
			return s.renamePrefix(ctx, fromBucket, fromKey+"/", ensureSlash(toKey))
		}
		return fmt.Errorf("%w: %s", ErrNotExist, from)
	}
	// The source is an exact file object. A slash-terminated target
	// spelling is a directory position — posix answers ENOTDIR-family for
	// file-onto-directory renames, and silently materializing an object
	// literally named "dst/" would be neither a file rename nor a marker
	// anyone asked for.
	if strings.HasSuffix(toKey, "/") {
		return fmt.Errorf("%w: a file cannot rename onto a directory spelling", ErrUnsupported)
	}
	if err := s.copyObject(ctx, fromBucket, fromKey, toKey); err != nil {
		return err
	}
	if err := s.deleteObject(ctx, fromBucket, fromKey); err != nil {
		// The halfway state, honestly: the copy exists at the target and
		// the source survives — nothing is lost, but it is not a rename.
		return fmt.Errorf("copy+delete halfway: copied to target, source delete failed: %w", err)
	}
	return nil
}

func ensureSlash(s string) string {
	if !strings.HasSuffix(s, "/") {
		return s + "/"
	}
	return s
}

// renamePrefix walks every key under the source prefix, copying each to
// the target spelling and deleting the source as it goes. The walk
// always reads the FIRST page of what remains rather than following
// continuation tokens across mutation: processed keys are already
// deleted, so each re-list surfaces the next batch — progress is
// guaranteed by deletion, never by token semantics S3 does not document
// for concurrent mutation. Memory stays bounded to one protocol page no
// matter how large the tree; the pre-accumulation shape (every key in
// memory before the first copy) let operator-triggered recursion amplify
// memory by the full object count of an externally-sized bucket.
//
// Object storage has no atomic multi-key move: a mid-walk failure
// reports the halfway state honestly — how many keys fully moved before
// the failure — rather than pretending otherwise.
func (s *S3) renamePrefix(ctx context.Context, bucket, fromPrefix, toPrefix string) error {
	moved := 0
	seen := false
	for {
		page, err := s.listPage(ctx, bucket, fromPrefix, "", "")
		if err != nil {
			if moved > 0 {
				return fmt.Errorf("prefix rename halfway: %d keys moved before a listing failure: %w", moved, err)
			}
			return err
		}
		if len(page.Contents) == 0 {
			if page.IsTruncated {
				// Non-delimiter listings never answer more-keys with an
				// empty page — accepting it as end-of-walk would report
				// completion over keys never seen, and following the
				// token would reintroduce mutation-pagination coupling.
				if moved > 0 {
					return fmt.Errorf("prefix rename halfway: %d keys moved before an incoherent empty-truncated listing page", moved)
				}
				return fmt.Errorf("listing returned an empty truncated page")
			}
			if !seen {
				return fmt.Errorf("%w: no keys under prefix", ErrNotExist)
			}
			return nil
		}
		seen = true
		for _, obj := range page.Contents {
			target := toPrefix + strings.TrimPrefix(obj.Key, fromPrefix)
			if err := s.copyObject(ctx, bucket, obj.Key, target); err != nil {
				return fmt.Errorf("prefix rename halfway: %d keys moved before copy failure at %s: %w", moved, obj.Key, err)
			}
			if err := s.deleteObject(ctx, bucket, obj.Key); err != nil {
				return fmt.Errorf("prefix rename halfway: %d keys moved; the copy of %s exists at the target but its source delete failed: %w", moved, obj.Key, err)
			}
			moved++
		}
	}
}

func (s *S3) Delete(ctx context.Context, path string, recursive bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bucket, key, err := splitKey(path)
	if err != nil {
		return err
	}
	if key == "" {
		return fmt.Errorf("%w: bucket deletion is not a file operation", ErrUnsupported)
	}
	isPrefix := strings.HasSuffix(key, "/")
	if !isPrefix {
		// File-shaped delete — but object storage cannot tell a bare file
		// from a slashless dir spelling; a file object wins the ambiguity.
		exists, err := s.objectExists(ctx, bucket, key)
		if err != nil {
			return err
		}
		if exists {
			return s.deleteObject(ctx, bucket, key)
		}
		// Fall through to the prefix interpretation with the slash added.
		key += "/"
		isPrefix = true
	}
	if !recursive {
		// The not-exist/not-empty verdicts need enumeration truth but not
		// the keys themselves: count in place and stop at the first
		// non-marker — memory stays constant no matter how large the
		// prefix. No mutation happens during this enumeration, so
		// continuation tokens are safe to follow here.
		seen := false
		token := ""
		for {
			page, err := s.listPage(ctx, bucket, key, token, "")
			if err != nil {
				return err
			}
			for _, obj := range page.Contents {
				seen = true
				if obj.Key != key {
					return fmt.Errorf("%w: prefix is not empty", ErrNotEmpty)
				}
			}
			if !page.IsTruncated {
				break
			}
			token = page.NextContinuationToken
			if token == "" {
				return fmt.Errorf("listing truncated without continuation")
			}
		}
		if !seen {
			return fmt.Errorf("%w: %s", ErrNotExist, path)
		}
		// Only the marker key itself — deleting it is the rmdir shape.
		return s.deleteObject(ctx, bucket, key)
	}
	// Recursive delete streams one protocol page at a time and always
	// re-lists the first page of what remains: deleted keys never
	// reappear, so progress never depends on continuation-token stability
	// under mutation, and memory stays bounded no matter how many objects
	// the externally-sized bucket holds. A delete failure stops the walk
	// before re-listing — reprocessed keys would loop forever — and the
	// error carries exactly how far the mutation went.
	deleted := 0
	seen := false
	for {
		page, err := s.listPage(ctx, bucket, key, "", "")
		if err != nil {
			if deleted > 0 {
				return fmt.Errorf("recursive delete interrupted: %d keys deleted before a listing failure, remainder unexamined: %w", deleted, err)
			}
			return err
		}
		if len(page.Contents) == 0 {
			if page.IsTruncated {
				if deleted > 0 {
					return fmt.Errorf("recursive delete interrupted: %d keys deleted before an incoherent empty-truncated listing page", deleted)
				}
				return fmt.Errorf("listing returned an empty truncated page")
			}
			if !seen {
				return fmt.Errorf("%w: %s", ErrNotExist, path)
			}
			return nil
		}
		seen = true
		failures := 0
		for _, obj := range page.Contents {
			if err := s.deleteObject(ctx, bucket, obj.Key); err != nil {
				failures++
			} else {
				deleted++
			}
		}
		if failures > 0 {
			return fmt.Errorf("recursive delete incomplete: %d keys deleted, %d deletes failed, remainder unexamined", deleted, failures)
		}
	}
}
