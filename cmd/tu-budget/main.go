// Ref: .teos/sections/12-deployment-operations.md — release budget gate.
// End-to-end client for CI smoke runs: login → spawn → live input echo →
// scrollback generation → websocket reconnect/resync. It exercises the
// production HTTP/WS contracts instead of mocking the budget away.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type options struct {
	baseURL          string
	user             string
	pass             string
	shell            string
	samples          int
	maxInputMS       float64
	maxResyncMS      float64
	minReplayBytes   int64
	generatedLines   int
	operationTimeout time.Duration
	netemOneWayMS    float64
	expectShellUser  string
}

type result struct {
	InputMedianMS  float64   `json:"input_median_ms"`
	InputSamplesMS []float64 `json:"input_samples_ms"`
	ResyncMS       float64   `json:"resync_ms"`
	ReplayBytes    int64     `json:"replay_bytes"`
	SessionID      string    `json:"session_id"`
	NetemOneWayMS  float64   `json:"netem_one_way_ms"`
	ShellUserOK    bool      `json:"shell_user_verified"`
	RecoveredDrop  bool      `json:"scrollback_recovered_after_drop"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "budget gate: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var o options
	flag.StringVar(&o.baseURL, "url", "", "base HTTP URL of the running server")
	flag.StringVar(&o.user, "user", "", "admin username")
	flag.StringVar(&o.pass, "pass", "", "admin password")
	flag.StringVar(&o.shell, "shell", "/bin/sh", "shell to spawn")
	flag.IntVar(&o.samples, "samples", 5, "input latency samples; the median is asserted")
	flag.Float64Var(&o.maxInputMS, "max-input-ms", 50, "maximum median keystroke-to-echo latency")
	flag.Float64Var(&o.maxResyncMS, "max-resync-ms", 3000, "maximum reconnect/resync latency")
	flag.Int64Var(&o.minReplayBytes, "min-replay-bytes", 16384, "minimum scrollback bytes the resync must replay")
	flag.IntVar(&o.generatedLines, "lines", 384, "scrollback lines to generate before resync")
	flag.DurationVar(&o.operationTimeout, "operation-timeout", 3*time.Second, "per-operation timeout")
	flag.Float64Var(&o.netemOneWayMS, "netem-one-way-ms", 10, "simulated one-way websocket network latency in ms (0 disables)")
	flag.StringVar(&o.expectShellUser, "expect-shell-user", "", "when set, prove the spawned shell runs as this user")
	flag.Parse()
	if o.baseURL == "" || o.user == "" || o.pass == "" {
		return errors.New("-url, -user, and -pass are required")
	}
	if o.samples <= 0 {
		return errors.New("-samples must be positive")
	}
	if o.generatedLines <= 0 {
		return errors.New("-lines must be positive")
	}
	if o.netemOneWayMS < 0 {
		return errors.New("-netem-one-way-ms must be non-negative")
	}

	ctx := context.Background()
	hc := &httpClient{base: strings.TrimRight(o.baseURL, "/"), hc: &http.Client{Timeout: 10 * time.Second}}
	if o.netemOneWayMS > 0 {
		proxied, closeProxy, err := startLatencyProxy(o.baseURL, time.Duration(o.netemOneWayMS*float64(time.Millisecond)))
		if err != nil {
			return fmt.Errorf("latency proxy: %w", err)
		}
		defer closeProxy()
		hc.wsBase = proxied
	}
	if err := hc.login(ctx, o.user, o.pass); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	sessionID, err := hc.spawn(ctx, o.shell)
	if err != nil {
		return fmt.Errorf("spawn: %w", err)
	}
	defer func() { _ = hc.kill(context.Background(), sessionID) }()

	c1, err := hc.dialSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("session websocket: %w", err)
	}
	r1 := &sessionReader{c: c1}
	if _, _, err := r1.attach(0, o.operationTimeout); err != nil {
		_ = c1.Close(websocket.StatusInternalError, "attach failed")
		return fmt.Errorf("initial attach: %w", err)
	}

	// Let the login shell finish its startup rc path. The PTY line discipline
	// would echo earlier input too, but measuring a settled shell keeps the
	// gate focused on the server/data plane rather than process startup.
	select {
	case <-time.After(150 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}

	samples := make([]float64, 0, o.samples)
	for i := 0; i < o.samples; i++ {
		token := fmt.Sprintf("TUQ%dX%d", time.Now().UnixNano()%100000000, i)
		start := time.Now()
		if err := writeBinary(c1, []byte(token), o.operationTimeout); err != nil {
			_ = c1.Close(websocket.StatusInternalError, "write failed")
			return fmt.Errorf("input sample %d write: %w", i, err)
		}
		if err := r1.waitOutput(token, o.operationTimeout); err != nil {
			_ = c1.Close(websocket.StatusInternalError, "echo missing")
			return fmt.Errorf("input sample %d echo: %w", i, err)
		}
		samples = append(samples, elapsedMS(start))
	}
	inputMedian := median(samples)

	// Clear the unsubmitted echo-measurement line before typing the generator.
	if err := writeBinary(c1, []byte{0x15}, o.operationTimeout); err != nil { // ctrl-u
		_ = c1.Close(websocket.StatusInternalError, "clear failed")
		return fmt.Errorf("clear input line: %w", err)
	}

	shellUserOK := false
	if o.expectShellUser != "" {
		userMarker := "TERMINU_USER:" + o.expectShellUser
		// The typed echo contains TERMINU_USER:${u}, never the expanded
		// expected user, so waiting for userMarker proves shell execution.
		probe := "u=$(id -un); echo TERMINU_USER:${u}\r"
		if err := writeBinary(c1, []byte(probe), o.operationTimeout); err != nil {
			_ = c1.Close(websocket.StatusInternalError, "user probe write failed")
			return fmt.Errorf("write shell-user probe: %w", err)
		}
		if err := r1.waitOutput(userMarker, o.operationTimeout); err != nil {
			_ = c1.Close(websocket.StatusInternalError, "user probe missing")
			return fmt.Errorf("shell user probe: expected %q: %w", userMarker, err)
		}
		shellUserOK = true
	}

	seed := fmt.Sprintf("%d", time.Now().UnixNano())
	marker := "TERMINU_BUDGET_READY_" + seed
	// The echoed command must not contain the contiguous marker, or the wait
	// would finish before the shell generated output. Splitting it across a
	// shell variable keeps typed echo and generated output distinct.
	cmd := fmt.Sprintf("i=0; while [ \"$i\" -lt %d ]; do printf 'terminu-budget-line-%%03d-abcdefghijklmnopqrstuvwxyz0123456789\\n' \"$i\"; i=$((i+1)); done; m=TERMINU_BUDGET_REA; echo ${m}DY_%s\r", o.generatedLines, seed)
	if err := writeBinary(c1, []byte(cmd), o.operationTimeout); err != nil {
		_ = c1.Close(websocket.StatusInternalError, "generator write failed")
		return fmt.Errorf("write scrollback generator: %w", err)
	}
	// A fast generator can legitimately overflow the first attachment's
	// bounded live queue before a delayed network path drains it. That is
	// the contract the drop+resync path exists for: the PTY and ring keep
	// going, so accept a dropped first socket when the reconnect can prove
	// the marker. Anything else remains a hard failure.
	generationErr := r1.waitOutput(marker, 10*time.Second)
	_ = c1.Close(websocket.StatusNormalClosure, "resync test")

	c2, err := hc.dialSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("resync websocket: %w", err)
	}
	defer c2.CloseNow()
	r2 := &sessionReader{c: c2}
	start := time.Now()
	replayBytes, _, err := r2.attach(0, 10*time.Second)
	if err != nil {
		return fmt.Errorf("resync attach: %w", err)
	}
	resyncMS := elapsedMS(start)
	recoveredDrop := false
	if generationErr != nil {
		if !bytes.Contains(r2.output, []byte(marker)) {
			if err := r2.waitOutput(marker, 10*time.Second); err != nil {
				return fmt.Errorf("generate scrollback: first attachment: %v; post-resync proof: %w", generationErr, err)
			}
		}
		recoveredDrop = true
	}

	res := result{
		InputMedianMS: inputMedian, InputSamplesMS: samples,
		ResyncMS: resyncMS, ReplayBytes: replayBytes, SessionID: sessionID,
		NetemOneWayMS: o.netemOneWayMS, ShellUserOK: shellUserOK, RecoveredDrop: recoveredDrop,
	}
	out, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))

	if inputMedian > o.maxInputMS {
		return fmt.Errorf("input latency budget exceeded: median %.2f ms > %.2f ms", inputMedian, o.maxInputMS)
	}
	if resyncMS > o.maxResyncMS {
		return fmt.Errorf("resync budget exceeded: %.2f ms > %.2f ms", resyncMS, o.maxResyncMS)
	}
	if replayBytes < o.minReplayBytes {
		return fmt.Errorf("resync proof too small: %d replayed bytes < %d", replayBytes, o.minReplayBytes)
	}
	return nil
}

func elapsedMS(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	cp := append([]float64(nil), v...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

func writeBinary(c *websocket.Conn, data []byte, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.Write(ctx, websocket.MessageBinary, data)
}

type httpClient struct {
	base   string
	wsBase string // optional latency-simulated websocket endpoint
	hc     *http.Client
	cookie string
}

func (c *httpClient) login(ctx context.Context, user, pass string) error {
	payload, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	body := bytes.NewReader(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/auth/login", body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s: %s", res.Status, readErr(res.Body))
	}
	for _, ck := range res.Cookies() {
		if ck.Name == "terminu_session" {
			c.cookie = ck.Name + "=" + ck.Value
			return nil
		}
	}
	return errors.New("login response missing terminu_session cookie")
}

func (c *httpClient) spawn(ctx context.Context, shell string) (string, error) {
	payload, _ := json.Marshal(map[string]any{"target": "local", "shell": shell, "cols": 80, "rows": 24})
	body := bytes.NewReader(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/sessions", body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	res, err := c.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("status %s: %s", res.Status, readErr(res.Body))
	}
	var env struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&env); err != nil {
		return "", err
	}
	if env.Data.ID == "" {
		return "", errors.New("spawn response missing session id")
	}
	return env.Data.ID, nil
}

func (c *httpClient) kill(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.base+"/api/sessions/"+id, nil)
	if err != nil {
		return err
	}
	c.authorize(req)
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("kill status %s", res.Status)
	}
	return nil
}

func (c *httpClient) authorize(req *http.Request) {
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}
}

func (c *httpClient) dialSession(ctx context.Context, id string) (*websocket.Conn, error) {
	base := c.base
	if c.wsBase != "" {
		base = c.wsBase
	}
	u := base + "/ws/session/" + id
	if strings.HasPrefix(u, "http://") {
		u = "ws://" + strings.TrimPrefix(u, "http://")
	} else if strings.HasPrefix(u, "https://") {
		u = "wss://" + strings.TrimPrefix(u, "https://")
	} else {
		return nil, fmt.Errorf("unsupported base URL scheme in %q", c.base)
	}
	h := http.Header{}
	if c.cookie != "" {
		h.Set("Cookie", c.cookie)
	}
	conn, res, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		if res != nil && res.Body != nil {
			defer res.Body.Close()
			return nil, fmt.Errorf("%w: %s", err, readErr(res.Body))
		}
		return nil, err
	}
	return conn, nil
}

// latencyProxy is a small TCP netem used only by the budget client. It
// models an asymmetric-network building block — one-way delay — without
// serializing throughput: chunks are timestamped and released after the
// delay, so streamed scrollback can pipeline just like packets on a LAN.
type latencyProxy struct {
	ln     net.Listener
	target string
	delay  time.Duration
	done   chan struct{}
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
}

func startLatencyProxy(baseURL string, delay time.Duration) (string, func(), error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", nil, err
	}
	if u.Scheme != "http" {
		return "", nil, fmt.Errorf("latency simulation supports plain http targets, got %q", u.Scheme)
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "80")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	p := &latencyProxy{
		ln: ln, target: host, delay: delay,
		done: make(chan struct{}), conns: map[net.Conn]struct{}{},
	}
	go p.accept()
	closeProxy := func() {
		close(p.done)
		_ = ln.Close()
		p.mu.Lock()
		for c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
	}
	return "http://" + ln.Addr().String(), closeProxy, nil
}

func (p *latencyProxy) accept() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(client)
	}
}

func (p *latencyProxy) track(c net.Conn) func() {
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.conns, c)
		p.mu.Unlock()
	}
}

func (p *latencyProxy) handle(client net.Conn) {
	upstream, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		_ = client.Close()
		return
	}
	untrackClient := p.track(client)
	untrackUpstream := p.track(upstream)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pumpDelayed(upstream, client, p.delay, p.done)
	}()
	go func() {
		defer wg.Done()
		pumpDelayed(client, upstream, p.delay, p.done)
	}()
	go func() {
		wg.Wait()
		_ = client.Close()
		_ = upstream.Close()
		untrackClient()
		untrackUpstream()
	}()
}

type delayedPacket struct {
	data    []byte
	release time.Time
}

// pumpDelayed copies src → dst through a release-ordered delay queue.
// Reading continues while prior packets wait, which is the important
// difference from sleep-per-read: latency is simulated without turning a
// 20 ms RTT into 20 ms of additional cost for every scrollback chunk.
func pumpDelayed(dst net.Conn, src net.Conn, delay time.Duration, done <-chan struct{}) {
	packets := make(chan delayedPacket, 128)
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		for pkt := range packets {
			if wait := time.Until(pkt.release); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-done:
					t.Stop()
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

func readErr(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 4096))
	return strings.TrimSpace(string(b))
}

type sessionReader struct {
	c      *websocket.Conn
	output []byte
	next   uint64
}

// attach writes the catalog's required first frame and consumes replay
// frames through hello. Binary payload bytes are appended to output so later
// waits observe one continuous PTY byte stream even when the server splits
// frames at arbitrary boundaries.
func (r *sessionReader) attach(lastSeq uint64, timeout time.Duration) (int64, uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	frame := fmt.Sprintf(`{"type":"attach","last_seq":%d}`, lastSeq)
	if err := r.c.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		return 0, 0, err
	}
	var replayBytes int64
	for {
		mt, data, err := r.c.Read(ctx)
		if err != nil {
			return replayBytes, 0, err
		}
		if mt == websocket.MessageBinary {
			if len(data) < 8 {
				return replayBytes, 0, fmt.Errorf("short binary data frame: %d bytes", len(data))
			}
			seq := binary.BigEndian.Uint64(data[:8])
			payload := data[8:]
			r.output = append(r.output, payload...)
			replayBytes += int64(len(payload))
			if seq >= r.next {
				r.next = seq + 1
			}
			continue
		}
		var ctl struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
			NextSeq uint64 `json:"next_seq"`
		}
		if err := json.Unmarshal(data, &ctl); err != nil {
			return replayBytes, 0, fmt.Errorf("control frame JSON: %w", err)
		}
		switch ctl.Type {
		case "hello":
			if ctl.NextSeq != 0 {
				r.next = ctl.NextSeq
			}
			return replayBytes, ctl.NextSeq, nil
		case "error":
			return replayBytes, 0, fmt.Errorf("server error frame %s: %s", ctl.Code, ctl.Message)
		}
	}
}

func (r *sessionReader) waitOutput(needle string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for !bytes.Contains(r.output, []byte(needle)) {
		mt, data, err := r.c.Read(ctx)
		if err != nil {
			return err
		}
		if mt != websocket.MessageBinary || len(data) < 8 {
			continue
		}
		r.output = append(r.output, data[8:]...)
	}
	return nil
}
