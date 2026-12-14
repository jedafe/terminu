package ncontrol

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
)

func TestControlRoundTrip(t *testing.T) {
	frames := []any{
		&Hello{Envelope: Envelope{V: 1, Type: THello}, NodeID: "n_0123456789abcdef",
			ConnID: strings.Repeat("ab", 32), NodeNonce: strings.Repeat("cd", 32),
			ControlProtocol: ProtoRange{Min: 1, Max: 1}},
		&Challenge{Envelope: Envelope{V: 1, Type: TChallenge}, CentralNonce: strings.Repeat("ef", 32)},
		&Ready{Envelope: Envelope{V: 1, Type: TReady}, SelectedProtocol: 1, KeyVersion: 1},
		&Error{Envelope: Envelope{V: 1, Type: TError}, Code: "protocol_error", Message: "x"},
		&Spawn{Envelope: Envelope{V: 1, Type: TSpawn}, OpID: "op_0123456789abcdef",
			SessionID: "s1", Shell: "/bin/sh", Argv: []string{"/bin/sh"}, Cols: 80, Rows: 24, InputEpoch: 1},
		&Inventory{Envelope: Envelope{V: 1, Type: TInventory}, Part: 0, Last: true,
			Sessions: []InventorySession{{SessionID: "s1", NextSeq: 5}}},
	}
	for _, frame := range frames {
		buf, err := EncodeControl(frame)
		if err != nil {
			t.Fatalf("encode %T: %v", frame, err)
		}
		back, err := DecodeControl(buf)
		if err != nil {
			t.Fatalf("decode %T: %v", frame, err)
		}
		a, _ := json.Marshal(frame)
		b, _ := json.Marshal(back)
		if string(a) != string(b) {
			t.Fatalf("round trip mismatch %T:\n%s\n%s", frame, a, b)
		}
	}
}

func TestStrictDecodeRejections(t *testing.T) {
	good, _ := EncodeControl(&Error{Envelope: Envelope{V: 1, Type: TError}, Code: "x"})
	cases := map[string][]byte{
		"unknown type":   []byte(`{"v":1,"type":"bogus"}`),
		"unknown field":  []byte(`{"v":1,"type":"error","code":"x","evil":1}`),
		"wrong v":        []byte(`{"v":2,"type":"error","code":"x"}`),
		"garbage":        []byte(`not json`),
		"missing code":   []byte(`{"v":1,"type":"error"}`),
		"oversize field": append(good[:len(good)-1], []byte(strings.Repeat(" ", FrameBytes))...),
	}
	for name, payload := range cases {
		if _, err := DecodeControl(payload); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestDirectionDiscipline(t *testing.T) {
	if !IsDirectionValid(THello, true) {
		t.Fatal("hello must be valid node->central")
	}
	if IsDirectionValid(TSpawn, true) {
		t.Fatal("spawn must never be valid node->central")
	}
	if !IsDirectionValid(TSpawn, false) {
		t.Fatal("spawn must be valid central->node")
	}
	if IsDirectionValid(TInventory, false) {
		t.Fatal("inventory must never be valid central->node")
	}
	if !IsDirectionValid(TError, true) || !IsDirectionValid(TError, false) {
		t.Fatal("error is shared both directions")
	}
}

func TestBinaryRoundTrip(t *testing.T) {
	hdr := &BinaryHeader{V: 1, Type: BOutput, SessionID: "s1", Seq: 42}
	payload := []byte("terminal bytes \x00\xff binary")
	frame, err := EncodeBinary(hdr, payload)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	back, rest, err := DecodeBinary(frame)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if back.Seq != 42 || back.SessionID != "s1" || string(rest) != string(payload) {
		t.Fatalf("round trip mismatch: %+v payload %q", back, rest)
	}
	// truncated frames reject
	if _, _, err := DecodeBinary(frame[:3]); err == nil {
		t.Fatal("truncated accepted")
	}
	// oversize header rejects
	bad := append([]byte{0xff, 0xff}, frame[2:]...)
	if _, _, err := DecodeBinary(bad); err == nil {
		t.Fatal("oversize header accepted")
	}
}

func TestTranscripts(t *testing.T) {
	enroll := EnrollTranscript("e_aa", "n_bb", "pubkey64", 1)
	if string(enroll) != "terminu-node-enroll/v1\ne_aa\nn_bb\npubkey64\n1" {
		t.Fatalf("enroll transcript wrong: %q", enroll)
	}
	auth := AuthTranscript("n_bb", "conn", "nn", "cn", 1, 3)
	if string(auth) != "terminu-node-auth/v1\nn_bb\nconn\nnn\ncn\n1\n3" {
		t.Fatalf("auth transcript wrong: %q", auth)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sig := Sign(priv, auth)
	if !VerifySignature(pub, auth, sig) {
		t.Fatal("signature did not verify")
	}
	if VerifySignature(pub, enroll, sig) {
		t.Fatal("signature verified against wrong transcript")
	}
	if VerifySignature([]byte("short"), auth, sig) {
		t.Fatal("short pubkey accepted")
	}
}
