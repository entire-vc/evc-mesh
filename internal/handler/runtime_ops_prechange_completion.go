package handler

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func (h *RuntimeHandler) PublishOpsPrechangeSHIP(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	if !mw.IsAgentKey(c) {
		return handleError(c, apierror.Forbidden("ops-prechange SHIP requires an agent key"))
	}
	var input domain.RuntimeOpsPrechangeSHIPInput
	if err = runtimeBody(c, &input); err != nil {
		return handleError(c, err)
	}
	if !input.Valid() {
		return handleError(c, apierror.BadRequest("invalid ops-prechange SHIP"))
	}
	if !mw.MayAccessTask(c, input.TaskID) {
		return handleError(c, apierror.NotFound("Source task"))
	}
	value, err := h.repo.PublishOpsPrechangeSHIP(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	status := http.StatusCreated
	if value.Replayed {
		status = http.StatusOK
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(status, value)
}

func (h *RuntimeHandler) RecordOpsPrechangeCompletion(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	if !mw.IsAgentKey(c) {
		return handleError(c, apierror.Forbidden("ops-prechange completion requires an agent key"))
	}
	var input domain.RuntimeOpsPrechangeCompletionInput
	if err = runtimeBody(c, &input); err != nil {
		return handleError(c, err)
	}
	if !mw.MayAccessTask(c, input.TaskID) {
		return handleError(c, apierror.NotFound("Source task"))
	}
	value, err := h.repo.RecordOpsPrechangeCompletion(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c), input)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, value)
}

func (h *RuntimeHandler) VerifyOpsPrechangeCompletion(c echo.Context) error {
	ws, owner, id, err := runtimeReservationScope(c, true)
	if err != nil {
		return handleError(c, err)
	}
	if !mw.IsAgentKey(c) {
		return handleError(c, apierror.Forbidden("ops-prechange completion requires an agent key"))
	}
	var expected domain.RuntimeOpsPrechangeCompletionPins
	if err = runtimeBody(c, &expected); err != nil {
		return handleError(c, err)
	}
	if !mw.MayAccessTask(c, expected.TaskID) {
		return handleError(c, apierror.NotFound("Source task"))
	}
	value, err := h.repo.VerifyOpsPrechangeCompletion(c.Request().Context(), owner, ws, c.Param("binding_id"), id, runtimeActor(c), expected)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, value)
}
