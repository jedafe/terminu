// Ref: .teos/sections/07-file-manager.md — production wiring for the
// sftp provider. The contract's mutation-invalidation rule is inherited
// rather than reimplemented: every operation resolves the profile fresh
// and Connect itself refuses a mutated endpoint — the old machine can
// never serve bytes across the boundary because the transport manager
// evicts it before any dial here can complete.
package files

import (
	"context"
	"fmt"
	"strings"

	"github.com/jedafe/terminu/internal/conn"
	"github.com/pkg/sftp"
)

// SFTPInstanceID composes the instance id for a profile.
func SFTPInstanceID(profileID string) string { return "sftp:" + profileID }

// ParseSFTPInstance decomposes an instance id; ok is false for non-sftp
// instances so callers can route instance kinds honestly.
func ParseSFTPInstance(instance string) (profileID string, ok bool) {
	rest, found := strings.CutPrefix(instance, "sftp:")
	if !found || rest == "" {
		return "", false
	}
	return rest, true
}

// ProfileResolver is the server layer's profile lookup shape. Resolution
// happens per operation burst, never cached across the mutation boundary
// the resolver is allowed to observe.
type ProfileResolver func(ctx context.Context, profileID string) (conn.Profile, error)

// SFTPDialerForProfile builds the production dial function for one
// sftp:<profile_id> instance. The client is always a fresh subsystem
// channel over the profile's shared multiplexed transport — sessions,
// scrapes, and file ops all ride the same connection.
func SFTPDialerForProfile(mgr *conn.Manager, resolve ProfileResolver, profileID string) func(ctx context.Context) (*sftp.Client, error) {
	return func(ctx context.Context) (*sftp.Client, error) {
		profile, err := resolve(ctx, profileID)
		if err != nil {
			return nil, fmt.Errorf("profile resolution: %w", err)
		}
		transport, err := mgr.Connect(ctx, profile)
		if err != nil {
			return nil, err
		}
		// Transport death between Connect and subsystem open is honest
		// failure — NewClient errors rather than serving a dying machine.
		client, err := sftp.NewClient(transport.SSHClient())
		if err != nil {
			return nil, fmt.Errorf("sftp subsystem: %w", err)
		}
		return client, nil
	}
}
