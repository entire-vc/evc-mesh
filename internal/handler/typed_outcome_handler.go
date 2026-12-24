package handler

import (
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// TypedOutcomeHandler serves the runner's side of typed turn outcomes: the
// reads /tasks/:task_id/turn-outcomes and /tasks/:task_id/wait, and the
// resolve /tasks/:task_id/waits/:wait_id/resolve (docs/api/typed-outcomes.md).
type TypedOutcomeHandler struct {
	outcomes service.TypedOutcomeService
	tasks    taskIDResolver
	shared   *SharedResultHandler
}

func (h *TypedOutcomeHandler) WithSharedResults(shared *SharedResultHandler) *TypedOutcomeHandler {
	h.shared = shared
	return h
}

func (h *TypedOutcomeHandler) sharedReceipt(c echo.Context, w *domain.TaskWait) error {
	if h.shared == nil {
		return handleError(c, apierror.NotFound("Shared result"))
	}
	return h.shared.receipt(c, w.TaskID, w.ID)
}

// NewTypedOutcomeHandler creates the handler.
func NewTypedOutcomeHandler(outcomes service.TypedOutcomeService, tasks taskIDResolver) *TypedOutcomeHandler {
	return &TypedOutcomeHandler{outcomes: outcomes, tasks: tasks}
}

// ListTurnOutcomes handles GET /tasks/:task_id/turn-outcomes?session_id=&limit=
// — the task's outcomes newest first, one session's when session_id is given.
// An empty list is the explicit no_outcome state, never an error.
func (h *TypedOutcomeHandler) ListTurnOutcomes(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	var sessionID *string
	if s := c.QueryParam("session_id"); s != "" {
		sessionID = &s
	}
	limit := 0
	if l := c.QueryParam("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 1 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("limit must be a positive integer"))
		}
	}
	list, err := h.outcomes.ListTurnOutcomes(c.Request().Context(), taskID, sessionID, limit)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, list)
}

// GetActiveWait handles GET /tasks/:task_id/wait?agent_id= — the active wait of
// that agent, or the newest active wait on the task without agent_id. None is
// 404 with error_code no_active_wait, so a reader tells "no wait" from "no task".
// With wait_id, returns that source card's exact receipt, including resolution.
func (h *TypedOutcomeHandler) GetActiveWait(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	if raw := c.QueryParam("wait_id"); raw != "" {
		waitID, perr := uuid.Parse(raw)
		if perr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid wait_id"))
		}
		w, rerr := h.outcomes.WaitReceipt(c.Request().Context(), taskID, waitID)
		if rerr != nil {
			return handleError(c, rerr)
		}
		if w.Kind == domain.TaskWaitSharedResult {
			return h.sharedReceipt(c, w)
		}
		if err = checkObserverWaitReader(c, w); err != nil {
			return handleError(c, err)
		}
		return c.JSON(http.StatusOK, w)
	}
	var agentID *uuid.UUID
	if a := c.QueryParam("agent_id"); a != "" {
		id, perr := uuid.Parse(a)
		if perr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
		}
		agentID = &id
	}
	w, err := h.outcomes.ActiveWait(c.Request().Context(), taskID, agentID)
	if err != nil {
		return handleError(c, err)
	}
	if w == nil {
		return c.JSON(http.StatusNotFound, &apierror.Error{
			Code:      http.StatusNotFound,
			ErrorCode: domain.CodeNoActiveWait,
			Message:   "no active wait on this task",
		})
	}
	if w.Kind == domain.TaskWaitSharedResult {
		return h.sharedReceipt(c, w)
	}
	if err = checkObserverWaitReader(c, w); err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, w)
}

// ResolveWait handles POST /tasks/:task_id/waits/:wait_id/resolve — the
// runner marks a wait ended by the event it observed
// (docs/api/typed-outcomes.md §Resolving a wait).
func (h *TypedOutcomeHandler) ResolveWait(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	if err != nil {
		return handleError(c, err)
	}
	waitID, err := uuid.Parse(c.Param("wait_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid wait id"))
	}
	if h.shared != nil {
		w, readErr := h.outcomes.WaitReceipt(c.Request().Context(), taskID, waitID)
		if readErr != nil {
			return handleError(c, readErr)
		}
		if w.Kind == domain.TaskWaitSharedResult {
			return h.shared.resolve(c, taskID, waitID)
		}
	}
	var in service.ResolveWaitInput
	if err = c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	by := service.WaitResolver{}
	by.AgentID, _ = mw.GetAgentID(c)
	by.AuthWorkspaceID, _ = mw.GetAgentAuthWorkspaceID(c)
	_, by.Connector = mw.GetOAuthConnectorUserID(c)
	_, _, nativeErr := observerNativeActor(c)
	by.Native = nativeErr == nil
	w, resolved, err := h.outcomes.ResolveWait(c.Request().Context(), taskID, waitID, by, in)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"wait": w, "resolved": resolved})
}
