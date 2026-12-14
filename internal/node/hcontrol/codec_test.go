package hcontrol

import (
	"net"
	"testing"
	"time"
)

func pair(t *testing.T) (*Conn, *Conn) {
	t.Helper()
	a, b := net.Pipe()
	return NewConn(a, 256*1024), NewConn(b, 256*1024)
}

func TestControlRoundTrip(t *testing.T) {
	c1, c2 := pair(t)
	defer c1.Close()
	defer c2.Close()
	sp := &Spawn{
		Envelope:  Envelope{V: 1, Type: TSpawn},
		OpID:      "op_1",
		SessionID: "s_1",
		Cols:      80, Rows: 24,
		Cwd: "/home/u", Shell: "/bin/sh",
		Argv:       []string{"/bin/sh", "-l"},
		Env:        map[string]string{"FOO": "bar"},
		InputEpoch: 1,
		Output:     SpawnOutput{Cursor: 0, GrantUpto: 262144, BufferKB: 512},
		Detection:  SpawnDetection{QuiescenceMS: 400, ScanBottomRows: 12},
	}
	buf, err := EncodeControl(sp)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	go c1.WriteFrame(ClassControl, buf)
	class, payload, err := c2.ReadFrame()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if class != ClassControl {
		t.Fatalf("class = %d", class)
	}
	frame, err := DecodeControl(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, ok := frame.(*Spawn)
	if !ok {
		t.Fatalf("type = %T", frame)
	}
	if got.OpID != "op_1" || got.Output.GrantUpto != 262144 || got.Argv[1] != "-l" {
		t.Fatalf("spawn = %+v", got)
	}
}

func TestStrictRejection(t *testing.T) {
	cases := map[string]string{
		"unknown type":                 `{"v":1,"type":"nope"}`,
		"wrong envelope v":             `{"v":2,"type":"spawn"}`,
		"unknown field":                `{"v":1,"type":"terminate","op_id":"op_1","session_id":"s_1","mystery":1}`,
		"missing identity":             `{"v":1,"type":"terminate","op_id":"op_1"}`,
		"bad dimensions":               `{"v":1,"type":"spawn","op_id":"op_1","session_id":"s_1","cols":0,"rows":24,"input_epoch":1}`,
		"input_reset boundary missing": `{"v":1,"type":"input_reset","session_id":"s_1","input_epoch":2}`,
		"trailing garbage":             `{"v":1,"type":"terminate","op_id":"op_1","session_id":"s_1"} {"x":1}`,
	}
	for name, js := range cases {
		if _, err := DecodeControl([]byte(js)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestFrameCapEnforced(t *testing.T) {
	a, b := net.Pipe()
	small := NewConn(a, 16)
	defer small.Close()
	defer NewConn(b, 16).Close()
	if err := small.WriteFrame(ClassControl, make([]byte, 32)); err == nil {
		t.Fatalf("oversize write accepted")
	}
	// reads: a frame claiming more than the cap is corruption
	big := NewConn(a, 1024*1024)
	r := NewConn(b, 16)
	go func() {
		big.WriteFrame(ClassControl, make([]byte, 100))
	}()
	done := make(chan error, 1)
	go func() {
		_, _, err := r.ReadFrame()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("oversize frame accepted on read")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("read hung")
	}
}

func TestUnknownClassRejected(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	w := NewConn(a, 1024)
	// craft a raw class-9 frame by hand
	go func() {
		w.c.Write([]byte{0, 0, 0, 2, 9, 'x'})
	}()
	r := NewConn(b, 1024)
	if _, _, err := r.ReadFrame(); err == nil {
		t.Fatalf("unknown class accepted")
	}
}

func TestBinaryRoundTrip(t *testing.T) {
	hdr := &BinaryHeader{V: 1, Type: BInput, SessionID: "s_1", Epoch: 3, Seq: 41}
	payload := []byte("keystrokes")
	buf, err := EncodeBinary(hdr, payload)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	h2, p2, err := DecodeBinary(buf)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if h2.Epoch != 3 || h2.Seq != 41 || h2.SessionID != "s_1" {
		t.Fatalf("header = %+v", h2)
	}
	if string(p2) != "keystrokes" {
		t.Fatalf("payload = %q", p2)
	}
}

func TestBinaryStrict(t *testing.T) {
	if _, _, err := DecodeBinary([]byte{0}); err == nil {
		t.Fatalf("truncated accepted")
	}
	hdr := &BinaryHeader{V: 1, Type: "mystery", SessionID: "s_1", Seq: 1}
	buf, _ := EncodeBinary(hdr, nil)
	if _, _, err := DecodeBinary(buf); err == nil {
		t.Fatalf("unknown binary type accepted")
	}
}
