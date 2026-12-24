package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

type fakePATAuth struct {
	tok   *domain.UserAPIToken
	user  *domain.User
	err   error
	calls int
}

func (f *fakePATAuth) Authenticate(_ context.Context, _ string) (*domain.UserAPIToken, *domain.User, error) {
	f.calls++
	return f.tok, f.user, f.err
}

const testPAT = "mpat_0123abcd_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func patRequest(bearer string) (echo.Context, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	return newEchoContext(req, rec), rec
}

func patOK(c echo.Context) error { return c.NoContent(http.StatusOK) }

func TestUserPATAuth_SetsUserActorAndScopes(t *testing.T) {
	user := &domain.User{ID: uuid.New(), Email: "p@example.com", Name: "P", IsActive: true}
	tok := &domain.UserAPIToken{ID: uuid.New(), UserID: user.ID, WorkspaceID: uuid.New(), Scopes: []string{"read", "human_gate:answer"}, ExpiresAt: time.Now().Add(time.Hour)}
	c, rec := patRequest(testPAT)
	var gotCtx context.Context
	h := UserPATAuth(&fakePATAuth{tok: tok, user: user})(func(c echo.Context) error {
		gotCtx = c.Request().Context()
		return patOK(c)
	})
	require.NoError(t, h(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, AuthTypeUser, c.Get(ContextKeyAuthType))
	assert.Equal(t, user.ID, c.Get(ContextKeyUserID))
	assert.True(t, IsUserPAT(c))
	assert.Equal(t, tok.WorkspaceID, c.Get(ContextKeyUserPATWorkspaceID))
	assert.Equal(t, []string{"read", "human_gate:answer"}, c.Get(ContextKeyUserPATScopes))
	assert.False(t, IsAgent(c))
	id, typ := actorctx.FromContext(gotCtx)
	assert.Equal(t, user.ID, id)
	assert.Equal(t, domain.ActorTypeUser, typ)
	assert.True(t, actorctx.IsUserPAT(gotCtx))
	assert.True(t, actorctx.CanAnswerHumanGate(gotCtx))
	// The workspace is NOT pre-set: WorkspaceRLS resolves it from the path and
	// UserPATGuard compares.
	assert.Nil(t, c.Get(ContextKeyWorkspaceID))
}

func TestUserPATAuth_RefusalsDoNotFallThrough(t *testing.T) {
	// An invalid token is 401 even with an X-Agent-Key alongside.
	c, rec := patRequest(testPAT)
	c.Request().Header.Set("X-Agent-Key", "agk_ws_whatever")
	reached := false
	h := UserPATAuth(&fakePATAuth{err: service.ErrUserAPITokenInvalid})(func(c echo.Context) error { reached = true; return nil })
	require.NoError(t, h(c))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.False(t, reached)

	// A storage failure is 503, never a silent pass.
	c, rec = patRequest(testPAT)
	h = UserPATAuth(&fakePATAuth{err: errors.New("db down " + testPAT)})(patOK)
	require.NoError(t, h(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotContains(t, rec.Body.String(), testPAT)

	// Not wired: still 401.
	c, rec = patRequest(testPAT)
	require.NoError(t, UserPATAuth(nil)(patOK)(c))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Another credential is untouched.
	f := &fakePATAuth{}
	c, rec = patRequest("eyJhbGciOi.jwt.like")
	require.NoError(t, UserPATAuth(f)(patOK)(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Zero(t, f.calls)
	assert.False(t, IsUserPAT(c))
}

func TestDualAuth_SkipsResolvedPATAndRefusesUnresolvedOne(t *testing.T) {
	svc := newTestAuthService()
	agents := &mockAgentService{AuthenticateFunc: func(context.Context, string, string) (*domain.Agent, error) {
		t.Fatal("an mpat_ request must never reach agent auth")
		return nil, nil
	}}

	// Resolved by UserPATAuth: DualAuth passes it through untouched.
	c, rec := patRequest(testPAT)
	c.Set(ContextKeyUserPAT, &domain.UserAPIToken{ID: uuid.New()})
	c.Set(ContextKeyAuthType, AuthTypeUser)
	require.NoError(t, DualAuth(svc, agents, nil)(patOK)(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	// Not resolved (a group without UserPATAuth): 401, even with an agent key.
	c, rec = patRequest(testPAT)
	c.Request().Header.Set("X-Agent-Key", "agk_test-ws_abcdefghijklmnopqrstuvwxyz123456")
	require.NoError(t, DualAuth(svc, agents, nil)(patOK)(c))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestRequireUserAuth_RefusesPAT(t *testing.T) {
	c, rec := patRequest("")
	c.Set(ContextKeyAuthType, AuthTypeUser)
	require.NoError(t, RequireUserAuth()(patOK)(c))
	assert.Equal(t, http.StatusOK, rec.Code, "control: an interactive user passes")

	c, rec = patRequest("")
	c.Set(ContextKeyAuthType, AuthTypeUser)
	c.Set(ContextKeyUserPAT, &domain.UserAPIToken{ID: uuid.New()})
	require.NoError(t, RequireUserAuth()(patOK)(c))
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestUserPATPermissionDenied_EveryForbiddenPermission(t *testing.T) {
	for perm := range userPATForbiddenPermissions {
		for _, guard := range map[string]echo.MiddlewareFunc{
			"RequirePermission":           RequirePermission(perm, nil),
			"RequireConnectorPermission":  RequireConnectorPermission(perm, nil, nil),
			"RequireSelfUserOrPermission": RequireSelfUserOrPermission("user_id", perm, nil),
		} {
			c, rec := patRequest("")
			c.Set(ContextKeyAuthType, AuthTypeUser)
			uid := uuid.New()
			c.Set(ContextKeyUserID, uid)
			c.Set(ContextKeyWorkspaceRole, domain.RoleOwner)
			c.Set(ContextKeyUserPAT, &domain.UserAPIToken{ID: uuid.New(), UserID: uid})
			c.SetParamNames("user_id")
			c.SetParamValues(uid.String())
			require.NoError(t, guard(patOK)(c))
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s", perm)
		}
	}
	// Control: a permission outside the list is not refused by this check.
	c, rec := patRequest("")
	c.Set(ContextKeyAuthType, AuthTypeUser)
	c.Set(ContextKeyUserPAT, &domain.UserAPIToken{ID: uuid.New()})
	require.NoError(t, RequireConnectorPermission(PermAddComment, nil, nil)(patOK)(c))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestUserPATGuard_AllowsDeleteSelfRegardlessOfScopes(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/me/tokens/self", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/api/v1/me/tokens/self")
	c.Set(ContextKeyAuthType, AuthTypeUser)
	c.Set(ContextKeyUserPAT, &domain.UserAPIToken{
		ID:          uuid.New(),
		WorkspaceID: uuid.New(),
		Scopes:      []string{domain.UserTokenScopeRead},
	})
	c.Set(ContextKeyUserPATScopes, []string{domain.UserTokenScopeRead})

	require.NoError(t, UserPATGuard(nil)(patOK)(c))
	assert.Equal(t, http.StatusOK, rec.Code, "a read-only PAT must still be allowed to self-revoke via DELETE /api/v1/me/tokens/self")
}
