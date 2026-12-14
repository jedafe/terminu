// Ref: .teos/conventions/env-vars-catalog.md, .teos/sections/15-remote-node-daemon.md
// Typed loading of the node-side TU_NODE_* knobs. Numeric vars are positive
// integers — zero/negative/malformed values fail config load honestly
// rather than clamping silently (7.03 catalog rule). Path/URL vars are the
// catalogued exceptions.
package nodecfg

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config is the node-side configuration surface. Fields are the exact
// catalogued defaults; env overrides must parse as positive integers.
type Config struct {
	StateDir            string // TU_NODE_STATE_DIR
	EnrollTimeoutS      int    // TU_NODE_ENROLL_TIMEOUT_S
	HandshakeTimeoutS   int    // TU_NODE_HANDSHAKE_TIMEOUT_S
	ReconnectInitialMS  int    // TU_NODE_RECONNECT_INITIAL_MS
	ReconnectMaxS       int    // TU_NODE_RECONNECT_MAX_S
	ControlKeepaliveS   int    // TU_NODE_CONTROL_KEEPALIVE_S
	ControlMaxFrameKB   int    // TU_NODE_CONTROL_MAX_FRAME_KB
	InventoryMaxKB      int    // TU_NODE_INVENTORY_MAX_KB
	StreamChunkKB       int    // TU_NODE_STREAM_CHUNK_KB
	SessionBufferKB     int    // TU_NODE_SESSION_BUFFER_KB
	ScreenScrollbackRow int    // TU_NODE_SCREEN_SCROLLBACK_ROWS
	SnapshotMaxKB       int    // TU_NODE_SNAPSHOT_MAX_KB
	InputFinalMax       int    // TU_NODE_INPUT_FINAL_MAX
	ProbeTimeoutS       int    // TU_NODE_PROBE_TIMEOUT_S
	ProbeOutputMaxKB    int    // TU_NODE_PROBE_OUTPUT_MAX_KB
	JournalMaxKB        int    // TU_NODE_JOURNAL_MAX_KB
	JournalMaxFiles     int    // TU_NODE_JOURNAL_MAX_FILES
	ExitTombstoneMax    int    // TU_NODE_EXIT_TOMBSTONE_MAX
	ExitTombstoneTTLH   int    // TU_NODE_EXIT_TOMBSTONE_TTL_H
}

// Defaults returns the catalogued default configuration.
func Defaults() Config {
	return Config{
		StateDir:            defaultStateDir(),
		EnrollTimeoutS:      15,
		HandshakeTimeoutS:   10,
		ReconnectInitialMS:  1000,
		ReconnectMaxS:       30,
		ControlKeepaliveS:   10,
		ControlMaxFrameKB:   256,
		InventoryMaxKB:      256,
		StreamChunkKB:       16,
		SessionBufferKB:     512,
		ScreenScrollbackRow: 1000,
		SnapshotMaxKB:       2048,
		InputFinalMax:       256,
		ProbeTimeoutS:       5,
		ProbeOutputMaxKB:    64,
		JournalMaxKB:        1024,
		JournalMaxFiles:     4,
		ExitTombstoneMax:    100,
		ExitTombstoneTTLH:   24,
	}
}

// defaultStateDir is the catalogued resolution: $XDG_STATE_HOME/terminu-node,
// else ~/.local/state/terminu-node.
func defaultStateDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "terminu-node")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "terminu-node")
	}
	return filepath.Join(".", "terminu-node-state")
}

func positiveInt(name string, def int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s: value %q is not a positive integer", name, raw)
	}
	return n, nil
}

// Load resolves the effective node configuration or fails honestly on the
// first malformed value.
func Load() (Config, error) {
	c := Defaults()
	if sd := os.Getenv("TU_NODE_STATE_DIR"); sd != "" {
		c.StateDir = sd
	}
	var err error
	type knob struct {
		name string
		dst  *int
	}
	for _, k := range []knob{
		{"TU_NODE_ENROLL_TIMEOUT_S", &c.EnrollTimeoutS},
		{"TU_NODE_HANDSHAKE_TIMEOUT_S", &c.HandshakeTimeoutS},
		{"TU_NODE_RECONNECT_INITIAL_MS", &c.ReconnectInitialMS},
		{"TU_NODE_RECONNECT_MAX_S", &c.ReconnectMaxS},
		{"TU_NODE_CONTROL_KEEPALIVE_S", &c.ControlKeepaliveS},
		{"TU_NODE_CONTROL_MAX_FRAME_KB", &c.ControlMaxFrameKB},
		{"TU_NODE_INVENTORY_MAX_KB", &c.InventoryMaxKB},
		{"TU_NODE_STREAM_CHUNK_KB", &c.StreamChunkKB},
		{"TU_NODE_SESSION_BUFFER_KB", &c.SessionBufferKB},
		{"TU_NODE_SCREEN_SCROLLBACK_ROWS", &c.ScreenScrollbackRow},
		{"TU_NODE_SNAPSHOT_MAX_KB", &c.SnapshotMaxKB},
		{"TU_NODE_INPUT_FINAL_MAX", &c.InputFinalMax},
		{"TU_NODE_PROBE_TIMEOUT_S", &c.ProbeTimeoutS},
		{"TU_NODE_PROBE_OUTPUT_MAX_KB", &c.ProbeOutputMaxKB},
		{"TU_NODE_JOURNAL_MAX_KB", &c.JournalMaxKB},
		{"TU_NODE_JOURNAL_MAX_FILES", &c.JournalMaxFiles},
		{"TU_NODE_EXIT_TOMBSTONE_MAX", &c.ExitTombstoneMax},
		{"TU_NODE_EXIT_TOMBSTONE_TTL_H", &c.ExitTombstoneTTLH},
	} {
		if *k.dst, err = positiveInt(k.name, *k.dst); err != nil {
			return Config{}, err
		}
	}
	return c, nil
}

// MaxFrameBytes is the byte form of the frame cap.
func (c Config) MaxFrameBytes() int { return c.ControlMaxFrameKB * 1024 }

// InventoryBytes is the byte form of the inventory cap.
func (c Config) InventoryBytes() int { return c.InventoryMaxKB * 1024 }

// StreamChunkBytes is the byte form of the binary payload chunk cap.
func (c Config) StreamChunkBytes() int { return c.StreamChunkKB * 1024 }

// SnapshotMaxBytes is the byte form of the decompressed snapshot cap.
func (c Config) SnapshotMaxBytes() int { return c.SnapshotMaxKB * 1024 }

// SessionBufferBytes is the byte form of the node-local ring cap.
func (c Config) SessionBufferBytes() int { return c.SessionBufferKB * 1024 }
