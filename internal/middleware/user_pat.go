package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Context keys set by UserPATAuth for a request authenticated with a scoped
// personal API token (mpat_). ContextKeyAuthType stays AuthTypeUser and the
// actor stays ActorTypeUser: the token acts AS its user, narrowed by
// UserPATGuard to one workspace and its scopes.
const (
	// ContextKeyUserPAT holds the *domain.UserAPIToken record.
	ContextKeyUserPAT = "user_pat"
	// ContextKeyUserPATWorkspaceID holds the token's workspace (uuid.UUID).
	ContextKeyUserPATWorkspaceID = "user_pat_workspace_id"
	// ContextKeyUserPATScopes holds the token's scopes ([]string).
	ContextKeyUserPATScopes = "user_pat_scopes"
)

// UserPATAuthenticator resolves a raw mpat_ token (service.UserAPITokenService).
type UserPATAuthenticator interface {
	Authenticate(ctx context.Context, raw string) (*domain.UserAPIToken, *domain.User, error)
}

// userPATBearer returns the Authorization Bearer value when it is an mpat_ token.
func userPATBearer(c echo.Context) (string, bool) {
	header := c.Request().Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(header, "Bearer ")
	if !strings.HasPrefix(token, domain.UserAPITokenPrefix) {
		return "", false
	}
	return token, true
}

// UserPATAuth resolves an `Authorization: Bearer mpat_…` token. It runs ahead
// of DualAuth on the /api/v1 group (DualAuth then skips the request), the same
// shape ExtensionAuth and ChatSessionAuth use. An mpat_ token that does not
// authenticate is a hard 401: it never falls through to another credential on
// the same request (an X-Agent-Key sent alongside is ignored).
func UserPATAuth(pats UserPATAuthenticator) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			raw, ok := userPATBearer(c)
			if !ok {
				return next(c)
			}
			if pats == nil {
				return unauthorizedJSON(c, "Invalid personal API token")
			}
			tok, user, err := pats.Authenticate(c.Request().Context(), raw)
			if err != nil {
				if errors.Is(err, service.ErrUserAPITokenInvalid) {
					return unauthorizedJSON(c, "Invalid personal API token")
				}
				slog.Error("UserPATAuth token verification failed",
					"request_id", c.Response().Header().Get(echo.HeaderXRequestID),
					"error", redactKeyMaterial(err.Error(), raw))
				c.Response().Header().Set("Retry-After", "2")
				return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("authentication backend unavailable"))
			}

			c.Set(ContextKeyAuthType, AuthTypeUser)
			c.Set(ContextKeyUserID, user.ID)
			c.Set(ContextKeyEmail, user.Email)
			c.Set(ContextKeyUserPAT, tok)
			c.Set(ContextKeyUserPATWorkspaceID, tok.WorkspaceID)
			scopes := append([]string{}, tok.Scopes...)
			c.Set(ContextKeyUserPATScopes, scopes)

			goCtx := actorctx.WithActor(c.Request().Context(), user.ID, domain.ActorTypeUser)
			goCtx = actorctx.WithActorName(goCtx, user.Name)
			goCtx = actorctx.WithUserPATScopes(goCtx, scopes)
			c.SetRequest(c.Request().WithContext(goCtx))
			return next(c)
		}
	}
}

// IsUserPAT reports whether the request authenticated with a personal API token.
func IsUserPAT(c echo.Context) bool {
	_, ok := c.Get(ContextKeyUserPAT).(*domain.UserAPIToken)
	return ok
}

// GetUserPAT returns the token record of a PAT-authenticated request.
func GetUserPAT(c echo.Context) (*domain.UserAPIToken, bool) {
	t, ok := c.Get(ContextKeyUserPAT).(*domain.UserAPIToken)
	return t, ok
}

// userPATHasScope reports whether the request's token carries scope.
func userPATHasScope(c echo.Context, scope string) bool {
	scopes, _ := c.Get(ContextKeyUserPATScopes).([]string)
	for _, s := range scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// userPATForbiddenPermissions are refused to a personal API token whatever the
// user's role: a token minted for a client must not be able to manage secrets,
// members or agents, or delete a workspace or project. Checked inside every
// RBAC guard (RequirePermission and its siblings), so a route gets it by
// carrying the permission, not by being on a list.
var userPATForbiddenPermissions = map[Permission]bool{
	PermManageSecrets:   true,
	PermDeleteWorkspace: true,
	PermDeleteProject:   true,
	PermRegisterAgent:   true,
	PermDeleteAgent:     true,
	PermManageMembers:   true,
}

// userPATPermissionDenied answers 403 (and returns true) when a PAT request
// reaches a guard for a permission a token may never use.
func userPATPermissionDenied(c echo.Context, perm Permission) (bool, error) {
	if !IsUserPAT(c) || !userPATForbiddenPermissions[perm] {
		return false, nil
	}
	return true, c.JSON(http.StatusForbidden, apierror.Forbidden("a personal API token cannot use this permission; sign in interactively"))
}

// UserPATWorkspaceFreeRoutes are the only routes a personal API token reaches
// without the request naming its workspace through a path parameter. Every
// other route that resolves no workspace from its path — user-wide lists
// (notifications, mentions), instance settings, routes that take a workspace
// from the query or body — is refused, because the token's workspace pin
// cannot be checked there. Keys are "METHOD path" with the /api/v1 prefix.
var UserPATWorkspaceFreeRoutes = map[string]bool{
	"GET /api/v1/auth/me":           true,
	"GET /api/v1/workspaces":        true, // the handler narrows it to the token's workspace
	"GET /api/v1/me/tokens/self":    true,
	"DELETE /api/v1/me/tokens/self": true, // revokes strictly the authenticating token itself
}

// userPATAnswerRoutes are the dedicated human-gate answer routes: they need
// human_gate:answer whatever other scope the token has, and with it they need
// no write scope.
var userPATAnswerRoutes = map[string]bool{
	"DELETE /api/v1/tasks/:task_id/human-gate":         true,
	"POST /api/v1/tasks/:task_id/human-gate-decisions": true,
}

// userPATCommentRoute is answerable with human_gate:answer alone only while
// the task's gate is armed (the comment is the answer).
const userPATCommentRoute = "POST /api/v1/tasks/:task_id/comments"

func userPATForbidden(c echo.Context, msg string) error {
	return c.JSON(http.StatusForbidden, apierror.Forbidden(msg))
}

// UserPATGuard narrows a personal API token to its workspace and scopes. Inert
// for every other principal. Must run after WorkspaceRLS and
// RequireWorkspaceMemberScoped, which resolve and check the workspace a path
// names.
//
//   - Workspace pin: the request's workspace must come from the path and be the
//     token's; a route without one is refused unless it is in
//     UserPATWorkspaceFreeRoutes.
//   - read: GET/HEAD need the read scope.
//   - write: other methods need write, except the human-gate answer routes for
//     a human_gate:answer token, and a comment on a task whose gate is armed.
//   - human_gate:answer: the dedicated gate routes need it even with write;
//     PATCH {human_gate:false} and comment auto-release check it in the service
//     layer (actorctx.CanAnswerHumanGate).
func UserPATGuard(db *sqlx.DB) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			tok, ok := GetUserPAT(c)
			if !ok {
				return next(c)
			}
			method := c.Request().Method
			route := method + " " + c.Path()

			// 1. Workspace pin.
			if !UserPATWorkspaceFreeRoutes[route] {
				src, _ := c.Get(ContextKeyWorkspaceSource).(string)
				wsID, wsErr := GetWorkspaceID(c)
				mismatch, _ := c.Get(ContextKeyWorkspaceParamMismatch).(bool)
				if src != WorkspaceSourceParam || wsErr != nil || wsID != tok.WorkspaceID || mismatch {
					return userPATForbidden(c, "a personal API token reaches only its own workspace")
				}
			}

			// 2. Scopes.
			if route == "DELETE /api/v1/me/tokens/self" {
				// Any valid personal API token may revoke itself regardless of its scopes.
				return next(c)
			}
			if isReadMethod(method) {
				if route == "GET /api/v1/me/tokens/self" || userPATHasScope(c, domain.UserTokenScopeRead) {
					return next(c)
				}
				return userPATForbidden(c, "personal API token lacks the read scope")
			}

			canAnswer := userPATHasScope(c, domain.UserTokenScopeHumanGateAnswer)
			if userPATAnswerRoutes[route] {
				if !canAnswer {
					return userPATForbidden(c, "personal API token lacks the human_gate:answer scope")
				}
				return next(c)
			}
			if userPATHasScope(c, domain.UserTokenScopeWrite) {
				return next(c)
			}
			if canAnswer && route == userPATCommentRoute && taskGateArmed(c.Request().Context(), db, c.Param("task_id")) {
				return next(c)
			}
			return userPATForbidden(c, "personal API token lacks the write scope")
		}
	}
}

// taskGateArmed reports whether the task's human gate is armed. Any failure is
// "not armed" (the caller then refuses).
func taskGateArmed(ctx context.Context, db *sqlx.DB, rawTaskID string) bool {
	if db == nil {
		return false
	}
	id, err := uuid.Parse(rawTaskID)
	if err != nil {
		return false
	}
	var gated bool
	if err := db.QueryRowContext(ctx, `SELECT human_gate FROM tasks WHERE id = $1 AND deleted_at IS NULL`, id).Scan(&gated); err != nil {
		return false
	}
	return gated
}

// UserWorkspaceMembership is UserIsWorkspaceMember with a storage failure kept
// apart from "not a member": a membership row with a role, or the owner of the
// live workspace. Personal API token authentication uses it so an outage
// answers 503, not a 401 that reads as a revoked token.
func UserWorkspaceMembership(ctx context.Context, db *sqlx.DB, wsID, userID uuid.UUID) (bool, error) {
	if db == nil {
		return false, errors.New("workspace membership: no database")
	}
	var member bool
	err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM workspace_members wm
			JOIN workspaces w ON w.id = wm.workspace_id
			WHERE wm.workspace_id = $1 AND wm.user_id = $2 AND w.deleted_at IS NULL
			  AND wm.role IS NOT NULL
		) OR EXISTS (
			SELECT 1 FROM workspaces WHERE id = $1 AND owner_id = $2 AND deleted_at IS NULL
		)`, wsID, userID).Scan(&member)
	if err != nil {
		return false, err
	}
	return member, nil
}
