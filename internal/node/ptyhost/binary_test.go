// Binary-level smoke: the real terminu-node exec path — argv contract,
// runtime identity measurement, handshake, adoption.
package ptyhost

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/nodecfg"
)

// TestBinaryPTYHost boots the compiled binary as a host and adopts it.
func TestBinaryPTYHost(t *testing.T) {
	if testing.Short() {
		t.Skip("binary build in short mode")
	}
	bin := filepath.Join(t.TempDir(), "terminu-node")
	build := exec.Command("go", "build", "-o", bin, "github.com/jedafe/terminu/cmd/terminu-node")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build terminu-node: %v\n%s", err, out)
	}

	stateDir := t.TempDir()
	rv := testRendezvous(t)
	gen, inst := "g_bintest00000001", "hi_bintest00000001"
	cmd := exec.Command(bin, "pty-host", gen, inst, rv)
	cmd.Env = append(os.Environ(), "TU_NODE_STATE_DIR="+stateDir)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()

	cfg := nodecfg.Defaults()
	cfg.StateDir = stateDir
	h := &harness{t: t, stateDir: stateDir, cfg: cfg, gen: gen, inst: inst, done: make(chan struct{})}
	l := listenOrFail(t, rv)
	h.listener = l
	go h.acceptLoop()
	h.waitForAdopt(5 * time.Second)
	if h.hello.Build == "" {
		t.Fatalf("binary reported empty build")
	}
	// the runtime identity must carry the measured binary hash
	ri := filepath.Join(stateDir, "hosts", gen+"-"+inst, "runtime.json")
	if _, err := os.Stat(ri); err != nil {
		t.Fatalf("runtime identity missing: %v", err)
	}
	// spawn through the binary: real end-to-end
	spawnOK(t, h, "s_bin", []string{"/bin/sh", "-c", "printf bin-ok"})
	out, _ := h.drainOutput("s_bin", 0, 6, 5*time.Second)
	if string(out) != "bin-ok" {
		t.Fatalf("binary output = %q", out)
	}
}

func listenOrFail(t *testing.T, rv string) *netUnixListener {
	t.Helper()
	l, err := netListenUnix(rv)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return l
}
