// Ref: .teos/.ai/architecture.yaml — cmd/terminu-server entry point.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/files"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/registry"
	"github.com/jedafe/terminu/internal/secrets"
	"github.com/jedafe/terminu/internal/server"
	"github.com/jedafe/terminu/internal/session"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// TU_LOG_LEVEL selects slog's floor; unknown values keep the info default.
	if lvl, ok := map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo,
		"warn": slog.LevelWarn, "error": slog.LevelError,
	}[strings.ToLower(cfg.LogLevel)]; ok {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})))
	}
	ctx := context.Background()

	d, err := db.Open(ctx, cfg.SQLitePath)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer func(d *sql.DB) { _ = d.Close() }(d)

	// §09: opening the secret store at boot is the honest-failure contract —
	// stored secrets without a matching TU_SECRETS_KEY stop the boot here
	// rather than surfacing as mysteriously broken SSH profiles later.
	// TU_SECRETS_KEY_ROTATE_FROM reseals the store under the new key before
	// anything serves; the rotation is audit-evidenced once the broker is up.
	secretStore, rotated, err := secrets.OpenWithRotation(filepath.Join(cfg.DataDir, "secrets.json"), cfg.SecretsKey, cfg.SecretsKeyRotateFrom)
	if err != nil {
		return fmt.Errorf("secrets: %w", err)
	}
	if cfg.SecretsKeyRotateFrom != "" && !rotated {
		slog.Warn("secrets key rotation pair set but store already answers the new key — unset TU_SECRETS_KEY_ROTATE_FROM")
	}

	q := gen.New(d)
	bus := session.NewEventBus()
	mgr := session.NewManager(cfg, q, bus)
	if err := mgr.Recover(ctx); err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	authSvc := auth.New(q, cfg.SessionSecret)
	if err := authSvc.Seed(ctx, cfg); err != nil {
		return fmt.Errorf("auth seed: %w", err)
	}
	br := broker.New(q)
	if rotated {
		// Key rotation is a security event — the audit row is written as
		// soon as the broker exists. No key material anywhere near the
		// argv: the fact of rotation is the evidence, never the keys.
		if err := br.Audit(ctx, broker.Op{
			Actor: auth.SystemPrincipal, Action: "secrets.rotate",
			Target: "secrets", Risk: broker.RiskControlled,
		}, "ok"); err != nil {
			return fmt.Errorf("secrets rotation audit: %w", err)
		}
		slog.Info("secrets store re-encrypted under the new TU_SECRETS_KEY — unset TU_SECRETS_KEY_ROTATE_FROM")
	}

	// §04: command registry — builtin + custom sources sync to the
	// table, shadow resolution rebuilds the search index.
	reg := registry.New(q, cfg.DataDir, cfg.HostPlacement())
	if err := reg.Sync(ctx); err != nil {
		return fmt.Errorf("registry sync: %w", err)
	}
	// §04: the installed-CLI inventory starts in the background. Keeping
	// the filesystem scan off the boot critical path makes cold start a
	// property of the daemon rather than of the host's PATH size/mount health.
	go reg.ScanLoop(ctx)
	// §06: declared adapter pins persist; the fixture suite replays at
	// boot so /api/adapters/{tool} reads a current pass/fail record.
	if err := mgr.SyncPins(ctx); err != nil {
		return fmt.Errorf("pin sync: %w", err)
	}
	replayFixtures(ctx, q)

	// §14: workload packs are backend-owned data. Sync even while the
	// feature gate is off so a later operator enablement sees the current
	// seed document without another code deployment.
	if err := server.SyncBuilderSeeds(ctx, d); err != nil {
		return fmt.Errorf("builder seed sync: %w", err)
	}

	// §08: the SSH transport manager — one multiplexed connection per
	// profile, lazy dial, honest state machine. State transitions publish
	// ssh.connection frames onto the same bus every other event rides.
	sshTrust := conn.NewTrustStore(cfg.SSHKnownHosts)
	sshMgr := conn.NewManager(secretStore, sshTrust, conn.Config{
		ConnectTimeout: time.Duration(cfg.SSHConnectTimeoutSec) * time.Second,
		Keepalive:      time.Duration(cfg.SSHKeepaliveSec) * time.Second,
	}, func(profileID string, state conn.ConnState, reason string) {
		bus.Pub(session.Event{
			Type: "ssh.connection", ProfileID: profileID,
			State: string(state), Reason: reason,
		})
	})

	// The session manager needs the transport for ssh-target spawns —
	// same manager, two consumers (route-level connect-test and spawn).
	mgr.SetSSH(sshMgr)

	srv := server.New(cfg, q, authSvc, br, mgr, bus, reg)
	srv.SetSSH(sshMgr)
	srv.SetSecrets(secretStore)

	// §07/§16 share exactly one confined local-provider construction. Project
	// OS may use the declared roots even when the file-manager UI is off;
	// neither feature widens the filesystem boundary to undeclared paths.
	var localProv *files.Local
	if (cfg.FilesEnabled || cfg.ProjectsEnabled) && strings.TrimSpace(cfg.FileLocalRoots) != "" {
		roots, err := files.ParseLocalRoots(cfg.FileLocalRoots)
		if err != nil {
			return fmt.Errorf("file local roots: %w", err)
		}
		localProv, err = files.NewLocal(roots)
		if err != nil {
			return fmt.Errorf("file local provider: %w", err)
		}
	}

	// §07 file manager — default-off master switch. Providers build only
	// when their configuration exists; the engine wires regardless of
	// which instances exist because transfers key to instance ids, not
	// provider kinds.
	if cfg.FilesEnabled {
		var s3Prov *files.S3
		if strings.TrimSpace(cfg.FileS3Endpoint) != "" {
			var err error
			s3Prov, err = files.NewS3(cfg.FileS3Endpoint, cfg.FileS3Region,
				cfg.FileS3AccessKey, cfg.FileS3SecretKey, cfg.FileS3PathStyle)
			if err != nil {
				return fmt.Errorf("file s3 provider: %w", err)
			}
		}
		srv.SetFiles(localProv, s3Prov, cfg.FilePreviewMaxKB, cfg.FileWriteMaxKB)
		if err := srv.EnableFileEngine(bus, cfg.FileTransferChunkKB, cfg.FileTransferMaxInFlight, cfg.FileTransferStagedMaxMB); err != nil {
			return fmt.Errorf("file engine: %w", err)
		}
	}

	// §16 Project OS — same local confinement, narrower write semantics. A
	// nil provider is honest empty-registry operation rather than failure.
	if cfg.ProjectsEnabled {
		srv.SetProjects(localProv, cfg.ProjectScanMaxFiles, cfg.ProjectScanMaxFileKB,
			cfg.ProjectScanMaxTotalKB, cfg.ProjectCorpusFileMaxKB)
	}

	// §15: the central node-control plane — machine channels, enrollment,
	// reconciliation. Node events ride the same bus as ssh.connection.
	nodeMgr := nodecentral.New(cfg, q, d)
	srv.SetNodes(nodeMgr)

	addr := cfg.Bind + ":" + strconv.Itoa(cfg.Port)
	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("terminu listening", "addr", addr,
			"mode", cfg.LocalTargetMode, "data", cfg.DataDir)
		errCh <- hs.ListenAndServe()
	}()

	// §09's retention carve-out: successful high-frequency system probe
	// rows are retention-managed; each prune writes its own evidence row.
	// ssh.pin_identity_scrape is the per-scrape endpoint inode stat class;
	// invocation-time pin measurements keep their separate forensic rows.
	// Zero retention days is strict append-only.
	janitorCtx, stopJanitor := context.WithCancel(context.Background())
	defer stopJanitor()
	retentionLog := func(f string, a ...any) { slog.Info(fmt.Sprintf(f, a...)) }
	broker.StartProbeRetention(janitorCtx, q, br, "ssh.ps_scrape",
		cfg.AuditProbeRetentionDays, retentionLog)
	broker.StartProbeRetention(janitorCtx, q, br, "ssh.pin_identity_scrape",
		cfg.AuditProbeRetentionDays, retentionLog)
	// The transfer queue carries the same boundedness contract: terminal
	// rows age out on the catalogued window, spools sweep in-step, and
	// every pass evidence-audits itself. Table maintenance, not engine
	// work — it runs whether or not the file manager is enabled, because
	// rows can outlive the configuration that produced them.
	srv.StartTransferRetention(janitorCtx, cfg.FileTransferRetentionDays, retentionLog)

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sig:
		slog.Info("shutting down")
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = hs.Shutdown(ctx)
	mgr.CloseAll()
	return nil
}

// replayFixtures registers every embedded .cast in the fixtures table
// and records the boot smoke result — a failing fixture warns loudly in
// logs and shows as last_result=fail on the adapter route.
func replayFixtures(ctx context.Context, q *gen.Queries) {
	results := adapter.SmokeAll()
	failed := 0
	for _, res := range results {
		status := "pass"
		if !res.Pass {
			status = "fail"
			failed++
		}
		if err := q.UpsertFixture(ctx, gen.UpsertFixtureParams{
			Tool: res.Tool, Version: res.Version,
			Scenario: res.Scenario, Path: res.Path,
		}); err != nil {
			slog.Warn("fixture upsert", "err", err)
			continue
		}
		if err := q.UpdateFixtureResult(ctx, gen.UpdateFixtureResultParams{
			LastResult: status, Tool: res.Tool,
			Version: res.Version, Scenario: res.Scenario,
		}); err != nil {
			slog.Warn("fixture result", "err", err)
		}
	}
	if failed > 0 {
		slog.Warn("fixture replay failures", "failed", failed, "total", len(results))
	} else {
		slog.Info("fixture replay green", "total", len(results))
	}
}
