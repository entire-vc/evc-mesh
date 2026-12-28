package handler

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

// Minimal in-memory repos — just enough to construct a real *auth.Service for
// the handler tests below. Register's happy path (workspace + membership
// creation) is exercised at the service layer already
// (internal/auth/service_test.go); these tests target the HTTP layer for the
// new registration-gate endpoints: GET /auth/config and the closed-registration
// 403 on POST /auth/register.

type authTestUserRepo struct {
	mu       sync.RWMutex
	users    map[uuid.UUID]*domain.User
	countErr error
}

func newAuthTestUserRepo() *authTestUserRepo {
	return &authTestUserRepo{users: make(map[uuid.UUID]*domain.User)}
}
func (r *authTestUserRepo) Create(_ context.Context, u *domain.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users[u.ID] = u
	return nil
}
func (r *authTestUserRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.users[id], nil
}
func (r *authTestUserRepo) GetByEmail(_ context.Context, email string) (*domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, u := range r.users {
		if u.Email == email {
			return u, nil
		}
	}
	return nil, nil
}
func (r *authTestUserRepo) Update(_ context.Context, u *domain.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users[u.ID] = u
	return nil
}
func (r *authTestUserRepo) UsernameExists(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (r *authTestUserRepo) SearchAddableUsers(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.User, error) {
	return nil, nil
}
func (r *authTestUserRepo) GetByUsername(_ context.Context, _ uuid.UUID, _ string) (*domain.User, error) {
	return nil, nil
}
func (r *authTestUserRepo) SearchInWorkspace(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.User, error) {
	return nil, nil
}
func (r *authTestUserRepo) GetByUsernameGlobal(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}
func (r *authTestUserRepo) Count(_ context.Context) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.countErr != nil {
		return 0, r.countErr
	}
	return len(r.users), nil
}

// authTestRefreshTokenRepo is an in-memory RefreshTokenRepository — real
// enough to exercise rotation and reuse detection (RefreshTokens' whole
// point), unlike the previous no-op stub which could never distinguish a
// live token from a revoked or unknown one.
type authTestRefreshTokenRepo struct {
	mu     sync.Mutex
	tokens map[string]*repository.RefreshToken
}

func newAuthTestRefreshTokenRepo() *authTestRefreshTokenRepo {
	return &authTestRefreshTokenRepo{tokens: make(map[string]*repository.RefreshToken)}
}
func (r *authTestRefreshTokenRepo) Create(_ context.Context, userID uuid.UUID, tokenHash string, expiresAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens[tokenHash] = &repository.RefreshToken{UserID: userID, TokenHash: tokenHash, ExpiresAt: expiresAt}
	return nil
}
func (r *authTestRefreshTokenRepo) GetByHash(_ context.Context, tokenHash string) (*repository.RefreshToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tokens[tokenHash], nil
}
func (r *authTestRefreshTokenRepo) RevokeByUserID(_ context.Context, userID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, t := range r.tokens {
		if t.UserID == userID && t.RevokedAt == nil {
			t.RevokedAt = &now
		}
	}
	return nil
}
func (r *authTestRefreshTokenRepo) RevokeByHash(_ context.Context, tokenHash, successorHash string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tokens[tokenHash]
	if !ok || t.RevokedAt != nil {
		return false, nil
	}
	now := time.Now()
	t.RevokedAt = &now
	t.ReplacedByHash = &successorHash
	return true, nil
}
func (r *authTestRefreshTokenRepo) DeleteExpired(_ context.Context) error { return nil }

// authTestWorkspaceRepo is a pure no-op stub: every method returns a zero
// value without touching shared state, so it needs no mutex of its own.
type authTestWorkspaceRepo struct{}

func (r *authTestWorkspaceRepo) Create(_ context.Context, _ *domain.Workspace) error { return nil }
func (r *authTestWorkspaceRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Workspace, error) {
	return nil, nil
}
func (r *authTestWorkspaceRepo) GetBySlug(_ context.Context, _ string) (*domain.Workspace, error) {
	return nil, nil
}
func (r *authTestWorkspaceRepo) Update(_ context.Context, _ *domain.Workspace) error { return nil }
func (r *authTestWorkspaceRepo) Delete(_ context.Context, _ uuid.UUID) error         { return nil }
func (r *authTestWorkspaceRepo) ListByOwner(_ context.Context, _ uuid.UUID) ([]domain.Workspace, error) {
	return nil, nil
}
func (r *authTestWorkspaceRepo) ListForUser(_ context.Context, _ uuid.UUID) ([]domain.Workspace, error) {
	return nil, nil
}

type authTestWorkspaceMemberRepo struct{}

func (authTestWorkspaceMemberRepo) Create(_ context.Context, _ *domain.WorkspaceMember) error {
	return nil
}
func (authTestWorkspaceMemberRepo) GetByWorkspaceAndUser(_ context.Context, _, _ uuid.UUID) (*domain.WorkspaceMember, error) {
	return nil, nil
}
func (authTestWorkspaceMemberRepo) GetRole(_ context.Context, _, _ uuid.UUID) (string, error) {
	return "", nil
}
func (authTestWorkspaceMemberRepo) List(_ context.Context, _ uuid.UUID) ([]domain.WorkspaceMemberWithUser, error) {
	return nil, nil
}
func (authTestWorkspaceMemberRepo) ListWithProjects(_ context.Context, _ uuid.UUID) ([]repository.HumanWithProjects, error) {
	return nil, nil
}
func (authTestWorkspaceMemberRepo) UpdateRole(_ context.Context, _, _ uuid.UUID, _ string) error {
	return nil
}
func (authTestWorkspaceMemberRepo) UpdateProfile(_ context.Context, _, _ uuid.UUID, _ domain.MemberProfileUpdate) (bool, error) {
	return true, nil
}
func (authTestWorkspaceMemberRepo) Delete(_ context.Context, _, _ uuid.UUID) error { return nil }
func (authTestWorkspaceMemberRepo) CountOwners(_ context.Context, _ uuid.UUID) (int, error) {
	return 1, nil
}

func newAuthHandlerTest(userRepo *authTestUserRepo, opts ...auth.Option) (*AuthHandler, *echo.Echo) {
	authSvc := auth.NewService(userRepo, newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "test-secret-key-for-jwt-signing-32b", opts...)
	return NewAuthHandler(authSvc), echo.New()
}

func TestAuthHandler_Config_RegistrationOpen(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo()) // default: allow

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Config(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	var body AuthConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "en", body.DefaultLocale)
	assert.True(t, body.RegistrationEnabled)
	assert.True(t, body.PasswordAuthEnabled)
	assert.True(t, body.AllowWorkspaceCreate)
	assert.True(t, body.AllowWorkspaceDelete)
	assert.NotNil(t, body.SSOProviders)
	assert.Empty(t, body.SSOProviders)
}

func TestAuthHandler_Config_AllowWorkspaceDelete(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo())
	for _, allow := range []bool{false, true} {
		h.WithAllowWorkspaceDelete(allow)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/config", http.NoBody), rec)
		require.NoError(t, h.Config(c))
		require.Equal(t, http.StatusOK, rec.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, allow, body["allow_workspace_delete"])
		assert.Equal(t, true, body["allow_workspace_create"])
	}
}

func TestAuthHandler_MeInstanceAdmin(t *testing.T) {
	repo := newAuthTestUserRepo()
	h, e := newAuthHandlerTest(repo)
	adminID := uuid.New()
	h.WithInstanceAdminChecker(fakeAdminChecker{allow: map[uuid.UUID]bool{adminID: true}})
	for _, id := range []uuid.UUID{adminID, uuid.New()} {
		require.NoError(t, repo.Create(context.Background(), &domain.User{ID: id, Name: "Alice", PasswordHash: "hidden"}))
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", http.NoBody), rec)
		c.Set(mw.ContextKeyUserID, id)
		require.NoError(t, h.Me(c))
		require.Equal(t, http.StatusOK, rec.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, id.String(), body["id"])
		assert.Equal(t, "Alice", body["name"])
		assert.NotContains(t, body, "password_hash")
		assert.Equal(t, id == adminID, body["is_instance_admin"])
	}

	h.WithInstanceAdminChecker(fakeAdminChecker{err: errors.New("checker down")})
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", http.NoBody), rec)
	c.Set(mw.ContextKeyUserID, adminID)
	require.NoError(t, h.Me(c))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "is_instance_admin")
}

func TestAuthHandler_Config_RegistrationClosed(t *testing.T) {
	userRepo := newAuthTestUserRepo()
	userRepo.Create(context.Background(), &domain.User{ID: uuid.New(), Email: "existing@example.com"})
	h, e := newAuthHandlerTest(userRepo, auth.WithAllowRegistration(false))

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Config(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	var body AuthConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.False(t, body.RegistrationEnabled)
}

func TestAuthHandler_Config_RegistrationClosedButBootstrapOpen(t *testing.T) {
	// Zero users + closed flag: the handler must report open (matching
	// auth.Service's bootstrap exception), not closed.
	h, e := newAuthHandlerTest(newAuthTestUserRepo(), auth.WithAllowRegistration(false))

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Config(c))

	var body AuthConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.True(t, body.RegistrationEnabled, "zero users must report open even with the flag off")
}

func TestAuthHandler_SSOOnlyAndConfigProviders(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo(), auth.WithDefaultLocale("ru"))
	h.WithSSOOnly(true).
		WithAllowWorkspaceCreate(false).
		WithSSOProviders([]SSOProvider{{ID: "oidc", Name: "Corp SSO", LoginURL: "/api/v1/auth/oidc/login"}})

	cfgReq := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	cfgRec := httptest.NewRecorder()
	require.NoError(t, h.Config(e.NewContext(cfgReq, cfgRec)))
	assert.Equal(t, http.StatusOK, cfgRec.Code)
	var cfg AuthConfigResponse
	require.NoError(t, json.Unmarshal(cfgRec.Body.Bytes(), &cfg))
	assert.Equal(t, "ru", cfg.DefaultLocale)
	assert.False(t, cfg.RegistrationEnabled)
	assert.False(t, cfg.PasswordAuthEnabled)
	assert.False(t, cfg.AllowWorkspaceCreate)
	require.Len(t, cfg.SSOProviders, 1)
	assert.Equal(t, "oidc", cfg.SSOProviders[0].ID)

	loginReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"email":"a@example.com","password":"StrongP4ss"}`))
	loginReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	loginRec := httptest.NewRecorder()
	require.NoError(t, h.Login(e.NewContext(loginReq, loginRec)))
	assert.Equal(t, http.StatusForbidden, loginRec.Code)
	assert.Contains(t, loginRec.Body.String(), "sso_only")

	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"email":"a@example.com","password":"StrongP4ss","name":"A"}`))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))
	assert.Equal(t, http.StatusForbidden, regRec.Code)
	assert.Contains(t, regRec.Body.String(), "sso_only")
}

func TestAuthHandler_Config_PropagatesRegistrationOpenError(t *testing.T) {
	// Closed registration + an existing user forces RegistrationOpen to call
	// Count; a Count failure must surface as an error response, not a silent
	// true/false default.
	userRepo := newAuthTestUserRepo()
	userRepo.Create(context.Background(), &domain.User{ID: uuid.New(), Email: "existing@example.com"})
	userRepo.countErr = errors.New("count query failed")
	h, e := newAuthHandlerTest(userRepo, auth.WithAllowRegistration(false))

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Config(c), "handleError writes the response itself, it does not bubble up")
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "a Count failure must surface as a 500, not a silent open/closed default")
}

func TestAuthHandler_Register_ClosedReturns403(t *testing.T) {
	userRepo := newAuthTestUserRepo()
	userRepo.Create(context.Background(), &domain.User{ID: uuid.New(), Email: "existing@example.com"})
	h, e := newAuthHandlerTest(userRepo, auth.WithAllowRegistration(false))

	body := `{"email":"newperson@example.com","password":"StrongP4ss","name":"New Person"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Register(c))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "registration is closed")

	stored, err := userRepo.GetByEmail(context.Background(), "newperson@example.com")
	require.NoError(t, err)
	assert.Nil(t, stored, "no user should be created when registration is closed")
}

func TestAuthHandler_Register_MissingFieldsStillValidatedWhenClosed(t *testing.T) {
	// Field validation (email/password/name required) happens before the
	// service is even called — must still fire regardless of the gate.
	h, e := newAuthHandlerTest(newAuthTestUserRepo(), auth.WithAllowRegistration(false))

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Register(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// findRefreshCookie extracts the refresh_token cookie from a recorded
// response, failing the test if it is missing.
func findRefreshCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == refreshCookieName {
			return c
		}
	}
	t.Fatalf("no %s cookie in response; Set-Cookie headers: %v", refreshCookieName, rec.Result().Header.Values("Set-Cookie"))
	return nil
}

func TestAuthHandler_Register_SetsHttpOnlyCookie_NotInBody(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo())

	body := `{"email":"cookie-register@example.com","password":"StrongP4ss","name":"Cookie Test"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Register(c))
	require.Equal(t, http.StatusCreated, rec.Code)

	// The refresh token must never appear in the JSON body — only the cookie.
	assert.NotContains(t, rec.Body.String(), "refresh_token",
		"refresh_token leaked into the response body; it must only travel via the httpOnly cookie")

	cookie := findRefreshCookie(t, rec)
	assert.True(t, cookie.HttpOnly, "refresh cookie must be HttpOnly — JS must never read it")
	assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
	assert.Equal(t, refreshCookiePath, cookie.Path, "cookie must be scoped to the refresh endpoint, not sent on every request")
	assert.NotEmpty(t, cookie.Value)
	assert.Greater(t, cookie.MaxAge, 0)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	tokens, ok := resp["tokens"].(map[string]any)
	require.True(t, ok)
	assert.NotEmpty(t, tokens["access_token"])
	_, hasRefresh := tokens["refresh_token"]
	assert.False(t, hasRefresh, "tokens object must not carry refresh_token in the body")
}

func TestAuthHandler_Login_SetsHttpOnlyCookie_NotInBody(t *testing.T) {
	userRepo := newAuthTestUserRepo()
	h, e := newAuthHandlerTest(userRepo)

	// Seed a user via Register first (through the handler, so hashing matches).
	regBody := `{"email":"cookie-login@example.com","password":"StrongP4ss","name":"Cookie Login"}`
	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(regBody))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))
	require.Equal(t, http.StatusCreated, regRec.Code)

	loginBody := `{"email":"cookie-login@example.com","password":"StrongP4ss"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(loginBody))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	require.NoError(t, h.Login(e.NewContext(req, rec)))
	require.Equal(t, http.StatusOK, rec.Code)

	assert.NotContains(t, rec.Body.String(), "refresh_token")
	cookie := findRefreshCookie(t, rec)
	assert.True(t, cookie.HttpOnly)
}

func TestAuthHandler_Refresh_MissingCookie_Returns401(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo())

	req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	rec := httptest.NewRecorder()

	require.NoError(t, h.Refresh(e.NewContext(req, rec)))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAuthHandler_Refresh_RotatesCookie(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo())

	regBody := `{"email":"cookie-refresh@example.com","password":"StrongP4ss","name":"Refresh Test"}`
	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(regBody))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))
	firstCookie := findRefreshCookie(t, regRec)

	req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: firstCookie.Value}) // nosemgrep: go.lang.security.audit.net.cookie-missing-httponly.cookie-missing-httponly,go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure -- AddCookie on an http.Request only serializes Name=Value into the Cookie request header; Secure/HttpOnly are response-cookie attributes and meaningless here
	rec := httptest.NewRecorder()
	require.NoError(t, h.Refresh(e.NewContext(req, rec)))
	require.Equal(t, http.StatusOK, rec.Code)

	rotated := findRefreshCookie(t, rec)
	assert.NotEqual(t, firstCookie.Value, rotated.Value, "refresh must rotate the token, not reissue the same one")
}

// failingCreateRefreshTokenRepo fails every Create once failCreate is set: the
// successor write of a rotation that has already revoked the presented token.
type failingCreateRefreshTokenRepo struct {
	*authTestRefreshTokenRepo
	failCreate atomic.Bool
}

func (r *failingCreateRefreshTokenRepo) Create(ctx context.Context, userID uuid.UUID, tokenHash string, expiresAt time.Time) error {
	if r.failCreate.Load() {
		return context.DeadlineExceeded
	}
	return r.authTestRefreshTokenRepo.Create(ctx, userID, tokenHash, expiresAt)
}

// TestAuthHandler_Refresh_RotationWriteFails_LogsCause: prod 27.10 answered a
// refresh with 500 and logged nothing about why — the service returns repo
// failures already wrapped as *apierror.Error, which handleError answers
// without a log line. The cause must reach the log.
func TestAuthHandler_Refresh_RotationWriteFails_LogsCause(t *testing.T) {
	repo := &failingCreateRefreshTokenRepo{authTestRefreshTokenRepo: newAuthTestRefreshTokenRepo()}
	authSvc := auth.NewService(newAuthTestUserRepo(), repo, &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "test-secret-key-for-jwt-signing-32b")
	h, e := NewAuthHandler(authSvc), echo.New()

	regBody := `{"email":"refresh-500@example.com","password":"StrongP4ss","name":"Refresh 500"}`
	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(regBody))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))
	cookie := findRefreshCookie(t, regRec)

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	repo.failCreate.Store(true)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", http.NoBody)
	req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: cookie.Value}) // nosemgrep: go.lang.security.audit.net.cookie-missing-httponly.cookie-missing-httponly,go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure -- request cookie header only
	rec := httptest.NewRecorder()
	require.NoError(t, h.Refresh(e.NewContext(req, rec)))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, logBuf.String(), "level=ERROR")
	assert.Contains(t, logBuf.String(), "method=POST")
	assert.Contains(t, logBuf.String(), "path=/api/v1/auth/refresh")
	assert.Contains(t, logBuf.String(), "context deadline exceeded")
}

// TestAuthHandler_Refresh_ReusedToken_ClearsCookieAndReturns401 pins AC7 (from
// #562, the httpOnly-cookie + Web Locks migration): a replay of an
// already-rotated refresh token must still be able to trip full reuse
// detection and clear the client cookie — the grace window added by
// Is a narrow, time-boxed exception (see the test below), not a
// removal of this guarantee. Grace window explicitly disabled here so this
// test keeps meaning exactly what it meant before that fix existed.
func TestAuthHandler_Refresh_ReusedToken_ClearsCookieAndReturns401(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo(), auth.WithRefreshReuseGraceWindow(0))

	regBody := `{"email":"cookie-reuse@example.com","password":"StrongP4ss","name":"Reuse Test"}`
	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(regBody))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))
	firstCookie := findRefreshCookie(t, regRec)

	// First use rotates it.
	req1 := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req1.AddCookie(&http.Cookie{Name: refreshCookieName, Value: firstCookie.Value}) // nosemgrep: go.lang.security.audit.net.cookie-missing-httponly.cookie-missing-httponly,go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure -- AddCookie on an http.Request only serializes Name=Value into the Cookie request header; Secure/HttpOnly are response-cookie attributes and meaningless here
	rec1 := httptest.NewRecorder()
	require.NoError(t, h.Refresh(e.NewContext(req1, rec1)))
	require.Equal(t, http.StatusOK, rec1.Code)

	// Presenting the now-revoked original token again must trip reuse
	// detection (the whole point of AC7 — a tolerant server would defeat
	// the theft-detection this task's Web Locks coordination relies on).
	req2 := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req2.AddCookie(&http.Cookie{Name: refreshCookieName, Value: firstCookie.Value}) // nosemgrep: go.lang.security.audit.net.cookie-missing-httponly.cookie-missing-httponly,go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure -- AddCookie on an http.Request only serializes Name=Value into the Cookie request header; Secure/HttpOnly are response-cookie attributes and meaningless here
	rec2 := httptest.NewRecorder()
	require.NoError(t, h.Refresh(e.NewContext(req2, rec2)))
	assert.Equal(t, http.StatusUnauthorized, rec2.Code)

	cleared := findRefreshCookie(t, rec2)
	assert.LessOrEqual(t, cleared.MaxAge, 0, "a reuse-detected refresh must clear the client cookie, not leave the dead token in place")
}

// TestAuthHandler_Refresh_ReusedToken_WithinGraceWindow_RotatesInstead is the
// new behavior an internal ticket adds on top of AC7 above: a replay of the just-
// rotated token, inside the default grace window, is the shape a mobile
// client produces when it never saw the rotation response (dropped
// connection, closed tab, proxy timeout) — it gets a fresh cookie instead of
// a 401. Uses the handler's DEFAULT service construction (grace window on),
// unlike the test above.
func TestAuthHandler_Refresh_ReusedToken_WithinGraceWindow_RotatesInstead(t *testing.T) {
	h, e := newAuthHandlerTest(newAuthTestUserRepo())

	regBody := `{"email":"cookie-grace@example.com","password":"StrongP4ss","name":"Grace Test"}`
	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(regBody))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))
	firstCookie := findRefreshCookie(t, regRec)

	req1 := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req1.AddCookie(&http.Cookie{Name: refreshCookieName, Value: firstCookie.Value}) // nosemgrep: go.lang.security.audit.net.cookie-missing-httponly.cookie-missing-httponly,go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure -- AddCookie on an http.Request only serializes Name=Value into the Cookie request header; Secure/HttpOnly are response-cookie attributes and meaningless here
	rec1 := httptest.NewRecorder()
	require.NoError(t, h.Refresh(e.NewContext(req1, rec1)))
	require.Equal(t, http.StatusOK, rec1.Code)

	// Simulate the client never seeing rec1's Set-Cookie (the response was
	// lost) by replaying the pre-rotation cookie value again, immediately.
	req2 := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req2.AddCookie(&http.Cookie{Name: refreshCookieName, Value: firstCookie.Value}) // nosemgrep: go.lang.security.audit.net.cookie-missing-httponly.cookie-missing-httponly,go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure -- AddCookie on an http.Request only serializes Name=Value into the Cookie request header; Secure/HttpOnly are response-cookie attributes and meaningless here
	rec2 := httptest.NewRecorder()
	require.NoError(t, h.Refresh(e.NewContext(req2, rec2)))
	require.Equal(t, http.StatusOK, rec2.Code, "a replay inside the grace window must succeed, not 401")

	freshCookie := findRefreshCookie(t, rec2)
	assert.Greater(t, freshCookie.MaxAge, 0, "the grace-window response must set a live cookie, not clear it")
	assert.NotEqual(t, firstCookie.Value, freshCookie.Value)
}

func TestAuthHandler_Logout_ClearsCookie(t *testing.T) {
	userRepo := newAuthTestUserRepo()
	h, e := newAuthHandlerTest(userRepo)

	regBody := `{"email":"cookie-logout@example.com","password":"StrongP4ss","name":"Logout Test"}`
	regReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(regBody))
	regReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	regRec := httptest.NewRecorder()
	require.NoError(t, h.Register(e.NewContext(regReq, regRec)))

	var regResp map[string]any
	require.NoError(t, json.Unmarshal(regRec.Body.Bytes(), &regResp))
	user := regResp["user"].(map[string]any)
	userID, err := uuid.Parse(user["id"].(string))
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set(mw.ContextKeyUserID, userID)

	require.NoError(t, h.Logout(c))
	require.Equal(t, http.StatusOK, rec.Code)

	cleared := findRefreshCookie(t, rec)
	assert.LessOrEqual(t, cleared.MaxAge, 0)
}

// TestIsRequestSecure_DoesNotTrustForwardedProto pins the Secure attribute
// against the topology that actually broke it. Our production edge terminates
// TLS and forwards over plain HTTP to a Caddy that rewrites X-Forwarded-Proto
// to "http" (measured, no trusted_proxies configured). A header-trusting
// implementation therefore drops Secure on a live https:// host, so the first
// case below is the regression test, not a hypothetical.
func TestIsRequestSecure_DoesNotTrustForwardedProto(t *testing.T) {
	tests := []struct {
		name       string
		host       string
		fwdProto   string
		tls        bool
		optOut     bool
		wantSecure bool
	}{
		{
			name:       "public host behind proxy that rewrote XFP to http",
			host:       "mesh.example.invalid",
			fwdProto:   "http",
			wantSecure: true,
		},
		{
			name:       "public host, XFP absent entirely",
			host:       "mesh.example.invalid",
			wantSecure: true,
		},
		{
			name:       "public host, attacker-supplied XFP cannot downgrade",
			host:       "mesh.example.invalid",
			fwdProto:   "http, http",
			wantSecure: true,
		},
		{
			name:       "localhost dev over plain http gets no Secure",
			host:       "localhost:8005",
			wantSecure: false,
		},
		{
			name:       "127.0.0.1 dev over plain http gets no Secure",
			host:       "127.0.0.1:8005",
			wantSecure: false,
		},
		{
			name:       "IPv6 loopback dev over plain http gets no Secure",
			host:       "[::1]:8005",
			wantSecure: false,
		},
		{
			name:       "localhost with real TLS still gets Secure",
			host:       "localhost:8443",
			tls:        true,
			wantSecure: true,
		},
		{
			name:       "explicit opt-out disables Secure on a public host",
			host:       "mesh.internal.lan",
			optOut:     true,
			wantSecure: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prev := cookieInsecureOptOut
			cookieInsecureOptOut = tc.optOut
			defer func() { cookieInsecureOptOut = prev }()

			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", http.NoBody)
			req.Host = tc.host
			if tc.fwdProto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.fwdProto)
			}
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}

			assert.Equal(t, tc.wantSecure, isRequestSecure(req))
		})
	}
}

func (r *authTestUserRepo) UpdateEmail(_ context.Context, _ uuid.UUID, _ string) error { return nil }

func (r *authTestUserRepo) UpdatePasswordHash(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}
