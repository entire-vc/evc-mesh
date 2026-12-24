package handler

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func googleStageActor(c echo.Context, ws uuid.UUID) (repository.RuntimeActor, error) {
	actor := runtimeActor(c)
	actor.AuthGrantID = mw.AgentKeyGrantID(c)
	if !mw.IsAgentKey(c) || actor.AuthGrantID == uuid.Nil || actor.UserID != uuid.Nil || actor.AgentID == uuid.Nil || actor.AuthWorkspaceID != ws || actor.Connector ||
		mw.GetChatSession(c) != nil || mw.GetExtensionPrincipal(c) != nil {
		return actor, apierror.Forbidden("Gemini StageReceipt requires a plain workspace agent key")
	}
	return actor, nil
}

func (h *RuntimeHandler) GoogleStageReceipt(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "private, no-store")
	ws, owner, _, err := runtimeReservationScope(c, false)
	if err != nil {
		return handleError(c, err)
	}
	actor, err := googleStageActor(c, ws)
	if err != nil {
		return handleError(c, err)
	}
	var in domain.RuntimeStageQuery
	err = runtimeBody(c, &in, "lane", "agent_id", "task_id", "profile_id", "fence", "profile_revision", "pool_set_digest")
	if err != nil {
		return handleError(c, err)
	}
	if in.Lane != c.Param("binding_id") {
		return handleError(c, apierror.BadRequest("Gemini StageQuery lane must match the path"))
	}
	if !mw.MayAccessTask(c, in.TaskID) {
		return handleError(c, apierror.NotFound("Task"))
	}
	receipt, err := h.repo.GoogleStageReceipt(c.Request().Context(), owner, ws, actor, in)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, receipt)
}

func (h *RuntimeHandler) SaveGoogleStageNative(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	actor, err := googleStageActor(c, ws)
	if err != nil {
		return handleError(c, err)
	}
	var in domain.RuntimeStageNativeReport
	err = runtimeBody(c, &in, "source_ref", "observed_at", "valid_until", "catalog_revision", "catalog_digest",
		"profile_id", "external_account_ref", "exact_account_ready", "auth_status", "pools")
	if err != nil {
		return handleError(c, err)
	}
	if err = h.repo.SaveGoogleStageNative(c.Request().Context(), ws, actor, in); err != nil {
		return handleError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

func (h *RuntimeHandler) SaveGoogleStageSpend(c echo.Context) error {
	ws, err := runtimeWorkspace(c)
	if err != nil {
		return handleError(c, err)
	}
	actor, err := googleStageActor(c, ws)
	if err != nil {
		return handleError(c, err)
	}
	var in domain.RuntimeStageSpendReport
	if err = runtimeBody(c, &in, "source_ref", "observed_at", "valid_until", "query", "spend_status"); err != nil {
		return handleError(c, err)
	}
	if err = h.repo.SaveGoogleStageSpend(c.Request().Context(), ws, actor, in); err != nil {
		return handleError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}
