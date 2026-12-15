// Ref: .teos/sections/15-remote-node-daemon.md — terminu-node CLI.
// 7.04 implements the internal pty-host invocation only; enrollment,
// service management, and the control plane land with their own tasks.
package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/jedafe/terminu/internal/node/buildinfo"
	"github.com/jedafe/terminu/internal/node/journal"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"github.com/jedafe/terminu/internal/node/ptyhost"
)

func usage() {
	fmt.Fprintf(os.Stderr, `terminu-node — the Terminu remote node daemon

usage:
  terminu-node version
  terminu-node enroll (--bundle-file <path> | --bundle-stdin) [--re-enroll]
  terminu-node run
  terminu-node identity
  terminu-node service install|start|stop|status|uninstall
  terminu-node pty-host <generation-key> <generation-instance> <rendezvous>

enroll performs the one-time enrollment exchange against central using an
operator-issued bundle. The bundle never rides the command line — process
tables and shell history are visible; pass it through a tightly
permissioned file or stdin (echo disabled when stdin is a terminal).
--re-enroll is required when a complete binding already exists, because
re-enrollment explicitly replaces identity.

service manages the systemd user unit for persistent node-control;
manual foreground run is valid but non-persistent.

pty-host is the internal control-plane invocation that owns PTYs for one
host-runtime generation; it is launched by node-control, never directly
by operators.
`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Println("terminu-node", buildinfo.Version)
	case "enroll":
		if err := runEnroll(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node enroll: %v\n", err)
			os.Exit(1)
		}
	case "run":
		if err := runControl(); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node run: %v\n", err)
			os.Exit(1)
		}
	case "build-facts":
		// internal release-pipeline invocation — never operator surface:
		// the digest manifest's protocol ranges must come from the exact
		// binary being distributed, not a duplicated constant
		runBuildFacts()
	case "service":
		if err := runService(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node service: %v\n", err)
			os.Exit(1)
		}
	case "upgrade":
		if err := runUpgrade(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node upgrade: %v\n", err)
			os.Exit(1)
		}
	case "uninstall":
		if err := runUninstall(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node uninstall: %v\n", err)
			os.Exit(1)
		}
	case "identity":
		if err := runIdentity(); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node identity: %v\n", err)
			os.Exit(1)
		}
	case "pty-host":
		if len(os.Args) != 5 {
			usage()
		}
		if err := runPTYHost(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			fmt.Fprintf(os.Stderr, "terminu-node pty-host: %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
	}
}

// runPTYHost executes one host generation: typed config, bounded journal,
// then the lifecycle loop. A failing prepare exits before any PTY exists.
func runPTYHost(generation, instance, rendezvous string) error {
	cfg, err := nodecfg.Load()
	if err != nil {
		return err
	}
	jw, err := journal.Open(cfg.StateDir, "host-"+generation+"-"+instance, cfg.JournalMaxKB, cfg.JournalMaxFiles)
	if err != nil {
		return fmt.Errorf("journal open: %w", err)
	}
	defer jw.Close()
	log := slog.New(slog.NewTextHandler(jw, &slog.HandlerOptions{Level: slog.LevelInfo}))
	h := ptyhost.New(cfg, ptyhost.Config{
		Generation: generation,
		Instance:   instance,
		Rendezvous: rendezvous,
		StateDir:   cfg.StateDir,
		Build:      buildinfo.Version,
		Log:        log,
	})
	return h.Run()
}
