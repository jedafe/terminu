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
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeS3 is an in-memory object store implementing exactly the S3 surface
// the provider uses — realistically enough that provider bugs cannot hide
// behind fake shallowness: delimiter collapsing, continuation pagination,
// ranged reads, copy-source semantics, idempotent-delete truth.
type fakeS3 struct {
	objects       map[string]map[string][]byte // bucket → key → bytes
	modTimes      map[string]time.Time
	forcePageSize int             // when > 0, paginate at this size regardless of max-keys
	ignoreRange   bool            // out-of-spec long-tail behavior: answer 200-full always
	failCopySrc   map[string]bool // copy reads of these source keys fail — halfway-injection
	failDeleteKey map[string]bool // deletes of these keys fail — halfway-injection
	t             *testing.T
}

func newFakeS3(t *testing.T) *fakeS3 {
	return &fakeS3{objects: map[string]map[string][]byte{}, modTimes: map[string]time.Time{}, t: t}
}

func (f *fakeS3) seed(bucket, key string, content string) {
	if f.objects[bucket] == nil {
		f.objects[bucket] = map[string][]byte{}
	}
	f.objects[bucket][key] = []byte(content)
	f.modTimes[bucket+"/"+key] = time.Now().UTC()
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Every request must carry a signature shape — unsigned is a client bug.
	if r.Header.Get("Authorization") == "" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "unsigned", 403)
		return
	}
	if r.Header.Get("X-Amz-Content-Sha256") == "" {
		http.Error(w, "content hash missing", 400)
		return
	}
	// Signature validation server-side, reconstructed from the WIRE bytes
	// exactly as the real service does — the regression pin for the
	// wire-coherence defect the review exposed: canonicalization math
	// can be vector-perfect while the wire diverges, and only a
	// validating server sees it. EscapedPath carries RawPath through,
	// so coherent clients validate byte-identically; incoherent ones
	// fail here instead of failing production.
	if verr := f.validateSignature(r); verr != nil {
		http.Error(w, "SignatureDoesNotMatch: "+verr.Error(), 403)
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	switch {
	case r.Method == "GET" && bucket == "":
		f.serveListBuckets(w)
	case r.Method == "GET" && key == "" && r.URL.Query().Get("list-type") == "2":
		f.serveListObjects(w, r, bucket)
	case r.Method == "HEAD":
		f.serveHead(w, bucket, key)
	case r.Method == "GET":
		f.serveGet(w, r, bucket, key)
	case r.Method == "PUT" && r.Header.Get("X-Amz-Copy-Source") != "":
		f.serveCopy(w, r, bucket, key)
	case r.Method == "PUT":
		f.servePut(w, r, bucket, key)
	case r.Method == "DELETE":
		f.serveDelete(w, bucket, key)
	default:
		http.Error(w, "unimplemented fake op "+r.Method+" "+r.URL.Path, 500)
	}
}

// xmlEscape entity-encodes exactly as real listing responses do — keys
// carrying '&' or '<' are legal object names and the wire XML must stay
// well-formed; the provider's decoder reverses it transparently.
func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "'", "&apos;", `"`, "&quot;")
	return r.Replace(s)
}

// validateSignature reconstructs the canonical request from the received
// wire shape — method, raw path (RawPath-preserving EscapedPath), strict
// re-encoded sorted query, signed headers exactly as sent — and compares
// the signature against the credential pair every test uses.
func (f *fakeS3) validateSignature(r *http.Request) error {
	auth := r.Header.Get("Authorization")
	var sig string
	var signedHeaders []string
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ", ") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "Signature":
			sig = kv[1]
		case "SignedHeaders":
			signedHeaders = strings.Split(kv[1], ";")
		}
	}
	if sig == "" || len(signedHeaders) == 0 {
		return fmt.Errorf("authorization shape incomplete")
	}

	// canonical URI: the exact wire path bytes
	canonicalURI := r.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	// canonical query: decode then strict re-encode, sorted — identity
	// for coherent clients, divergence-revealing for incoherent ones
	var pairs []string
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			pairs = append(pairs, uriEncode(k, false)+"="+uriEncode(v, false))
		}
	}
	sort.Strings(pairs)
	canonicalQuery := strings.Join(pairs, "&")

	// canonical headers exactly as the signed list names them
	var canonicalHeaders strings.Builder
	for _, h := range signedHeaders {
		var v string
		if h == "host" {
			v = r.Host
		} else {
			v = strings.Join(strings.Fields(r.Header.Get(h)), " ")
		}
		canonicalHeaders.WriteString(h + ":" + strings.TrimSpace(v) + "\n")
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	canonicalRequest := strings.Join([]string{
		r.Method, canonicalURI, canonicalQuery,
		canonicalHeaders.String(), strings.Join(signedHeaders, ";"), payloadHash,
	}, "\n")

	amzDate := r.Header.Get("X-Amz-Date")
	dateStamp := amzDate[:8]
	scope := dateStamp + "/us-east-1/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canonicalRequest)),
	}, "\n")
	kDate := hmacSHA256([]byte("AWS4SECRET"), dateStamp)
	kRegion := hmacSHA256(kDate, "us-east-1")
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	want := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	if want != sig {
		return fmt.Errorf("signature mismatch (canonical uri %q query %q)", canonicalURI, canonicalQuery)
	}

	// the content hash must commit to the body actually received — the
	// spool-transmission proof the fake has always carried
	if r.Body != nil && r.Method == "PUT" {
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if sha256Hex(body) != payloadHash {
			return fmt.Errorf("content hash mismatch")
		}
	}
	return nil
}

func (f *fakeS3) serveListBuckets(w http.ResponseWriter) {
	var names []string
	for b := range f.objects {
		names = append(names, b)
	}
	sort.Strings(names)
	var sb strings.Builder
	sb.WriteString("<ListAllMyBucketsResult><Buckets>")
	for _, n := range names {
		fmt.Fprintf(&sb, "<Bucket><Name>%s</Name><CreationDate>2026-01-01T00:00:00.000Z</CreationDate></Bucket>", n)
	}
	sb.WriteString("</Buckets></ListAllMyBucketsResult>")
	w.Write([]byte(sb.String()))
}

func (f *fakeS3) serveListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix := r.URL.Query().Get("prefix")
	delimiter := r.URL.Query().Get("delimiter")
	maxKeys := 1000
	if mk := r.URL.Query().Get("max-keys"); mk != "" {
		maxKeys, _ = strconv.Atoi(mk)
	}
	if f.forcePageSize > 0 {
		maxKeys = f.forcePageSize
	}
	type item struct {
		key  string
		size int64
		dir  bool
	}
	var items []item
	seen := map[string]bool{}
	var keys []string
	for k := range f.objects[bucket] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if delimiter != "" {
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				dirKey := prefix + rest[:idx] + delimiter
				if !seen["d"+dirKey] {
					seen["d"+dirKey] = true
					items = append(items, item{key: dirKey, dir: true})
				}
				continue
			}
		}
		if !seen["f"+k] {
			seen["f"+k] = true
			items = append(items, item{key: k, size: int64(len(f.objects[bucket][k]))})
		}
	}
	// Pagination: pages of at most maxKeys items.
	token := r.URL.Query().Get("continuation-token")
	start := 0
	if token != "" {
		start, _ = strconv.Atoi(token)
	}
	end := start + maxKeys
	truncated := end < len(items)
	if end > len(items) {
		end = len(items)
	}
	page := items[start:end]
	var sb strings.Builder
	sb.WriteString("<ListBucketResult>")
	for _, it := range page {
		if it.dir {
			fmt.Fprintf(&sb, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", xmlEscape(it.key))
		} else {
			fmt.Fprintf(&sb, "<Contents><Key>%s</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><Size>%d</Size></Contents>", xmlEscape(it.key), it.size)
		}
	}
	fmt.Fprintf(&sb, "<IsTruncated>%t</IsTruncated>", truncated)
	if truncated {
		fmt.Fprintf(&sb, "<NextContinuationToken>%d</NextContinuationToken>", end)
	}
	sb.WriteString("</ListBucketResult>")
	w.Write([]byte(sb.String()))
}

func (f *fakeS3) serveHead(w http.ResponseWriter, bucket, key string) {
	body, ok := f.objects[bucket][key]
	if !ok {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	mod := f.modTimes[bucket+"/"+key]
	if mod.IsZero() {
		mod = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	w.Header().Set("Last-Modified", mod.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"))
	// Real S3 answers an ETag that changes across object replacement —
	// version evidence, never a contractually-content-hash. The fake
	// derives it from current content so overwrites always move it, which
	// is exactly the mutation-detection property tests rely on.
	sum := sha256.Sum256(body)
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	w.WriteHeader(200)
}

func (f *fakeS3) serveGet(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, ok := f.objects[bucket][key]
	if !ok {
		w.WriteHeader(404)
		return
	}
	if rg := r.Header.Get("Range"); rg != "" && !f.ignoreRange {
		var off int
		fmt.Sscanf(rg, "bytes=%d-", &off)
		if off >= len(body) {
			// Real S3 answers 416; a whole-object 200 would be wrong here.
			w.WriteHeader(416)
			return
		}
		w.WriteHeader(206)
		w.Write(body[off:])
		return
	}
	w.Write(body)
}

func (f *fakeS3) servePut(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", 500)
		return
	}
	// Server-side integrity proof: the signed content hash must match the
	// exact bytes received — the spooled-write design's core invariant.
	sum := sha256.Sum256(body)
	if got := r.Header.Get("X-Amz-Content-Sha256"); got != hex.EncodeToString(sum[:]) {
		http.Error(w, "content hash mismatch — signature does not commit to received bytes", 400)
		return
	}
	f.seed(bucket, key, string(body))
	w.WriteHeader(200)
}

func (f *fakeS3) serveCopy(w http.ResponseWriter, r *http.Request, bucket, key string) {
	src := r.Header.Get("X-Amz-Copy-Source")
	// Real S3 URL-decodes the copy source — the header is wire encoding,
	// not object truth.
	if un, err := url.PathUnescape(src); err == nil {
		src = un
	}
	srcParts := strings.SplitN(src, "/", 2)
	if len(srcParts) != 2 {
		http.Error(w, "bad copy source", 400)
		return
	}
	body, ok := f.objects[srcParts[0]][srcParts[1]]
	if !ok {
		w.WriteHeader(404)
		return
	}
	if f.failCopySrc[srcParts[1]] {
		http.Error(w, "injected copy failure", 500)
		return
	}
	f.seed(bucket, key, string(body))
	w.Write([]byte("<CopyObjectResult/>"))
}

func (f *fakeS3) serveDelete(w http.ResponseWriter, bucket, key string) {
	if f.failDeleteKey[key] {
		http.Error(w, "injected delete failure", 500)
		return
	}
	// Real S3 delete succeeds idempotently even for missing keys.
	delete(f.objects[bucket], key)
	w.WriteHeader(204)
}

func s3ProviderForTest(t *testing.T, f *fakeS3) *S3 {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	p, err := NewS3(srv.URL, "us-east-1", "AKID", "SECRET", true)
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	return p
}

func TestS3ListBucketAndPrefixIllusion(t *testing.T) {
	f := newFakeS3(t)
	f.seed("media", "backups/x.tar", "data")
	f.seed("media", "backups/y.tar", "data2")
	f.seed("media", "top.txt", "top")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	// Synthetic root lists buckets.
	ents, err := p.List(ctx, "/")
	if err != nil || len(ents) != 1 || ents[0].Name != "media" || ents[0].Kind != KindDir {
		t.Fatalf("bucket list: %+v %v", ents, err)
	}
	// Bucket root: top-level truth only — dir illusion plus top file.
	ents, err = p.List(ctx, "/media")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var dir, file int
	for _, e := range ents {
		if e.Name == "backups" && e.Kind == KindDir && e.Size == -1 {
			dir++
		}
		if e.Name == "top.txt" && e.Kind == KindFile {
			file++
		}
	}
	if dir != 1 || file != 1 {
		t.Fatalf("prefix illusion broken: %+v", ents)
	}
	// Inside the prefix.
	ents, err = p.List(ctx, "/media/backups")
	if err != nil || len(ents) != 2 {
		t.Fatalf("prefix listing: %+v %v", ents, err)
	}
	names := []string{ents[0].Name, ents[1].Name}
	sort.Strings(names)
	if names[0] != "x.tar" || names[1] != "y.tar" {
		t.Fatalf("prefix children: %v", names)
	}
}

func TestS3MarkerKeyRendersAsDir(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "photos/", "") // the mkdir marker shape
	p := s3ProviderForTest(t, f)
	ents, err := p.List(context.Background(), "/b")
	if err != nil || len(ents) != 1 || ents[0].Kind != KindDir || ents[0].Name != "photos" {
		t.Fatalf("marker must render as dir, never empty file: %+v %v", ents, err)
	}
}

func TestS3PaginationCompleteness(t *testing.T) {
	f := newFakeS3(t)
	f.forcePageSize = 2 // three-token continuation chain for five keys
	for i := 0; i < 5; i++ {
		f.seed("b", fmt.Sprintf("k%03d", i), "x")
	}
	p := s3ProviderForTest(t, f)
	// A listing is complete or it is a lie: the continuation loop must
	// follow every token to exhaustion across real multi-page responses.
	ents, err := p.List(context.Background(), "/b")
	if err != nil {
		t.Fatalf("paginated listing: %v", err)
	}
	if len(ents) != 5 {
		t.Fatalf("pagination dropped keys: got %d of 5 — truncated listings are lies", len(ents))
	}
	seen := map[string]bool{}
	for _, e := range ents {
		seen[e.Name] = true
	}
	for i := 0; i < 5; i++ {
		if !seen[fmt.Sprintf("k%03d", i)] {
			t.Fatalf("missing key k%03d", i)
		}
	}
}

func TestS3ReadRangeIgnoredDrainsHonestly(t *testing.T) {
	f := newFakeS3(t)
	f.ignoreRange = true
	f.seed("b", "file.txt", "hello")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()
	// The server ignores Range and answers 200-full. Serving that as the
	// range is a byte-lie; serving empty is data loss — the drain fallback
	// must yield exactly the suffix the caller asked for.
	rc, err := p.Read(ctx, "/b/file.txt", 2)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "llo" {
		t.Fatalf("drain must yield exact suffix: %q", b)
	}
}

func TestS3ReadEOFHonestShapes(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "file.txt", "hello")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()
	// Offset past end: the fake answers 416 — EOF must be honestly empty,
	// never an error and never phantom bytes.
	rc, err := p.Read(ctx, "/b/file.txt", 100)
	if err != nil {
		t.Fatalf("past-end read: %v", err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if len(b) != 0 {
		t.Fatalf("past-end must be empty: %q", b)
	}
}

func TestS3StatShapes(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "file.txt", "hello")
	f.seed("b", "docs/a.txt", "a")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	meta, err := p.Stat(ctx, "/b/file.txt")
	if err != nil || meta.Kind != KindFile || meta.Size != 5 {
		t.Fatalf("file stat: %+v %v", meta, err)
	}
	// Slashless dir spelling resolves through the ambiguity probe.
	meta, err = p.Stat(ctx, "/b/docs")
	if err != nil || meta.Kind != KindDir || meta.Size != -1 {
		t.Fatalf("dir stat: %+v %v", meta, err)
	}
	if _, err := p.Stat(ctx, "/b/missing"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing stat: %v", err)
	}
}

func TestS3ReadRanges(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "file.txt", "hello world")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	rc, err := p.Read(ctx, "/b/file.txt", 6)
	if err != nil {
		t.Fatalf("ranged read: %v", err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "world" {
		t.Fatalf("ranged content: %q", b)
	}
	rc, err = p.Read(ctx, "/b/file.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(rc)
	rc.Close()
	if string(b) != "hello world" {
		t.Fatalf("full content: %q", b)
	}
	if _, err := p.Read(ctx, "/b/missing", 0); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing read: %v", err)
	}
}

func TestS3WriteObjectAtomic(t *testing.T) {
	f := newFakeS3(t)
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	if err := p.Write(ctx, "/b/obj", 0, strings.NewReader("object-bytes")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := string(f.objects["b"]["obj"]); got != "object-bytes" {
		t.Fatalf("stored: %q", got)
	}
	// Nonzero offset is impossible — ErrUnsupported, never emulation.
	if err := p.Write(ctx, "/b/obj", 5, strings.NewReader("x")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("offset write must be unsupported: %v", err)
	}
	// Large write spools correctly — 2MB through the hash/spool path.
	big := strings.Repeat("x", 2<<20)
	if err := p.Write(ctx, "/b/big", 0, strings.NewReader(big)); err != nil {
		t.Fatalf("big write: %v", err)
	}
	if len(f.objects["b"]["big"]) != 2<<20 {
		t.Fatalf("big object truncated: %d", len(f.objects["b"]["big"]))
	}
}

func TestS3MkdirHonest(t *testing.T) {
	f := newFakeS3(t)
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	if err := p.Mkdir(ctx, "/b/newdir"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, ok := f.objects["b"]["newdir/"]; !ok {
		t.Fatalf("marker key missing: %v", f.objects["b"])
	}
	// Collision: prefix already lives.
	if err := p.Mkdir(ctx, "/b/newdir"); !errors.Is(err, ErrExist) {
		t.Fatalf("mkdir collision: %v", err)
	}
}

func TestS3RenameCopyDelete(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "old.txt", "content")
	f.seed("b", "exists.txt", "other")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	if err := p.Rename(ctx, "/b/old.txt", "/b/new.txt"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if string(f.objects["b"]["new.txt"]) != "content" {
		t.Fatalf("copy target missing")
	}
	if _, ok := f.objects["b"]["old.txt"]; ok {
		t.Fatalf("source must be deleted")
	}
	// Collision is ErrExist, never silent replacement.
	f.seed("b", "a.txt", "a")
	if err := p.Rename(ctx, "/b/a.txt", "/b/exists.txt"); !errors.Is(err, ErrExist) {
		t.Fatalf("rename collision: %v", err)
	}
	if string(f.objects["b"]["exists.txt"]) != "other" {
		t.Fatalf("target silently replaced")
	}
	// Missing source is honest absence.
	if err := p.Rename(ctx, "/b/missing.txt", "/b/z.txt"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
}

func TestS3RenamePrefixWalk(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "src/", "")
	f.seed("b", "src/a.txt", "a")
	f.seed("b", "src/deep/b.txt", "b")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	if err := p.Rename(ctx, "/b/src/", "/b/dst/"); err != nil {
		t.Fatalf("prefix rename: %v", err)
	}
	for _, want := range []string{"dst/", "dst/a.txt", "dst/deep/b.txt"} {
		if _, ok := f.objects["b"][want]; !ok {
			t.Fatalf("missing %s after prefix rename: %v", want, f.objects["b"])
		}
	}
	for _, gone := range []string{"src/", "src/a.txt", "src/deep/b.txt"} {
		if _, ok := f.objects["b"][gone]; ok {
			t.Fatalf("source key %s survived", gone)
		}
	}
}

func TestS3DeleteShapes(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "file.txt", "x")
	f.seed("b", "dir/", "")
	f.seed("b", "dir/a.txt", "a")
	f.seed("b", "empty/", "")
	p := s3ProviderForTest(t, f)
	ctx := context.Background()

	// Non-recursive on non-empty prefix: ErrNotEmpty.
	if err := p.Delete(ctx, "/b/dir", false); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("not-empty: %v", err)
	}
	// Recursive clears the whole prefix.
	if err := p.Delete(ctx, "/b/dir", true); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	for k := range f.objects["b"] {
		if strings.HasPrefix(k, "dir/") {
			t.Fatalf("key survived recursive delete: %s", k)
		}
	}
	// Marker-only prefix non-recursive is the rmdir shape.
	if err := p.Delete(ctx, "/b/empty/", false); err != nil {
		t.Fatalf("rmdir marker: %v", err)
	}
	// File delete.
	if err := p.Delete(ctx, "/b/file.txt", false); err != nil {
		t.Fatalf("file delete: %v", err)
	}
	if _, ok := f.objects["b"]["file.txt"]; ok {
		t.Fatalf("file survived")
	}
	// Missing is honest absence — s3's idempotent delete must not lie.
	if err := p.Delete(ctx, "/b/never-existed", false); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing delete: %v", err)
	}
}

func TestS3ConstructionValidation(t *testing.T) {
	if _, err := NewS3("", "us-east-1", "a", "s", true); err == nil {
		t.Fatal("empty endpoint accepted")
	}
	if _, err := NewS3("not-a-url", "us-east-1", "a", "s", true); err == nil {
		t.Fatal("shapeless endpoint accepted")
	}
	if _, err := NewS3("https://x", "us-east-1", "", "s", true); err == nil {
		t.Fatal("missing credentials accepted")
	}
}

var _ = xml.Name{}

// TestS3AdversarialKeyNames — the wire-coherence regression pin. Keys
// carrying sub-delim characters must round-trip through a VALIDATING
// server: before the coherence fix the wire bytes diverged from the
// signed bytes and every one of these operations would 403 on a real
// service. The negative control proves the validation is not vacuous.
func TestS3AdversarialKeyNames(t *testing.T) {
	f := newFakeS3(t)
	p := s3ProviderForTest(t, f)
	ctx := context.Background()
	adversarial := []string{
		"media/report+final.txt",  // plus — the classic divergence
		"media/a=b.txt",           // equals
		"media/AT&T notes.txt",    // ampersand AND space
		"media/x,y;z$w@q.txt",     // the full sub-delim battery
		"media/uni-e\xCC\x82.txt", // non-ascii bytes
	}
	for i, key := range adversarial {
		content := fmt.Sprintf("content-%d", i)
		if err := p.Write(ctx, "/"+key, 0, strings.NewReader(content)); err != nil {
			t.Fatalf("write %q: %v", key, err)
		}
		rc, err := p.Read(ctx, "/"+key, 0)
		if err != nil {
			t.Fatalf("read %q: %v", key, err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if string(got) != content {
			t.Fatalf("read-back %q: %q", key, got)
		}
	}
	// spaced directory names exercise the query-encoding coherence:
	// the prefix value must reach the server exactly as named
	if err := p.Mkdir(ctx, "/media/my dir"); err != nil {
		t.Fatalf("mkdir spaced: %v", err)
	}
	ents, err := p.List(ctx, "/media")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, e := range ents {
		if e.Name == "my dir" {
			found = true
		}
	}
	if !found {
		t.Fatalf("spaced dir lost through query encoding: %v", ents)
	}

	// rename across the sub-delim battery — copy-source encoding coherence
	if err := p.Write(ctx, "/media/rename+me.txt", 0, strings.NewReader("rn")); err != nil {
		t.Fatal(err)
	}
	if err := p.Rename(ctx, "/media/rename+me.txt", "/media/renamed&done.txt"); err != nil {
		t.Fatalf("rename adversarial: %v", err)
	}
	rc, err := p.Read(ctx, "/media/renamed&done.txt", 0)
	if err != nil {
		t.Fatalf("read renamed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "rn" {
		t.Fatalf("renamed content: %q", got)
	}

	// NEGATIVE CONTROL: a hand-built request with lenient wire encoding —
	// the pre-fix shape — MUST fail validation or the pin is vacuous
	srv := httptest.NewServer(f)
	defer srv.Close()
	lenientURL := srv.URL + "/media/report+final.txt" // literal '+' on the wire — divergent
	req, _ := http.NewRequest("GET", lenientURL, nil)
	// sign it with correct canonicalization math (the pre-fix signer):
	// the signature is over the STRICT form while the wire stays lenient
	creds := sigv4Credentials{accessKey: "AKID", secretKey: "SECRET", region: "us-east-1"}
	strictTarget, _ := url.Parse(srv.URL + "/media/" + uriEncode("report+final.txt", false))
	_ = strictTarget
	// emulate the incoherent client: strict signature, lenient wire
	signReq, _ := http.NewRequest("GET", srv.URL+"/media/report+final.txt", nil)
	creds.sign(signReq, emptyHash, time.Now())
	req.Header = signReq.Header
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("control request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("VACUOUS PIN: lenient-wire request accepted with %d — validation proves nothing", resp.StatusCode)
	}
}

// TestRenameIntoOwnChildRefused — the destruction shape: copies would
// land under the source prefix and the delete pass would reap them with
// the originals. Refusal is the only honest answer.
func TestRenameIntoOwnChildRefused(t *testing.T) {
	fake := newFakeS3(t)
	prov := s3ProviderForTest(t, fake)
	ctx := context.Background()
	mustWrite := func(key, body string) {
		if err := prov.Write(ctx, "/media/"+key, 0, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("tree/a.txt", "aa")
	mustWrite("tree/deep/b.txt", "bb")

	err := prov.Rename(ctx, "/media/tree/", "/media/tree/sub/")
	if err == nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("rename into own child = %v, want refusal", err)
	}
	// slash-less dir spelling is the same shape
	err = prov.Rename(ctx, "/media/tree", "/media/tree/inner/")
	if err == nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("slash-less rename into own child = %v, want refusal", err)
	}
	// The tree survives untouched — no copy+delete pair ever started.
	for key, want := range map[string]string{"tree/a.txt": "aa", "tree/deep/b.txt": "bb"} {
		if got := fake.objects["media"][key]; string(got) != want {
			t.Fatalf("%s corrupted or missing after refused rename: %q", key, got)
		}
	}
	// A legitimate sibling rename still works — the guard is narrow.
	if err := prov.Rename(ctx, "/media/tree/", "/media/moved/"); err != nil {
		t.Fatalf("legitimate prefix rename broke: %v", err)
	}
	if string(fake.objects["media"]["moved/a.txt"]) != "aa" {
		t.Fatal("sibling rename did not move bytes")
	}
}

// TestMkdirFileCollisionRefused — a file holding the exact spelling
// means a posix-impossible ambiguity; mkdir must refuse rather than
// create a namespace no client can render.
func TestMkdirFileCollisionRefused(t *testing.T) {
	fake := newFakeS3(t)
	prov := s3ProviderForTest(t, fake)
	ctx := context.Background()
	if err := prov.Write(ctx, "/media/plain.txt", 0, strings.NewReader("f")); err != nil {
		t.Fatal(err)
	}
	err := prov.Mkdir(ctx, "/media/plain.txt")
	if err == nil || !errors.Is(err, ErrExist) {
		t.Fatalf("mkdir over file = %v, want file_exists", err)
	}
	// And a real mkdir with no collision still succeeds.
	if err := prov.Mkdir(ctx, "/media/freshdir"); err != nil {
		t.Fatalf("fresh mkdir broke: %v", err)
	}
}

// TestS3RenameSlashlessPrefixNeverOverwritesDestination — the review's
// exact reproduction. The slashless-source prefix fallback once probed
// only the exact target object, then renamePrefix overwrote colliding
// destination keys and deleted the sources: silent data loss wearing a
// success answer. The matrix pins every occupation shape.
func TestS3RenameSlashlessPrefixNeverOverwritesDestination(t *testing.T) {
	ctx := context.Background()

	// Shape 1 — the review's repro: slashless source that resolves to a
	// prefix, destination prefix already occupied. Must refuse AND leave
	// every key untouched.
	f := newFakeS3(t)
	f.seed("b", "src/a.txt", "source-a")
	f.seed("b", "dst/keep", "precious")
	p := s3ProviderForTest(t, f)
	err := p.Rename(ctx, "/b/src", "/b/dst")
	if !errors.Is(err, ErrExist) {
		t.Fatalf("slashless prefix rename onto occupied prefix must conflict, got %v", err)
	}
	if string(f.objects["b"]["dst/keep"]) != "precious" {
		t.Fatal("destination key destroyed — the review's exact data-loss shape")
	}
	if string(f.objects["b"]["src/a.txt"]) != "source-a" {
		t.Fatal("source keys must survive a refused rename")
	}

	// Shape 2 — slashless prefix source, exact file object at target.
	f = newFakeS3(t)
	f.seed("b", "src/a.txt", "a")
	f.seed("b", "dst", "file-object")
	p = s3ProviderForTest(t, f)
	if err := p.Rename(ctx, "/b/src", "/b/dst"); !errors.Is(err, ErrExist) {
		t.Fatalf("prefix rename onto exact file must conflict: %v", err)
	}
	if string(f.objects["b"]["dst"]) != "file-object" {
		t.Fatal("exact target object must survive")
	}

	// Shape 3 — ambiguous target: exact file AND children. Refusal.
	f = newFakeS3(t)
	f.seed("b", "src/a.txt", "a")
	f.seed("b", "dst", "file-object")
	f.seed("b", "dst/child", "child")
	p = s3ProviderForTest(t, f)
	if err := p.Rename(ctx, "/b/src", "/b/dst"); !errors.Is(err, ErrExist) {
		t.Fatalf("ambiguous target must conflict: %v", err)
	}

	// Shape 4 — clean target: the slashless prefix rename still works.
	f = newFakeS3(t)
	f.seed("b", "src/a.txt", "a")
	f.seed("b", "src/deep/b.txt", "b")
	p = s3ProviderForTest(t, f)
	if err := p.Rename(ctx, "/b/src", "/b/dst"); err != nil {
		t.Fatalf("clean slashless prefix rename must succeed: %v", err)
	}
	if string(f.objects["b"]["dst/a.txt"]) != "a" || string(f.objects["b"]["dst/deep/b.txt"]) != "b" {
		t.Fatalf("clean rename keys wrong: %v", f.objects["b"])
	}
}

// TestS3RenameFileOntoPrefixNamespaceCollision — the inverse ambiguity:
// a FILE rename whose target position is occupied by prefix children.
// Materializing the file there would create the file+dir namespace
// ambiguity posix cannot represent.
func TestS3RenameFileOntoPrefixNamespaceCollision(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	f.seed("b", "a.txt", "content")
	f.seed("b", "dst/child", "child")
	p := s3ProviderForTest(t, f)
	if err := p.Rename(ctx, "/b/a.txt", "/b/dst"); !errors.Is(err, ErrExist) {
		t.Fatalf("file rename onto prefix-occupied position must conflict: %v", err)
	}
	if string(f.objects["b"]["dst/child"]) != "child" {
		t.Fatal("prefix child must survive")
	}
	if string(f.objects["b"]["a.txt"]) != "content" {
		t.Fatal("source must survive a refused rename")
	}

	// A file renaming onto a slash-terminated directory spelling is not
	// a file operation in posix terms — refusal, never a literal "dst/"
	// object nobody asked for.
	f = newFakeS3(t)
	f.seed("b", "a.txt", "content")
	p = s3ProviderForTest(t, f)
	if err := p.Rename(ctx, "/b/a.txt", "/b/dst/"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("file onto directory spelling: %v", err)
	}
	if _, ok := f.objects["b"]["dst/"]; ok {
		t.Fatal("refused rename materialized a marker-shaped object")
	}
}

// TestS3RenameSlashSuffixedOntoExactFileRefused — the slash-suffixed dir
// rename whose target position holds an exact file object: copying keys
// beneath dst/ would create the file+dir ambiguity even though no key is
// overwritten. Refusal is the namespace-coherent answer.
func TestS3RenameSlashSuffixedOntoExactFileRefused(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	f.seed("b", "src/a.txt", "a")
	f.seed("b", "dst", "exact-file")
	p := s3ProviderForTest(t, f)
	if err := p.Rename(ctx, "/b/src/", "/b/dst/"); !errors.Is(err, ErrExist) {
		t.Fatalf("dir rename onto exact-file position must conflict: %v", err)
	}
	if string(f.objects["b"]["dst"]) != "exact-file" {
		t.Fatal("exact file must survive")
	}
}

// TestS3RenamePrefixMultiPageCompleteness — the streaming-recursion
// regression pin. Recursive rename must move every key no matter how the
// listing paginates: the walk re-lists the first page of what remains
// rather than trusting continuation-token stability across mutation,
// which S3 does not document. One key per page is the adversarial shape
// — any skip, repeat, or token-confusion leaves a source key behind or
// drops a target.
func TestS3RenamePrefixMultiPageCompleteness(t *testing.T) {
	f := newFakeS3(t)
	f.forcePageSize = 1
	f.seed("b", "src/", "")
	for i := 0; i < 6; i++ {
		f.seed("b", fmt.Sprintf("src/k%d.txt", i), fmt.Sprintf("content-%d", i))
	}
	p := s3ProviderForTest(t, f)
	if err := p.Rename(context.Background(), "/b/src/", "/b/dst/"); err != nil {
		t.Fatalf("multi-page prefix rename: %v", err)
	}
	for k := range f.objects["b"] {
		if strings.HasPrefix(k, "src/") {
			t.Fatalf("source key survived multi-page rename: %s", k)
		}
	}
	for i := 0; i < 6; i++ {
		got, ok := f.objects["b"][fmt.Sprintf("dst/k%d.txt", i)]
		if !ok || string(got) != fmt.Sprintf("content-%d", i) {
			t.Fatalf("target key k%d wrong after multi-page rename: ok=%v", i, ok)
		}
	}
}

// TestS3RecursiveDeleteMultiPageCompleteness — same streaming proof for
// recursive delete: every key under the prefix must go, one page at a
// time, without unbounded accumulation or token confusion.
func TestS3RecursiveDeleteMultiPageCompleteness(t *testing.T) {
	f := newFakeS3(t)
	f.forcePageSize = 1
	f.seed("b", "dir/", "")
	for i := 0; i < 6; i++ {
		f.seed("b", fmt.Sprintf("dir/k%d.txt", i), "x")
	}
	p := s3ProviderForTest(t, f)
	if err := p.Delete(context.Background(), "/b/dir", true); err != nil {
		t.Fatalf("multi-page recursive delete: %v", err)
	}
	for k := range f.objects["b"] {
		if strings.HasPrefix(k, "dir/") {
			t.Fatalf("key survived multi-page recursive delete: %s", k)
		}
	}
}

// TestS3RenamePrefixHalfwayHonesty — a copy failure mid-walk must report
// the exact halfway truth: keys fully moved are gone from the source,
// the failed key and everything after it never moved, and the error
// carries the count. Object storage has no atomic multi-key move, so
// the error text IS the operator's reconciliation evidence.
func TestS3RenamePrefixHalfwayHonesty(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "src/a.txt", "a")
	f.seed("b", "src/b.txt", "b")
	f.seed("b", "src/c.txt", "c")
	f.failCopySrc = map[string]bool{"src/b.txt": true}
	p := s3ProviderForTest(t, f)
	err := p.Rename(context.Background(), "/b/src/", "/b/dst/")
	if err == nil || !strings.Contains(err.Error(), "halfway") || !strings.Contains(err.Error(), "1 keys moved") {
		t.Fatalf("copy failure must surface exact halfway truth: %v", err)
	}
	// a.txt fully moved; b.txt never copied; c.txt untouched.
	if _, ok := f.objects["b"]["dst/a.txt"]; !ok {
		t.Fatal("moved key missing at target")
	}
	if _, ok := f.objects["b"]["src/b.txt"]; !ok {
		t.Fatal("failed-copy key must survive at source")
	}
	if _, ok := f.objects["b"]["dst/b.txt"]; ok {
		t.Fatal("failed copy materialized at target")
	}
	if _, ok := f.objects["b"]["src/c.txt"]; !ok {
		t.Fatal("unwalked key must be untouched at source")
	}
}

// TestS3RecursiveDeleteFailureHonestyNoLoop — a failing delete must stop
// the walk rather than loop forever on the re-list (the key never
// disappears, so re-listing would reprocess it endlessly), and the error
// must carry the partial truth of how far the mutation went.
func TestS3RecursiveDeleteFailureHonestyNoLoop(t *testing.T) {
	f := newFakeS3(t)
	f.seed("b", "dir/a.txt", "a")
	f.seed("b", "dir/z.txt", "z")
	f.failDeleteKey = map[string]bool{"dir/a.txt": true}
	p := s3ProviderForTest(t, f)
	done := make(chan error, 1)
	go func() { done <- p.Delete(context.Background(), "/b/dir", true) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("delete failure must surface incomplete truth: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recursive delete looped on the failing key — the re-list never terminates")
	}
}
