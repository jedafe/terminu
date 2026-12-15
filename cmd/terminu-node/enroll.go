// enroll/run/identity command implementations — the operator-facing node
// lifecycle. The enrollment exchange signs proof-of-possession with the
// durably staged key; run holds the exclusive control lock for process
// lifetime.
package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/buildinfo"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/node/journal"
	"github.com/jedafe/terminu/internal/node/nclient"
	"github.com/jedafe/terminu/internal/node/nctrl"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"runtime"
)

// runEnroll performs the manual enrollment path: read the bundle from a
// file or echo-disabled stdin — never a positional argument, because
// command lines are visible in process tables and shell history — parse
// it strictly, stage the key durably before the network exchange, sign
// the exact transcript, and write the binding only after central answers.
func runEnroll(args []string) error {
	var bundleFile string
	var bundleStdin, reEnroll bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--bundle-file":
			if i+1 >= len(args) {
				return fmt.Errorf("--bundle-file requires a path")
			}
			i++
			bundleFile = args[i]
		case "--bundle-stdin":
			bundleStdin = true
		case "--re-enroll":
			reEnroll = true
		default:
			return fmt.Errorf("unknown enroll flag %q — the bundle never rides the command line; use --bundle-file or --bundle-stdin", args[i])
		}
	}
	if (bundleFile == "") == !bundleStdin {
		return fmt.Errorf("exactly one of --bundle-file <path> or --bundle-stdin is required")
	}
	var bundleText string
	if bundleFile != "" {
		buf, err := os.ReadFile(bundleFile)
		if err != nil {
			return fmt.Errorf("bundle file: %w", err)
		}
		bundleText = strings.TrimSpace(string(buf))
	} else {
		in := os.Stdin
		if term.IsTerminal(int(in.Fd())) {
			// echo disabled — the bundle is a possession secret; it must
			// not persist in visible terminal scrollback. ReadPassword
			// manipulates termios for exactly this: canonical line input
			// with ECHO cleared, restored on return.
			fmt.Fprintln(os.Stderr, "paste enrollment bundle, then Enter (echo disabled):")
			buf, err := term.ReadPassword(int(in.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return fmt.Errorf("bundle read: %w", err)
			}
			bundleText = strings.TrimSpace(string(buf))
		} else {
			reader := bufio.NewReader(in)
			line, err := reader.ReadString('\n')
			if err != nil && line == "" {
				return fmt.Errorf("bundle read: %w", err)
			}
			bundleText = strings.TrimSpace(line)
		}
	}
	cfg, err := nodecfg.Load()
	if err != nil {
		return err
	}
	bundle, err := enroll.Decode(bundleText, 64*1024)
	if err != nil {
		return fmt.Errorf("bundle rejected: %w", err)
	}
	store, err := binding.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	// enrollment takes the same lock so two attempts cannot tear keys.json
	lock, err := store.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()

	existing, err := store.LoadCentral()
	if err != nil {
		return err
	}
	if existing != nil && !reEnroll {
		return fmt.Errorf("already enrolled as node %s — re-enrollment is an explicit identity replacement requiring --re-enroll", existing.NodeID)
	}

	keys, priv, err := store.StageEnrollmentKey(binding.EnrollmentCandidate{
		EnrollmentID: bundle.EnrollmentID,
		NodeID:       bundle.NodeID,
		CentralURL:   bundle.CentralURL,
		TLSMode:      bundle.TLS.Mode,
		TLSCAPEM:     bundle.TLS.CAPEM,
		TLSSPKI:      bundle.TLS.SPKISHA256,
	})
	if err != nil {
		return fmt.Errorf("key staging: %w", err)
	}
	_ = keys

	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(cfg.EnrollTimeoutS)*time.Second)
	defer cancel()
	resp, err := nclient.Enroll(ctx, bundle, priv, nclient.BuildFacts{
		Version: buildinfo.Version, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
	}, time.Duration(cfg.EnrollTimeoutS)*time.Second, 64*1024)
	if err != nil {
		// transport timeout is uncertain completion evidence — the same
		// staged key survives for the retry, so the idempotent same-key
		// path can succeed
		return err
	}

	// central accepted — commit the binding and promote the staged key
	if err := store.SaveCentral(&binding.Central{
		V:            1,
		NodeID:       resp.NodeID,
		CentralURL:   bundle.CentralURL,
		ControlPath:  resp.ControlPath,
		RegisteredAt: resp.RegisteredAt,
		TLSMode:      bundle.TLS.Mode,
		TLSCAPEM:     bundle.TLS.CAPEM,
		TLSSPKI:      bundle.TLS.SPKISHA256,
		KeyVersion:   1,
	}); err != nil {
		return fmt.Errorf("binding write: %w", err)
	}
	if err := store.PromoteStagedKey(); err != nil {
		return fmt.Errorf("key promotion: %w", err)
	}
	fmt.Printf("enrolled as node %s (registered %s)\n", resp.NodeID, resp.RegisteredAt)
	return nil
}

// runIdentity prints the non-secret identity probe — SSH-assisted
// lifecycle operations use it to verify the endpoint before mutating.
func runIdentity() error {
	cfg, err := nodecfg.Load()
	if err != nil {
		return err
	}
	store, err := binding.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	central, err := store.LoadCentral()
	if err != nil {
		return err
	}
	keys, err := store.LoadKeys()
	if err != nil {
		return err
	}
	// incomplete enrollment candidates print their non-secret state too —
	// assisted lifecycle operations inspect exactly this output to apply
	// the resume/replace/conflict proof rules (§15); a staged public key
	// is not secret material
	if keys != nil && keys.StagedKey != "" && keys.StagedEnrollmentID != "" {
		if seed, err := base64.RawURLEncoding.DecodeString(keys.StagedKey); err == nil && len(seed) == ed25519.SeedSize {
			pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
			fmt.Printf("candidate_enrollment=%s\ncandidate_node=%s\ncandidate_fingerprint=%x\n",
				keys.StagedEnrollmentID, keys.StagedNodeID, sha256Of(pub))
		}
	}
	if central == nil || keys == nil || keys.ActiveKey == "" {
		if keys != nil && keys.StagedKey != "" {
			// candidate-only state exits zero — the inspection succeeded;
			// the absence of active binding is what the output says
			return nil
		}
		return fmt.Errorf("not enrolled")
	}
	seed, err := base64.RawURLEncoding.DecodeString(keys.ActiveKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return fmt.Errorf("active key material malformed")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	fmt.Printf("node_id=%s\nkey_fingerprint=%x\nversion=%d\n",
		central.NodeID, sha256Of(pub), keys.ActiveVersion)
	return nil
}

func sha256Of(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// runControl executes the node-control daemon.
func runControl() error {
	cfg, err := nodecfg.Load()
	if err != nil {
		return err
	}
	store, err := binding.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	lock, err := store.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	central, err := store.LoadCentral()
	if err != nil {
		return err
	}
	keys, err := store.LoadKeys()
	if err != nil {
		return err
	}
	if central == nil || keys == nil || keys.ActiveKey == "" {
		return fmt.Errorf("not enrolled — run terminu-node enroll first")
	}
	jw, err := journal.Open(cfg.StateDir, "control", cfg.JournalMaxKB, cfg.JournalMaxFiles)
	if err != nil {
		return err
	}
	defer jw.Close()
	log := slog.New(slog.NewTextHandler(jw, &slog.HandlerOptions{Level: slog.LevelInfo}))
	log2 := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	_ = log2
	ctl, err := nctrl.New(cfg, store, central, keys, log)
	if err != nil {
		return err
	}
	return ctl.Run(context.Background())
}
