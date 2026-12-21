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

// stagedUploadTruthReader binds staged finalization to the integrity chain
// at the exact trust boundary: the byte stream the provider consumes. A
// naive hash-then-flush would leave a TOCTOU window — the spool is a
// mutable local file for the entire admission window, and re-reading it
// for the write after a separate verification pass could flush bytes the
// verification never saw. Wrapping the reader instead makes verification
// inseparable from consumption: the hash covers exactly the bytes pulled
// by the provider write, the stream refuses to certify anything beyond or
// short of the admitted length, and a final one-byte probe rejects growth.
//
// The provider may hash-pass then write-pass (object backends do), so the
// reader implements Seek: rewinding to zero re-arms verification from
// scratch. Seeking anywhere else invalidates the stream — a partial second
// pass can never represent the admitted bytes.
type stagedUploadTruthReader struct {
	rs       io.ReadSeeker
	expected []byte
	total    int64

	h        hash.Hash
	read     int64
	verified bool
	invalid  bool
	// certified is sticky across rewinds: it records that at least one
	// pass verified end-to-end. It is load-bearing ONLY for the vacuous
	// case — a certified empty admission transmits zero bytes on the
	// write pass (LimitReader caps exactly), so nothing remains to
	// consume and verified alone could never become true. Non-empty
	// streams must verify their final consumed pass outright; see
	// requireComplete.
	certified bool
}

func newStagedUploadTruthReader(rs io.ReadSeeker, chain string, total int64) (*stagedUploadTruthReader, error) {
	expected, err := uploadDigest(chain)
	if err != nil {
		return nil, err
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("staging spool is not rewindable: %w", err)
	}
	return &stagedUploadTruthReader{
		rs: rs, expected: expected, total: total, h: sha256.New(),
	}, nil
}

func (r *stagedUploadTruthReader) conflict(msg string) error {
	return fmt.Errorf("%w: staging spool %s — refusing to certify externally mutated bytes", ErrTransferConflict, msg)
}

func (r *stagedUploadTruthReader) reset() {
	r.h = sha256.New()
	r.read = 0
	r.verified = false
	r.invalid = false
}

func (r *stagedUploadTruthReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := r.rs.Seek(offset, whence)
	if err != nil {
		return pos, err
	}
	if pos == 0 {
		r.reset()
	} else {
		r.invalid = true
	}
	return pos, nil
}

// verifyDigestAndEnd runs once exactly `total` bytes have been consumed:
// the hash must match the chain and the very next byte must be EOF.
func (r *stagedUploadTruthReader) verifyDigestAndEnd() error {
	if !bytes.Equal(r.h.Sum(nil), r.expected) {
		return r.conflict("diverges from the admitted upload bytes")
	}
	var extra [1]byte
	xn, xerr := r.rs.Read(extra[:])
	if xn > 0 || xerr == nil {
		return r.conflict("grew beyond the admitted upload length")
	}
	if xerr != io.EOF {
		return fmt.Errorf("staging spool length evidence unavailable: %w", xerr)
	}
	r.verified = true
	r.certified = true
	return nil
}

func (r *stagedUploadTruthReader) Read(p []byte) (int, error) {
	if r.invalid {
		return 0, fmt.Errorf("%w: staged upload stream was consumed out of order", ErrTransferConflict)
	}
	if r.verified {
		return 0, io.EOF
	}
	remaining := r.total - r.read
	if remaining == 0 {
		if err := r.verifyDigestAndEnd(); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > remaining {
		p = p[:int(remaining)]
	}
	n, err := r.rs.Read(p)
	if n > 0 {
		r.h.Write(p[:n])
		r.read += int64(n)
	}
	if err != nil && err != io.EOF {
		return n, err
	}
	if r.read < r.total {
		if err == io.EOF {
			return n, r.conflict("ended before the admitted upload length")
		}
		return n, nil
	}
	// Exactly the admitted length is now consumed. Verify immediately —
	// including the growth probe — so the provider can never write a byte
	// the chain has not certified.
	if verr := r.verifyDigestAndEnd(); verr != nil {
		return n, verr
	}
	return n, nil
}

// requireComplete is the post-write gate: a provider that consumed only
// a prefix of the stream and reported success has not written the
// admitted object, whatever it claims. The final pass must have verified
// end-to-end — a certified earlier pass cannot stand in for a partially
// consumed later one, because the bytes the provider transmitted last
// are the object the store now holds. The single exception is vacuous
// transmission: a certified empty admission writes zero bytes on the
// write pass (object backends cap the body at exactly the declared
// length), so there is nothing left to consume and nothing that could
// diverge.
func (r *stagedUploadTruthReader) requireComplete() error {
	if r.verified {
		return nil
	}
	if r.certified && r.total == 0 {
		return nil
	}
	return fmt.Errorf("%w: staged provider did not consume the admitted upload stream", ErrTransferConflict)
}
