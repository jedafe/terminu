package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

func openTestDB(t *testing.T) *gen.Queries {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return gen.New(d)
}

func TestSeedRequiresBootstrapAdminOnFirstBoot(t *testing.T) {
	ctx := context.Background()
	q := openTestDB(t)
	svc := New(q, "test-secret")
	if err := svc.Seed(ctx, &config.Config{}); err == nil {
		t.Fatal("empty first boot should require TU_ADMIN_USER")
	}
	if err := svc.Seed(ctx, &config.Config{AdminUser: "admin"}); err == nil {
		t.Fatal("admin user without password material should fail")
	}
	if err := svc.Seed(ctx, &config.Config{AdminUser: "admin", AdminPassword: "pass"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Once a user exists the bootstrap envs are unnecessary — operators may
	// remove first-boot plaintext without breaking restarts.
	if err := svc.Seed(ctx, &config.Config{}); err != nil {
		t.Fatalf("restart seed with existing user: %v", err)
	}
}

func TestKeyedTokenHashAndLegacyFallback(t *testing.T) {
	ctx := context.Background()
	q := openTestDB(t)
	svc := New(q, "test-secret")
	if err := svc.Seed(ctx, &config.Config{AdminUser: "admin", AdminPassword: "pass"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	token, err := svc.Login(ctx, "admin", "pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := svc.AuthenticateToken(ctx, token); err != nil {
		t.Fatalf("keyed token did not authenticate: %v", err)
	}
	legacy := sha256.Sum256([]byte(token))
	if _, err := q.GetAuthSession(ctx, hex.EncodeToString(legacy[:])); err == nil {
		t.Fatal("new login unexpectedly stored the legacy bare-SHA256 token hash")
	}

	// Rows created before TU_SESSION_SECRET keyed the digest remain valid
	// until expiry, so upgrades do not forcibly log every operator out.
	legacyToken := "legacy-token"
	legacySum := sha256.Sum256([]byte(legacyToken))
	u, err := q.GetUserByName(ctx, "admin")
	if err != nil {
		t.Fatalf("user: %v", err)
	}
	if _, err := q.CreateAuthSession(ctx, gen.CreateAuthSessionParams{
		UserID: u.ID, TokenHash: hex.EncodeToString(legacySum[:]),
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("legacy row: %v", err)
	}
	if _, err := svc.AuthenticateToken(ctx, legacyToken); err != nil {
		t.Fatalf("legacy token did not authenticate: %v", err)
	}
	svc.Logout(ctx, legacyToken)
	if _, err := svc.AuthenticateToken(ctx, legacyToken); err == nil {
		t.Fatal("legacy token still authenticated after logout")
	}
}
