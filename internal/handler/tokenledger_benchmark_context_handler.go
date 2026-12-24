package handler

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/extensions/uictx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type benchmarkContextRequest struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
}

type benchmarkContextResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TokenLedgerBenchmarkContext issues a read bearer to a workspace member.
func (h *ExtensionUIHandler) TokenLedgerBenchmarkContext(c echo.Context) error {
	ctx := c.Request().Context()
	userID, ok := currentUserID(c)
	if !ok {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("a signed-in user is required"))
	}
	var req benchmarkContextRequest
	if err := c.Bind(&req); err != nil || req.WorkspaceID == uuid.Nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("workspace_id is required"))
	}
	role, err := h.members.GetRole(ctx, req.WorkspaceID, userID)
	if err != nil || role == "" {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("not a member of this workspace"))
	}
	const extensionID = "tokenledger"
	if _, found := h.reg.Get(extensionID); !found {
		return c.JSON(http.StatusNotFound, apierror.NotFound("extension"))
	}
	resolved, err := h.reg.Resolve(ctx, req.WorkspaceID, extensionID)
	if err != nil {
		return handleError(c, err)
	}
	if !resolved.Enabled {
		return c.JSON(http.StatusConflict, apierror.Conflict("the extension is not enabled in this workspace"))
	}
	token, expires, err := h.signer.IssueTokenLedgerBenchmark(ctx, userID, req.WorkspaceID)
	if errors.Is(err, uictx.ErrKeyUnavailable) {
		return c.JSON(http.StatusServiceUnavailable, apierror.ServiceUnavailable("signing key is not available on this instance"))
	}
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, benchmarkContextResponse{Token: token, ExpiresAt: expires})
}
