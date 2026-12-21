package files

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// Ref: .teos/sections/07-file-manager.md — staged-finalization byte truth.
// The truth reader is the anti-TOCTOU boundary: it certifies exactly the
// bytes the provider consumes, in the same pass, and refuses truncation,
// growth, mutation, and out-of-order consumption as terminal conflicts.

func chainFor(t *testing.T, payload []byte) string {
	t.Helper()
	chain, err := newUploadIntegrity()
	if err != nil {
		t.Fatal(err)
	}
	if chain, err = advanceUploadIntegrity(chain, payload); err != nil {
		t.Fatal(err)
	}
	return chain
}

func spoolFile(t *testing.T, body []byte) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "spool")
	if err := os.WriteFile(p, body, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestStagedTruthReaderCertifiesExactStream(t *testing.T) {
	payload := bytes.Repeat([]byte("t"), 5000) // spans multiple read buffer fills
	f := spoolFile(t, payload)
	r, err := newStagedUploadTruthReader(f, chainFor(t, payload), int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("exact stream must verify: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("bytes diverge: %d vs %d", len(got), len(payload))
	}
	if err := r.requireComplete(); err != nil {
		t.Fatalf("verified stream must satisfy completion: %v", err)
	}
	// The provider's two-pass shape: rewind to zero re-arms verification
	// and the second pass must certify independently.
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	again, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(again, payload) {
		t.Fatalf("second pass after rewind: %v len=%d", err, len(again))
	}
}

func TestStagedTruthReaderRejectsMutationShapes(t *testing.T) {
	payload := bytes.Repeat([]byte("m"), 2048)
	chain := chainFor(t, payload)
	cases := map[string]struct {
		body  []byte
		total int64
	}{
		"same-length rewrite": {body: append([]byte("X"), payload[1:]...), total: 2048},
		"truncated spool":     {body: payload[:2047], total: 2048},
		"grown spool":         {body: append(append([]byte{}, payload...), 0x41), total: 2048},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := spoolFile(t, tc.body)
			r, err := newStagedUploadTruthReader(f, chain, tc.total)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(r)
			if err == nil || !errors.Is(err, ErrTransferConflict) {
				t.Fatalf("mutated spool consumed cleanly — the finalized-lie shape: %v", err)
			}
		})
	}
}

func TestStagedTruthReaderEmptyStream(t *testing.T) {
	f := spoolFile(t, nil)
	r, err := newStagedUploadTruthReader(f, chainFor(t, nil), 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty stream: %v len=%d", err, len(got))
	}
	if err := r.requireComplete(); err != nil {
		t.Fatal(err)
	}
	// A nonempty spool against an empty admission is pure growth.
	f2 := spoolFile(t, []byte("x"))
	r2, err := newStagedUploadTruthReader(f2, chainFor(t, nil), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r2); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("grown empty-admission spool = %v, want conflict", err)
	}
}

func TestStagedTruthReaderRejectsOutOfOrderConsumption(t *testing.T) {
	payload := bytes.Repeat([]byte("o"), 1024)
	f := spoolFile(t, payload)
	r, err := newStagedUploadTruthReader(f, chainFor(t, payload), 1024)
	if err != nil {
		t.Fatal(err)
	}
	// A provider seeking mid-stream and reading can never represent the
	// admitted bytes — the stream must refuse rather than certify a slice.
	if _, err := r.Seek(512, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("out-of-order consumption = %v, want conflict", err)
	}
	// Rewinding to zero re-arms — recovery is possible, dishonesty is not.
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("rewound pass must verify: %v", err)
	}
}

func TestStagedTruthReaderRejectsPartialFinalPass(t *testing.T) {
	payload := bytes.Repeat([]byte("p"), 1024)
	f := spoolFile(t, payload)
	r, err := newStagedUploadTruthReader(f, chainFor(t, payload), 1024)
	if err != nil {
		t.Fatal(err)
	}
	// Pass one certifies end-to-end (the object backend hash pass).
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	// Rewind, then consume only a prefix — a provider reporting success
	// here has transmitted a partial object, and the sticky certification
	// of the earlier pass must not stand in for it.
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	if err := r.requireComplete(); !errors.Is(err, ErrTransferConflict) {
		t.Fatalf("partial final pass = %v, want conflict", err)
	}
	// The vacuous exception stays exact: a certified EMPTY admission
	// transmits zero bytes on the write pass, so nothing remains to
	// consume and the gate must pass.
	ef := spoolFile(t, nil)
	er, err := newStagedUploadTruthReader(ef, chainFor(t, nil), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(er); err != nil {
		t.Fatal(err)
	}
	if _, err := er.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	// Write pass consumes nothing (LimitReader caps at zero).
	if err := er.requireComplete(); err != nil {
		t.Fatalf("certified empty admission must pass the vacuous gate: %v", err)
	}
}
