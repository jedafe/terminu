// Ref: .teos/sections/07-file-manager.md — positional-upload byte truth.
// The upload chain is ordinary SHA-256 over the concatenated payload,
// checkpointed with the standard library hash's own binary marshaling so
// resume survives process restarts without depending on client chunk
// boundaries. Chunk boundaries are protocol mechanics, never content
// truth; the hash deliberately does not depend on them.
package files

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"fmt"
	"hash"
	"io"
	"strings"
)

const uploadIntegrityPrefix = "sha256v1:"

// newUploadIntegrity returns the empty-stream checkpoint every new upload
// row carries. Keeping even the empty state explicit distinguishes a row
// created under byte-truth semantics from a pre-migration row whose empty
// column means "no evidence exists".
func newUploadIntegrity() (string, error) {
	h := sha256.New()
	return marshalUploadHash(h)
}

func marshalUploadHash(h hash.Hash) (string, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return "", fmt.Errorf("sha256 hash does not support binary marshaling")
	}
	raw, err := m.MarshalBinary()
	if err != nil {
		return "", err
	}
	return uploadIntegrityPrefix + base64.StdEncoding.EncodeToString(raw), nil
}

func unmarshalUploadHash(state string) (hash.Hash, error) {
	if !strings.HasPrefix(state, uploadIntegrityPrefix) {
		return nil, fmt.Errorf("upload integrity state has unknown format")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(state, uploadIntegrityPrefix))
	if err != nil {
		return nil, fmt.Errorf("upload integrity state corrupt: %w", err)
	}
	h := sha256.New()
	u, ok := h.(encoding.BinaryUnmarshaler)
	if !ok {
		return nil, fmt.Errorf("sha256 hash does not support binary unmarshaling")
	}
	if err := u.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("upload integrity state corrupt: %w", err)
	}
	return h, nil
}

// advanceUploadIntegrity folds one admitted chunk into the durable cursor
// hash. The input reader must contain exactly the admitted bytes and no
// more; callers already hold the bounded chunk in memory, so bytes here is
// not a second trust boundary.
func advanceUploadIntegrity(state string, chunk []byte) (string, error) {
	h, err := unmarshalUploadHash(state)
	if err != nil {
		return "", err
	}
	if _, err := h.Write(chunk); err != nil {
		return "", err
	}
	return marshalUploadHash(h)
}

// uploadDigest derives the expected digest of the byte stream represented
// by a checkpoint. Sum does not mutate the checkpointed state.
func uploadDigest(state string) ([]byte, error) {
	h, err := unmarshalUploadHash(state)
	if err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// verifyUploadDigest streams exactly length bytes from actual and compares
// them in digest space with the checkpoint's represented stream. Both EOF
// shapes are integrity failures here: short means truncation, and one
// extra readable byte means growth — digest equality over a prefix is never
// proof of trailing-byte truth.
func verifyUploadDigest(state string, actual io.Reader, length int64) error {
	expected, err := uploadDigest(state)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.CopyN(h, actual, length)
	if err != nil {
		return fmt.Errorf("destination ended before verified length: %w", err)
	}
	if n != length {
		return fmt.Errorf("destination ended before verified length")
	}
	if !bytes.Equal(h.Sum(nil), expected) {
		return fmt.Errorf("destination bytes diverge from admitted upload bytes")
	}
	var extra [1]byte
	if _, err := io.ReadFull(actual, extra[:]); err != io.EOF {
		if err == nil {
			return fmt.Errorf("destination grew beyond verified length")
		}
		return fmt.Errorf("destination length evidence unavailable: %w", err)
	}
	return nil
}
