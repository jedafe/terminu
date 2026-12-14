package gridv1

import "testing"

func TestGzipRoundTrip(t *testing.T) {
	payload := Encode(sampleGrid())
	z, err := Compress(payload)
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	back, err := Decompress(z, len(payload))
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if string(back) != string(payload) {
		t.Fatalf("round trip mismatch")
	}
	if _, err := Decompress(z, len(payload)-1); err == nil {
		t.Fatalf("cap not enforced on decompression")
	}
	if _, err := Decompress([]byte("not gzip"), 1024); err == nil {
		t.Fatalf("garbage accepted as gzip")
	}
}
