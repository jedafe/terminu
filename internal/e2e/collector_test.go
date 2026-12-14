//go:build linux

package e2e

import (
	"context"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

// collector is a continuous-read output accumulator — websocket read
// errors are terminal for a connection, so retry-oriented tests must
// never use per-read timeouts; one reader runs for the attach lifetime.
type collector struct {
	mu  sync.Mutex
	buf []byte
	ctl []map[string]any
	err error
}

func startCollector(ws *websocket.Conn) *collector {
	c := &collector{}
	go func() {
		for {
			mt, data, err := ws.Read(context.Background())
			if err != nil {
				c.mu.Lock()
				c.err = err
				c.mu.Unlock()
				return
			}
			c.mu.Lock()
			if mt == websocket.MessageBinary && len(data) > 8 {
				c.buf = append(c.buf, data[8:]...)
			}
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *collector) contains(needle string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Contains(string(c.buf), needle)
}
