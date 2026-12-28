package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type fakeReadOnlyReader struct {
	state       domain.ReadOnlyState
	stateErr    error
	allowDelete bool
	touches     atomic.Int32
}

func (f *fakeReadOnlyReader) GetReadOnlyState(context.Context, uuid.UUID) (domain.ReadOnlyState, error) {
	if f.stateErr != nil {
		return domain.ReadOnlyState{}, f.stateErr
	}
	return f.state, nil
}

func (f *fakeReadOnlyReader) TouchLastActivity(context.Context, uuid.UUID) error {
	f.touches.Add(1)
	return nil
}

func (f *fakeReadOnlyReader) AllowWorkspaceDelete() bool {
	return f.allowDelete
}

func TestWorkspaceReadOnlyGuard_BlocksMutationsAndAllowsReadsAndAllowlist(t *testing.T) {
	wsID := uuid.New()
	reader := &fakeReadOnlyReader{state: domain.ReadOnlyState{ReadOnly: true, Reason: "trial_expired"}}
	guard := WorkspaceReadOnlyGuard(reader)
	e := echo.New()

	call := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, http.NoBody)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPath(path)
		c.Set(ContextKeyWorkspaceID, wsID)
		err := guard(func(c echo.Context) error {
			return c.NoContent(http.StatusOK)
		})(c)
		require.NoError(t, err)
		return rec
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := call(method, "/api/v1/workspaces/:ws_id/projects")
		assert.Equal(t, http.StatusForbidden, rec.Code, method)
		var body apierror.Error
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, apierror.CodeWorkspaceReadOnly, body.ErrorCode)
		assert.Equal(t, "trial_expired", body.Context["reason"])
	}

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		assert.Equal(t, http.StatusOK, call(method, "/api/v1/workspaces/:ws_id/projects").Code, method)
	}
	assert.Equal(t, http.StatusOK, call(http.MethodPost, "/api/v1/auth/logout").Code)
	assert.Equal(t, http.StatusOK, call(http.MethodDelete, "/api/v1/auth/me").Code)
	assert.Equal(t, http.StatusOK, call(http.MethodPut, "/api/v1/admin/workspaces/:ws_id/limits").Code)
	// DELETE /api/v1/workspaces/:ws_id stays blocked when allow_workspace_delete=false.
	assert.Equal(t, http.StatusForbidden, call(http.MethodDelete, "/api/v1/workspaces/:ws_id").Code)
	// Allowed for GDPR/152-FZ owner deletion when allow_workspace_delete=true, while PATCH stays blocked.
	reader.allowDelete = true
	assert.Equal(t, http.StatusOK, call(http.MethodDelete, "/api/v1/workspaces/:ws_id").Code)
	assert.Equal(t, http.StatusForbidden, call(http.MethodPatch, "/api/v1/workspaces/:ws_id").Code)
	assert.Equal(t, int32(0), reader.touches.Load())
}

func TestWorkspaceReadOnlyGuard_TouchesActivityOncePerHour(t *testing.T) {
	wsID := uuid.New()
	reader := &fakeReadOnlyReader{state: domain.ReadOnlyState{ReadOnly: false}}
	guard := WorkspaceReadOnlyGuard(reader)
	e := echo.New()

	for range 3 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/projects", http.NoBody)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPath("/api/v1/workspaces/:ws_id/projects")
		c.Set(ContextKeyWorkspaceID, wsID)
		err := guard(func(c echo.Context) error { return c.NoContent(http.StatusOK) })(c)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	assert.Eventually(t, func() bool { return reader.touches.Load() == 1 }, time.Second, 10*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(1), reader.touches.Load())
}

func TestWorkspaceReadOnlyGuard_MissingWSStateErrorAndURLPathFallback(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	reader := &fakeReadOnlyReader{stateErr: errors.New("db down")}
	guard := WorkspaceReadOnlyGuard(reader)

	// Missing workspace_id passes through to next handler.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	require.NoError(t, guard(func(c echo.Context) error { return c.NoContent(http.StatusOK) })(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	// Empty c.Path() falls back to URL.Path for allowlisted token route.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/me/tokens/self", http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.Set(ContextKeyWorkspaceID, wsID)
	require.NoError(t, guard(func(c echo.Context) error { return c.NoContent(http.StatusOK) })(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	// GetReadOnlyState error fails closed with 500.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/projects", http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetPath("/api/v1/workspaces/:ws_id/projects")
	c.Set(ContextKeyWorkspaceID, wsID)
	require.NoError(t, guard(func(c echo.Context) error { return c.NoContent(http.StatusOK) })(c))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// shouldTouchWorkspaceActivity updates again after the throttle interval.
	var store sync.Map
	t0 := time.Now()
	assert.True(t, shouldTouchWorkspaceActivity(&store, wsID, t0))
	assert.False(t, shouldTouchWorkspaceActivity(&store, wsID, t0.Add(30*time.Minute)))
	assert.True(t, shouldTouchWorkspaceActivity(&store, wsID, t0.Add(workspaceActivityTouchInterval+time.Second)))
}
