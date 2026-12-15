// Ref: .teos/sections/09-authn-authz-broker.md
// Cookie sessions over argon2id — single-admin bootstrap via TU_ADMIN_*.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db/gen"
)

const CookieName = "terminu_session"
const sessionTTL = 30 * 24 * time.Hour

// argon2id params (OWASP baseline).
const (
	aTime    = 1
	aMemory  = 64 * 1024
	aThreads = 4
	aKeyLen  = 32
	saltLen  = 16
)

type Service struct {
	q      *gen.Queries
	secret string
}

type Principal struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

func New(q *gen.Queries, sessionSecret string) *Service {
	return &Service{q: q, secret: sessionSecret}
}

// HashPassword returns the $argon2id$ PHC string for TU_ADMIN_PASS_HASH.
func HashPassword(pw string) string {
	salt := make([]byte, saltLen)
	_, _ = rand.Read(salt)
	key := argon2.IDKey([]byte(pw), salt, aTime, aMemory, aThreads, aKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, aMemory, aTime, aThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key))
}

func verify(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		return false
	}
	var mem, t, p uint32
	var v int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &v); err != nil {
		return false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &t, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, mem, uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// Seed creates the first admin when users is empty. TU_ADMIN_PASS_HASH
// preferred; TU_ADMIN_PASSWORD is hashed then discarded (never stored).
func (s *Service) Seed(ctx context.Context, cfg *config.Config) error {
	n, err := s.q.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if cfg.AdminUser == "" {
		return errors.New("TU_ADMIN_USER is required on first boot")
	}
	hash := cfg.AdminPassHash
	if hash == "" && cfg.AdminPassword != "" {
		hash = HashPassword(cfg.AdminPassword)
	}
	if hash == "" {
		return errors.New("TU_ADMIN_USER set but no TU_ADMIN_PASS_HASH/TU_ADMIN_PASSWORD")
	}
	res, err := s.q.CreateUser(ctx, gen.CreateUserParams{
		Username: cfg.AdminUser, PasswordHash: hash, Role: "admin"})
	if err != nil {
		return err
	}
	_ = res
	return nil
}

// dummyHash keeps unknown-user logins on the same argon2 path as real
// ones — a fast return on a missing account is a user-existence oracle.
var (
	dummyHash     string
	dummyHashOnce sync.Once
)

// Login checks credentials and returns a session token.
func (s *Service) Login(ctx context.Context, username, password string) (string, error) {
	u, err := s.q.GetUserByName(ctx, username)
	if err != nil {
		// Verify against a valid-format hash anyway so timing can't
		// distinguish "no such user" from "wrong password".
		dummyHashOnce.Do(func() { dummyHash = HashPassword("terminu-dummy") })
		_ = verify(dummyHash, password)
		return "", errors.New("invalid credentials")
	}
	if !verify(u.PasswordHash, password) {
		return "", errors.New("invalid credentials")
	}
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	token := base64.RawURLEncoding.EncodeToString(tok)
	sum := s.tokenHash(token)
	exp := time.Now().UTC().Add(sessionTTL).Format(time.RFC3339)
	if _, err := s.q.CreateAuthSession(ctx, gen.CreateAuthSessionParams{
		UserID: u.ID, TokenHash: sum, ExpiresAt: exp}); err != nil {
		return "", err
	}
	return token, nil
}

// tokenHash is the stored authenticator fingerprint. The raw bearer token
// never touches SQLite; keying the digest with TU_SESSION_SECRET makes the
// catalogued secret part of the auth surface instead of dead configuration.
func (s *Service) tokenHash(token string) string {
	mac := hmac.New(sha256.New, []byte(s.secret))
	_, _ = mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

func legacyTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Service) Logout(ctx context.Context, token string) {
	_ = s.q.RevokeAuthSession(ctx, s.tokenHash(token))
	// Pre-keyed rows from upgrades are revoked too — logout must not depend
	// on which hash generation issued the cookie.
	_ = s.q.RevokeAuthSession(ctx, legacyTokenHash(token))
}

// Authenticate resolves the cookie to a principal.
func (s *Service) Authenticate(ctx context.Context, r *http.Request) (*Principal, error) {
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return nil, errors.New("unauthorized")
	}
	return s.AuthenticateToken(ctx, c.Value)
}

// AuthenticateToken resolves a raw session token — the WS layer re-checks
// it on live connections so a revoked login stops authorizing input
// (§10 per-message authz, throttled by the caller).
func (s *Service) AuthenticateToken(ctx context.Context, token string) (*Principal, error) {
	row, err := s.q.GetAuthSession(ctx, s.tokenHash(token))
	if err != nil {
		// Upgrade compatibility: pre-keyed deployments stored a bare SHA-256
		// of the bearer token. Accept those rows until they expire or rotate;
		// new login rows are always keyed by TU_SESSION_SECRET.
		row, err = s.q.GetAuthSession(ctx, legacyTokenHash(token))
	}
	if err != nil {
		return nil, errors.New("unauthorized")
	}
	if row.RevokedAt.Valid {
		return nil, errors.New("unauthorized")
	}
	exp, err := time.Parse(time.RFC3339, row.ExpiresAt)
	if err != nil || time.Now().After(exp) {
		return nil, errors.New("unauthorized")
	}
	return &Principal{UserID: row.UserID, Username: row.Username, Role: row.Role}, nil
}

// SetCookie writes the session cookie.
func SetCookie(w http.ResponseWriter, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func ClearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: "", Path: "/", MaxAge: -1,
	})
}

// SystemPrincipal is the audit actor for daemon-initiated execution —
// gate-driven probes have no HTTP request behind them. UserID 0 is no
// user row; audit stores NULL for it.
var SystemPrincipal = &Principal{Username: "system", Role: "admin"}

// NodePrincipal is the audit actor for machine-originated node evidence —
// enrollment exchanges and centrally licensed probe execution have no
// operator request behind them, and "anonymous" is never acceptable for
// security evidence (§09: explicit system/node principal, never a daemon
// fast path). UserID 0 like the system principal — no user row exists.
func NodePrincipal(nodeID string) *Principal {
	return &Principal{Username: "node:" + nodeID, Role: "admin"}
}
