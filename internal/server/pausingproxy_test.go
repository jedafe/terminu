// Ref: .teos/sections/08-infrastructure-view.md — endpoint mutation races.
// Test TCP proxy that accepts immediately but withholds all bytes until
// released: enough control to park an SSH handshake mid-flight without
// mocking the SSH client, server, or transport manager.
package server

import (
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type pausingTCPProxy struct {
	ln       net.Listener
	backend  string
	release  chan struct{}
	accepted chan struct{}
	once     sync.Once
}

func startPausingTCPProxy(t *testing.T, backend string) *pausingTCPProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &pausingTCPProxy{
		ln: ln, backend: backend,
		release: make(chan struct{}), accepted: make(chan struct{}, 8),
	}
	go p.acceptLoop()
	t.Cleanup(func() {
		p.open()
		_ = ln.Close()
	})
	return p
}

func (p *pausingTCPProxy) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.accepted <- struct{}{}
		go p.pipeAfterRelease(c)
	}
}

func (p *pausingTCPProxy) pipeAfterRelease(c net.Conn) {
	<-p.release
	up, err := net.DialTimeout("tcp", p.backend, 2*time.Second)
	if err != nil {
		_ = c.Close()
		return
	}
	go func() {
		_, _ = io.Copy(up, c)
		_ = up.Close()
	}()
	_, _ = io.Copy(c, up)
	_ = c.Close()
	_ = up.Close()
}

func (p *pausingTCPProxy) open() { p.once.Do(func() { close(p.release) }) }

func (p *pausingTCPProxy) addr() (string, int) {
	host, portText, _ := net.SplitHostPort(p.ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portText, "%d", &port)
	return host, port
}

func awaitTCPProxyAccept(t *testing.T, p *pausingTCPProxy, what string) {
	t.Helper()
	select {
	case <-p.accepted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s proxy connection", what)
	}
}
