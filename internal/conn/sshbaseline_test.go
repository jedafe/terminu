//go:build sshbaseline

package conn

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/proc"
)

// Ref: .teos/adr/ADR-013-remote-node-daemon.md — Phase 07 SSH baseline.
// This measurement harness is excluded from normal test runs because it
// exists to produce latency evidence, not pass/fail product behavior:
//
//	go test -tags sshbaseline ./internal/conn -run '^TestSSHBaselineMeasurement$' -v
//
// The proxy delays every packet in each direction without collapsing the
// stream into sleep-per-read serialization. Numbers are therefore useful for
// round-trip scaling, not for real OpenSSH CPU or WAN-variance claims.

type latencyLink struct {
	ln      net.Listener
	backend string
	delay   time.Duration
	done    chan struct{}
}

type delayedPacket struct {
	data    []byte
	release time.Time
}

func startLatencyLink(t *testing.T, backend string, delay time.Duration) *latencyLink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &latencyLink{ln: ln, backend: backend, delay: delay, done: make(chan struct{})}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.pipe(c)
		}
	}()
	t.Cleanup(func() { close(l.done); _ = ln.Close() })
	return l
}

func (l *latencyLink) pipe(client net.Conn) {
	up, err := net.DialTimeout("tcp", l.backend, 2*time.Second)
	if err != nil {
		_ = client.Close()
		return
	}
	go pumpDelayed(up, client, l.delay, l.done)
	go pumpDelayed(client, up, l.delay, l.done)
}

func pumpDelayed(dst net.Conn, src net.Conn, delay time.Duration, done <-chan struct{}) {
	packets := make(chan delayedPacket, 128)
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		for pkt := range packets {
			if wait := time.Until(pkt.release); wait > 0 {
				tm := time.NewTimer(wait)
				select {
				case <-tm.C:
				case <-done:
					tm.Stop()
					return
				}
			}
			for len(pkt.data) > 0 {
				n, err := dst.Write(pkt.data)
				if err != nil {
					return
				}
				pkt.data = pkt.data[n:]
			}
		}
	}()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			data := append([]byte(nil), buf[:n]...)
			select {
			case packets <- delayedPacket{data: data, release: time.Now().Add(delay)}:
			case <-done:
				close(packets)
				<-writeDone
				return
			}
		}
		if err != nil {
			break
		}
	}
	close(packets)
	<-writeDone
	if tcp, ok := dst.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
}

func (l *latencyLink) addr() (string, int) {
	host, portText, _ := net.SplitHostPort(l.ln.Addr().String())
	port, _ := strconv.Atoi(portText)
	return host, port
}

func medianMS(vals []float64) float64 {
	sort.Float64s(vals)
	return vals[len(vals)/2]
}

func TestSSHBaselineMeasurement(t *testing.T) {
	for _, oneWayMS := range []int{0, 10, 50} {
		mgr, store, srv, _ := newHarness(t)
		mgr.cfg.Keepalive = 30 * time.Second // production default
		srv.SetPassword("pw")
		backendHost, backendPort := srv.Addr()
		link := startLatencyLink(t, net.JoinHostPort(backendHost, fmt.Sprint(backendPort)), time.Duration(oneWayMS)*time.Millisecond)
		p := passwordProfile(t, store, srv, "pw")
		p.Host, p.Port = link.addr()
		if err := mgr.trust.Trust(NormalizeHostPort(p.Host, p.Port), srv.HostKey(), false); err != nil {
			t.Fatal(err)
		}

		cold := []float64{}
		for i := 0; i < 5; i++ {
			start := time.Now()
			if _, err := mgr.Connect(context.Background(), p); err != nil {
				t.Fatalf("cold connect: %v", err)
			}
			cold = append(cold, float64(time.Since(start).Microseconds())/1000)
			mgr.Drop(p.ID)
		}
		c, err := mgr.Connect(context.Background(), p)
		if err != nil {
			t.Fatalf("warm connect: %v", err)
		}
		openPTY := []float64{}
		for i := 0; i < 5; i++ {
			start := time.Now()
			ch, err := c.OpenShell("", "/bin/sh", 80, 24)
			if err != nil {
				t.Fatalf("open shell: %v", err)
			}
			openPTY = append(openPTY, float64(time.Since(start).Microseconds())/1000)
			_ = ch.Close()
		}
		scrape := []float64{}
		for i := 0; i < 5; i++ {
			start := time.Now()
			if _, err := c.ExecCapture(context.Background(), proc.PSArgv, 1<<20); err != nil {
				t.Fatalf("ps capture: %v", err)
			}
			scrape = append(scrape, float64(time.Since(start).Microseconds())/1000)
		}
		t.Logf("BASELINE one_way_ms=%d cold_connect_median_ms=%.3f open_pty_median_ms=%.3f ps_capture_median_ms=%.3f cold_samples=%v open_samples=%v ps_samples=%v", oneWayMS, medianMS(cold), medianMS(openPTY), medianMS(scrape), cold, openPTY, scrape)
	}
}
