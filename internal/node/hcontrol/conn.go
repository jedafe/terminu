// Ref: .teos/sections/15-remote-node-daemon.md (PTY-host IPC contract),
// .teos/conventions/websocket-message-catalog.md (Host-control IPC registry)
// Length-framed control/binary frame transport over the abstract Unix
// rendezvous socket: u32be frame_len || u8 frame_class || frame bytes.
// frame_len includes the class byte and frame bytes, is at least one, and
// never exceeds the catalogued maximum frame size. Unknown frame classes
// are host-protocol errors, not skippable extension data.
package hcontrol

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
)

const (
	// ClassControl is a compact JSON control object.
	ClassControl = 1
	// ClassBinary is the u16be header_len || JSON header || payload shape.
	ClassBinary = 2
)

// Conn is one framed host-control transport. Not safe for concurrent
// writers — the owning plane serializes writes (single writer flush or
// external locking), which the ordered-truth contract requires anyway.
type Conn struct {
	c        net.Conn
	maxFrame int
	rbuf     []byte
	wmu      sync.Mutex // serializes header+payload as one frame on the wire
}

// NewConn wraps an established stream. maxFrame is the byte cap on one
// whole frame (length prefix excluded), enforced both ways.
func NewConn(c net.Conn, maxFrame int) *Conn {
	return &Conn{c: c, maxFrame: maxFrame, rbuf: make([]byte, 5)}
}

// Close ends the transport.
func (c *Conn) Close() error { return c.c.Close() }

// Raw exposes the underlying net.Conn for deadline/credential operations.
func (c *Conn) Raw() net.Conn { return c.c }

// WriteFramePair atomically writes two frames back-to-back under one
// hold of the write serializer — no third-party frame can interleave.
// The gate-event/detection-snapshot contract requires this pairing.
func (c *Conn) WriteFramePair(class1 int, payload1 []byte, class2 int, payload2 []byte) error {
	for _, p := range [][2]int{{class1, len(payload1)}, {class2, len(payload2)}} {
		if p[0] != ClassControl && p[0] != ClassBinary {
			return fmt.Errorf("hcontrol: unknown frame class %d on write", p[0])
		}
	}
	if len(payload1)+1 > c.maxFrame || len(payload2)+1 > c.maxFrame {
		return fmt.Errorf("hcontrol: frame exceeds cap on paired write")
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	for i, frame := range []struct {
		class   int
		payload []byte
	}{{class1, payload1}, {class2, payload2}} {
		_ = i
		n := len(frame.payload) + 1
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[:4], uint32(n))
		hdr[4] = byte(frame.class)
		if _, err := c.c.Write(hdr[:]); err != nil {
			return err
		}
		if len(frame.payload) > 0 {
			if _, err := c.c.Write(frame.payload); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteFrame sends one frame of the given class. Payload length must fit
// the frame cap minus the class byte.
func (c *Conn) WriteFrame(class int, payload []byte) error {
	if class != ClassControl && class != ClassBinary {
		return fmt.Errorf("hcontrol: unknown frame class %d on write", class)
	}
	n := len(payload) + 1
	if n > c.maxFrame {
		return fmt.Errorf("hcontrol: frame %d bytes exceeds cap %d", n, c.maxFrame)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(n))
	hdr[4] = byte(class)
	if _, err := c.c.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := c.c.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadFrame reads one frame, returning its class and payload. Unknown
// classes and cap violations are hard errors — the caller treats them as
// host-protocol corruption.
func (c *Conn) ReadFrame() (class int, payload []byte, err error) {
	if _, err = io.ReadFull(c.c, c.rbuf); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(c.rbuf[:4])
	class = int(c.rbuf[4])
	if n < 1 {
		return 0, nil, fmt.Errorf("hcontrol: frame_len %d below minimum 1", n)
	}
	if int(n) > c.maxFrame {
		return 0, nil, fmt.Errorf("hcontrol: frame_len %d exceeds cap %d", n, c.maxFrame)
	}
	if class != ClassControl && class != ClassBinary {
		return 0, nil, fmt.Errorf("hcontrol: unknown frame class %d", class)
	}
	payload = make([]byte, int(n)-1)
	if _, err = io.ReadFull(c.c, payload); err != nil {
		return 0, nil, err
	}
	return class, payload, nil
}
