package nodeboot

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/enroll"
)

// BootstrapRequest is the validated operator intent.
type BootstrapRequest struct {
	SSHProfileID      int64  `json:"ssh_profile_id"`
	ArtifactVersion   string `json:"artifact_version,omitempty"`
	AllowSessionBound bool   `json:"allow_session_bound"`
	TLSMode           string `json:"tls_mode"`
	TLSCAPEM          string `json:"tls_ca_pem,omitempty"`
	TLSSPKI           string `json:"tls_spki_sha256,omitempty"`
	Actor             string // operator principal for enrollment minting
}

// Bootstrap validates intent, snapshots endpoint identity durably,
// commits the operation row, and launches asynchronous execution —
// the response is the op id, never a claim of remote application.
func (o *Orchestrator) Bootstrap(ctx context.Context, req BootstrapRequest) (string, error) {
	// 1. resolve the profile into the normalized endpoint snapshot —
	//    host/port/user plus the trusted host-key fingerprint, never the
	//    mutable profile row identity
	prof, err := o.q.GetSSHProfile(ctx, req.SSHProfileID)
	if err != nil {
		return "", fmt.Errorf("ssh profile: %w", err)
	}
	hostKeyFP, err := o.trustedFingerprint(ctx, prof.Host, int(prof.Port))
	if err != nil {
		return "", err
	}
	// 2. artifact availability — an assisted bootstrap naming an
	//    unavailable version is a validation failure, not a mid-op surprise
	version := req.ArtifactVersion
	if version == "" {
		version = o.defaultArtifactVersion()
	}
	if version == "" {
		return "", fmt.Errorf("no artifact version available — distribution is unavailable and none was requested")
	}
	// arch is unknown until probe — validate that SOME artifact of the
	// version is trusted; the probe stage resolves the exact one
	if !o.versionAvailable(version) {
		return "", fmt.Errorf("artifact version %s unavailable — no trusted digest exists", version)
	}

	// 3. serialization — the unit is machine identity (verified host key
	//    plus login user), never the spelled endpoint: one machine reached
	//    by different names/addresses is one serialization unit. Check-
	//    and-claim is one critical section, so concurrent same-machine
	//    requests can never both pass; the durable scan runs inside the
	//    claim's protection and covers cross-restart residue
	key := machineKey(hostKeyFP, prof.User)
	opID := newOpID()
	if !o.claimEndpoint(key, opID) {
		return "", ErrEndpointBusy
	}
	claimed := false
	defer func() {
		if !claimed {
			o.releaseEndpoint(key)
		}
	}()
	if err := o.checkDurableBusy(ctx, key); err != nil {
		return "", err
	}

	// 4. mint the enrollment — short-lived because assisted delivery
	//    consumes it within minutes; failure before consumption revokes it
	tlsMode := req.TLSMode
	if tlsMode == "" {
		tlsMode = "webpki"
	}
	enrollTTL := 600
	if o.cfg != nil && o.cfg.NodeBootstrapEnrollTTLSec > 0 {
		enrollTTL = o.cfg.NodeBootstrapEnrollTTLSec
	}
	bundleText, bundle, err := o.nodes.MintEnrollment(ctx, enrollTTL, enroll.TLSTrust{
		Mode: tlsMode, CAPEM: req.TLSCAPEM, SPKISHA256: req.TLSSPKI,
	}, req.Actor)
	if err != nil {
		return "", fmt.Errorf("enrollment minting: %w", err)
	}

	// 5. commit the durable operation row — snapshot evidence complete
	payload, _ := json.Marshal(map[string]any{
		"artifact_version": version, "allow_session_bound": req.AllowSessionBound,
		"tls_mode": tlsMode, "enrollment_id": bundle.EnrollmentID,
		"candidate_node_id": bundle.NodeID,
	})
	// node_id stays NULL: the node row does not exist until enrollment
	// consumption — an FK reference would be a lie. The candidate id is
	// payload evidence; the commit stage attaches the real reference once
	// the authenticated channel proves the node exists.
	_, err = o.q.CreateNodeOp(ctx, gen.CreateNodeOpParams{
		ID: opID, Kind: "bootstrap", State: "queued",
		Stage:        "",
		EndpointHost: prof.Host, EndpointPort: sqlNullInt64(int64(prof.Port)),
		EndpointUser: prof.User, HostKeyFp: hostKeyFP,
		Payload: string(payload),
	})
	if err != nil {
		// the enrollment must not outlive the operation that minted it
		_, _ = o.q.RevokeNodeEnrollment(ctx, bundle.EnrollmentID)
		return "", fmt.Errorf("operation commit: %w", err)
	}

	st := &opState{
		opID: opID, kind: "bootstrap", nodeID: bundle.NodeID, enrollID: bundle.EnrollmentID,
		bundle: bundleText,
		host:   prof.Host, port: int(prof.Port), user: prof.User,
		hostKeyFP: hostKeyFP, profileID: req.SSHProfileID,
	}
	o.emitOp(st, "bootstrap", "queued", "", "")
	claimed = true // the executor's completion now owns the release
	go func() {
		defer func() {
			o.mu.Lock()
			delete(o.running, key)
			o.mu.Unlock()
		}()
		o.execute(context.Background(), st, version, req.AllowSessionBound)
	}()
	return opID, nil
}
