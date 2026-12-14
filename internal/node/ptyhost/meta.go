// Ref: .teos/sections/15-remote-node-daemon.md (Host generation launch)
// Host-owned metadata: runtime identity, spawn-acceptance records, exit
// tombstones, finalized-input evidence. Atomic replacement means write a
// temporary file in the same filesystem, fsync it, rename it, and fsync
// the containing directory — protecting one record, never pretending a
// whole directory is transactional. Payload bytes, environment, and
// arbitrary argv are never persisted here.
package ptyhost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// atomicWrite replaces one file atomically per the contract above.
func atomicWrite(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// runtimeIdentity is the host's self-written identity record — written
// before host_hello; if the write fails the host exits before creating
// any PTY rather than becoming an untracked session owner.
type runtimeIdentity struct {
	Generation  string `json:"generation"`
	Instance    string `json:"instance"`
	PID         int    `json:"pid"`
	StartTimeMS int64  `json:"start_time_ms"`
	BootID      string `json:"boot_id"`
	Build       string `json:"build"`
	ExePath     string `json:"exe_path"`
	ExeSHA256   string `json:"exe_sha256"`
	ExeDevice   uint64 `json:"exe_device"`
	ExeInode    uint64 `json:"exe_inode"`
	ProtoMin    int    `json:"proto_min"`
	ProtoMax    int    `json:"proto_max"`
	Rendezvous  string `json:"rendezvous"`
}

// spawnAcceptance is the durable idempotence evidence for one session.
// state is in_flight | live | failed. The digest is a SHA256 over
// canonical JSON process-spawn parameters — never plaintext argv/env.
type spawnAcceptance struct {
	SessionID  string `json:"session_id"`
	Digest     string `json:"digest"`
	State      string `json:"state"`
	ErrorClass string `json:"error_class,omitempty"`
	UpdatedMS  int64  `json:"updated_ms"`
}

// spawnDigest canonicalizes the process-spawn identity fields — cwd,
// shell, argv, env overlay, bound tool — with sorted keys. Dimensions,
// epochs, cursors, and detection policy are transport state, never part
// of user-spawn identity.
func spawnDigest(sp *hcontrol.Spawn) string {
	envKeys := make([]string, 0, len(sp.Env))
	for k := range sp.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	envPairs := make([][2]string, 0, len(envKeys))
	for _, k := range envKeys {
		envPairs = append(envPairs, [2]string{k, sp.Env[k]})
	}
	canonical := struct {
		Cwd       string      `json:"cwd"`
		Shell     string      `json:"shell"`
		Argv      []string    `json:"argv"`
		Env       [][2]string `json:"env"`
		BoundTool string      `json:"bound_tool"`
	}{sp.Cwd, sp.Shell, sp.Argv, envPairs, sp.BoundTool}
	if canonical.Argv == nil {
		canonical.Argv = []string{}
	}
	buf, err := json.Marshal(canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

// metaStore is the host's metadata root:
// state/hosts/<gen>-<instance>/{runtime.json, spawns/, tombstones/, input-final.json}
type metaStore struct {
	dir string
}

func newMetaStore(stateDir, generation, instance string) *metaStore {
	return &metaStore{dir: filepath.Join(stateDir, "hosts", generation+"-"+instance)}
}

// safeName rejects session IDs that could escape their directory —
// metadata names are never a path-traversal surface.
func safeName(id string) bool {
	return id != "" && !strings.ContainsAny(id, "/\x00") && !strings.Contains(id, "..")
}

func (m *metaStore) writeRuntime(id *runtimeIdentity) error {
	buf, err := json.Marshal(id)
	if err != nil {
		return err
	}
	return atomicWrite(m.dir, "runtime.json", buf)
}

func (m *metaStore) writeSpawnAcceptance(a *spawnAcceptance) error {
	if !safeName(a.SessionID) {
		return fmt.Errorf("session id unsafe for metadata name")
	}
	a.UpdatedMS = time.Now().UnixMilli()
	buf, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(m.dir, "spawns"), a.SessionID+".json", buf)
}

// readSpawnAcceptances returns the valid acceptance records plus the set
// of session IDs whose evidence files exist but are corrupt. Corruption
// is never silently absence: a corrupt file blocks resurrection of its
// session as honest metadata failure rather than risking a second process.
func (m *metaStore) readSpawnAcceptances() (map[string]*spawnAcceptance, map[string]bool, error) {
	out := map[string]*spawnAcceptance{}
	corrupt := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join(m.dir, "spawns"))
	if err != nil {
		if os.IsNotExist(err) {
			return out, corrupt, nil
		}
		return nil, nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		buf, err := os.ReadFile(filepath.Join(m.dir, "spawns", e.Name()))
		if err != nil {
			corrupt[id] = true
			continue
		}
		a := &spawnAcceptance{}
		if json.Unmarshal(buf, a) == nil && a.SessionID != "" {
			out[a.SessionID] = a
		} else {
			corrupt[id] = true
		}
	}
	return out, corrupt, nil
}

func (m *metaStore) writeTombstone(t *hcontrol.Tombstone) error {
	if !safeName(t.SessionID) {
		return fmt.Errorf("session id unsafe for metadata name")
	}
	buf, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(m.dir, "tombstones"), t.SessionID+".json", buf)
}

// readTombstones returns the valid tombstones; corrupt evidence files are
// never silently absent — the corrupt flag degrades host health honestly.
func (m *metaStore) readTombstones() ([]hcontrol.Tombstone, bool, error) {
	out := []hcontrol.Tombstone{}
	corrupt := false
	entries, err := os.ReadDir(filepath.Join(m.dir, "tombstones"))
	if err != nil {
		if os.IsNotExist(err) {
			return out, false, nil
		}
		return nil, false, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		buf, err := os.ReadFile(filepath.Join(m.dir, "tombstones", e.Name()))
		if err != nil {
			corrupt = true
			continue
		}
		var t hcontrol.Tombstone
		if json.Unmarshal(buf, &t) == nil && t.SessionID != "" {
			out = append(out, t)
		} else {
			corrupt = true
		}
	}
	return out, corrupt, nil
}

// inputFinalEvidence is the persisted finalized-epoch set — one small
// atomically replaced document, bounded by the catalogued cap. Order is
// the host-local finalization sequence driving oldest-first eviction;
// evicted records the highest evicted epoch per session so no evidence
// ever drops markerless.
type inputFinalEvidence struct {
	Sessions  map[string][]orderedFinal `json:"sessions"`
	Overflow  bool                      `json:"overflow"`
	Evicted   map[string]uint64         `json:"evicted,omitempty"`
	NextOrder uint64                    `json:"next_order"`
}

// orderedFinal is one finalized epoch plus its host-local finalization
// sequence — the eviction ordering the cap discipline requires.
type orderedFinal struct {
	Epoch   uint64 `json:"epoch"`
	Seen    uint64 `json:"seen"`
	Applied uint64 `json:"applied"`
	Order   uint64 `json:"order"`
}

func (m *metaStore) writeInputFinal(ev *inputFinalEvidence) error {
	buf, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return atomicWrite(m.dir, "input-final.json", buf)
}

func (m *metaStore) readInputFinal() (*inputFinalEvidence, error) {
	buf, err := os.ReadFile(filepath.Join(m.dir, "input-final.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return &inputFinalEvidence{Sessions: map[string][]orderedFinal{}}, nil
		}
		return nil, err
	}
	ev := &inputFinalEvidence{}
	if err := json.Unmarshal(buf, ev); err != nil {
		return nil, err
	}
	if ev.Sessions == nil {
		ev.Sessions = map[string][]orderedFinal{}
	}
	return ev, nil
}
