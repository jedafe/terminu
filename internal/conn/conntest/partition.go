package conntest

import (
	"io"
	"net"
	"sync"
	"testing"
)

// PartitionProxy is a TCP forwarder that can silently freeze: bytes stop
// flowing in both directions WITHOUT either endpoint seeing a close or
// reset — the exact shape of a silent network partition. Stock TCP
// detects this only at retransmission timeout (minutes), which is why
// application-level timed probes are the detection bound that matters.
type PartitionProxy struct {
	listener net.Listener
	upstream string

	mu     sync.Mutex
	frozen bool
	wake   chan struct{} // closed/reopened broadcast on state change
	conns  []net.Conn
}

// NewPartitionProxy listens on a loopback ephemeral port and forwards to
// upstream (host:port). Start forwarding immediately in the unfrozen state.
func NewPartitionProxy(t *testing.T, upstream string) *PartitionProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &PartitionProxy{listener: ln, upstream: upstream, wake: make(chan struct{})}
	go p.acceptLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *PartitionProxy) Addr() (string, int) {
	a := p.listener.Addr().(*net.TCPAddr)
	return "127.0.0.1", a.Port
}

// Freeze stops all forwarding silently — no close, no reset, no error.
func (p *PartitionProxy) Freeze() {
	p.mu.Lock()
	if !p.frozen {
		p.frozen = true
		close(p.wake)
		p.wake = make(chan struct{})
	}
	p.mu.Unlock()
}

// Thaw resumes forwarding — the partition heals.
func (p *PartitionProxy) Thaw() {
	p.mu.Lock()
	if p.frozen {
		p.frozen = false
		close(p.wake)
		p.wake = make(chan struct{})
	}
	p.mu.Unlock()
}

func (p *PartitionProxy) Close() {
	p.listener.Close()
	p.mu.Lock()
	for _, c := range p.conns {
		c.Close()
	}
	p.mu.Unlock()
}

func (p *PartitionProxy) acceptLoop() {
	for {
		c, err := p.listener.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", p.upstream)
		if err != nil {
			c.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, c, up)
		p.mu.Unlock()
		go p.pump(c, up)
		go p.pump(up, c)
	}
}

// pump copies dst←src except while frozen. The freeze check must gate
// the WRITE, not just the read: a pump blocked in Read when the freeze
// lands would otherwise complete one write into the partition — a
// porous freeze that lets a single probe round-trip straight through,
// which is exactly the leak that invalidates silent-death evidence.
// In-flight bytes are held, never dropped: a real partition delays
// bytes indefinitely, it does not eat them.
func (p *PartitionProxy) pump(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.waitThaw()
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if err == io.EOF {
				// Half-close propagation matters less for these tests than
				// simplicity — close both directions.
				dst.Close()
				src.Close()
			}
			return
		}
	}
}

// waitThaw blocks while frozen — partition silence: no error, no close,
// just nothing.
func (p *PartitionProxy) waitThaw() {
	for {
		p.mu.Lock()
		frozen := p.frozen
		wake := p.wake
		p.mu.Unlock()
		if !frozen {
			return
		}
		<-wake
	}
}
