package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
)

type stubInviteAcceptService struct {
	service.WorkspaceInviteService
	called bool
	input  service.AcceptInviteInput
}

func (s *stubInviteAcceptService) AcceptInvite(_ context.Context, input service.AcceptInviteInput) (accessToken, refreshToken string, err error) {
	s.called = true
	s.input = input
	return "access-tok", "refresh-tok", nil
}

func newInviteHandlerTestAuth() *auth.Service {
	return auth.NewService(newAuthTestUserRepo(), newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "invite-handler-secret")
}

func TestInviteHandler_Accept_BearerAndSSOOnly(t *testing.T) {
	e := echo.New()

	t.Run("expired bearer header returns 401 instead of anonymous fallthrough", func(t *testing.T) {
		svc := &stubInviteAcceptService{}
		h := NewInviteHandler(svc, newInviteHandlerTestAuth()).WithSSOOnly(false)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/tok123/accept", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer expired.jwt.token")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("token")
		c.SetParamValues("tok123")

		require.NoError(t, h.Accept(c))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.False(t, svc.called)
	})

	t.Run("expired bearer under sso_only still returns 401 for refresh", func(t *testing.T) {
		svc := &stubInviteAcceptService{}
		h := NewInviteHandler(svc, newInviteHandlerTestAuth()).WithSSOOnly(true)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/tok123/accept", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer expired.jwt.token")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("token")
		c.SetParamValues("tok123")

		require.NoError(t, h.Accept(c))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.False(t, svc.called)
	})

	t.Run("no auth header allowed for legacy password branch when sso_only is false", func(t *testing.T) {
		svc := &stubInviteAcceptService{}
		h := NewInviteHandler(svc, newInviteHandlerTestAuth()).WithSSOOnly(false)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/tok123/accept", bytes.NewBufferString(`{"name":"Alice","password":"Password123"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("token")
		c.SetParamValues("tok123")

		require.NoError(t, h.Accept(c))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, svc.called)
		assert.Equal(t, uuid.Nil, svc.input.AuthenticatedUserID)
		assert.Equal(t, "Alice", svc.input.Name)
	})

	t.Run("sso_only blocks anonymous password accept with 403 sso_only", func(t *testing.T) {
		svc := &stubInviteAcceptService{}
		h := NewInviteHandler(svc, newInviteHandlerTestAuth()).WithSSOOnly(true)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/tok123/accept", bytes.NewBufferString(`{"name":"Alice","password":"Password123"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("token")
		c.SetParamValues("tok123")

		require.NoError(t, h.Accept(c))
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "sso_only")
		assert.False(t, svc.called)
	})

	t.Run("sso_only allows authenticated passwordless user accept", func(t *testing.T) {
		svc := &stubInviteAcceptService{}
		h := NewInviteHandler(svc, newInviteHandlerTestAuth()).WithSSOOnly(true)
		uid := uuid.New()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/tok123/accept", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer valid.jwt.token")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("token")
		c.SetParamValues("tok123")
		c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
		c.Set(mw.ContextKeyUserID, uid)

		require.NoError(t, h.Accept(c))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, svc.called)
		assert.Equal(t, uid, svc.input.AuthenticatedUserID)
	})
}
