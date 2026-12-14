//go:build linux

package e2e

import (
	"context"
	"log/slog"

	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/nctrl"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"github.com/jedafe/terminu/internal/node/ptyhost"
)

// newTestControl builds the node control daemon with the in-process host
// seam: the host runs as a goroutine but still dials the genuine abstract
// rendezvous socket, so the IPC handshake, credential check, inventory
// assembly, and relay are fully exercised — only the fork/exec boundary
// is elided.
func newTestControl(cfg nodecfg.Config, central *binding.Central, keys *binding.Keys, log *slog.Logger, hosts *[]*ptyhost.Host) (*nctrl.Control, error) {
	// the binding lock is already held by the harness — control's own
	// lock acquisition would deadlock the same process; the store hands
	// through because flock is per-fd and the harness holds it
	ctl, err := nctrl.New(cfg, bindingStoreShim(cfg), central, keys, log)
	if err != nil {
		return nil, err
	}
	ctl.SetHostLauncher(func(ctx context.Context, generation, instance, rendezvous string) error {
		host := ptyhost.New(cfg, ptyhost.Config{
			Generation: generation,
			Instance:   instance,
			Rendezvous: rendezvous,
			StateDir:   cfg.StateDir,
			Build:      "test",
			Log:        log,
		})
		*hosts = append(*hosts, host)
		go func() { _ = host.Run() }()
		return nil
	})
	return ctl, nil
}

// bindingStoreShim reopens the store without re-locking — the harness
// process already holds the flock, and flock is per-open-file-description
// so a second Lock() in-process would not conflict, but control never
// locks internally anyway (the CLI does).
func bindingStoreShim(cfg nodecfg.Config) *binding.Store {
	st, err := binding.Open(cfg.StateDir)
	if err != nil {
		panic(err)
	}
	return st
}
