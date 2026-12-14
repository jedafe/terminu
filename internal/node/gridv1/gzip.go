// Ref: .teos/sections/15-remote-node-daemon.md — snapshot payloads are
// gzip-compressed on the wire (encoding "screen-grid.v1+gzip"); the
// decompressed grid must fit the catalogued cap enforced as a streaming
// decode limit rather than allocate-then-measure.
package gridv1

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
)

// Compress gzips one encoded screen-grid.v1 payload for wire transport.
func Compress(payload []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Decompress inflates one gzip snapshot payload enforcing maxBytes as a
// streaming limit — decompression stops at the cap rather than expanding
// a zip bomb into memory.
func Decompress(payload []byte, maxBytes int) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("snapshot gzip header: %w", err)
	}
	defer r.Close()
	var out bytes.Buffer
	// Read at most maxBytes+1 so oversize is detected without trusting
	// the claimed stream.
	if _, err := io.CopyN(&out, r, int64(maxBytes)+1); err != nil && err != io.EOF {
		return nil, fmt.Errorf("snapshot gzip stream: %w", err)
	}
	if out.Len() > maxBytes {
		return nil, errMalformed("decompressed snapshot exceeds cap %d", maxBytes)
	}
	return out.Bytes(), nil
}
