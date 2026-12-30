package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
	"unicode/utf8"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jackc/pgx/v5"

	"github.com/piwi3910/nexora/mgmt/internal/store"
)

// Trusted proxy sign-in: a proxy that already authenticated the user (a firewall embedding the GUI)
// sends "Authorization: Bearer <JWT>" with every request, signed with its Ed25519 key.
const (
	proxyAudience    = "nexora"
	proxyTokenMaxTTL = 5 * time.Minute
	proxyTokenLeeway = 30 * time.Second
	maxProxySubject  = 255
)

type proxyClaims struct {
	jwt.Claims
	Username string `json:"preferred_username"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Role     string `json:"role"`
}

// LoadProxyKeys reads the Ed25519 public keys (PEM, PKIX) of file. Several keys allow rotation.
func LoadProxyKeys(file string) ([]ed25519.PublicKey, error) {
	rest, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var keys []ed25519.PublicKey
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("%s: unexpected PEM block %q, want PUBLIC KEY", file, block.Type)
		}
		k, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		ed, ok := k.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("%s: %T is not an Ed25519 public key", file, k)
		}
		keys = append(keys, ed)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s: no PEM public key", file)
	}
	return keys, nil
}

// verifyProxyToken checks signature, audience and lifetime of token. A token must be short-lived
// because it cannot be revoked.
func verifyProxyToken(keys []ed25519.PublicKey, token string, now time.Time) (proxyClaims, error) {
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		return proxyClaims{}, err
	}
	var c proxyClaims
	err = errors.New("no key")
	for _, k := range keys {
		c = proxyClaims{}
		if err = parsed.Claims(k, &c); err == nil {
			break
		}
	}
	if err != nil {
		return proxyClaims{}, err
	}
	if c.Expiry == nil || c.IssuedAt == nil {
		return proxyClaims{}, errors.New("exp and iat are required")
	}
	if c.Expiry.Time().Sub(c.IssuedAt.Time()) > proxyTokenMaxTTL {
		return proxyClaims{}, fmt.Errorf("lifetime exceeds %s", proxyTokenMaxTTL)
	}
	if err := c.ValidateWithLeeway(jwt.Expected{AnyAudience: jwt.Audience{proxyAudience}, Time: now}, proxyTokenLeeway); err != nil {
		return proxyClaims{}, err
	}
	if c.Subject == "" || len(c.Subject) > maxProxySubject {
		return proxyClaims{}, errors.New("sub is missing or too long")
	}
	if !usernameRE.MatchString(c.Username) {
		return proxyClaims{}, errors.New("preferred_username is not a valid username")
	}
	if _, err := ParseRole(c.Role); err != nil {
		return proxyClaims{}, err
	}
	if utf8.RuneCountInString(c.Name) > maxDisplayNameRunes {
		return proxyClaims{}, fmt.Errorf("name exceeds %d characters", maxDisplayNameRunes)
	}
	return c, nil
}

// authenticateProxy identifies the user named by a trusted proxy's token, creating it on its first
// request. The keys are read per request, so replacing the file rotates them without a restart.
func (s *Service) authenticateProxy(ctx context.Context, token string) (Principal, error) {
	keys, err := LoadProxyKeys(s.ProxyKeyFile)
	if err != nil {
		slog.Error("proxy sign-in keys", "err", err)
		return Principal{}, ErrUnauthenticated
	}
	c, err := verifyProxyToken(keys, token, time.Now())
	if err != nil {
		slog.Info("proxy sign-in refused", "reason", err)
		return Principal{}, ErrUnauthenticated
	}
	u, err := s.proxyUser(ctx, c)
	if err != nil {
		return Principal{}, err
	}
	if u.Disabled {
		return Principal{}, ErrUnauthenticated
	}
	// An interactive user, like one with a session cookie.
	return Principal{Kind: "session", UserID: u.ID, Username: u.Username, Role: u.Role}, nil
}

// proxyUser returns the user with c's subject, writing only when it is new, its claims changed or its
// last sign-in is over an hour old. The username is fixed at creation, so audit entries stay
// attributable; it gets a "-proxy" suffix when another user already has it.
func (s *Service) proxyUser(ctx context.Context, c proxyClaims) (User, error) {
	find := func(q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) (User, error) {
		return ScanUser(q.QueryRow(ctx, "select "+UserColumns+" from users where proxy_subject = $1", c.Subject))
	}
	u, err := find(s.st.Pool)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return User{}, store.MapError(err)
	}
	if err == nil && u.Email == c.Email && u.DisplayName == c.Name && u.Role == Role(c.Role) &&
		u.LastLoginAt != nil && time.Since(*u.LastLoginAt) < time.Hour {
		return u, nil
	}
	err = s.st.InTx(ctx, func(tx pgx.Tx) error {
		// A page sends many requests at once; the lock lets only the first create the user.
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtext('nexora:proxy_user'))"); err != nil {
			return err
		}
		var err error
		if u, err = find(tx); err == nil {
			u, err = ScanUser(tx.QueryRow(ctx, `update users set email = $2, display_name = $3, role = $4, last_login_at = now(),
				updated_at = now(), revision = revision + case when (email, display_name, role) is distinct from ($2, $3, $4) then 1 else 0 end
				where id = $1 returning `+UserColumns, u.ID, c.Email, c.Name, c.Role))
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		name := c.Username
		var taken bool
		if err := tx.QueryRow(ctx, "select exists(select 1 from users where username = $1)", name).Scan(&taken); err != nil {
			return err
		}
		if taken {
			name = name[:min(len(name), 58)] + "-proxy"
		}
		u, err = ScanUser(tx.QueryRow(ctx, `insert into users(username, email, display_name, role, source, proxy_subject, last_login_at)
			values ($1, $2, $3, $4, 'proxy', $5, now()) returning `+UserColumns, name, c.Email, c.Name, c.Role, c.Subject))
		return err
	})
	return u, store.MapError(err)
}
