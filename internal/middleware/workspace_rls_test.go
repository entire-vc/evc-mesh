package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

func setupRLSContext(e *echo.Echo, wsID uuid.UUID) (echo.Context, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set(ContextKeyWorkspaceID, wsID)
	c.Set(ContextKeyAuthType, AuthTypeAgent)
	c.Set(ContextKeyAgentID, uuid.New())
	return c, rec
}

// TestWorkspaceRLS_SetsContextWithoutAutocommitSetConfig verifies that
// WorkspaceRLS resolves and stores ContextKeyWorkspaceID and
// ContextKeyWorkspaceSource in Echo context and propagates workspace ID into
// c.Request().Context() without executing an autocommit SELECT set_config(...)
// query on the DB pool.
func TestWorkspaceRLS_SetsContextWithoutAutocommitSetConfig(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	c, rec := setupRLSContext(e, wsID)

	mw := WorkspaceRLS(nil /* no DB set_config call */, nil)
	reachedHandler := false
	err := mw(func(c echo.Context) error {
		reachedHandler = true
		assert.Equal(t, wsID, c.Get(ContextKeyWorkspaceID))
		assert.Equal(t, WorkspaceSourceAuth, c.Get(ContextKeyWorkspaceSource))
		gotWS, ok := repository.WorkspaceIDFromContext(c.Request().Context())
		assert.True(t, ok)
		assert.Equal(t, wsID, gotWS)
		return c.String(http.StatusOK, "ok")
	})(c)

	require.NoError(t, err)
	assert.True(t, reachedHandler)
	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestWorkspaceRLS_NoWorkspaceResolved_PassesThrough verifies that when no
// workspace ID can be resolved (no route params, no auth context), the
// middleware passes through without touching the DB or setting tenant context.
func TestWorkspaceRLS_NoWorkspaceResolved_PassesThrough(t *testing.T) {
	e := echo.New()

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	mw := WorkspaceRLS(nil /* db never called */, nil)
	reachedHandler := false
	err := mw(func(c echo.Context) error {
		reachedHandler = true
		gotWS, ok := repository.WorkspaceIDFromContext(c.Request().Context())
		assert.False(t, ok)
		assert.Equal(t, uuid.Nil, gotWS)
		return c.String(http.StatusOK, "ok")
	})(c)

	require.NoError(t, err)
	assert.True(t, reachedHandler)
	assert.Equal(t, http.StatusOK, rec.Code, "unresolved workspace must pass through")
}
