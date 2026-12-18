// Strict control-frame codec. Unknown types, malformed required fields,
// and trailing garbage are protocol errors; unknown additive fields are
// rejected at v1 because nothing negotiates their presence yet — the
// evolution path is protocol negotiation, not silent tolerance.
package hcontrol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// controlTypes maps registered type strings to their struct factory.
var controlTypes = map[string]func() any{
	THostReady:        func() any { return &HostReady{} },
	TSpawn:            func() any { return &Spawn{} },
	TTerminate:        func() any { return &Terminate{} },
	TResize:           func() any { return &Resize{} },
	TStreamResume:     func() any { return &StreamResume{} },
	TStreamClose:      func() any { return &StreamClose{} },
	TOutputGrant:      func() any { return &OutputGrant{} },
	TInputReset:       func() any { return &InputReset{} },
	TInputFinalAck:    func() any { return &InputFinalAck{} },
	TScanRequest:      func() any { return &ScanRequest{} },
	TClassifyRequest:  func() any { return &ClassifyRequest{} },
	TClassifyEvidence: func() any { return &ClassifyEvidence{} },
	TSnapshotRequest:  func() any { return &SnapshotRequest{} },
	TRetireWhenEmpty:  func() any { return &RetireWhenEmpty{} },
	THostHello:        func() any { return &HostHello{} },
	THostInventory:    func() any { return &HostInventory{} },
	TSpawnResult:      func() any { return &SpawnResult{} },
	TExit:             func() any { return &Exit{} },
	TStreamState:      func() any { return &StreamState{} },
	TStreamLoss:       func() any { return &StreamLoss{} },
	TInputAck:         func() any { return &InputAck{} },
	TGateEvent:        func() any { return &GateEvent{} },
	THostStatus:       func() any { return &HostStatus{} },
	TError:            func() any { return &Error{} },
}

// maxJSONControl is the hard bound on one control JSON object inside the
// frame — control frames are small; bulk data never rides them.
const maxJSONControl = 64 * 1024

// EncodeControl serializes one typed control frame, enforcing the
// envelope invariants.
func EncodeControl(frame any) ([]byte, error) {
	buf, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	if len(buf) > maxJSONControl {
		return nil, fmt.Errorf("hcontrol: control frame %d bytes exceeds JSON bound", len(buf))
	}
	return buf, nil
}

// DecodeControl parses one control payload into its registered type with
// strict field checking. The return is one of the frame structs.
func DecodeControl(payload []byte) (any, error) {
	if len(payload) > maxJSONControl {
		return nil, fmt.Errorf("hcontrol: control frame %d bytes exceeds JSON bound", len(payload))
	}
	var env Envelope
	dec := json.NewDecoder(bytes.NewReader(payload))
	if err := dec.Decode(&env); err != nil {
		return nil, fmt.Errorf("hcontrol: envelope decode: %w", err)
	}
	if env.V != 1 {
		return nil, fmt.Errorf("hcontrol: envelope v=%d unsupported", env.V)
	}
	factory, ok := controlTypes[env.Type]
	if !ok {
		return nil, fmt.Errorf("hcontrol: unknown control type %q", env.Type)
	}
	frame := factory()
	dec = json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(frame); err != nil {
		return nil, fmt.Errorf("hcontrol: %s decode: %w", env.Type, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("hcontrol: %s trailing data", env.Type)
	}
	if err := validate(frame); err != nil {
		return nil, err
	}
	return frame, nil
}

// validate enforces required-field truth the type system cannot express.
func validate(frame any) error {
	switch f := frame.(type) {
	case *HostHello:
		if f.Generation == "" || f.Instance == "" || f.BootID == "" || f.ProtoMin < 1 || f.ProtoMax < f.ProtoMin {
			return fmt.Errorf("hcontrol: host_hello missing required facts")
		}
	case *Spawn:
		if f.OpID == "" || f.SessionID == "" {
			return fmt.Errorf("hcontrol: spawn missing op/session identity")
		}
		if f.Cols < 1 || f.Rows < 1 {
			return fmt.Errorf("hcontrol: spawn dimensions %dx%d invalid", f.Cols, f.Rows)
		}
		if f.InputEpoch < 1 {
			return fmt.Errorf("hcontrol: spawn input_epoch must be >= 1")
		}
		// shell is row/diagnostic truth, not a competing execution
		// selector: non-empty argv must agree with it — a frame naming a
		// different shell is malformed rather than silently interpreted
		if len(f.Argv) > 0 && f.Shell != "" && f.Shell != f.Argv[0] {
			return fmt.Errorf("hcontrol: spawn shell %q disagrees with argv[0] %q", f.Shell, f.Argv[0])
		}
		for k := range f.Env {
			if !validEnvName(k) {
				return fmt.Errorf("hcontrol: spawn env name %q invalid", k)
			}
		}
	case *Terminate:
		if f.OpID == "" || f.SessionID == "" {
			return fmt.Errorf("hcontrol: terminate missing op/session identity")
		}
	case *Resize:
		if f.SessionID == "" || f.Cols < 1 || f.Rows < 1 {
			return fmt.Errorf("hcontrol: resize malformed")
		}
	case *StreamResume:
		if f.SessionID == "" {
			return fmt.Errorf("hcontrol: stream_resume missing session")
		}
	case *StreamClose:
		if f.SessionID == "" {
			return fmt.Errorf("hcontrol: stream_close missing session")
		}
	case *OutputGrant:
		if f.SessionID == "" {
			return fmt.Errorf("hcontrol: output_grant missing session")
		}
	case *InputReset:
		if f.SessionID == "" || f.InputEpoch < 1 || f.ConnID == "" {
			return fmt.Errorf("hcontrol: input_reset missing epoch/boundary facts")
		}
	case *InputFinalAck:
		if f.SessionID == "" || f.ThroughEpoch < 1 {
			return fmt.Errorf("hcontrol: input_final_ack malformed")
		}
	case *ScanRequest:
		if f.SessionID == "" || f.Reason == "" {
			return fmt.Errorf("hcontrol: scan_request malformed")
		}
	case *SnapshotRequest:
		if f.SessionID == "" || f.Purpose != PurposeRepair {
			return fmt.Errorf("hcontrol: snapshot_request must be purpose repair")
		}
	case *Exit:
		if f.SessionID == "" || (f.Outcome != OutcomeExit && f.Outcome != OutcomeTerminated) {
			return fmt.Errorf("hcontrol: exit malformed")
		}
	case *HostInventory:
		if f.Generation == "" || f.Instance == "" || f.Part < 0 {
			return fmt.Errorf("hcontrol: host_inventory malformed")
		}
	case *Error:
		if f.Code == "" {
			return fmt.Errorf("hcontrol: error frame missing class")
		}
	}
	return nil
}

// validEnvName enforces the overlay name contract — [A-Za-z_][A-Za-z0-9_]*.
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

// maxBinaryHeader is the registered u16be header_len bound.
const maxBinaryHeader = 1024

// EncodeBinary packs one class-2 payload: u16be header_len || compact
// JSON header || payload.
func EncodeBinary(hdr *BinaryHeader, payload []byte) ([]byte, error) {
	if hdr.V == 0 {
		hdr.V = 1
	}
	hbuf, err := json.Marshal(hdr)
	if err != nil {
		return nil, err
	}
	if len(hbuf) > maxBinaryHeader {
		return nil, fmt.Errorf("hcontrol: binary header %d bytes exceeds bound", len(hbuf))
	}
	out := make([]byte, 2+len(hbuf)+len(payload))
	binary.BigEndian.PutUint16(out[:2], uint16(len(hbuf)))
	copy(out[2:], hbuf)
	copy(out[2+len(hbuf):], payload)
	return out, nil
}

// DecodeBinary unpacks one class-2 frame strictly.
func DecodeBinary(buf []byte) (*BinaryHeader, []byte, error) {
	if len(buf) < 2 {
		return nil, nil, fmt.Errorf("hcontrol: truncated binary header length")
	}
	hlen := int(binary.BigEndian.Uint16(buf[:2]))
	if hlen > maxBinaryHeader {
		return nil, nil, fmt.Errorf("hcontrol: binary header %d exceeds bound", hlen)
	}
	if len(buf) < 2+hlen {
		return nil, nil, fmt.Errorf("hcontrol: truncated binary header")
	}
	hdr := &BinaryHeader{}
	dec := json.NewDecoder(bytes.NewReader(buf[2 : 2+hlen]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(hdr); err != nil {
		return nil, nil, fmt.Errorf("hcontrol: binary header decode: %w", err)
	}
	if hdr.V != 1 {
		return nil, nil, fmt.Errorf("hcontrol: binary header v=%d unsupported", hdr.V)
	}
	if hdr.SessionID == "" {
		return nil, nil, fmt.Errorf("hcontrol: binary header missing session")
	}
	switch hdr.Type {
	case BInput, BOutput, BSnapshot:
	default:
		return nil, nil, fmt.Errorf("hcontrol: unknown binary type %q", hdr.Type)
	}
	return hdr, buf[2+hlen:], nil
}
