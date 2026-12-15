package nodeboot

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
)

// connHandle is the stage transport surface — the Phase-06 connection's
// bounded-exec primitives, nothing more.
type connHandle interface {
	ExecCapture(ctx context.Context, argv []string, maxBytes int) ([]byte, error)
	ExecStdin(ctx context.Context, argv []string, stdin io.Reader, maxBytes int) ([]byte, error)
}

func connProfileOf(prof gen.SshProfile, secretRef string) conn.Profile {
	return conn.Profile{
		ID: fmt.Sprintf("%d", prof.ID), Host: prof.Host, Port: int(prof.Port),
		User: prof.User, AuthKind: prof.AuthKind, SecretRef: secretRef,
	}
}

func (o *Orchestrator) setStage(ctx context.Context, st *opState, stage string) {
	_ = o.q.AdvanceNodeOpStage(ctx, gen.AdvanceNodeOpStageParams{Stage: stage, ID: st.opID})
	o.emitOp(st, st.kind, "running", stage, "")
}

func (o *Orchestrator) revokeEnrollmentBestEffort(ctx context.Context, st *opState) {
	// failure before consumption revokes the server-side enrollment this
	// attempt created — it is never recycled into a later attempt
	enr, err := o.q.GetNodeEnrollment(ctx, st.enrollID)
	if err == nil && !enr.ConsumedAt.Valid {
		_, _ = o.q.RevokeNodeEnrollment(ctx, st.enrollID)
	}
}

// opTimeout bounds the whole operation by the catalogued knob.
func (o *Orchestrator) opTimeout() time.Duration {
	if o.cfg.NodeBootstrapTimeoutSec > 0 {
		return time.Duration(o.cfg.NodeBootstrapTimeoutSec) * time.Second
	}
	return 180 * time.Second
}

// channelWait is the catalogued post-restart authenticated-channel wait.
// The zero-value fallback exists only for unit rigs without config —
// production config load never yields zero.
func (o *Orchestrator) channelWait() time.Duration {
	if o.cfg != nil && o.cfg.NodeChannelWaitSec > 0 {
		return time.Duration(o.cfg.NodeChannelWaitSec) * time.Second
	}
	return 90 * time.Second
}

// drainTimeout is the catalogued uninstall drain wait — same fallback
// discipline as channelWait.
func (o *Orchestrator) drainTimeout() time.Duration {
	if o.cfg != nil && o.cfg.NodeDrainTimeoutSec > 0 {
		return time.Duration(o.cfg.NodeDrainTimeoutSec) * time.Second
	}
	return 60 * time.Second
}

// execute runs the stage sequence. Every stage boundary is durably
// recorded before execution so a crash never reconstructs progress from
// intent; failure before enrollment consumption revokes the server-side
// enrollment it created, with the short expiry as backstop.
func (o *Orchestrator) execute(ctx context.Context, st *opState, version string, allowSessionBound bool) {
	ctx, cancel := context.WithTimeout(ctx, o.opTimeout())
	defer cancel()
	fail := func(stage string, class string, err error) {
		o.setStage(ctx, st, stage)
		_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
			State: "failed", FailureClass: class, ID: st.opID,
		})
		o.emitOp(st, "bootstrap", "failed", stage, class)
		o.revokeEnrollmentBestEffort(ctx, st)
	}
	// claim: the running transition must commit before any remote side
	// effect — a queued row's claim is what makes restart recovery safe
	claimed, err := o.q.ClaimNodeOp(ctx, st.opID)
	if err != nil || claimed == 0 {
		return // raced or crashed — the row's durable state is the truth
	}
	o.emitOp(st, "bootstrap", "running", "connect", "")

	if err := o.verifyEndpointUnchanged(ctx, st); err != nil {
		fail("validate", "endpoint_conflict", err)
		return
	}
	c, err := o.connectProfile(ctx, st)
	if err != nil {
		fail("connect", "transport", err)
		return
	}

	if err := o.stageProbe(ctx, st, c); err != nil {
		fail("probe", "platform", err)
		return
	}
	if err := o.acquireFor(ctx, st, c, version); err != nil {
		fail("probe", "artifact_unavailable", err)
		return
	}
	defer st.acquired.File.Close()

	if err := o.stagePreflight(ctx, st, c, allowSessionBound); err != nil {
		fail("preflight", "preflight", err)
		return
	}
	if err := o.stageCopyVerifyInstall(ctx, st, c); err != nil {
		fail("install", "install", err)
		return
	}
	if err := o.stageEnroll(ctx, st, c); err != nil {
		fail("enroll", "enroll", err)
		return
	}
	if err := o.stageService(ctx, st, c); err != nil {
		fail("service", "service", err)
		return
	}
	if err := o.stageCommit(ctx, st, c); err != nil {
		fail("commit", "commit", err)
		return
	}
	_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
		State: "succeeded", FailureClass: "", ID: st.opID,
	})
	o.emitOp(st, "bootstrap", "succeeded", "commit", "")
}

func (o *Orchestrator) connectProfile(ctx context.Context, st *opState) (connHandle, error) {
	prof, err := o.q.GetSSHProfile(ctx, st.profileID)
	if err != nil {
		return nil, err
	}
	secret := ""
	if prof.SecretRef.Valid {
		secret = prof.SecretRef.String
	}
	return o.conn.Connect(ctx, connProfileOf(prof, secret))
}

// capture runs one bounded structured-exec probe.
func capture(ctx context.Context, c connHandle, argv ...string) (string, error) {
	out, err := c.ExecCapture(ctx, argv, 64*1024)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// stageProbe verifies Linux and machine architecture using fixed
// structured commands — unsupported platforms fail before mutation.
func (o *Orchestrator) stageProbe(ctx context.Context, st *opState, c connHandle) error {
	o.setStage(ctx, st, "probe")
	return o.probePlatform(ctx, st, c)
}

// probePlatform is the stageless probe mechanics — upgrade performs the
// same probe inside its own registered preflight stage, since its stage
// vocabulary has no probe step.
func (o *Orchestrator) probePlatform(ctx context.Context, st *opState, c connHandle) error {
	// endpoint-exactness is enforced at validation time and before the
	// dial; mid-operation profile mutation kills the transport itself —
	// the conn manager treats endpoint change as invalidation, so no
	// stage can silently continue against a different machine
	os, err := capture(ctx, c, "uname", "-s")
	if err != nil {
		return fmt.Errorf("platform probe: %w", err)
	}
	if os != "Linux" {
		return fmt.Errorf("unsupported platform %q — terminu-node is Linux-only", os)
	}
	user, err := capture(ctx, c, "id", "-un")
	if err != nil {
		return fmt.Errorf("user probe: %w", err)
	}
	st.remoteUser = user
	return nil
}

// probeArch resolves the machine architecture into artifact spelling.
func probeArch(ctx context.Context, c connHandle) (string, error) {
	machine, err := capture(ctx, c, "uname", "-m")
	if err != nil {
		return "", fmt.Errorf("architecture probe: %w", err)
	}
	switch machine {
	case "x86_64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("unsupported machine architecture %q", machine)
}

// acquireFor resolves the exact artifact for the probed architecture —
// the probe's arch evidence selects which trusted binary installs.

// acquireFor resolves the exact artifact for the probed architecture —
// the probe's arch evidence selects which trusted binary installs.
func (o *Orchestrator) acquireFor(ctx context.Context, st *opState, c connHandle, version string) error {
	arch, err := probeArch(ctx, c)
	if err != nil {
		return err
	}
	acq, err := o.dist.Acquire(ctx, "terminu-node-linux-"+arch, version)
	if err != nil {
		return err
	}
	st.acquired = acq
	return nil
}

// stagePreflight verifies writable install/state directories, systemd
// user availability, and lingering state — the persistence truth that
// decides whether bootstrap may proceed at all.
func (o *Orchestrator) stagePreflight(ctx context.Context, st *opState, c connHandle, allowSessionBound bool) error {
	o.setStage(ctx, st, "preflight")
	// install/state directories exist or are creatable — mkdir is a fixed
	// structured command, never shell interpolation
	for _, dir := range []string{".local/bin", ".local/state/terminu-node"} {
		if _, err := capture(ctx, c, "mkdir", "-p", dir); err != nil {
			return fmt.Errorf("directory preparation %s: %w", dir, err)
		}
		if _, err := capture(ctx, c, "test", "-w", dir); err != nil {
			return fmt.Errorf("directory %s not writable by %s", dir, st.remoteUser)
		}
	}
	// systemd user manager presence — without it no persistent service
	// exists at all and bootstrap cannot proceed under any override.
	// Presence is reachability, never health: is-system-running exits
	// nonzero for degraded state, capture discards stdout on nonzero
	// exit, and a degraded manager (any failed user unit — common on
	// real systems) would otherwise be indistinguishable from absence
	// and fail with a false diagnosis. list-units exits zero whenever
	// the manager is reachable regardless of system state.
	if _, err := capture(ctx, c, "systemctl", "--user", "list-units", "--no-legend", "--plain"); err != nil {
		return fmt.Errorf("no systemd user manager on the endpoint — assisted bootstrap requires user-level systemd; manual enrollment remains available")
	}
	// lingering decides logout survival; absence fails honestly unless the
	// operator explicitly accepted session-bound degraded persistence
	linger, _ := capture(ctx, c, "loginctl", "show-user", st.remoteUser, "--property=Linger", "--value")
	if strings.TrimSpace(linger) != "yes" && !allowSessionBound {
		return fmt.Errorf("endpoint cannot achieve a persistent user service (lingering disabled) — enable linger for %s or retry with allow_session_bound accepting degraded persistence", st.remoteUser)
	}
	return nil
}

// remotePaths are the spec-fixed managed install locations.
const (
	remoteBinary = ".local/bin/terminu-node"
	remoteTmp    = ".local/bin/.terminu-node.dl"
)

// stageCopyVerifyInstall copies the artifact to a temporary file in the
// install directory using fixed structured commands and binary stdin,
// verifies the remote hash against the trusted digest locally, and
// atomically renames into place. Idempotent: an identical verified
// artifact already in place is not recopied.
func (o *Orchestrator) stageCopyVerifyInstall(ctx context.Context, st *opState, c connHandle) error {
	o.setStage(ctx, st, "copy")
	trusted := st.acquired.Artifact
	// idempotence: exact artifact already installed — verify by remote
	// hash rather than assuming
	if out, err := capture(ctx, c, "sha256sum", remoteBinary); err == nil {
		fields := strings.Fields(out)
		if len(fields) > 0 && strings.EqualFold(fields[0], trusted.SHA256) {
			return nil // identical verified artifact — not recopied
		}
	}
	if _, err := c.ExecStdin(ctx, []string{"dd", "of=" + remoteTmp, "bs=65536"},
		io.LimitReader(st.acquired.File, trusted.Bytes), 4096); err != nil {
		return fmt.Errorf("artifact copy: %w", err)
	}
	if _, err := capture(ctx, c, "chmod", "755", remoteTmp); err != nil {
		return fmt.Errorf("artifact chmod: %w", err)
	}
	o.setStage(ctx, st, "verify")
	out, err := capture(ctx, c, "sha256sum", remoteTmp)
	if err != nil {
		return fmt.Errorf("remote hash: %w", err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 || !strings.EqualFold(fields[0], trusted.SHA256) {
		// mismatch removes the temporary file and fails — never a
		// half-trusted artifact left executable
		_, _ = capture(ctx, c, "rm", "-f", remoteTmp)
		return fmt.Errorf("remote digest mismatch — copy corrupted in transit")
	}
	o.setStage(ctx, st, "install")
	if _, err := capture(ctx, c, "mv", remoteTmp, remoteBinary); err != nil {
		return fmt.Errorf("atomic install rename: %w", err)
	}
	return nil
}

// parseIdentity maps the non-secret identity output lines.
func parseIdentity(out string) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[k] = v
		}
	}
	return fields
}

// stageEnroll runs the node binary enrollment with the bundle on stdin.
// Existing binding identity is inspected through non-secret identity
// output, and the resume/replace/conflict proof rules apply exactly:
//
//   - a complete active binding matching this operation's node id is
//     reused, never re-enrolled
//   - an incomplete candidate for THIS enrollment resumes naturally —
//     the node side accepts the identical bundle
//   - an incomplete candidate for a DIFFERENT enrollment is replaceable
//     only because central can prove the original is revoked — this
//     operation only ever runs after revoking its own prior attempt's
//     enrollment, and a candidate from any other enrollment id is a
//     conflict requiring an operator decision
//   - mismatched active identity is a conflict, never overwritten
func (o *Orchestrator) stageEnroll(ctx context.Context, st *opState, c connHandle) error {
	o.setStage(ctx, st, "enroll")
	out, err := capture(ctx, c, remoteBinary, "identity")
	if err == nil {
		fields := parseIdentity(out)
		if nodeID := fields["node_id"]; nodeID != "" {
			if nodeID == st.nodeID {
				return nil // complete matching binding reused, never re-enrolled
			}
			return fmt.Errorf("endpoint carries a mismatched active node identity (%s vs %s) — conflict requiring an operator decision, never silent overwrite", nodeID, st.nodeID)
		}
		if candEnroll := fields["candidate_enrollment"]; candEnroll != "" && candEnroll != st.enrollID {
			// a foreign incomplete candidate — the original enrollment
			// must be proven dead before discard is safe. This operation
			// minted exactly one enrollment (its own); anything else is
			// outside its proof power.
			enr, qerr := o.q.GetNodeEnrollment(ctx, candEnroll)
			if qerr != nil {
				return fmt.Errorf("foreign enrollment candidate %s unresolvable centrally — conflict, not silent replacement", candEnroll)
			}
			dead := enr.RevokedAt.Valid || enr.ConsumedAt.Valid
			if !dead {
				// expiry is also death — an unparseable expiry is treated
				// as live: caution beats discarding proof-carrying state
				if t, perr := time.Parse(time.RFC3339, enr.ExpiresAt); perr != nil || time.Now().Before(t) {
					return fmt.Errorf("foreign enrollment candidate %s not proven dead — discard requires proof of revocation, consumption, or expiry, so this is a conflict", candEnroll)
				}
			}
			// proven dead — explicit re-enrollment replaces the corpse
			if _, err := c.ExecStdin(ctx, []string{remoteBinary, "enroll", "--bundle-stdin", "--re-enroll"},
				strings.NewReader(st.bundle+"\n"), 8192); err != nil {
				return fmt.Errorf("enrollment exchange after proven-dead replacement: %w", err)
			}
			return nil
		}
	}
	if _, err := c.ExecStdin(ctx, []string{remoteBinary, "enroll", "--bundle-stdin"},
		strings.NewReader(st.bundle+"\n"), 8192); err != nil {
		return fmt.Errorf("enrollment exchange: %w", err)
	}
	return nil
}

// stageService installs and starts the user unit — install overwrites
// the same owned unit, so retry is idempotent at install-unit granularity.
func (o *Orchestrator) stageService(ctx context.Context, st *opState, c connHandle) error {
	o.setStage(ctx, st, "service")
	if _, err := capture(ctx, c, remoteBinary, "service", "install"); err != nil {
		return fmt.Errorf("service install: %w", err)
	}
	if _, err := capture(ctx, c, remoteBinary, "service", "start"); err != nil {
		return fmt.Errorf("service start: %w", err)
	}
	return nil
}

// stageCommit waits for central's authenticated channel — bootstrap is
// never reported healthy before the node's own proof arrives — then
// records the install marker in the op payload.
func (o *Orchestrator) stageCommit(ctx context.Context, st *opState, c connHandle) error {
	o.setStage(ctx, st, "commit")
	deadline := time.Now().Add(o.channelWait())
	for time.Now().Before(deadline) {
		if o.nodes.State(st.nodeID).Online {
			o.mergePayload(ctx, st.opID, map[string]any{
				"install_marker": "healthy", "artifact": st.acquired.Artifact.SHA256,
				"source": st.acquired.Source,
			})
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("operation timeout waiting for the authenticated channel — never reporting healthy without the node's own proof")
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("authenticated channel never arrived — install truth unknown, not healthy")
}
