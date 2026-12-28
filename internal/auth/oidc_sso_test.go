package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

type mockOIDCIdP struct {
	server *httptest.Server
	mu     sync.Mutex

	rsaKey      *rsa.PrivateKey
	rsaKid      string
	ecKey       *ecdsa.PrivateKey
	ecKid       string
	jwksHits    atomic.Int32
	discHits    atomic.Int32
	lastForm    url.Values
	tokenError  int
	customJWT   string
	makeClaims  func(nonce string) jwt.MapClaims
	useES256    bool
	overrideIss string
}

func newMockOIDCIdP(t *testing.T) *mockOIDCIdP {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	idp := &mockOIDCIdP{
		rsaKey: rsaKey,
		rsaKid: "rsa-1",
		ecKey:  ecKey,
		ecKid:  "ec-1",
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		idp.discHits.Add(1)
		idp.mu.Lock()
		iss := idp.server.URL
		if idp.overrideIss != "" {
			iss = idp.overrideIss
		}
		idp.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 iss,
			"authorization_endpoint": idp.server.URL + "/authorize",
			"token_endpoint":         idp.server.URL + "/token",
			"jwks_uri":               idp.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		idp.jwksHits.Add(1)
		idp.mu.Lock()
		rk, rkid := idp.rsaKey, idp.rsaKid
		ek, ekid := idp.ecKey, idp.ecKid
		idp.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"use": "sig",
					"kid": rkid,
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(rk.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rk.E)).Bytes()),
				},
				{
					"kty": "EC",
					"use": "sig",
					"kid": ekid,
					"alg": "ES256",
					"crv": "P-256",
					"x":   base64.RawURLEncoding.EncodeToString(ek.X.Bytes()),
					"y":   base64.RawURLEncoding.EncodeToString(ek.Y.Bytes()),
				},
			},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		idp.mu.Lock()
		idp.lastForm = r.PostForm
		code := idp.tokenError
		custom := idp.customJWT
		useEC := idp.useES256
		mc := idp.makeClaims
		rk, rkid := idp.rsaKey, idp.rsaKid
		ek, ekid := idp.ecKey, idp.ecKid
		idp.mu.Unlock()

		if code != 0 {
			w.WriteHeader(code)
			return
		}
		if custom != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id_token": custom})
			return
		}
		nonce := r.Header.Get("X-Test-Nonce")
		if mc == nil {
			mc = func(n string) jwt.MapClaims {
				return jwt.MapClaims{
					"iss":            idp.server.URL,
					"sub":            "user-1",
					"aud":            "mesh-client",
					"exp":            time.Now().Add(5 * time.Minute).Unix(),
					"iat":            time.Now().Unix(),
					"nonce":          n,
					"email":          "Alice@Example.com",
					"email_verified": true,
					"name":           "Alice Example",
				}
			}
		}
		claims := mc(nonce)
		var signed string
		var signErr error
		if useEC {
			tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
			tok.Header["kid"] = ekid
			signed, signErr = tok.SignedString(ek)
		} else {
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
			tok.Header["kid"] = rkid
			signed, signErr = tok.SignedString(rk)
		}
		require.NoError(t, signErr)
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": signed})
	})

	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

type fakeOIDCProvisioner struct {
	mu             sync.Mutex
	usersBySub     map[string]*domain.User
	usersByEmail   map[string]*domain.User
	workspaces     map[uuid.UUID]int
	issuerLinks    map[string]bool
	calls          int
	createdUsers   int
	createdWSCount int
}

func newFakeOIDCProvisioner() *fakeOIDCProvisioner {
	return &fakeOIDCProvisioner{
		usersBySub:   map[string]*domain.User{},
		usersByEmail: map[string]*domain.User{},
		workspaces:   map[uuid.UUID]int{},
		issuerLinks:  map[string]bool{},
	}
}

func (f *fakeOIDCProvisioner) ProvisionOIDCUser(_ context.Context, in repository.OIDCProvisionInput) (*repository.OIDCProvisionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	key := in.Issuer + "\x00" + in.Subject
	if u, ok := f.usersBySub[key]; ok {
		if !u.IsActive {
			return nil, repository.ErrOIDCUserInactive
		}
		return &repository.OIDCProvisionResult{User: u, Created: false}, nil
	}
	if _, ok := f.usersByEmail[in.Email]; ok {
		return nil, repository.ErrOIDCEmailConflict
	}
	hash, err := in.GeneratePasswordHash()
	if err != nil {
		return nil, err
	}
	u := &domain.User{
		ID:           uuid.New(),
		Email:        in.Email,
		PasswordHash: hash,
		Name:         in.Name,
		Username:     in.UsernameCandidate(0),
		IsActive:     true,
	}
	f.usersBySub[key] = u
	f.usersByEmail[in.Email] = u
	f.issuerLinks[u.ID.String()+"\x00"+in.Issuer] = true
	f.createdUsers++
	if in.CreatePersonalWorkspace {
		f.workspaces[u.ID]++
		f.createdWSCount++
	}
	return &repository.OIDCProvisionResult{User: u, Created: true}, nil
}

func newTestAuthService(t *testing.T) *Service {
	t.Helper()
	return NewService(newMockUserRepo(), newMockRefreshTokenRepo(), newMockWorkspaceRepo(), newMockWorkspaceMemberRepo(), "test-jwt-secret")
}

func TestOIDCSSO_PKCE_RS256_ES256_AndConcurrentFirstLogin(t *testing.T) {
	idp := newMockOIDCIdP(t)
	prov := newFakeOIDCProvisioner()
	authSvc := newTestAuthService(t)
	svc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:       idp.server.URL,
		ClientID:     "mesh-client",
		ClientSecret: "client-secret",
		RedirectURL:  "http://localhost:8005/api/v1/auth/oidc/callback",
		Scopes:       []string{"openid", "profile", "email"},
		DisplayName:  "Corp SSO",
		JWTSecret:    "test-jwt-secret",
	}, authSvc, prov, WithOIDCJWKSMinRefresh(0))

	authURL, cookieVal, err := svc.BuildAuthorizationURL(context.Background(), "", "/projects/abc?tab=1")
	require.NoError(t, err)

	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	q := parsed.Query()
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.NotEmpty(t, q.Get("code_challenge"))
	assert.NotEmpty(t, q.Get("state"))
	assert.NotEmpty(t, q.Get("nonce"))

	tx, err := svc.verifyTx(cookieVal)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(tx.CodeVerifier))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), q.Get("code_challenge"))

	idp.mu.Lock()
	idp.makeClaims = func(_ string) jwt.MapClaims {
		return jwt.MapClaims{
			"iss":            idp.server.URL,
			"sub":            "sub-concurrent",
			"aud":            "mesh-client",
			"exp":            time.Now().Add(5 * time.Minute).Unix(),
			"nonce":          tx.Nonce,
			"email":          "Alice@Example.com",
			"email_verified": true,
			"name":           "Alice",
		}
	}
	idp.mu.Unlock()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, tokens, outTx, cerr := svc.CompleteLogin(context.Background(), "auth-code", tx.State, cookieVal)
			if cerr == nil {
				assert.NotEmpty(t, tokens.AccessToken)
				assert.NotEmpty(t, tokens.RefreshToken)
				assert.Equal(t, "/projects/abc?tab=1", outTx.Next)
			}
			errs <- cerr
		}()
	}
	wg.Wait()
	close(errs)
	for cerr := range errs {
		require.NoError(t, cerr)
	}

	assert.Equal(t, 1, prov.createdUsers, "concurrent first logins must create one user")
	assert.Equal(t, 1, prov.createdWSCount, "concurrent first logins must create one personal workspace")
	assert.Equal(t, "client-secret", idp.lastForm.Get("client_secret"))
	assert.Equal(t, tx.CodeVerifier, idp.lastForm.Get("code_verifier"))
	assert.Equal(t, int32(1), idp.discHits.Load(), "discovery should be cached")
	assert.Equal(t, int32(1), idp.jwksHits.Load(), "jwks should be cached")

	// Rotate RSA key and switch to ES256: kid miss must refresh JWKS.
	newEC, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	idp.mu.Lock()
	idp.ecKey = newEC
	idp.ecKid = "ec-2"
	idp.useES256 = true
	idp.mu.Unlock()

	_, _, _, err = svc.CompleteLogin(context.Background(), "auth-code-2", tx.State, cookieVal)
	require.NoError(t, err)
	assert.Equal(t, int32(2), idp.jwksHits.Load(), "kid miss must trigger JWKS refresh")
}

func TestOIDCSSO_ExactIssuer(t *testing.T) {
	idp := newMockOIDCIdP(t)
	issuer := idp.server.URL + "/"
	idp.overrideIss = issuer
	cfg := OIDCSSOConfig{
		Issuer:      idp.server.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   "test-jwt-secret",
	}
	prov := newFakeOIDCProvisioner()
	authSvc := newTestAuthService(t)
	svc := NewOIDCSSOService(cfg, authSvc, prov)
	_, _, err := svc.BuildAuthorizationURL(t.Context(), "", "/")
	require.ErrorContains(t, err, "discovery issuer mismatch")

	cfg.Issuer = issuer
	svc = NewOIDCSSOService(cfg, authSvc, prov)
	_, cookie, err := svc.BuildAuthorizationURL(t.Context(), "", "/")
	require.NoError(t, err)
	tx, err := svc.verifyTx(cookie)
	require.NoError(t, err)
	for _, iss := range []string{idp.server.URL, issuer + " ", issuer} {
		idp.mu.Lock()
		idp.makeClaims = func(string) jwt.MapClaims {
			return jwt.MapClaims{
				"iss": iss, "sub": "u1", "aud": cfg.ClientID, "nonce": tx.Nonce,
				"exp": time.Now().Add(time.Minute).Unix(), "email": "alice@example.com",
			}
		}
		idp.mu.Unlock()
		_, _, _, err = svc.CompleteLogin(t.Context(), "code", tx.State, cookie)
		if iss != issuer {
			require.ErrorIs(t, err, ErrOIDCInvalidToken)
			continue
		}
		require.NoError(t, err)
		require.Contains(t, prov.usersBySub, issuer+"\x00u1")
	}
}

func TestOIDCSSO_SecurityRejections(t *testing.T) {
	idp := newMockOIDCIdP(t)
	prov := newFakeOIDCProvisioner()
	authSvc := newTestAuthService(t)
	now := time.Now()
	svc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      idp.server.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   "test-jwt-secret",
	}, authSvc, prov, WithOIDCClock(func() time.Time { return now }))

	// Open-redirect rejections.
	for _, bad := range []string{"https://evil.example", "//evil.example", "/\\evil.example", "/%5cevil.com", "/%5Cevil.com", "/ok\nfoo", "relative"} {
		_, _, err := svc.BuildAuthorizationURL(context.Background(), "", bad)
		require.ErrorIs(t, err, ErrOIDCInvalidNext, "bad next=%q", bad)
	}
	_, _, err := svc.BuildAuthorizationURL(context.Background(), "../bad/invite", "/")
	require.ErrorIs(t, err, ErrOIDCInvalidInvite)

	_, cookieVal, err := svc.BuildAuthorizationURL(context.Background(), "", "/")
	require.NoError(t, err)
	tx, err := svc.verifyTx(cookieVal)
	require.NoError(t, err)

	// State mismatch and tampered cookie.
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", "wrong-state", cookieVal)
	require.ErrorIs(t, err, ErrOIDCInvalidState)
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal+"x")
	require.ErrorIs(t, err, ErrOIDCInvalidState)

	// Nonce mismatch, wrong issuer, wrong audience, multi-aud without azp, expired exp.
	cases := []struct {
		name   string
		claims jwt.MapClaims
	}{
		{"wrong nonce", jwt.MapClaims{"iss": idp.server.URL, "sub": "u1", "aud": "mesh-client", "exp": now.Add(time.Minute).Unix(), "nonce": "other", "email": "a@example.com"}},
		{"wrong iss", jwt.MapClaims{"iss": "https://other.example.invalid", "sub": "u1", "aud": "mesh-client", "exp": now.Add(time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com"}},
		{"wrong aud", jwt.MapClaims{"iss": idp.server.URL, "sub": "u1", "aud": "other-client", "exp": now.Add(time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com"}},
		{"multi aud bad azp", jwt.MapClaims{"iss": idp.server.URL, "sub": "u1", "aud": []string{"mesh-client", "other"}, "azp": "other", "exp": now.Add(time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com"}},
		{"expired", jwt.MapClaims{"iss": idp.server.URL, "sub": "u1", "aud": "mesh-client", "exp": now.Add(-10 * time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idp.mu.Lock()
			idp.customJWT = ""
			idp.makeClaims = func(string) jwt.MapClaims { return tc.claims }
			idp.mu.Unlock()
			_, _, _, cerr := svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
			require.ErrorIs(t, cerr, ErrOIDCInvalidToken)
		})
	}

	// Reject HS256 token.
	hsTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": idp.server.URL, "sub": "u1", "aud": "mesh-client",
		"exp": now.Add(time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com",
	})
	hsKey := make([]byte, 32)
	_, err = rand.Read(hsKey)
	require.NoError(t, err)
	hsSigned, err := hsTok.SignedString(hsKey)
	require.NoError(t, err)
	idp.mu.Lock()
	idp.customJWT = hsSigned
	idp.mu.Unlock()
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
	require.ErrorIs(t, err, ErrOIDCInvalidToken)

	// Expired tx cookie.
	now = now.Add(15 * time.Minute)
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
	require.ErrorIs(t, err, ErrOIDCInvalidState)

	// Plain HTTP non-loopback issuer refused.
	badSvc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      "http://idp.example.invalid",
		ClientID:    "mesh-client",
		RedirectURL: "https://mesh.example.invalid/api/v1/auth/oidc/callback",
		JWTSecret:   "test-jwt-secret",
	}, authSvc, prov)
	_, _, err = badSvc.BuildAuthorizationURL(context.Background(), "", "/")
	require.Error(t, err)
}

func TestOIDCSSO_InviteSkipsWorkspaceAndUnverifiedEmailConflicts(t *testing.T) {
	idp := newMockOIDCIdP(t)
	prov := newFakeOIDCProvisioner()
	prov.usersByEmail["existing@example.com"] = &domain.User{
		ID: uuid.New(), Email: "existing@example.com", IsActive: true,
	}
	authSvc := newTestAuthService(t)
	svc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      idp.server.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   "test-jwt-secret",
	}, authSvc, prov)

	_, cookieVal, err := svc.BuildAuthorizationURL(context.Background(), "tok_abc123", "/")
	require.NoError(t, err)
	tx, err := svc.verifyTx(cookieVal)
	require.NoError(t, err)

	idp.mu.Lock()
	idp.makeClaims = func(string) jwt.MapClaims {
		return jwt.MapClaims{
			"iss":            idp.server.URL,
			"sub":            "sub-invited",
			"aud":            "mesh-client",
			"exp":            time.Now().Add(time.Minute).Unix(),
			"nonce":          tx.Nonce,
			"email":          "invited@example.com",
			"email_verified": true,
			"name":           "Invited User",
		}
	}
	idp.mu.Unlock()

	_, _, outTx, err := svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
	require.NoError(t, err)
	assert.Equal(t, "tok_abc123", outTx.InviteToken)
	assert.Equal(t, 1, prov.createdUsers)
	assert.Equal(t, 0, prov.createdWSCount, "invite flow must not create a personal workspace")

	// Unverified email matching existing user must fail with conflict.
	idp.mu.Lock()
	idp.makeClaims = func(string) jwt.MapClaims {
		return jwt.MapClaims{
			"iss":            idp.server.URL,
			"sub":            "sub-evil",
			"aud":            "mesh-client",
			"exp":            time.Now().Add(time.Minute).Unix(),
			"nonce":          tx.Nonce,
			"email":          "existing@example.com",
			"email_verified": false,
		}
	}
	idp.mu.Unlock()
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
	require.ErrorIs(t, err, ErrOIDCEmailConflict)
}

func TestOIDCSSO_HTTPSIssuerRejectsLoopbackHTTPEndpoints(t *testing.T) {
	for _, field := range []string{"authorization_endpoint", "token_endpoint", "jwks_uri"} {
		t.Run(field, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/.well-known/openid-configuration" {
					doc := map[string]any{
						"issuer":                 srv.URL,
						"authorization_endpoint": srv.URL + "/authorize",
						"token_endpoint":         srv.URL + "/token",
						"jwks_uri":               srv.URL + "/jwks",
					}
					doc[field] = "http://127.0.0.1:12345/" + field
					_ = json.NewEncoder(w).Encode(doc)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			t.Cleanup(srv.Close)

			svc := NewOIDCSSOService(OIDCSSOConfig{
				Issuer:      srv.URL,
				ClientID:    "mesh-client",
				RedirectURL: "https://mesh.example.invalid/api/v1/auth/oidc/callback",
				JWTSecret:   "test-jwt-secret",
			}, newTestAuthService(t), newFakeOIDCProvisioner(), WithOIDCHTTPClient(srv.Client()))

			_, _, err := svc.BuildAuthorizationURL(context.Background(), "", "/")
			require.Error(t, err)
			assert.Contains(t, err.Error(), field)
		})
	}
}

func TestOIDCSSO_MinorHardening(t *testing.T) {
	// validateEmail rejects display-name form.
	require.Error(t, validateEmail("Display <addr@example.com>"))
	require.NoError(t, validateEmail("addr@example.com"))

	// parseJWKPublicKey rejects even and overflowing RSA exponents.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, err)
	nB64 := base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes())
	_, err = parseJWKPublicKey(jwkKey{Kty: "RSA", N: nB64, E: base64.RawURLEncoding.EncodeToString([]byte{0x04})})
	require.Error(t, err)
	overflow := new(big.Int).Lsh(big.NewInt(1), 65)
	_, err = parseJWKPublicKey(jwkKey{Kty: "RSA", N: nB64, E: base64.RawURLEncoding.EncodeToString(overflow.Bytes())})
	require.Error(t, err)

	// getJWKS updates cooldown even on failed refresh.
	var hits atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jwks" {
			hits.Add(1)
			if s := status.Load(); s != http.StatusOK {
				w.WriteHeader(int(s))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA", "use": "sig", "kid": "k1", "alg": "RS256",
					"n": nB64,
					"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
				}},
			})
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Unix(1_800_000_000, 0)
	svc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      srv.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   "test-jwt-secret",
	}, newTestAuthService(t), newFakeOIDCProvisioner(),
		WithOIDCClock(func() time.Time { return now }),
		WithOIDCJWKSMinRefresh(10*time.Second),
	)
	_, _, err = svc.getJWKS(context.Background(), srv.URL+"/jwks", false)
	require.NoError(t, err)
	assert.Equal(t, int32(1), hits.Load())

	// Fail on forced refresh, then confirm cooldown suppresses immediate retry.
	status.Store(http.StatusInternalServerError)
	now = now.Add(15 * time.Second)
	_, _, err = svc.getJWKS(context.Background(), srv.URL+"/jwks", true)
	require.Error(t, err)
	assert.Equal(t, int32(2), hits.Load())

	now = now.Add(2 * time.Second)
	_, refreshed, err := svc.getJWKS(context.Background(), srv.URL+"/jwks", true)
	require.NoError(t, err)
	assert.False(t, refreshed)
	assert.Equal(t, int32(2), hits.Load(), "failed refresh must still trigger cooldown")

	// verifyIDToken uses injected clock for exp/nbf.
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":   srv.URL,
		"sub":   "u1",
		"aud":   "mesh-client",
		"nbf":   now.Add(-time.Minute).Unix(),
		"exp":   now.Add(5 * time.Minute).Unix(),
		"nonce": "n1",
		"email": "a@example.com",
	})
	tok.Header["kid"] = "k1"
	signed, err := tok.SignedString(rsaKey)
	require.NoError(t, err)
	doc := &OIDCDiscoveryDoc{Issuer: srv.URL, JWKSURI: srv.URL + "/jwks"}
	_, err = svc.verifyIDToken(context.Background(), doc, signed, "n1")
	require.NoError(t, err)

	// Advance injected clock past exp.
	now = now.Add(10 * time.Minute)
	_, err = svc.verifyIDToken(context.Background(), doc, signed, "n1")
	require.ErrorIs(t, err, ErrOIDCInvalidToken)
}

type stubOIDCProvisioner struct {
	res *repository.OIDCProvisionResult
	err error
}

func (p stubOIDCProvisioner) ProvisionOIDCUser(context.Context, repository.OIDCProvisionInput) (*repository.OIDCProvisionResult, error) {
	return p.res, p.err
}

func randomTestSecret(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(b)
}

func signRawTx(svc *OIDCSSOService, payload []byte) string {
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, svc.txKey)
	_, _ = mac.Write([]byte(encoded))
	return encoded + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestOIDCSSO_ErrorBranchesAndHelpers(t *testing.T) {
	idp := newMockOIDCIdP(t)
	authSvc := newTestAuthService(t)
	secret := randomTestSecret(t)
	now := time.Unix(1_800_000_000, 0)

	svc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      idp.server.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   secret,
	}, authSvc, newFakeOIDCProvisioner(), WithOIDCClock(func() time.Time { return now }))

	// DisplayName default and default CheckRedirect refuses redirects.
	assert.Equal(t, "SSO", svc.DisplayName())
	assert.ErrorIs(t, svc.httpClient.CheckRedirect(nil, nil), http.ErrUseLastResponse)

	// SanitizeNextPath and ValidInviteToken boundary cases.
	got, ok := SanitizeNextPath("")
	assert.True(t, ok)
	assert.Equal(t, "/", got)
	_, ok = SanitizeNextPath("/" + strings.Repeat("a", oidcMaxNextLen))
	assert.False(t, ok)
	_, ok = SanitizeNextPath("/%ZZ")
	assert.False(t, ok)
	assert.False(t, ValidInviteToken(""))
	assert.False(t, ValidInviteToken(strings.Repeat("a", oidcMaxInviteLen+1)))

	// validateOIDCURL error branches.
	require.Error(t, validateOIDCURL("/relative", true))
	require.Error(t, validateOIDCURL("ftp://idp.example.invalid", true))
	require.Error(t, validateOIDCURL("http://idp.example.invalid", true))

	// verifyTx malformed inputs.
	for _, badCookie := range []string{
		"no-dot",
		".sig",
		"a.b.c",
		"abc.!!!",
		signRawTx(svc, []byte("{bad-json")),
		signRawTx(svc, []byte(`{"state":"","nonce":"n","code_verifier":"v","expires_at":9999999999}`)),
	} {
		_, err := svc.verifyTx(badCookie)
		require.ErrorIs(t, err, ErrOIDCInvalidState)
	}
	badB64Encoded := "!!!"
	mac := hmac.New(sha256.New, svc.txKey)
	_, _ = mac.Write([]byte(badB64Encoded))
	_, err := svc.verifyTx(badB64Encoded + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	require.ErrorIs(t, err, ErrOIDCInvalidState)

	// Helper to mint a valid signed cookie for CompleteLogin checks.
	_, cookieVal, err := svc.BuildAuthorizationURL(context.Background(), "", "/")
	require.NoError(t, err)
	tx, err := svc.verifyTx(cookieVal)
	require.NoError(t, err)

	// Empty authorization code fails with ErrOIDCExchangeFailed.
	_, _, _, err = svc.CompleteLogin(context.Background(), "   ", tx.State, cookieVal)
	require.ErrorIs(t, err, ErrOIDCExchangeFailed)

	// Token endpoint non-200 fails with ErrOIDCExchangeFailed.
	idp.mu.Lock()
	idp.tokenError = http.StatusBadGateway
	idp.mu.Unlock()
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
	require.ErrorIs(t, err, ErrOIDCExchangeFailed)
	idp.mu.Lock()
	idp.tokenError = 0
	idp.mu.Unlock()

	// CompleteLogin missing email claim.
	idp.mu.Lock()
	idp.makeClaims = func(string) jwt.MapClaims {
		return jwt.MapClaims{
			"iss":   idp.server.URL,
			"sub":   "u1",
			"aud":   "mesh-client",
			"exp":   now.Add(time.Minute).Unix(),
			"nonce": tx.Nonce,
		}
	}
	idp.mu.Unlock()
	_, _, _, err = svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
	require.ErrorIs(t, err, ErrOIDCMissingEmail)

	// CompleteLogin azp mismatch (single audience) and empty sub.
	for _, tc := range []struct {
		name   string
		claims jwt.MapClaims
	}{
		{"single aud azp mismatch", jwt.MapClaims{"iss": idp.server.URL, "sub": "u1", "aud": "mesh-client", "azp": "other-client", "exp": now.Add(time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com"}},
		{"empty sub", jwt.MapClaims{"iss": idp.server.URL, "sub": "", "aud": "mesh-client", "exp": now.Add(time.Minute).Unix(), "nonce": tx.Nonce, "email": "a@example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp.mu.Lock()
			idp.makeClaims = func(string) jwt.MapClaims { return tc.claims }
			idp.mu.Unlock()
			_, _, _, cerr := svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
			require.ErrorIs(t, cerr, ErrOIDCInvalidToken)
		})
	}

	// Restore valid claims and cover provisioner error branches.
	idp.mu.Lock()
	idp.makeClaims = func(string) jwt.MapClaims {
		return jwt.MapClaims{
			"iss":   idp.server.URL,
			"sub":   "u1",
			"aud":   "mesh-client",
			"exp":   now.Add(time.Minute).Unix(),
			"nonce": tx.Nonce,
			"email": "a@example.com",
		}
	}
	idp.mu.Unlock()

	for _, tc := range []struct {
		name string
		prov repository.OIDCProvisioner
		want error
	}{
		{"nil provisioner", nil, nil},
		{"inactive user", stubOIDCProvisioner{err: repository.ErrOIDCUserInactive}, ErrUserInactive},
		{"generic error", stubOIDCProvisioner{err: errors.New("db down")}, nil},
		{"empty result", stubOIDCProvisioner{res: &repository.OIDCProvisionResult{}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc.provisioner = tc.prov
			_, _, _, cerr := svc.CompleteLogin(context.Background(), "code", tx.State, cookieVal)
			require.Error(t, cerr)
			if tc.want != nil {
				require.ErrorIs(t, cerr, tc.want)
			}
		})
	}

	// CompleteLogin when discovery fails.
	brokenDisc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(brokenDisc.Close)
	brokenSvc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      brokenDisc.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   secret,
	}, authSvc, newFakeOIDCProvisioner(), WithOIDCClock(func() time.Time { return now }))
	_, brokenCookie, err := svc.BuildAuthorizationURL(context.Background(), "", "/")
	require.NoError(t, err)
	brokenTx, err := brokenSvc.verifyTx(brokenCookie)
	require.NoError(t, err)
	_, _, _, err = brokenSvc.CompleteLogin(context.Background(), "code", brokenTx.State, brokenCookie)
	require.ErrorIs(t, err, ErrOIDCExchangeFailed)
}

func TestOIDCSSO_DiscoveryExchangeJWKSAndSelectBranches(t *testing.T) {
	authSvc := newTestAuthService(t)
	secret := randomTestSecret(t)

	// Discovery: non-200, bad JSON, issuer mismatch.
	var discMode atomic.Int32
	var discSrv *httptest.Server
	discSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch discMode.Load() {
		case 0:
			w.WriteHeader(http.StatusInternalServerError)
		case 1:
			_, _ = w.Write([]byte("{not-json"))
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 "http://127.0.0.1:1/wrong",
				"authorization_endpoint": discSrv.URL + "/a",
				"token_endpoint":         discSrv.URL + "/t",
				"jwks_uri":               discSrv.URL + "/j",
			})
		}
	}))
	t.Cleanup(discSrv.Close)
	discSvc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      discSrv.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   secret,
	}, authSvc, newFakeOIDCProvisioner())
	for _, mode := range []int32{0, 1, 2} {
		discMode.Store(mode)
		_, err := discSvc.getDiscovery(context.Background())
		require.Error(t, err)
	}

	// exchangeCode: invalid endpoint URL, malformed JSON, missing id_token.
	var tokMode atomic.Int32
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if tokMode.Load() == 0 {
			_, _ = w.Write([]byte("{not-json"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": "  "})
	}))
	t.Cleanup(tokSrv.Close)
	tokSvc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      tokSrv.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   secret,
	}, authSvc, newFakeOIDCProvisioner())
	_, err := tokSvc.exchangeCode(context.Background(), "ftp://bad.invalid/token", "c", "v")
	require.Error(t, err)
	tokMode.Store(0)
	_, err = tokSvc.exchangeCode(context.Background(), tokSrv.URL+"/token", "c", "v")
	require.Error(t, err)
	tokMode.Store(1)
	_, err = tokSvc.exchangeCode(context.Background(), tokSrv.URL+"/token", "c", "v")
	require.Error(t, err)

	// getJWKS: invalid URL, malformed JSON, only enc/unsupported keys.
	var jwksMode atomic.Int32
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch jwksMode.Load() {
		case 0:
			_, _ = w.Write([]byte("{not-json"))
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{"kty": "RSA", "use": "enc", "kid": "e1"},
					{"kty": "OKP", "use": "sig", "kid": "o1"},
				},
			})
		}
	}))
	t.Cleanup(jwksSrv.Close)
	jwksSvc := NewOIDCSSOService(OIDCSSOConfig{
		Issuer:      jwksSrv.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   secret,
	}, authSvc, newFakeOIDCProvisioner(), WithOIDCJWKSMinRefresh(0))
	_, _, err = jwksSvc.getJWKS(context.Background(), "ftp://bad.invalid/jwks", false)
	require.Error(t, err)
	jwksMode.Store(0)
	_, _, err = jwksSvc.getJWKS(context.Background(), jwksSrv.URL+"/jwks", true)
	require.Error(t, err)
	jwksMode.Store(1)
	_, _, err = jwksSvc.getJWKS(context.Background(), jwksSrv.URL+"/jwks", true)
	require.Error(t, err)

	// verifyIDToken surfaces getJWKS error.
	_, err = jwksSvc.verifyIDToken(context.Background(), &OIDCDiscoveryDoc{Issuer: jwksSrv.URL, JWKSURI: jwksSrv.URL + "/jwks"}, "tok", "n")
	require.ErrorIs(t, err, ErrOIDCInvalidToken)

	// selectJWK branches.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = selectJWK([]cachedJWK{{kid: "k1", alg: "RS256", key: &rsaKey.PublicKey}}, "k1", "ES256")
	require.Error(t, err)
	gotKey, err := selectJWK([]cachedJWK{
		{kid: "r1", alg: "RS256", key: &rsaKey.PublicKey},
		{kid: "e1", alg: "ES256", key: &ecKey.PublicKey},
	}, "", "RS256")
	require.NoError(t, err)
	assert.Equal(t, &rsaKey.PublicKey, gotKey)
	gotKey, err = selectJWK([]cachedJWK{{kid: "e1", alg: "ES256", key: &ecKey.PublicKey}}, "", "ES256")
	require.NoError(t, err)
	assert.Equal(t, &ecKey.PublicKey, gotKey)
	_, err = selectJWK([]cachedJWK{
		{kid: "r1", alg: "RS256", key: &rsaKey.PublicKey},
		{kid: "r2", alg: "RS256", key: &rsaKey.PublicKey},
	}, "", "RS256")
	require.ErrorIs(t, err, errOIDCJWKSKeyNotFound)

	// parseJWKPublicKey error branches (no 2048-bit rsa.GenerateKey).
	shortMod := make([]byte, 128)
	shortMod[0] = 0x80
	shortMod[len(shortMod)-1] = 0x01
	eB64 := base64.RawURLEncoding.EncodeToString([]byte{0x01, 0x00, 0x01})
	badCoord := base64.RawURLEncoding.EncodeToString([]byte{0x01})
	tooLong := base64.RawURLEncoding.EncodeToString(make([]byte, 33))
	for _, k := range []jwkKey{
		{Kty: "RSA", N: "!!!", E: eB64},
		{Kty: "RSA", N: base64.RawURLEncoding.EncodeToString(shortMod), E: "!!!"},
		{Kty: "RSA", N: base64.RawURLEncoding.EncodeToString(shortMod), E: eB64},
		{Kty: "EC", Crv: "P-384", X: badCoord, Y: badCoord},
		{Kty: "EC", Crv: "P-256", X: "!!!", Y: badCoord},
		{Kty: "EC", Crv: "P-256", X: badCoord, Y: "!!!"},
		{Kty: "EC", Crv: "P-256", X: tooLong, Y: badCoord},
		{Kty: "EC", Crv: "P-256", X: badCoord, Y: base64.RawURLEncoding.EncodeToString([]byte{0x02})},
		{Kty: "OKP"},
	} {
		_, perr := parseJWKPublicKey(k)
		require.Error(t, perr, "expected error for k=%+v", k)
	}
}

func TestOIDCSSO_AllowedOwner(t *testing.T) {
	runLogin := func(t *testing.T, allowedOwner string, ownerClaim any, includeOwner bool) (*fakeOIDCProvisioner, error) {
		t.Helper()
		idp := newMockOIDCIdP(t)
		prov := newFakeOIDCProvisioner()
		authSvc := newTestAuthService(t)
		svc := NewOIDCSSOService(OIDCSSOConfig{
			Issuer:       idp.server.URL,
			ClientID:     "mesh-client",
			ClientSecret: "client-secret",
			RedirectURL:  "http://localhost:8005/api/v1/auth/oidc/callback",
			Scopes:       []string{"openid", "profile", "email"},
			DisplayName:  "Corp SSO",
			JWTSecret:    "test-jwt-secret",
			AllowedOwner: allowedOwner,
		}, authSvc, prov)

		_, cookieVal, err := svc.BuildAuthorizationURL(context.Background(), "", "/")
		require.NoError(t, err)
		tx, err := svc.verifyTx(cookieVal)
		require.NoError(t, err)

		idp.mu.Lock()
		idp.makeClaims = func(_ string) jwt.MapClaims {
			claims := jwt.MapClaims{
				"iss":            idp.server.URL,
				"sub":            "sub-owner-test",
				"aud":            "mesh-client",
				"exp":            time.Now().Add(5 * time.Minute).Unix(),
				"nonce":          tx.Nonce,
				"email":          "owner-test@example.com",
				"email_verified": true,
				"name":           "Owner Test",
			}
			if includeOwner {
				claims["owner"] = ownerClaim
			}
			return claims
		}
		idp.mu.Unlock()

		_, _, _, err = svc.CompleteLogin(context.Background(), "auth-code", tx.State, cookieVal)
		return prov, err
	}

	t.Run("disabled allowedOwner accepts missing or any owner including non-string claims", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			owner        any
			includeOwner bool
		}{
			{"missing owner", "", false},
			{"empty owner", "", true},
			{"built-in owner", "built-in", true},
			{"org_a owner", "org_a", true},
			{"object owner", map[string]any{"id": 1}, true},
			{"numeric owner", 42, true},
			{"array owner", []string{"org_a"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prov, err := runLogin(t, "", tc.owner, tc.includeOwner)
				require.NoError(t, err)
				assert.Equal(t, 1, prov.calls)
				assert.Equal(t, 1, prov.createdUsers)
			})
		}
	})

	t.Run("configured allowedOwner accepts matching owner", func(t *testing.T) {
		prov, err := runLogin(t, "  org_a  ", "org_a", true)
		require.NoError(t, err)
		assert.Equal(t, 1, prov.calls)
		assert.Equal(t, 1, prov.createdUsers)
		assert.Equal(t, 1, prov.createdWSCount)
	})

	t.Run("configured allowedOwner rejects built-in, other, empty, missing, and non-string without provisioning", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			owner        any
			includeOwner bool
		}{
			{"built-in", "built-in", true},
			{"other org", "other", true},
			{"empty owner", "", true},
			{"whitespace owner", "   ", true},
			{"missing owner", "", false},
			{"object owner", map[string]any{"id": 1}, true},
			{"numeric owner", 42, true},
			{"array owner", []string{"org_a"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prov, err := runLogin(t, "org_a", tc.owner, tc.includeOwner)
				require.ErrorIs(t, err, ErrOIDCOwnerNotAllowed)
				assert.Equal(t, 0, prov.calls, "ProvisionOIDCUser must not be called when owner is rejected")
				assert.Equal(t, 0, prov.createdUsers)
				assert.Equal(t, 0, prov.createdWSCount)
			})
		}
	})
}

func TestResolveOIDCDisplayName(t *testing.T) {
	const email = "user@example.com"
	for _, tc := range []struct{ label, payload, want string }{
		{"displayName", `{"displayName":" Alex ","name":"Other","given_name":"Other"}`, "Alex"},
		{"name", `{"displayName":"  ","name":" Alice ","given_name":"Other","preferred_username":"alias"}`, "Alice"},
		{"standard parts", `{"name":" USER@example.com ","given_name":" Ana ","family_name":" Kim ","firstName":"Other","preferred_username":"alias"}`, "Ana Kim"},
		{"family only", `{"given_name":null,"family_name":"Kim","firstName":"Other"}`, "Kim"},
		{"camel case", `{"given_name":" ","firstName":" Ana ","lastName":" Kim ","preferred_username":"alias"}`, "Ana Kim"},
		{"first only", `{"firstName":"Ana","lastName":null}`, "Ana"},
		{"preferred", `{"name":"USER@example.com","preferred_username":" alias "}`, "alias"},
		{"email name", `{"name":" USER@example.com ","preferred_username":"User@example.com"}`, "USER@example.com"},
		{"null", `{"displayName":null,"name":null,"given_name":null,"family_name":null,"firstName":null,"lastName":null,"preferred_username":null}`, email},
		{"email fallback", `{"preferred_username":" USER@example.com "}`, email},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var claims oidcIDTokenClaims
			require.NoError(t, json.Unmarshal([]byte(tc.payload), &claims))
			assert.Equal(t, tc.want, resolveOIDCDisplayName(&claims, email))
		})
	}
}
