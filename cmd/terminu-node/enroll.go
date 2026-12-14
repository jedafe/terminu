// enroll/run/identity command implementations — the operator-facing node
// lifecycle. The enrollment exchange signs proof-of-possession with the
// durably staged key; run holds the exclusive control lock for process
// lifetime.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/buildinfo"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/node/journal"
	"github.com/jedafe/terminu/internal/node/nclient"
	"github.com/jedafe/terminu/internal/node/nctrl"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"runtime"
)

// runEnroll performs the manual enrollment path: parse the bundle
// strictly, stage the key durably before the network exchange, sign the
// exact transcript, and write the binding only after central answers.
func runEnroll(bundleText string) error {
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
	if existing != nil {
		return fmt.Errorf("already enrolled to node %s — purge the binding before re-enrolling", existing.NodeID)
	}

	keys, priv, err := store.StageEnrollmentKey()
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
	if central == nil || keys == nil || keys.ActiveKey == "" {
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
