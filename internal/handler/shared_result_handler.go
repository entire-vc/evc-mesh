package handler

import (
	"context"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type sharedResultRepository interface {
	Stage(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultStageRequest) (*domain.SharedResultStaged, error)
	Preview(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (*domain.SharedResultPreview, error)
	PreviewContent(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (*domain.SharedResultContentPreview, error)
	Authorize(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultConsentRequest) (*domain.SharedResultDisclosure, error)
	Activate(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultGrantMutation) (*domain.SharedResultDisclosure, error)
	Revoke(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultGrantMutation) (*domain.SharedResultDisclosure, error)
	Inspect(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (any, error)
	Content(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (*domain.SharedResultContentPreview, error)
	Arm(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultWaitRequest, *domain.ResultFence) (*domain.SharedResultAcceptedWait, error)
	WaitReceipt(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (any, error)
	Claim(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultClaim) (any, error)
	Cancel(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (any, error)
	Deliver(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, domain.SharedResultDeliveryRequest) (any, error)
}

// SharedResultHandler exposes only the consented object projection. Global
// export/grant paths deliberately do not require source project membership:
// disclosure authority is independently checked by the transactional repository.
type SharedResultHandler struct {
	repo         sharedResultRepository
	tasks        taskIDResolver
	capabilities domain.SharedResultCapabilities
}

func NewSharedResultHandler(repo sharedResultRepository, tasks taskIDResolver, capability, exposure bool) *SharedResultHandler {
	return &SharedResultHandler{repo: repo, tasks: tasks, capabilities: domain.NewSharedResultCapabilities(capability, exposure)}
}

func sharedResultActor(c echo.Context) (actor, ws uuid.UUID, err error) {
	if _, reader := mw.ReaderProjectID(c); reader {
		return uuid.Nil, uuid.Nil, apierror.NotFound("Shared result")
	}
	actor, ws, err = observerNativeActor(c)
	if err != nil {
		return uuid.Nil, uuid.Nil, apierror.NotFound("Shared result")
	}
	return actor, ws, nil
}

func sharedResultKey(c echo.Context) (uuid.UUID, error) {
	raw := c.Request().Header.Get("Idempotency-Key")
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil || raw != id.String() {
		return uuid.Nil, apierror.BadRequest("Idempotency-Key UUID is required")
	}
	return id, nil
}

func sharedResultParam(c echo.Context, name string) (uuid.UUID, error) {
	raw := c.Param(name)
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil || raw != id.String() {
		return uuid.Nil, apierror.BadRequest("Invalid shared result identifier")
	}
	return id, nil
}

func bindSharedResult[T interface{ Validate() error }](c echo.Context, body *T) error {
	// 1 MiB of copied bytes expands under base64; the wire still has a hard
	// independent bound and the domain checks the decoded aggregate.
	raw, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, 2<<20))
	if err != nil || domain.DecodeSharedResultJSON(raw, body) != nil || (*body).Validate() != nil {
		return apierror.BadRequest("Invalid shared result request")
	}
	return nil
}

func sharedResultResponse(c echo.Context, status int, value any, err error) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(status, value)
}

func (h *SharedResultHandler) Capabilities(c echo.Context) error {
	if _, _, err := sharedResultActor(c); err != nil {
		return handleError(c, err)
	}
	return sharedResultResponse(c, http.StatusOK, h.capabilities, nil)
}

func (h *SharedResultHandler) Stage(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	source, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	key, err := sharedResultKey(c)
	if err != nil {
		return handleError(c, err)
	}
	var body domain.SharedResultStageRequest
	if err = bindSharedResult(c, &body); err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Stage(c.Request().Context(), a, ws, source, key, body)
	return sharedResultResponse(c, http.StatusCreated, v, err)
}

func (h *SharedResultHandler) Preview(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	id, err := sharedResultParam(c, "export_id")
	if err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Preview(c.Request().Context(), a, ws, id)
	return sharedResultResponse(c, http.StatusOK, v, err)
}

func (h *SharedResultHandler) PreviewContent(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	id, err := sharedResultParam(c, "export_id")
	if err != nil {
		return handleError(c, err)
	}
	file, err := sharedResultParam(c, "export_artifact_id")
	if err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.PreviewContent(c.Request().Context(), a, ws, id, file)
	return sharedResultResponse(c, http.StatusOK, v, err)
}

func (h *SharedResultHandler) Authorize(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	id, err := sharedResultParam(c, "export_id")
	if err != nil {
		return handleError(c, err)
	}
	key, err := sharedResultKey(c)
	if err != nil {
		return handleError(c, err)
	}
	var body domain.SharedResultConsentRequest
	if err = bindSharedResult(c, &body); err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Authorize(c.Request().Context(), a, ws, id, key, body)
	return sharedResultResponse(c, http.StatusCreated, v, err)
}

func (h *SharedResultHandler) Activate(c echo.Context) error { return h.mutateGrant(c, false) }
func (h *SharedResultHandler) Revoke(c echo.Context) error   { return h.mutateGrant(c, true) }

func (h *SharedResultHandler) mutateGrant(c echo.Context, revoke bool) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	id, err := sharedResultParam(c, "disclosure_id")
	if err != nil {
		return handleError(c, err)
	}
	key, err := sharedResultKey(c)
	if err != nil {
		return handleError(c, err)
	}
	var body domain.SharedResultGrantMutation
	if err = bindSharedResult(c, &body); err != nil {
		return handleError(c, err)
	}
	var v *domain.SharedResultDisclosure
	if revoke {
		v, err = h.repo.Revoke(c.Request().Context(), a, ws, id, key, body)
	} else {
		v, err = h.repo.Activate(c.Request().Context(), a, ws, id, key, body)
	}
	return sharedResultResponse(c, http.StatusOK, v, err)
}

func (h *SharedResultHandler) Inspect(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	id, err := sharedResultParam(c, "disclosure_id")
	if err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Inspect(c.Request().Context(), a, ws, id)
	return sharedResultResponse(c, http.StatusOK, v, err)
}

func (h *SharedResultHandler) Content(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	id, err := sharedResultParam(c, "disclosure_id")
	if err != nil {
		return handleError(c, err)
	}
	file, err := sharedResultParam(c, "export_artifact_id")
	if err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Content(c.Request().Context(), a, ws, id, file)
	return sharedResultResponse(c, http.StatusOK, v, err)
}

func (h *SharedResultHandler) arm(c echo.Context, task uuid.UUID, body domain.SharedResultWaitRequest, fence *domain.ResultFence) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	key, err := sharedResultKey(c)
	if err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Arm(c.Request().Context(), a, ws, task, key, body, fence)
	return sharedResultResponse(c, http.StatusCreated, v, err)
}

func (h *SharedResultHandler) receipt(c echo.Context, task, wait uuid.UUID) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.WaitReceipt(c.Request().Context(), a, ws, task, wait)
	return sharedResultResponse(c, http.StatusOK, v, err)
}

func (h *SharedResultHandler) resolve(c echo.Context, task, wait uuid.UUID) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	key, err := sharedResultKey(c)
	if err != nil {
		return handleError(c, err)
	}
	var body domain.SharedResultResolveRequest
	if err = bindSharedResult(c, &body); err != nil {
		return handleError(c, err)
	}
	var v any
	if body.Resolution == "cancelled" {
		v, err = h.repo.Cancel(c.Request().Context(), a, ws, task, wait, key)
	} else {
		v, err = h.repo.Claim(c.Request().Context(), a, ws, task, wait, key, *body.SharedResultClaim)
	}
	return sharedResultResponse(c, http.StatusOK, map[string]any{"wait": v, "resolved": true}, err)
}

func (h *SharedResultHandler) Delivery(c echo.Context) error {
	a, ws, err := sharedResultActor(c)
	if err != nil {
		return handleError(c, err)
	}
	task, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	wait, err := sharedResultParam(c, "wait_id")
	if err != nil {
		return handleError(c, err)
	}
	key, err := sharedResultKey(c)
	if err != nil {
		return handleError(c, err)
	}
	var body domain.SharedResultDeliveryRequest
	if err = bindSharedResult(c, &body); err != nil {
		return handleError(c, err)
	}
	v, err := h.repo.Deliver(c.Request().Context(), a, ws, task, wait, key, body)
	return sharedResultResponse(c, http.StatusOK, v, err)
}
