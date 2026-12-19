// Ref: .teos/sections/15-remote-node-daemon.md — the PTY-host plane.
// The host owns PTYs, byte rings, screen models, input epochs, and exit
// truth for one host-runtime generation. Control-process death is a
// transport boundary, never session death: PTYs and rings stay alive and
// the host retries the same instance rendezvous with the catalogued
// backoff.
package ptyhost

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/nodecfg"
)

// Host is one PTY-host generation instance.
type Host struct {
	cfg        nodecfg.Config
	build      string
	stateDir   string
	generation string
	instance   string
	rendezvous string
	bootID     string
	meta       *metaStore
	log        *slog.Logger

	mu                 sync.Mutex
	sessions           map[string]*hostSession
	retiring           bool
	tombstoneOverflow  bool
	inputFinalOverflow bool
	metadataLoss       bool
	finalOrder         uint64
	evictedThrough     map[string]uint64

	// conn is the current host-control transport — nil while reconnecting.
	// Writes test-and-use it atomically; a dead incarnation fails writes
	// and is replaced only by the serve loop.
	connMu sync.Mutex
	conn   *hcontrol.Conn

	// nudge wakes the relay scheduler — output appended, credit granted,
	// resume state changed, or exit pending.
	nudge chan struct{}

	done    chan struct{} // process shutdown coordination
	exitNow chan struct{} // retiring drain complete — main should exit
}

// Config carries the process-level invocation facts.
type Config struct {
	Generation string
	Instance   string
	Rendezvous string
	StateDir   string
	Build      string
	Log        *slog.Logger
}

// New constructs the host; Run executes it.
func New(cfg nodecfg.Config, hc Config) *Host {
	return &Host{
		cfg:        cfg,
		build:      hc.Build,
		stateDir:   hc.StateDir,
		generation: hc.Generation,
		instance:   hc.Instance,
		rendezvous: hc.Rendezvous,
		meta:       newMetaStore(hc.StateDir, hc.Generation, hc.Instance),
		log:        hc.Log,
		sessions:   map[string]*hostSession{},
		nudge:      make(chan struct{}, 1),
		done:       make(chan struct{}),
		exitNow:    make(chan struct{}),
	}
}

// readBootID loads the kernel boot identity — without it the host cannot
// honestly participate in reboot truth, so it refuses to run.
func readBootID() (string, error) {
	buf, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(buf)), nil
}

// measureExe hashes the running executable and captures its device/inode
// identity — the host-side half of the generation-contradiction check.
func measureExe() (path string, sum string, dev, ino uint64, err error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", 0, 0, err
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", "", 0, 0, err
	}
	h := sha256.Sum256(data)
	st, err := os.Stat(exe)
	if err != nil {
		return "", "", 0, 0, err
	}
	if stat, ok := st.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(stat.Dev), uint64(stat.Ino)
	}
	return exe, hex.EncodeToString(h[:]), dev, ino, nil
}

// prepare validates identity facts and writes the runtime record — before
// any PTY exists, exactly as the contract requires.
func (h *Host) prepare() error {
	boot, err := readBootID()
	if err != nil {
		return fmt.Errorf("boot id unreadable — cannot honestly run: %w", err)
	}
	h.bootID = boot
	exe, sum, dev, ino, err := measureExe()
	if err != nil {
		return fmt.Errorf("executable measurement failed: %w", err)
	}
	ri := &runtimeIdentity{
		Generation:  h.generation,
		Instance:    h.instance,
		PID:         os.Getpid(),
		StartTimeMS: time.Now().UnixMilli(),
		BootID:      boot,
		Build:       h.build,
		ExePath:     exe,
		ExeSHA256:   sum,
		ExeDevice:   dev,
		ExeInode:    ino,
		ProtoMin:    hcontrol.ProtoMin,
		ProtoMax:    hcontrol.ProtoMax,
		Rendezvous:  h.rendezvous,
	}
	if err := h.meta.writeRuntime(ri); err != nil {
		return fmt.Errorf("runtime identity persistence failed — refusing untracked ownership: %w", err)
	}
	return nil
}

// ExitedForTest reports whether the host lifecycle has ended — the
// retiring drain completing closes exitNow, which is exactly process
// exit for a real deployment. Test harnesses use it to prove drain
// completion; production never observes itself this way.
func (h *Host) ExitedForTest() bool {
	select {
	case <-h.exitNow:
		return true
	default:
		return false
	}
}

// writeRetiredMarker persists the clean-retirement fact — the evidence
// that lets a later control distinguish drained-and-exited from crashed.
// Failure is logged, never fatal: tombstones remain the load-bearing
// exit truth and the worst case is conservative misclassification.
func (h *Host) writeRetiredMarker() {
	buf := []byte(fmt.Sprintf(`{"retired":true,"time_ms":%d}`, time.Now().UnixMilli()))
	if err := atomicWrite(h.meta.dir, "retired.json", buf); err != nil {
		h.log.Warn("retirement marker write failed — classification degrades conservatively", "err", err)
	}
}

// StopForTest force-drains the host — every session terminated with
// real process-group semantics, then the lifecycle exits. Production
// never calls this: host survival across control death is the entire
// design point. Test harnesses use it so in-process hosts do not leak
// zombie PTYs and goroutines across a shared test binary.
func (h *Host) StopForTest() {
	h.mu.Lock()
	ids := make([]string, 0, len(h.sessions))
	for id := range h.sessions {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.handleTerminate(&hcontrol.Terminate{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TTerminate},
			OpID:      "test-stop",
			SessionID: id,
		})
	}
	// wait for exits to settle, then end the lifecycle
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.sessions)
		h.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-h.exitNow:
	default:
		close(h.exitNow)
	}
}

// Run executes the host lifecycle: prepare, relay scheduler, rendezvous
// connect loop. It returns when the retiring drain completes.
func (h *Host) Run() error {
	if err := h.prepare(); err != nil {
		return err
	}
	go h.relayLoop()
	go h.connectLoop()
	<-h.exitNow
	return nil
}

// connectLoop retries the same instance rendezvous with the catalogued
// backoff — never a fresh rendezvous, never exit on control death.
func (h *Host) connectLoop() {
	initial := time.Duration(h.cfg.ReconnectInitialMS) * time.Millisecond
	maxB := time.Duration(h.cfg.ReconnectMaxS) * time.Second
	backoff := initial
	for {
		select {
		case <-h.exitNow:
			return
		default:
		}
		err := h.serveOne()
		if err != nil {
			h.log.Debug("host-control connection ended", "err", err)
		}
		// control death is a transport boundary: finalize input epochs,
		// pause relays, keep every PTY alive
		h.onDisconnect()
		select {
		case <-h.exitNow:
			return
		case <-time.After(jitter(backoff)):
		}
		backoff *= 2
		if backoff > maxB {
			backoff = maxB
		}
	}
}

// jitter applies ±20% to the backoff — never a fixed thundering retry.
func jitter(d time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(400))
	if err != nil {
		return d
	}
	factor := 0.8 + float64(n.Int64())/1000.0
	return time.Duration(float64(d) * factor)
}

// validateHostReadyProtocol enforces maximum-overlap selection without
// confusing the host's own newest additive version with the pair's
// negotiated version. A v2 host speaking to a v1 control must accept
// protocol 1: that is the overlap's maximum, not a downgrade. A selection
// below the computed overlap remains protocol drift and is fatal.
func validateHostReadyProtocol(ready *hcontrol.HostReady) error {
	overlap := min(ready.ControlProtoMax, hcontrol.ProtoMax)
	floor := max(ready.ControlProtoMin, hcontrol.ProtoMin)
	if overlap < floor {
		return fmt.Errorf("no host protocol overlap with control")
	}
	if ready.Protocol != overlap {
		return fmt.Errorf("selected protocol %d is not maximum overlap %d — downgrade or drift", ready.Protocol, overlap)
	}
	return nil
}

// serveOne runs one connection incarnation: dial, credential check,
// handshake, inventory, dispatch. Any failure ends the incarnation.
func (h *Host) serveOne() error {
	addr := &net.UnixAddr{Name: h.rendezvous, Net: "unix"}
	raw, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return err
	}
	defer raw.Close()
	if err := checkPeerCred(raw); err != nil {
		return err
	}
	conn := hcontrol.NewConn(raw, h.cfg.MaxFrameBytes())
	deadline := time.Now().Add(time.Duration(h.cfg.HandshakeTimeoutS) * time.Second)
	raw.SetDeadline(deadline)

	// host_hello first — exact generation/instance/boot facts
	hello := &hcontrol.HostHello{
		Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.THostHello},
		Generation: h.generation,
		Instance:   h.instance,
		BootID:     h.bootID,
		Build:      h.build,
		ProtoMin:   hcontrol.ProtoMin,
		ProtoMax:   hcontrol.ProtoMax,
	}
	if err := writeControl(conn, hello); err != nil {
		return err
	}
	class, payload, err := conn.ReadFrame()
	if err != nil {
		return err
	}
	if class != hcontrol.ClassControl {
		return errors.New("host_ready expected, got binary frame")
	}
	frame, err := hcontrol.DecodeControl(payload)
	if err != nil {
		return err
	}
	ready, ok := frame.(*hcontrol.HostReady)
	if !ok {
		return errors.New("host_ready expected first")
	}
	if err := validateHostReadyProtocol(ready); err != nil {
		return err
	}
	raw.SetDeadline(time.Time{})

	// exactly one logical inventory before any other runtime truth: the
	// connection is published to relay/exit/input paths only after the
	// final inventory part is on the wire, so no output, exit, or ack can
	// ever race ahead of it on a new channel
	if err := h.sendInventory(conn); err != nil {
		return err
	}
	h.connMu.Lock()
	h.conn = conn
	h.connMu.Unlock()
	h.log.Info("host adopted", "generation", h.generation, "instance", h.instance)
	h.wake()
	return h.dispatch(conn)
}

// checkPeerCred rejects any peer that is not the node user — including
// root. The rendezvous is a local control plane, not a network listener.
func checkPeerCred(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var credErr error
	err = raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if uint32(os.Getuid()) != cred.Uid {
		return fmt.Errorf("peer uid %d rejected — not the node user", cred.Uid)
	}
	return nil
}

func writeControl(conn *hcontrol.Conn, frame any) error {
	buf, err := hcontrol.EncodeControl(frame)
	if err != nil {
		return err
	}
	return conn.WriteFrame(hcontrol.ClassControl, buf)
}

func (h *Host) clearConn(conn *hcontrol.Conn) {
	h.connMu.Lock()
	if h.conn == conn {
		h.conn = nil
	}
	h.connMu.Unlock()
}

// currentConn returns the live incarnation or nil.
func (h *Host) currentConn() *hcontrol.Conn {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	return h.conn
}

// send writes one control frame on the current incarnation — best-effort:
// a dead connection drops the write and the next reconciliation rebuilds
// truth, but while connected ordering is exact.
func (h *Host) send(frame any) error {
	conn := h.currentConn()
	if conn == nil {
		return errors.New("no control connection")
	}
	return writeControl(conn, frame)
}

func (h *Host) sendBinary(hdr *hcontrol.BinaryHeader, payload []byte) error {
	conn := h.currentConn()
	if conn == nil {
		return errors.New("no control connection")
	}
	buf, err := hcontrol.EncodeBinary(hdr, payload)
	if err != nil {
		return err
	}
	return conn.WriteFrame(hcontrol.ClassBinary, buf)
}
