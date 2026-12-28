package handler

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const contextKeyAdminActor = "admin_actor_label"

// QuotaHandler serves self-service workspace limit reads and instance-admin
// workspace quota management endpoints.
type QuotaHandler struct {
	quotaService  service.QuotaService
	authService   *auth.Service
	admins        InstanceAdminChecker
	adminAPIToken string
}

// NewQuotaHandler creates a QuotaHandler. adminAPIToken may be empty, in which
// case only authenticated human instance admins may access /api/v1/admin/*.
func NewQuotaHandler(
	quotaService service.QuotaService,
	authService *auth.Service,
	admins InstanceAdminChecker,
	adminAPIToken string,
) *QuotaHandler {
	return &QuotaHandler{
		quotaService:  quotaService,
		authService:   authService,
		admins:        admins,
		adminAPIToken: strings.TrimSpace(adminAPIToken),
	}
}

// AdminAuth authorizes /api/v1/admin/* requests via either:
//  1. Constant-time match against MESH_ADMIN_API_TOKEN (Bearer token), or
//  2. Authenticated human JWT belonging to an instance admin.
//
// Fails closed when adminAPIToken is empty and the caller is not an instance admin.
func (h *QuotaHandler) AdminAuth() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			bearer := ""
			authHeader := c.Request().Header.Get("Authorization")
			if strings.HasPrefix(authHeader, "Bearer ") {
				bearer = strings.TrimPrefix(authHeader, "Bearer ")
			}

			if h.adminAPIToken != "" && bearer != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(h.adminAPIToken)) == 1 {
				c.Set(contextKeyAdminActor, "admin_token")
				return next(c)
			}

			if c.Request().Header.Get("X-Agent-Key") != "" {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("admin endpoints require an instance administrator or admin token"))
			}

			if bearer == "" || h.authService == nil {
				return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("authentication required"))
			}

			claims, err := h.authService.ValidateAccessToken(bearer)
			if err != nil {
				return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("invalid credentials"))
			}
			userID, err := uuid.Parse(claims.Subject)
			if err != nil {
				return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("invalid token subject"))
			}
			if h.admins == nil {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("instance admin checker unavailable"))
			}
			ok, err := h.admins.IsInstanceAdmin(c.Request().Context(), userID)
			if err != nil {
				return c.JSON(http.StatusInternalServerError, apierror.InternalError("admin check failed"))
			}
			if !ok {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("only an instance administrator can access admin endpoints"))
			}

			c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
			c.Set(mw.ContextKeyUserID, userID)
			c.Set(mw.ContextKeyEmail, claims.Email)
			c.Set(contextKeyAdminActor, "user:"+userID.String())
			goCtx := actorctx.WithActor(c.Request().Context(), userID, domain.ActorTypeUser)
			goCtx = actorctx.WithActorName(goCtx, claims.Name)
			c.SetRequest(c.Request().WithContext(goCtx))
			return next(c)
		}
	}
}

// GetWorkspaceLimits handles GET /api/v1/workspaces/:ws_id/limits.
func (h *QuotaHandler) GetWorkspaceLimits(c echo.Context) error {
	wsID, err := uuid.Parse(c.Param("ws_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid workspace_id"))
	}
	snapshot, err := h.quotaService.GetWorkspaceLimits(c.Request().Context(), wsID)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, snapshot)
}

// ListAdminWorkspaces handles GET /api/v1/admin/workspaces.
func (h *QuotaHandler) ListAdminWorkspaces(c echo.Context) error {
	filter := domain.AdminWorkspaceFilter{
		PlanID: strings.TrimSpace(c.QueryParam("plan_id")),
		Search: strings.TrimSpace(c.QueryParam("search")),
		Limit:  50,
	}
	if raw := strings.TrimSpace(c.QueryParam("owner_id")); raw != "" {
		ownerID, err := uuid.Parse(raw)
		if err != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid owner_id"))
		}
		filter.OwnerID = &ownerID
	}
	if raw := strings.TrimSpace(c.QueryParam("read_only_mode")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid read_only_mode"))
		}
		filter.ReadOnlyMode = &v
	}
	if raw := strings.TrimSpace(c.QueryParam("expires_before")); raw != "" {
		ts, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("expires_before must be RFC3339"))
		}
		filter.ExpiresBefore = &ts
	}
	if raw := strings.TrimSpace(c.QueryParam("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid limit"))
		}
		filter.Limit = n
	}
	if raw := strings.TrimSpace(c.QueryParam("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid offset"))
		}
		filter.Offset = n
	}
	if filter.Limit == 0 {
		filter.Limit = 50
	}
	if filter.Limit > 200 {
		filter.Limit = 200
	}

	items, total, err := h.quotaService.ListAdminWorkspaces(c.Request().Context(), filter)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"items":  items,
		"total":  total,
		"limit":  filter.Limit,
		"offset": filter.Offset,
	})
}

// UpdateAdminWorkspaceLimits handles PUT /api/v1/admin/workspaces/:ws_id/limits.
func (h *QuotaHandler) UpdateAdminWorkspaceLimits(c echo.Context) error {
	wsID, err := uuid.Parse(c.Param("ws_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid workspace_id"))
	}
	var req domain.UpdateWorkspaceLimitsRequest
	if bindErr := c.Bind(&req); bindErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	actorLabel, _ := c.Get(contextKeyAdminActor).(string)
	snapshot, err := h.quotaService.UpdateWorkspaceLimits(c.Request().Context(), wsID, req, actorLabel)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, snapshot)
}
