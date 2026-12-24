package handler

import (
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// UserAPITokenHandler serves the scoped personal API tokens (mpat_) of the
// signed-in user: /api/v1/me/tokens*. Issue, list and revoke-by-id are mounted
// behind mw.RequireUserAuth(), which refuses a personal API token, so a token
// can never mint, list or revoke other tokens; /me/tokens/self (GET and DELETE)
// is the one route a token reaches here, operating strictly on itself.
type UserAPITokenHandler struct {
	svc *service.UserAPITokenService
}

// NewUserAPITokenHandler builds the handler.
func NewUserAPITokenHandler(svc *service.UserAPITokenService) *UserAPITokenHandler {
	return &UserAPITokenHandler{svc: svc}
}

type issueUserAPITokenRequest struct {
	Label         string    `json:"label"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	Scopes        []string  `json:"scopes"`
	ExpiresInDays int       `json:"expires_in_days"`
}

type userAPITokenResponse struct {
	ID            uuid.UUID  `json:"id"`
	UserID        uuid.UUID  `json:"user_id"`
	WorkspaceID   uuid.UUID  `json:"workspace_id"`
	WorkspaceName string     `json:"workspace_name,omitempty"`
	TokenPrefix   string     `json:"token_prefix"`
	Label         string     `json:"label"`
	Scopes        []string   `json:"scopes"`
	ExpiresAt     time.Time  `json:"expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

type issuedUserAPITokenResponse struct {
	userAPITokenResponse
	// Token is the raw secret, returned by this response only.
	Token string `json:"token"`
}

type selfUserAPITokenResponse struct {
	ID          uuid.UUID `json:"id"`
	UserID      uuid.UUID `json:"user_id"`
	WorkspaceID uuid.UUID `json:"workspace_id"`
	Label       string    `json:"label"`
	Scopes      []string  `json:"scopes"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Issue handles POST /me/tokens.
func (h *UserAPITokenHandler) Issue(c echo.Context) error {
	userID, err := mw.GetUserID(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("user authentication required"))
	}
	var req issueUserAPITokenRequest
	if bindErr := c.Bind(&req); bindErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	issued, err := h.svc.Issue(c.Request().Context(), service.IssueUserAPITokenInput{
		UserID:        userID,
		WorkspaceID:   req.WorkspaceID,
		Label:         req.Label,
		Scopes:        req.Scopes,
		ExpiresInDays: req.ExpiresInDays,
	})
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Response().Header().Set("Pragma", "no-cache")
	t := issued.Token
	return c.JSON(http.StatusCreated, issuedUserAPITokenResponse{
		userAPITokenResponse: userAPITokenResponse{
			ID: t.ID, UserID: t.UserID, WorkspaceID: t.WorkspaceID, TokenPrefix: t.TokenPrefix,
			Label: t.Label, Scopes: t.Scopes, ExpiresAt: t.ExpiresAt, CreatedAt: t.CreatedAt,
		},
		Token: issued.Raw,
	})
}

// List handles GET /me/tokens (metadata only, never a secret or digest).
func (h *UserAPITokenHandler) List(c echo.Context) error {
	userID, err := mw.GetUserID(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("user authentication required"))
	}
	toks, err := h.svc.List(c.Request().Context(), userID)
	if err != nil {
		return handleError(c, err)
	}
	out := make([]userAPITokenResponse, 0, len(toks))
	for _, t := range toks {
		out = append(out, userAPITokenResponse{
			ID: t.ID, UserID: t.UserID, WorkspaceID: t.WorkspaceID, WorkspaceName: t.WorkspaceName,
			TokenPrefix: t.TokenPrefix, Label: t.Label, Scopes: t.Scopes, ExpiresAt: t.ExpiresAt,
			LastUsedAt: t.LastUsedAt, RevokedAt: t.RevokedAt, CreatedAt: t.CreatedAt,
		})
	}
	return c.JSON(http.StatusOK, map[string]any{"tokens": out})
}

// Revoke handles DELETE /me/tokens/:token_id.
func (h *UserAPITokenHandler) Revoke(c echo.Context) error {
	userID, err := mw.GetUserID(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("user authentication required"))
	}
	tokenID, err := uuid.Parse(c.Param("token_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid token_id"))
	}
	if err := h.svc.Revoke(c.Request().Context(), userID, tokenID); err != nil {
		return handleError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// Self handles GET /me/tokens/self: the metadata of the personal API token the
// request authenticated with. Any other credential gets 403.
func (h *UserAPITokenHandler) Self(c echo.Context) error {
	t, ok := mw.GetUserPAT(c)
	if !ok {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("this route answers only for a personal API token"))
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, selfUserAPITokenResponse{
		ID: t.ID, UserID: t.UserID, WorkspaceID: t.WorkspaceID, Label: t.Label,
		Scopes: t.Scopes, ExpiresAt: t.ExpiresAt,
	})
}

// RevokeSelf handles DELETE /me/tokens/self: revokes strictly the personal API
// token authenticating the current request. Any other credential (JWT, agent
// key, OAuth connector) gets 403.
func (h *UserAPITokenHandler) RevokeSelf(c echo.Context) error {
	t, ok := mw.GetUserPAT(c)
	if !ok {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("this route answers only for a personal API token"))
	}
	if err := h.svc.RevokeSelf(c.Request().Context(), t); err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.NoContent(http.StatusNoContent)
}
