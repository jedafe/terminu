// Control-side test harness: plays node-control against a live in-process
// host — owns the rendezvous listener, validates the handshake, drives
// frames, and asserts truth. This is the 7.04 stand-in for the control
// plane that 7.05 implements.
package ptyhost

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/nodecfg"
)

func testRendezvous(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	rand.Read(b)
	return "@terminu-node-test-" + hex.EncodeToString(b)
}

// harness is the control plane for tests.
type harness struct {
	t        *testing.T
	host     *Host
	listener *net.UnixListener
	stateDir string
	cfg      nodecfg.Config
	gen      string
	inst     string

	mu        sync.Mutex
	conn      *hcontrol.Conn
	inventory *hcontrol.HostInventory
	hello     *hcontrol.HostHello

	// captured wire truth, in order received
	mu2     sync.Mutex
	control []any
	binary  []binCapture
	done    chan struct{}
}

type binCapture struct {
	hdr     *hcontrol.BinaryHeader
	payload []byte
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessCfg(t, nil)
}

// newHarnessCfg builds a harness with config mutations applied before the
// host starts — config is immutable once the host runs.
func newHarnessCfg(t *testing.T, mutate func(*nodecfg.Config)) *harness {
	t.Helper()
	stateDir := t.TempDir()
	cfg := nodecfg.Defaults()
	cfg.StateDir = stateDir
	if mutate != nil {
		mutate(&cfg)
	}
	rv := testRendezvous(t)
	h := &harness{
		t:        t,
		stateDir: stateDir,
		cfg:      cfg,
		gen:      "g_testgeneration",
		inst:     "hi_testinstance01",
		done:     make(chan struct{}),
	}
	host := New(cfg, Config{
		Generation: "g_testgeneration",
		Instance:   "hi_testinstance01",
		Rendezvous: rv,
		StateDir:   stateDir,
		Build:      "test-build",
		Log:        testLogger(),
	})
	h.host = host
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: rv, Net: "unix"})
	if err != nil {
		t.Fatalf("rendezvous listen: %v", err)
	}
	h.listener = l
	go host.Run()
	go h.acceptLoop()
	return h
}

type netUnixListener = net.UnixListener

func netListenUnix(name string) (*net.UnixListener, error) {
	return net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// acceptLoop adopts one connection incarnation.
func (h *harness) acceptLoop() {
	raw, err := h.listener.AcceptUnix()
	if err != nil {
		return
	}
	conn := hcontrol.NewConn(raw, h.cfg.MaxFrameBytes())
	raw.SetDeadline(time.Now().Add(5 * time.Second))
	class, payload, err := conn.ReadFrame()
	if err != nil {
		h.t.Errorf("hello read: %v", err)
		return
	}
	if class != hcontrol.ClassControl {
		h.t.Errorf("first frame not control")
		return
	}
	frame, err := hcontrol.DecodeControl(payload)
	if err != nil {
		h.t.Errorf("hello decode: %v", err)
		return
	}
	hello, ok := frame.(*hcontrol.HostHello)
	if !ok {
		h.t.Errorf("first frame %T not host_hello", frame)
		return
	}
	h.mu.Lock()
	h.hello = hello
	h.mu.Unlock()
	h.mu.Lock()
	gen, inst := h.gen, h.inst
	h.mu.Unlock()
	if gen != "" && (hello.Generation != gen || hello.Instance != inst) {
		h.t.Errorf("hello identity = %s/%s want %s/%s", hello.Generation, hello.Instance, gen, inst)
	}
	ready := &hcontrol.HostReady{
		Envelope:        hcontrol.Envelope{V: 1, Type: hcontrol.THostReady},
		Protocol:        hcontrol.ProtoMax,
		ControlBuild:    "control-test",
		ControlProtoMin: hcontrol.ProtoMin,
		ControlProtoMax: hcontrol.ProtoMax,
	}
	buf, _ := hcontrol.EncodeControl(ready)
	if err := conn.WriteFrame(hcontrol.ClassControl, buf); err != nil {
		h.t.Errorf("host_ready write: %v", err)
		return
	}
	raw.SetDeadline(time.Time{})
	h.mu.Lock()
	h.conn = conn
	h.mu.Unlock()
	go h.readLoop(conn)
}

// readLoop captures everything the host says, in order.
func (h *harness) readLoop(conn *hcontrol.Conn) {
	for {
		class, payload, err := conn.ReadFrame()
		if err != nil {
			close(h.done)
			return
		}
		if class == hcontrol.ClassControl {
			frame, err := hcontrol.DecodeControl(payload)
			if err != nil {
				h.t.Errorf("control decode: %v", err)
				continue
			}
			if inv, ok := frame.(*hcontrol.HostInventory); ok {
				h.mu.Lock()
				h.inventory = inv
				h.mu.Unlock()
			}
			h.mu2.Lock()
			h.control = append(h.control, frame)
			h.mu2.Unlock()
		} else {
			hdr, data, err := hcontrol.DecodeBinary(payload)
			if err != nil {
				h.t.Errorf("binary decode: %v", err)
				continue
			}
			h.mu2.Lock()
			h.binary = append(h.binary, binCapture{hdr, append([]byte(nil), data...)})
			h.mu2.Unlock()
		}
	}
}

// send writes one control frame as control.
func (h *harness) send(frame any) {
	h.t.Helper()
	h.mu.Lock()
	conn := h.conn
	h.mu.Unlock()
	if conn == nil {
		h.t.Fatalf("no adopted connection")
	}
	buf, err := hcontrol.EncodeControl(frame)
	if err != nil {
		h.t.Fatalf("encode: %v", err)
	}
	if err := conn.WriteFrame(hcontrol.ClassControl, buf); err != nil {
		h.t.Fatalf("write: %v", err)
	}
}

func (h *harness) sendInput(sessionID string, epoch, seq uint64, data []byte) {
	h.t.Helper()
	h.mu.Lock()
	conn := h.conn
	h.mu.Unlock()
	hdr := &hcontrol.BinaryHeader{V: 1, Type: hcontrol.BInput, SessionID: sessionID, Epoch: epoch, Seq: seq}
	buf, err := hcontrol.EncodeBinary(hdr, data)
	if err != nil {
		h.t.Fatalf("encode input: %v", err)
	}
	if err := conn.WriteFrame(hcontrol.ClassBinary, buf); err != nil {
		h.t.Fatalf("write input: %v", err)
	}
}

// waitControl waits for one control frame of the type pred matches.
func (h *harness) waitControl(pred func(any) bool, what string, timeout time.Duration) any {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu2.Lock()
		for i, f := range h.control {
			if pred(f) {
				out := f
				h.control = append(h.control[:i], h.control[i+1:]...)
				h.mu2.Unlock()
				return out
			}
		}
		h.mu2.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
	return nil
}

// waitBinary collects binary stream truth for a session.
func (h *harness) waitBinary(pred func(*binCapture) bool, what string, timeout time.Duration) binCapture {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu2.Lock()
		for i, f := range h.binary {
			if pred(&f) {
				out := f
				h.binary = append(h.binary[:i], h.binary[i+1:]...)
				h.mu2.Unlock()
				return out
			}
		}
		h.mu2.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
	return binCapture{}
}

// drainOutput collects output payload for a session into one byte stream,
// validating contiguous ordering from the cursor.
func (h *harness) drainOutput(sessionID string, cursor uint64, want int, timeout time.Duration) ([]byte, uint64) {
	h.t.Helper()
	out := []byte{}
	deadline := time.Now().Add(timeout)
	for len(out) < want && time.Now().Before(deadline) {
		h.mu2.Lock()
		progress := false
		for i, f := range h.binary {
			if f.hdr.Type == hcontrol.BOutput && f.hdr.SessionID == sessionID && f.hdr.Seq == cursor+uint64(len(out)) {
				out = append(out, f.payload...)
				h.binary = append(h.binary[:i], h.binary[i+1:]...)
				progress = true
				break
			}
		}
		h.mu2.Unlock()
		if !progress {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if len(out) < want {
		h.t.Fatalf("drained %d bytes want %d", len(out), want)
	}
	return out, cursor + uint64(len(out))
}

// closeConn simulates control death without process death.
func (h *harness) closeConn() {
	h.mu.Lock()
	conn := h.conn
	h.conn = nil
	h.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
	<-h.done
	h.done = make(chan struct{})
	h.control = nil
	h.binary = nil
	h.inventory = nil
}

// waitClosed waits for the host to close the current incarnation —
// protocol-fatal input must kill the channel, never be silently ignored.
func (h *harness) waitClosed(timeout time.Duration) {
	h.t.Helper()
	select {
	case <-h.done:
		h.done = make(chan struct{})
	case <-time.After(timeout):
		h.t.Fatalf("host never closed the malformed incarnation")
	}
}

// readopt re-adopts after control restart: new listener accept pass.
func (h *harness) readopt() {
	go h.acceptLoop()
	h.waitForAdopt(5 * time.Second)
}

func (h *harness) waitForAdopt(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		ok := h.inventory != nil
		h.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("host never re-adopted")
}

func spawnFrame(sessionID, opID string, cols, rows int, argv []string) *hcontrol.Spawn {
	sp := &hcontrol.Spawn{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TSpawn},
		OpID:      opID,
		SessionID: sessionID,
		Cols:      cols, Rows: rows,
		Shell:      "/bin/sh",
		Argv:       argv,
		Env:        map[string]string{},
		InputEpoch: 1,
		Output:     hcontrol.SpawnOutput{Cursor: 0, GrantUpto: 1 << 40, BufferKB: 512},
		Detection:  hcontrol.SpawnDetection{QuiescenceMS: 400, ScanBottomRows: 12},
	}
	return sp
}

var _ = fmt.Sprintf
