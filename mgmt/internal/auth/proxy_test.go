package auth_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/piwi3910/nexora/mgmt/internal/auth"
	"github.com/piwi3910/nexora/mgmt/internal/store/storetest"
)

func newProxyKey(t *testing.T) (ed25519.PrivateKey, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func signToken(t *testing.T, alg jose.SignatureAlgorithm, key any, claims map[string]any) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(s).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func proxyClaims(override map[string]any) map[string]any {
	now := time.Now().Unix()
	c := map[string]any{"aud": "nexora", "sub": "u-1", "preferred_username": "pat", "name": "Pat", "email": "pat@example.net",
		"role": "operator", "iat": now, "exp": now + 60}
	for k, v := range override {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

func proxied(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestProxySignIn(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	priv, pub := newProxyKey(t)
	other, otherPub := newProxyKey(t)
	file := filepath.Join(t.TempDir(), "proxy.pem")
	if err := os.WriteFile(file, pub, 0o600); err != nil {
		t.Fatal(err)
	}
	svc := auth.NewService(st, false)
	svc.ProxyKeyFile = file
	signIn := func(override map[string]any) (auth.Principal, error) {
		return svc.Authenticate(ctx, proxied(signToken(t, jose.EdDSA, priv, proxyClaims(override))))
	}

	// A page's first requests arrive together: all succeed as one user.
	var wg sync.WaitGroup
	ids, errs := make([]string, 8), make([]error, 8)
	tok := signToken(t, jose.EdDSA, priv, proxyClaims(nil))
	for i := range ids {
		wg.Go(func() {
			p, err := svc.Authenticate(ctx, proxied(tok))
			ids[i], errs[i] = p.UserID, err
		})
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("concurrent first sign-in: ids %v errs %v", ids, errs)
		}
	}

	// The role follows the token both ways; the user and its username stay.
	for _, role := range []string{"admin", "viewer"} {
		p, err := signIn(map[string]any{"role": role, "preferred_username": "renamed"})
		if err != nil || string(p.Role) != role || p.UserID != ids[0] || p.Username != "pat" {
			t.Fatalf("role %s: %+v %v", role, p, err)
		}
		if a := p.Actor(); a.Type != "user" || a.Name != "pat" {
			t.Fatalf("audit actor %+v", a)
		}
	}
	if p, err := signIn(map[string]any{"sub": "u-2"}); err != nil || p.Username != "pat-proxy" || p.UserID == ids[0] {
		t.Fatalf("second user with a taken name: %+v %v", p, err)
	}

	now := time.Now().Unix()
	for name, tok := range map[string]string{
		"other key":      signToken(t, jose.EdDSA, other, proxyClaims(nil)),
		"public as hmac": signToken(t, jose.HS256, pub, proxyClaims(nil)),
		"alg none":       "eyJhbGciOiJub25lIn0.eyJhdWQiOiJuZXhvcmEiLCJzdWIiOiJ1LTEifQ.",
		"garbage":        "abc",
		"wrong audience": signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"aud": "other"})),
		"no audience":    signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"aud": nil})),
		"expired":        signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"iat": now - 200, "exp": now - 100})),
		"from future":    signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"iat": now + 100, "exp": now + 200})),
		"no expiry":      signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"exp": nil})),
		"no issue time":  signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"iat": nil})),
		"long-lived":     signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"exp": now + 3600})),
		"no subject":     signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"sub": nil})),
		"bad username":   signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"preferred_username": "a b"})),
		"unknown role":   signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"role": "root"})),
		"no role":        signToken(t, jose.EdDSA, priv, proxyClaims(map[string]any{"role": nil})),
	} {
		if p, err := svc.Authenticate(ctx, proxied(tok)); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: %+v %v, want ErrUnauthenticated", name, p, err)
		}
	}

	// Both keys during a rotation, without a restart; then only the new one.
	otherTok := signToken(t, jose.EdDSA, other, proxyClaims(nil))
	if err := os.WriteFile(file, append(append([]byte{}, pub...), otherPub...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{tok, otherTok} {
		if _, err := svc.Authenticate(ctx, proxied(tok)); err != nil {
			t.Fatalf("during rotation: %v", err)
		}
	}
	if err := os.WriteFile(file, otherPub, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, proxied(tok)); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("old key after rotation: %v", err)
	}

	if _, err := st.Pool.Exec(ctx, "update users set disabled = true where proxy_subject = 'u-1'"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, proxied(otherTok)); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("disabled user: %v", err)
	}

	// Proxy users neither complete first-run setup nor sign in with a password.
	if required, err := svc.SetupRequired(ctx); err != nil || !required {
		t.Fatalf("setup required = %t, %v", required, err)
	}
	if _, _, err := svc.Login(ctx, "pat-proxy", "correct horse battery", "192.0.2.1"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("password login: %v", err)
	}
	// Off unless configured.
	if _, err := auth.NewService(st, false).Authenticate(ctx, proxied(otherTok)); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("proxy sign-in while off: %v", err)
	}
}

func TestLoadProxyKeysRejects(t *testing.T) {
	_, pub := newProxyKey(t)
	for name, data := range map[string]string{
		"empty": "", "text": "nope", "wrong block": strings.ReplaceAll(string(pub), "PUBLIC KEY", "PRIVATE KEY"),
	} {
		file := filepath.Join(t.TempDir(), "k.pem")
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.LoadProxyKeys(file); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
