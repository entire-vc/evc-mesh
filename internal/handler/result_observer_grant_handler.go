package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type observerGrantRepository interface {
	Create(context.Context, uuid.UUID, uuid.UUID, domain.ResultObserverGrant) (*domain.ResultObserverGrant, error)
	Get(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, bool) (*domain.ResultObserverGrant, error)
}

type ResultObserverGrantHandler struct {
	grants observerGrantRepository
	tasks  taskIDResolver
}

func NewResultObserverGrantHandler(grants observerGrantRepository, tasks taskIDResolver) *ResultObserverGrantHandler {
	return &ResultObserverGrantHandler{grants: grants, tasks: tasks}
}

// Every new capability operation requires the presented native workspace key,
// including receipt reads. Actor-shaped delegation is never a native identity.
func observerNativeActor(c echo.Context) (agentID, workspaceID uuid.UUID, err error) {
	_, connector := mw.GetOAuthConnectorUserID(c)
	if !mw.IsAgent(c) || connector || mw.IsReadOnlyAgent(c) || mw.IsExtension(c) || mw.IsChatSession(c) || mw.IsUserPAT(c) {
		return uuid.Nil, uuid.Nil, apierror.Forbidden("result observer requires a native workspace agent")
	}
	agent, err := mw.GetAgentID(c)
	if err != nil || agent == uuid.Nil {
		return uuid.Nil, uuid.Nil, apierror.Forbidden("native agent required")
	}
	ws, err := mw.GetAgentAuthWorkspaceID(c)
	if err != nil || ws == uuid.Nil {
		return uuid.Nil, uuid.Nil, apierror.Forbidden("native workspace key required")
	}
	routeWS, err := mw.GetWorkspaceID(c)
	if err != nil || routeWS != ws {
		return uuid.Nil, uuid.Nil, apierror.Forbidden("workspace mismatch")
	}
	return agent, ws, nil
}

func (h *ResultObserverGrantHandler) Create(c echo.Context) error {
	actor, ws, err := observerNativeActor(c)
	if err != nil {
		return handleError(c, err)
	}
	source, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	var body struct {
		ReceiverTaskID    uuid.UUID `json:"receiver_task_id"`
		ConsumerAgentID   uuid.UUID `json:"consumer_agent_id"`
		ResultName        string    `json:"result_name"`
		ResultHeadSHA     string    `json:"result_head_sha"`
		ResultPreviewRef  string    `json:"result_preview_ref"`
		ResultPublisherID uuid.UUID `json:"result_publisher_id"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 16384))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&body); err != nil {
		return handleError(c, apierror.BadRequest("invalid grant body"))
	}
	if err = dec.Decode(new(any)); err != io.EOF {
		return handleError(c, apierror.BadRequest("one grant body required"))
	}
	g, err := h.grants.Create(c.Request().Context(), actor, ws, domain.ResultObserverGrant{
		NamedResultBinding: domain.NamedResultBinding{TargetTaskID: source, ResultName: body.ResultName, ResultHeadSHA: body.ResultHeadSHA, ResultPreviewRef: body.ResultPreviewRef, ResultPublisherID: body.ResultPublisherID},
		ReceiverTaskID:     body.ReceiverTaskID, ConsumerAgentID: body.ConsumerAgentID})
	if err != nil {
		return turnError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusCreated, g)
}

func (h *ResultObserverGrantHandler) Get(c echo.Context) error    { return h.get(c, false) }
func (h *ResultObserverGrantHandler) Revoke(c echo.Context) error { return h.get(c, true) }

func (h *ResultObserverGrantHandler) get(c echo.Context, revoke bool) error {
	actor, ws, err := observerNativeActor(c)
	if err != nil {
		return handleError(c, err)
	}
	task, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	id, err := uuid.Parse(c.Param("observer_grant_id"))
	if err != nil {
		return handleError(c, apierror.BadRequest("invalid observer grant id"))
	}
	g, err := h.grants.Get(c.Request().Context(), actor, ws, task, id, revoke)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, g)
}

func checkObserverWaitReader(c echo.Context, w *domain.TaskWait) error {
	if w == nil || w.ResultObserverGrantID == nil {
		return nil
	}
	actor, _, err := observerNativeActor(c)
	if err != nil {
		return err
	}
	if actor != w.AgentID {
		return apierror.NotFound("Wait")
	}
	return nil
}
