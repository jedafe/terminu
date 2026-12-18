// Machine-channel codec: strict control-frame decode with direction
// discipline, binary stream framing, and the handshake transcripts.
package ncontrol

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// FrameBytes is the catalogued control-frame cap (256 KiB); the binary
// channel cap and stream-chunk cap bound stream frames separately.
const FrameBytes = 256 * 1024

// MaxBinaryHeader is the registered u16be header_len bound.
const MaxBinaryHeader = 1024

// controlTypes maps the registered vocabulary to factories. Decode is
// exhaustive by construction: a registered-but-missing type fails to
// compile here rather than silently dropping at runtime.
var controlTypes = map[string]func() any{
	THello:             func() any { return &Hello{} },
	TAuthResponse:      func() any { return &AuthResponse{} },
	TInventory:         func() any { return &Inventory{} },
	TStreamState:       func() any { return &StreamState{} },
	TStreamLoss:        func() any { return &StreamLoss{} },
	TInputAck:          func() any { return &InputAck{} },
	TDetection:         func() any { return &Detection{} },
	TProbeRequest:      func() any { return &ProbeRequest{} },
	TProbeResult:       func() any { return &ProbeResult{} },
	TSpawnResult:       func() any { return &SpawnResult{} },
	TExit:              func() any { return &Exit{} },
	TOpAck:             func() any { return &OpAck{} },
	THostStatus:        func() any { return &HostStatus{} },
	TRotateKeyResponse: func() any { return &RotateKeyResponse{} },
	TChallenge:         func() any { return &Challenge{} },
	TReady:             func() any { return &Ready{} },
	TInventoryAck:      func() any { return &InventoryAck{} },
	TSpawn:             func() any { return &Spawn{} },
	TTerminate:         func() any { return &Terminate{} },
	TResize:            func() any { return &Resize{} },
	TStreamResume:      func() any { return &StreamResume{} },
	TStreamClose:       func() any { return &StreamClose{} },
	TOutputGrant:       func() any { return &OutputGrant{} },
	TInputFinalAck:     func() any { return &InputFinalAck{} },
	TScanRequest:       func() any { return &ScanRequest{} },
	TClassifyRequest:   func() any { return &ClassifyRequest{} },
	TClassifyResult:    func() any { return &ClassifyResult{} },
	TProbePermit:       func() any { return &ProbePermit{} },
	TProbeDeny:         func() any { return &ProbeDeny{} },
	TRotateKey:         func() any { return &RotateKey{} },
	TRotateKeyCommit:   func() any { return &RotateKeyCommit{} },
	TRotateKeyAbort:    func() any { return &RotateKeyAbort{} },
	TError:             func() any { return &Error{} },
}

// nodeToCentral is the direction discipline — frames valid node→central.
var nodeToCentral = map[string]bool{
	THello: true, TAuthResponse: true, TInventory: true, TStreamState: true,
	TStreamLoss: true, TInputAck: true, TDetection: true, TProbeRequest: true,
	TProbeResult: true, TSpawnResult: true, TExit: true, TOpAck: true,
	THostStatus: true, TRotateKeyResponse: true, TClassifyResult: true, TError: true,
}

// IsDirectionValid reports whether the frame type may travel in the
// named direction — a valid node key is never authority to emit central
// intent, and vice versa.
func IsDirectionValid(typeName string, nodeToCentralDir bool) bool {
	if nodeToCentralDir {
		return nodeToCentral[typeName]
	}
	_, ok := controlTypes[typeName]
	return ok && !nodeToCentral[typeName] || typeName == TError
}

// EncodeControl marshals one control frame, enforcing the frame cap.
func EncodeControl(frame any) ([]byte, error) {
	buf, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	if len(buf) > FrameBytes {
		return nil, fmt.Errorf("ncontrol: control frame %d bytes exceeds cap", len(buf))
	}
	return buf, nil
}

// DecodeControl parses one control payload into its registered type with
// strict field checking — unknown fields and wrong types reject.
func DecodeControl(payload []byte) (any, error) {
	if len(payload) > FrameBytes {
		return nil, fmt.Errorf("ncontrol: control frame %d bytes exceeds cap", len(payload))
	}
	var env Envelope
	dec := json.NewDecoder(bytes.NewReader(payload))
	if err := dec.Decode(&env); err != nil {
		return nil, fmt.Errorf("ncontrol: envelope decode: %w", err)
	}
	if env.V != 1 {
		return nil, fmt.Errorf("ncontrol: envelope v=%d unsupported", env.V)
	}
	factory, ok := controlTypes[env.Type]
	if !ok {
		return nil, fmt.Errorf("ncontrol: unknown control type %q", env.Type)
	}
	frame := factory()
	sdec := json.NewDecoder(bytes.NewReader(payload))
	sdec.DisallowUnknownFields()
	if err := sdec.Decode(frame); err != nil {
		return nil, fmt.Errorf("ncontrol: %s malformed: %v", env.Type, err)
	}
	if err := validate(frame); err != nil {
		return nil, err
	}
	return frame, nil
}

// validate enforces required-field and semantic rules per type.
func validate(frame any) error {
	switch f := frame.(type) {
	case *Hello:
		if len(f.NodeID) != 18 || f.ConnID == "" || f.NodeNonce == "" {
			return fmt.Errorf("ncontrol: hello missing identity/nonce material")
		}
		if f.ControlProtocol.Min < 1 || f.ControlProtocol.Max < f.ControlProtocol.Min {
			return fmt.Errorf("ncontrol: hello control range malformed")
		}
	case *AuthResponse:
		if f.SelectedProtocol < 1 || f.Signature == "" {
			return fmt.Errorf("ncontrol: auth_response incomplete")
		}
	case *Inventory:
		if f.Part < 0 || (f.Part == 0 && len(f.Sessions) == 0 && len(f.Tombstones) == 0 &&
			len(f.Generations) == 0 && !f.Last) {
			return fmt.Errorf("ncontrol: inventory fragmentation malformed")
		}
	case *Spawn:
		if f.OpID == "" || f.SessionID == "" {
			return fmt.Errorf("ncontrol: spawn missing op/session identity")
		}
		if f.Cols < 1 || f.Rows < 1 {
			return fmt.Errorf("ncontrol: spawn dimensions %dx%d invalid", f.Cols, f.Rows)
		}
		if f.InputEpoch < 1 {
			return fmt.Errorf("ncontrol: spawn input_epoch must be >= 1")
		}
		if len(f.Argv) > 0 && f.Shell != "" && f.Shell != f.Argv[0] {
			return fmt.Errorf("ncontrol: spawn shell %q disagrees with argv[0] %q", f.Shell, f.Argv[0])
		}
		for k := range f.Env {
			if !validEnvName(k) {
				return fmt.Errorf("ncontrol: spawn env name %q invalid", k)
			}
		}
	case *Terminate:
		if f.OpID == "" || f.SessionID == "" {
			return fmt.Errorf("ncontrol: terminate missing op/session identity")
		}
	case *SpawnResult:
		if f.Outcome != "spawned" && f.Outcome != "failed" {
			return fmt.Errorf("ncontrol: spawn_result outcome %q", f.Outcome)
		}
	case *Exit:
		if f.Outcome != "exit" && f.Outcome != "terminated" && f.Outcome != "host_lost" {
			return fmt.Errorf("ncontrol: exit outcome %q", f.Outcome)
		}
	case *StreamResume:
		if f.SessionID == "" || f.InputEpoch < 1 {
			return fmt.Errorf("ncontrol: stream_resume missing session/epoch boundary")
		}
	case *Error:
		if f.Code == "" {
			return fmt.Errorf("ncontrol: error frame missing code")
		}
	}
	return nil
}

func validEnvName(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			continue
		}
		if i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// EncodeBinary produces one binary stream frame:
// u16be header_len || compact JSON header || payload.
func EncodeBinary(hdr *BinaryHeader, payload []byte) ([]byte, error) {
	hbuf, err := json.Marshal(hdr)
	if err != nil {
		return nil, err
	}
	if len(hbuf) > MaxBinaryHeader {
		return nil, fmt.Errorf("ncontrol: binary header %d bytes exceeds bound", len(hbuf))
	}
	out := make([]byte, 2+len(hbuf)+len(payload))
	binary.BigEndian.PutUint16(out, uint16(len(hbuf)))
	copy(out[2:], hbuf)
	copy(out[2+len(hbuf):], payload)
	return out, nil
}

// DecodeBinary parses one binary stream frame.
func DecodeBinary(frame []byte) (*BinaryHeader, []byte, error) {
	if len(frame) < 2 {
		return nil, nil, fmt.Errorf("ncontrol: binary frame truncated")
	}
	hlen := int(binary.BigEndian.Uint16(frame))
	if hlen > MaxBinaryHeader {
		return nil, nil, fmt.Errorf("ncontrol: header_len %d exceeds bound", hlen)
	}
	if len(frame) < 2+hlen {
		return nil, nil, fmt.Errorf("ncontrol: binary frame truncated in header")
	}
	var hdr BinaryHeader
	dec := json.NewDecoder(bytes.NewReader(frame[2 : 2+hlen]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&hdr); err != nil {
		return nil, nil, fmt.Errorf("ncontrol: binary header malformed: %v", err)
	}
	if hdr.V != 1 || hdr.SessionID == "" {
		return nil, nil, fmt.Errorf("ncontrol: binary header missing v/session_id")
	}
	switch hdr.Type {
	case BOutput, BInput, BSnapshot:
	default:
		return nil, nil, fmt.Errorf("ncontrol: binary type %q unknown", hdr.Type)
	}
	return &hdr, frame[2+hlen:], nil
}

// EnrollTranscript is the exact newline-delimited proof-of-possession
// transcript the enrollment key_signature signs.
func EnrollTranscript(enrollmentID, nodeID, publicKeyB64 string, keyVersion int) []byte {
	return []byte(fmt.Sprintf("terminu-node-enroll/v1\n%s\n%s\n%s\n%d",
		enrollmentID, nodeID, publicKeyB64, keyVersion))
}

// AuthTranscript is the exact channel-auth transcript the auth_response
// signature covers — hex/nonces/integer fields rendered as in the
// envelopes so none can contain the delimiter.
func AuthTranscript(nodeID, connID, nodeNonce, centralNonce string, selectedProtocol, keyVersion int) []byte {
	return []byte(fmt.Sprintf("terminu-node-auth/v1\n%s\n%s\n%s\n%s\n%d\n%d",
		nodeID, connID, nodeNonce, centralNonce, selectedProtocol, keyVersion))
}

// RotateTranscript is the canonical rotation transcript signed identically
// by both the old and new keys.
func RotateTranscript(nodeID, connID, rotationNonce string, oldKeyVersion, newKeyVersion int, newPublicKeyB64 string) []byte {
	return []byte(fmt.Sprintf("terminu-node-key-rotate/v1\n%s\n%s\n%s\n%d\n%d\n%s",
		nodeID, connID, rotationNonce, oldKeyVersion, newKeyVersion, newPublicKeyB64))
}

// Sign produces an Ed25519 signature over the exact transcript bytes.
func Sign(priv ed25519.PrivateKey, transcript []byte) []byte {
	return ed25519.Sign(priv, transcript)
}

// VerifySignature checks an Ed25519 signature against the raw public key.
func VerifySignature(pubRaw []byte, transcript, sig []byte) bool {
	if len(pubRaw) != ed25519.PublicKeySize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pubRaw), transcript, sig)
}
