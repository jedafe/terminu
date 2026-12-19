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
	forcePageSize int  // when > 0, paginate at this size regardless of max-keys
	ignoreRange   bool // out-of-spec long-tail behavior: answer 200-full always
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
			fmt.Fprintf(&sb, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", it.key)
		} else {
			fmt.Fprintf(&sb, "<Contents><Key>%s</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><Size>%d</Size></Contents>", it.key, it.size)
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
	w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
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
	f.seed(bucket, key, string(body))
	w.Write([]byte("<CopyObjectResult/>"))
}

func (f *fakeS3) serveDelete(w http.ResponseWriter, bucket, key string) {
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
