package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

type handlerOIDCProvisioner struct {
	user *domain.User
	err  error
}

func (p *handlerOIDCProvisioner) ProvisionOIDCUser(_ context.Context, _ repository.OIDCProvisionInput) (*repository.OIDCProvisionResult, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &repository.OIDCProvisionResult{User: p.user, Created: true}, nil
}

func newHandlerOIDCIdP(t *testing.T, email string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, err)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 srv.URL,
				"authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint":         srv.URL + "/token",
				"jwks_uri":               srv.URL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA", "use": "sig", "kid": "k1", "alg": "RS256",
					"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
				}},
			})
		case "/token":
			// Use the authorization nonce as the mock code so concurrent logins are independent.
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss":            srv.URL,
				"sub":            "oidc-sub-1",
				"aud":            "mesh-client",
				"exp":            time.Now().Add(time.Minute).Unix(),
				"nonce":          r.FormValue("code"),
				"email":          email,
				"email_verified": true,
				"name":           "SSO User",
			})
			tok.Header["kid"] = "k1"
			signed, serr := tok.SignedString(key)
			require.NoError(t, serr)
			_ = json.NewEncoder(w).Encode(map[string]any{"id_token": signed})
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func newHandlerOIDCFixture(t *testing.T, prov repository.OIDCProvisioner) (*OIDCSSOHandler, *echo.Echo) {
	t.Helper()
	issuer := newHandlerOIDCIdP(t, "sso@example.com")
	userRepo := newAuthTestUserRepo()
	authSvc := auth.NewService(userRepo, newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "handler-secret")
	ssoSvc := auth.NewOIDCSSOService(auth.OIDCSSOConfig{
		Issuer:      issuer,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		DisplayName: "Acme SSO",
		JWTSecret:   "handler-secret",
	}, authSvc, prov)
	return NewOIDCSSOHandler(ssoSvc, authSvc), echo.New()
}

func oidcCallbackRequest(loc *url.URL) *http.Request {
	query := url.Values{"state": {loc.Query().Get("state")}, "code": {loc.Query().Get("nonce")}}
	return httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?"+query.Encode(), http.NoBody)
}

func findCookieByName(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestOIDCSSOHandler_LoginAndCallbackFlow(t *testing.T) {
	u := &domain.User{ID: uuid.New(), Email: "sso@example.com", Name: "SSO User", IsActive: true}
	h, e := newHandlerOIDCFixture(t, &handlerOIDCProvisioner{user: u})

	// Reject open redirect on login.
	badReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?next=https://evil.example", http.NoBody)
	badRec := httptest.NewRecorder()
	require.NoError(t, h.Login(e.NewContext(badReq, badRec)))
	assert.Equal(t, http.StatusBadRequest, badRec.Code)

	// Login redirects to IdP and sets HttpOnly SameSite=Lax tx cookie.
	loginReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?next=/dashboard", http.NoBody)
	loginReq.Host = "localhost:8005"
	loginRec := httptest.NewRecorder()
	require.NoError(t, h.Login(e.NewContext(loginReq, loginRec)))
	assert.Equal(t, http.StatusFound, loginRec.Code)

	txCookie := findCookieByName(loginRec, oidcTxCookieName)
	require.NotNil(t, txCookie)
	assert.True(t, txCookie.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, txCookie.SameSite)
	assert.Equal(t, oidcTxCookiePath, txCookie.Path)

	loc, err := url.Parse(loginRec.Header().Get("Location"))
	require.NoError(t, err)

	// Callback sets refresh cookie, clears tx cookie, redirects without leaking tokens in URL.
	cbReq := oidcCallbackRequest(loc)
	cbReq.Host = "localhost:8005"
	cbReq.AddCookie(txCookie)
	cbRec := httptest.NewRecorder()
	require.NoError(t, h.Callback(e.NewContext(cbReq, cbRec)))
	assert.Equal(t, http.StatusFound, cbRec.Code)
	assert.Equal(t, "/dashboard", cbRec.Header().Get("Location"))
	assert.NotContains(t, cbRec.Header().Get("Location"), "token")

	cleared := findCookieByName(cbRec, oidcTxCookieName)
	require.NotNil(t, cleared)
	assert.Equal(t, -1, cleared.MaxAge)
	ref := findCookieByName(cbRec, refreshCookieName)
	require.NotNil(t, ref)
	assert.NotEmpty(t, ref.Value)

	// IdP error redirect does not reflect untrusted error text.
	errReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?error=access_denied&error_description=<script>alert(1)</script>", http.NoBody)
	errRec := httptest.NewRecorder()
	require.NoError(t, h.Callback(e.NewContext(errReq, errRec)))
	assert.Equal(t, http.StatusFound, errRec.Code)
	assert.Equal(t, "/login?error=sso_denied", errRec.Header().Get("Location"))
}

func TestOIDCSSOHandler_CallbackInviteRedirect(t *testing.T) {
	u := &domain.User{ID: uuid.New(), Email: "sso@example.com", Name: "SSO User", IsActive: true}
	h, e := newHandlerOIDCFixture(t, &handlerOIDCProvisioner{user: u})

	loginReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?invite=inv_123", http.NoBody)
	loginReq.Host = "localhost:8005"
	loginRec := httptest.NewRecorder()
	require.NoError(t, h.Login(e.NewContext(loginReq, loginRec)))
	txCookie := findCookieByName(loginRec, oidcTxCookieName)
	loc, _ := url.Parse(loginRec.Header().Get("Location"))

	cbReq := oidcCallbackRequest(loc)
	cbReq.Host = "localhost:8005"
	cbReq.AddCookie(txCookie)
	cbRec := httptest.NewRecorder()
	require.NoError(t, h.Callback(e.NewContext(cbReq, cbRec)))
	assert.Equal(t, http.StatusFound, cbRec.Code)
	assert.Equal(t, "/accept-invite/inv_123", cbRec.Header().Get("Location"))
}

func TestOIDCSSOHandler_DisabledMissingCookieAndErrorMapping(t *testing.T) {
	e := echo.New()

	// Nil SSO service returns 404 on Login and redirects sso_unavailable on Callback.
	nilH := NewOIDCSSOHandler(nil, nil)
	loginRec := httptest.NewRecorder()
	require.NoError(t, nilH.Login(e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login", http.NoBody), loginRec)))
	assert.Equal(t, http.StatusNotFound, loginRec.Code)

	cbRec := httptest.NewRecorder()
	require.NoError(t, nilH.Callback(e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback", http.NoBody), cbRec)))
	assert.Equal(t, http.StatusFound, cbRec.Code)
	assert.Equal(t, "/login?error=sso_unavailable", cbRec.Header().Get("Location"))

	// Login returns 502 when discovery fails.
	badDisc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(badDisc.Close)
	secret := make([]byte, 32)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	authSvc := auth.NewService(newAuthTestUserRepo(), newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, base64.RawURLEncoding.EncodeToString(secret))
	badSSO := auth.NewOIDCSSOService(auth.OIDCSSOConfig{
		Issuer:      badDisc.URL,
		ClientID:    "mesh-client",
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
		JWTSecret:   base64.RawURLEncoding.EncodeToString(secret),
	}, authSvc, &handlerOIDCProvisioner{})
	badH := NewOIDCSSOHandler(badSSO, authSvc)
	badRec := httptest.NewRecorder()
	require.NoError(t, badH.Login(e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login", http.NoBody), badRec)))
	assert.Equal(t, http.StatusBadGateway, badRec.Code)

	// Callback without tx cookie redirects sso_invalid_state.
	noCookieRec := httptest.NewRecorder()
	require.NoError(t, badH.Callback(e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=c&state=s", http.NoBody), noCookieRec)))
	assert.Equal(t, "/login?error=sso_invalid_state", noCookieRec.Header().Get("Location"))

	// Callback maps provisioner failure into error redirect query.
	u := &domain.User{ID: uuid.New(), Email: "sso@example.com", Name: "SSO User", IsActive: true}
	prov := &handlerOIDCProvisioner{user: u}
	h, he := newHandlerOIDCFixture(t, prov)
	lReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login", http.NoBody)
	lRec := httptest.NewRecorder()
	require.NoError(t, h.Login(he.NewContext(lReq, lRec)))
	txCookie := findCookieByName(lRec, oidcTxCookieName)
	loc, err := url.Parse(lRec.Header().Get("Location"))
	require.NoError(t, err)

	prov.err = errors.New("boom")
	cReq := oidcCallbackRequest(loc)
	cReq.AddCookie(txCookie)
	cRec := httptest.NewRecorder()
	require.NoError(t, h.Callback(he.NewContext(cReq, cRec)))
	assert.Equal(t, http.StatusFound, cRec.Code)
	assert.Equal(t, "/login?error=sso_failed", cRec.Header().Get("Location"))

	// Callback redirects to /login?error=sso_owner_not_allowed when owner does not match AllowedOwner.
	issuer := newHandlerOIDCIdP(t, "sso@example.com")
	ownerAuthSvc := auth.NewService(newAuthTestUserRepo(), newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "handler-secret")
	ownerProv := &handlerOIDCProvisioner{user: u}
	ownerSSO := auth.NewOIDCSSOService(auth.OIDCSSOConfig{
		Issuer:       issuer,
		ClientID:     "mesh-client",
		RedirectURL:  "http://localhost:8005/api/v1/auth/oidc/callback",
		DisplayName:  "Acme SSO",
		JWTSecret:    "handler-secret",
		AllowedOwner: "org_a",
	}, ownerAuthSvc, ownerProv)
	ownerH := NewOIDCSSOHandler(ownerSSO, ownerAuthSvc)
	ownerE := echo.New()
	olReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login", http.NoBody)
	olRec := httptest.NewRecorder()
	require.NoError(t, ownerH.Login(ownerE.NewContext(olReq, olRec)))
	ownerTxCookie := findCookieByName(olRec, oidcTxCookieName)
	ownerLoc, err := url.Parse(olRec.Header().Get("Location"))
	require.NoError(t, err)
	ocReq := oidcCallbackRequest(ownerLoc)
	ocReq.AddCookie(ownerTxCookie)
	ocRec := httptest.NewRecorder()
	require.NoError(t, ownerH.Callback(ownerE.NewContext(ocReq, ocRec)))
	assert.Equal(t, http.StatusFound, ocRec.Code)
	assert.Equal(t, "/login?error=sso_owner_not_allowed", ocRec.Header().Get("Location"))

	// Exhaustive mapOIDCCallbackError check.
	assert.Equal(t, "sso_invalid_state", mapOIDCCallbackError(auth.ErrOIDCInvalidState))
	assert.Equal(t, "sso_exchange_failed", mapOIDCCallbackError(auth.ErrOIDCExchangeFailed))
	assert.Equal(t, "sso_invalid_token", mapOIDCCallbackError(auth.ErrOIDCInvalidToken))
	assert.Equal(t, "sso_invalid_token", mapOIDCCallbackError(auth.ErrOIDCMissingEmail))
	assert.Equal(t, "sso_email_conflict", mapOIDCCallbackError(auth.ErrOIDCEmailConflict))
	assert.Equal(t, "sso_owner_not_allowed", mapOIDCCallbackError(auth.ErrOIDCOwnerNotAllowed))
	assert.Equal(t, "sso_account_inactive", mapOIDCCallbackError(auth.ErrUserInactive))
	assert.Equal(t, "sso_failed", mapOIDCCallbackError(errors.New("other")))
}
