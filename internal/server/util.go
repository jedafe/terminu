package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Version reports the running build — overridden at build time via
// -ldflags "-X github.com/jedafe/terminu/internal/server.Version=vX.Y.Z".
// Unstamped local compiles honestly report dev rather than a stale release.
var Version = "dev"

func parseID(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

func parseT(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// pathBase is the POSIX base name for provider paths — never host-shaped
// filepath semantics on what are remote posix truths.
func pathBase(p string) string {
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "/"
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// controlMaxBodyBytes is the uniform control-plane JSON body cap — a
// cost-model constant in the builder-cap class (§10), never a knob.
// Every legitimate control shape fits with an order of magnitude of
// headroom; file payloads are not control JSON and carry their own
// operation-shaped caps. The cap exists because decoding allocates
// proportional to the body's scalar values: without it a POST of
// unlimited size exhausts daemon memory before authorization even runs.
const controlMaxBodyBytes = 64 * 1024

// errControlBodyTooLarge is the over-cap verdict — mapped to the
// registered request_too_large refusal rather than smeared into the
// malformed-JSON shape, because the two have different remedies.
var errControlBodyTooLarge = errors.New("control body exceeds the uniform cap")

// decodeControl reads one control-plane JSON body under the uniform cap.
// Content-Length cooperation gives the precise 413 up front; without it
// the limited reader still bounds memory and an over-cap body fails
// decoding honestly as malformed — memory is bounded either way.
func decodeControl(r *http.Request, v any) error {
	if r.ContentLength > controlMaxBodyBytes {
		return errControlBodyTooLarge
	}
	return json.NewDecoder(io.LimitReader(r.Body, controlMaxBodyBytes+1)).Decode(v)
}

// writeDecodeErr maps decodeControl failures into the site's error
// shape: over-cap is the registered 413, everything else is the site's
// ordinary bad_request with its field-level message.
func writeDecodeErr(w http.ResponseWriter, err error, fieldMsg string) {
	if errors.Is(err, errControlBodyTooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "control body exceeds the uniform 64 KiB cap")
		return
	}
	writeErr(w, http.StatusBadRequest, "bad_request", fieldMsg)
}
