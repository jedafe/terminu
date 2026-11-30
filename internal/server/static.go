// Ref: .teos/sections/10, .teos/sections/12 — single-binary asset serving.
// go:embed of the built SPA; SPA-fallback to index.html for client routes.
package server

import (
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed all:web
var webFS embed.FS

// staticHandler serves the embedded SvelteKit build with SPA fallback.
func (s *Server) staticHandler() http.HandlerFunc {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		sub = webFS
	}
	return serveStatic(sub)
}

// serveStatic serves fsys with SPA fallback. Deploy builds ship
// precompressed ".gz" siblings for the heavy assets
// (scripts/precompress-web.sh) — served when the client accepts gzip;
// absent siblings fall through to the plain file, so un-built local
// trees behave exactly as before.
func serveStatic(fsys fs.FS) http.HandlerFunc {
	fileServer := http.FileServer(http.FS(fsys))
	return func(w http.ResponseWriter, r *http.Request) {
		p := path.Clean("/" + r.URL.Path)
		name := strings.TrimPrefix(p, "/")
		if f, err := fsys.Open(name); err == nil {
			f.Close()
			// Vite emits content-hashed names under _app/immutable —
			// safe to cache effectively forever. Everything else (the
			// index.html entry point above all) revalidates each load —
			// heuristic caching of it is how stale bundles linger.
			if strings.HasPrefix(p, "/_app/immutable/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			if serveGzipVariant(w, r, fsys, name) {
				return
			}
			fileServer.ServeHTTP(w, r)
			return
		}
		// SPA fallback — client-side routing owns unknown paths.
		w.Header().Set("Cache-Control", "no-cache")
		r.URL.Path = "/"
		fileServer.ServeHTTP(w, r)
	}
}

// serveGzipVariant streams name+".gz" when present and the client accepts
// gzip. ServeContent derives Content-Type from the real name — .gz carries
// no meaningful extension — and keeps conditional-request handling. Vary
// and the source file's mtime apply whether or not the variant serves:
// caches must key on Accept-Encoding either way, and Last-Modified tracks
// content, not when the release pipeline happened to run gzip.
func serveGzipVariant(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) bool {
	f, err := fsys.Open(name + ".gz")
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		return false
	}
	w.Header().Add("Vary", "Accept-Encoding")
	if !acceptsEncoding(r, "gzip") {
		return false
	}
	rs, ok := f.(io.ReadSeeker)
	if !ok {
		return false
	}
	mod := st.ModTime()
	if src, err := fs.Stat(fsys, name); err == nil {
		mod = src.ModTime()
	}
	w.Header().Set("Content-Encoding", "gzip")
	http.ServeContent(w, r, name, mod, rs)
	return true
}

// acceptsEncoding checks the Accept-Encoding token list — a substring scan
// would match "xgzip", and a bare token match would ignore "gzip;q=0",
// either of which sends bytes the client cannot decode.
func acceptsEncoding(r *http.Request, enc string) bool {
	for tok := range strings.SplitSeq(r.Header.Get("Accept-Encoding"), ",") {
		parts := strings.Split(tok, ";")
		if !strings.EqualFold(strings.TrimSpace(parts[0]), enc) {
			continue
		}
		rejected := false
		for _, p := range parts[1:] {
			kv := strings.SplitN(p, "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				if v, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil && v <= 0 {
					rejected = true
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}
