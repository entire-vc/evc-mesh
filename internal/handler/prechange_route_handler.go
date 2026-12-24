package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type prechangeRouteStore interface {
	PrechangeRoutes(context.Context, uuid.UUID, uuid.UUID, bool) ([]domain.PrechangeRoute, error)
	ReplacePrechangeRoute(context.Context, uuid.UUID, uuid.UUID, domain.PrechangeRouteInput) (*domain.PrechangeRoute, error)
	TransitionPrechangeRoute(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID, string, string) (*domain.PrechangeRoute, error)
}

type PrechangeRouteHandler struct {
	store prechangeRouteStore
	tasks taskIDResolver
}

func NewPrechangeRouteHandler(store prechangeRouteStore, tasks taskIDResolver) *PrechangeRouteHandler {
	return &PrechangeRouteHandler{store: store, tasks: tasks}
}

func (h *PrechangeRouteHandler) scope(c echo.Context) (task, workspace uuid.UUID, err error) {
	workspace, err = middleware.GetWorkspaceID(c)
	if err != nil {
		return uuid.Nil, uuid.Nil, apierror.Forbidden("workspace context is required")
	}
	task, err = resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	return task, workspace, err
}

func (h *PrechangeRouteHandler) Get(c echo.Context) error {
	task, ws, err := h.scope(c)
	if err != nil {
		return handleError(c, err)
	}
	history := c.QueryParam("include_history") == "true"
	routes, err := h.store.PrechangeRoutes(c.Request().Context(), task, ws, history)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	if history {
		return c.JSON(http.StatusOK, struct {
			domain.PrechangeRoute
			History []domain.PrechangeRoute `json:"history"`
		}{PrechangeRoute: routes[0], History: routes})
	}
	return c.JSON(http.StatusOK, routes[0])
}

func (h *PrechangeRouteHandler) Put(c echo.Context) error {
	task, ws, err := h.scope(c)
	if err != nil {
		return handleError(c, err)
	}
	in := domain.PrechangeRouteInput{Version: 2}
	if !decodePrechangeRouteBody(c, &in) {
		return handleError(c, apierror.BadRequest("invalid PRE-CHANGE route body"))
	}
	route, err := h.store.ReplacePrechangeRoute(c.Request().Context(), task, ws, in)
	if err != nil {
		return commandError(c, err)
	}
	return c.JSON(http.StatusOK, route)
}

func (h *PrechangeRouteHandler) Transition(c echo.Context) error {
	task, ws, err := h.scope(c)
	if err != nil {
		return handleError(c, err)
	}
	var in struct {
		RouteID *uuid.UUID `json:"route_id"`
		State   string     `json:"state"`
		Reason  string     `json:"reason"`
	}
	if !decodePrechangeRouteBody(c, &in) {
		return handleError(c, apierror.BadRequest("invalid PRE-CHANGE transition body"))
	}
	route, err := h.store.TransitionPrechangeRoute(c.Request().Context(), task, ws, in.RouteID, in.State, in.Reason)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, route)
}

func decodePrechangeRouteBody(c echo.Context, out any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Response().Writer, c.Request().Body, 32<<10))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF
}
