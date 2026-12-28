package middleware

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const workspaceActivityTouchInterval = time.Hour

// WorkspaceReadOnlyReader provides the state for a resolved workspace.
type WorkspaceReadOnlyReader interface {
	GetReadOnlyState(ctx context.Context, workspaceID uuid.UUID) (domain.ReadOnlyState, error)
}

// WorkspaceQuotaGuardReader is the narrow slice of service.QuotaService used by
// WorkspaceReadOnlyGuard.
type WorkspaceQuotaGuardReader interface {
	WorkspaceReadOnlyReader
	TouchLastActivity(ctx context.Context, workspaceID uuid.UUID) error
	AllowWorkspaceDelete() bool
}

// CheckWorkspaceWritable also applies to handlers that resolve the workspace
// only after the route middleware has run.
func CheckWorkspaceWritable(ctx context.Context, reader WorkspaceReadOnlyReader, wsID uuid.UUID) *apierror.Error {
	if reader == nil || wsID == uuid.Nil {
		return nil
	}
	state, err := reader.GetReadOnlyState(ctx, wsID)
	if err != nil {
		return apierror.InternalError("failed to check workspace state")
	}
	if state.ReadOnly {
		return apierror.WorkspaceReadOnly(state.Reason)
	}
	return nil
}

// WorkspaceReadOnlyGuard blocks mutating requests on workspace-scoped routes
// when workspace_quotas.read_only_mode is true, and asynchronously refreshes
// workspace_quotas.last_activity_at (throttled to at most once per hour per
// workspace per process).
func WorkspaceReadOnlyGuard(reader WorkspaceQuotaGuardReader) echo.MiddlewareFunc {
	var lastTouched sync.Map // map[uuid.UUID]int64 (unix nanos)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if reader == nil || isReadMethod(c.Request().Method) || isReadOnlyAllowedPath(c, reader) {
				return next(c)
			}
			wsID, err := GetWorkspaceID(c)
			if err != nil || wsID == uuid.Nil {
				return next(c)
			}
			if checkErr := CheckWorkspaceWritable(c.Request().Context(), reader, wsID); checkErr != nil {
				return c.JSON(checkErr.StatusCode(), checkErr)
			}

			if shouldTouchWorkspaceActivity(&lastTouched, wsID, time.Now()) {
				baseCtx := context.WithoutCancel(c.Request().Context())
				go func(ctx context.Context, id uuid.UUID) {
					touchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					_ = reader.TouchLastActivity(touchCtx, id)
				}(baseCtx, wsID)
			}
			return next(c)
		}
	}
}

func isReadOnlyAllowedPath(c echo.Context, reader WorkspaceQuotaGuardReader) bool {
	path := c.Path()
	if path == "" {
		path = c.Request().URL.Path
	}
	if path == "/api/v1/auth/logout" || path == "/api/v1/auth/me" {
		return true
	}
	if path == "/api/v1/admin" || strings.HasPrefix(path, "/api/v1/admin/") {
		return true
	}
	if path == "/api/v1/me/tokens/self" || path == "/api/v1/me/tokens/:token_id" {
		return true
	}
	// GDPR/152-FZ owner self-deletion remains allowed in read-only mode only
	// when workspace deletion is enabled (demo instances keep it blocked).
	if c.Request().Method == http.MethodDelete && path == "/api/v1/workspaces/:ws_id" && reader != nil && reader.AllowWorkspaceDelete() {
		return true
	}
	return false
}

func shouldTouchWorkspaceActivity(store *sync.Map, wsID uuid.UUID, now time.Time) bool {
	nowUnix := now.UnixNano()
	threshold := now.Add(-workspaceActivityTouchInterval).UnixNano()
	for {
		cur, loaded := store.Load(wsID)
		if !loaded {
			if _, raced := store.LoadOrStore(wsID, nowUnix); !raced {
				return true
			}
			continue
		}
		prev, _ := cur.(int64)
		if prev > threshold {
			return false
		}
		if store.CompareAndSwap(wsID, cur, nowUnix) {
			return true
		}
	}
}
