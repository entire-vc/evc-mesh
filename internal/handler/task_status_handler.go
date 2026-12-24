package handler

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// TaskStatusHandler handles HTTP requests for task status management.
type TaskStatusHandler struct {
	statusService service.TaskStatusService
}

// NewTaskStatusHandler creates a new TaskStatusHandler with the given service.
func NewTaskStatusHandler(ss service.TaskStatusService) *TaskStatusHandler {
	return &TaskStatusHandler{statusService: ss}
}

// createTaskStatusRequest represents the JSON body for creating a task status.
type createTaskStatusRequest struct {
	Name      string                `json:"name"`
	Slug      string                `json:"slug"`
	IsDefault bool                  `json:"is_default"`
	Color     string                `json:"color"`
	Category  domain.StatusCategory `json:"category"`
}

// updateTaskStatusRequest represents the JSON body for updating a task status.
type updateTaskStatusRequest struct {
	Name      *string                `json:"name"`
	IsDefault *bool                  `json:"is_default"`
	Slug      *string                `json:"slug"`
	Color     *string                `json:"color"`
	Category  *domain.StatusCategory `json:"category"`
}

// reorderStatusesRequest represents the JSON body for reordering statuses.
type reorderStatusesRequest struct {
	StatusIDs []uuid.UUID `json:"status_ids"`
}

// List handles GET /projects/:proj_id/statuses
func (h *TaskStatusHandler) List(c echo.Context) error {
	projIDStr := c.Param("proj_id")
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
	}

	statuses, err := h.statusService.ListByProject(c.Request().Context(), projID)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, statuses)
}

// ListByTask handles GET /tasks/:task_id/statuses
//
// It returns the statuses of the project the task belongs to. The route is registered
// under the workspace gate — deliberately the same gate as POST /tasks/:task_id/move,
// which cannot be performed without this lookup. Project-scoped status routes keep
// their project gate; this is an additive path, not a relaxation of those.
func (h *TaskStatusHandler) ListByTask(c echo.Context) error {
	taskIDStr := c.Param("task_id")
	taskID, err := uuid.Parse(taskIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}

	statuses, err := h.statusService.ListByTask(c.Request().Context(), taskID)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, statuses)
}

// Create handles POST /projects/:proj_id/statuses
func (h *TaskStatusHandler) Create(c echo.Context) error {
	projIDStr := c.Param("proj_id")
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
	}

	var req createTaskStatusRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if req.Name == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"name": "name is required",
		}))
	}

	status := &domain.TaskStatus{
		ID:        uuid.New(),
		ProjectID: projID,
		Name:      req.Name,
		Slug:      req.Slug,
		IsDefault: req.IsDefault,
		Color:     req.Color,
		Category:  req.Category,
	}

	if err := h.statusService.Create(c.Request().Context(), status); err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusCreated, status)
}

// Delete handles DELETE /projects/:proj_id/statuses/:status_id.
func (h *TaskStatusHandler) Delete(c echo.Context) error {
	projectID, err := uuid.Parse(c.Param("proj_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
	}
	statusID, err := uuid.Parse(c.Param("status_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid status_id"))
	}

	// Resolve through the project in the URL, never delete an arbitrary status
	// just because the caller may manage a different project.
	statuses, err := h.statusService.ListByProject(c.Request().Context(), projectID)
	if err != nil {
		return handleError(c, err)
	}
	for _, status := range statuses {
		if status.ID == statusID {
			if err := h.statusService.Delete(c.Request().Context(), statusID); err != nil {
				return handleError(c, err)
			}
			return c.NoContent(http.StatusNoContent)
		}
	}
	return c.JSON(http.StatusNotFound, apierror.NotFound("TaskStatus"))
}

// Update handles PATCH /projects/:proj_id/statuses/:status_id
//
// The status has to belong to the project in the path. It did not have to before:
// :proj_id was only ever read by the middleware, the handler addressed the status
// by its own id, and the service merged whatever it found. So a member of any
// workspace could send their own :proj_id together with a stranger's :status_id
// and rename, recolour or recategorise another tenant's workflow column — 200, and
// the write landed. Recategorising is the sharp end: a status silently moved to
// "done" closes that tenant's tasks out from under them.
//
// The guard refuses this request before it arrives now
// (middleware.workspaceParamResolvers); this is the same check written where the
// write happens.
func (h *TaskStatusHandler) Update(c echo.Context) error {
	projID, err := uuid.Parse(c.Param("proj_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
	}

	statusIDStr := c.Param("status_id")
	statusID, err := uuid.Parse(statusIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid status_id"))
	}

	existing, err := h.statusService.ListByProject(c.Request().Context(), projID)
	if err != nil {
		return handleError(c, err)
	}
	belongs := false
	for i := range existing {
		if existing[i].ID == statusID {
			belongs = true
			break
		}
	}
	if !belongs {
		return c.JSON(http.StatusNotFound, apierror.NotFound("TaskStatus"))
	}

	var req updateTaskStatusRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	// Build an update from the request. We pass a minimal TaskStatus with
	// only the fields that need updating; the service layer handles the merge.
	status := &domain.TaskStatus{
		ID: statusID,
	}

	if req.Name != nil {
		status.Name = *req.Name
	}
	if req.Slug != nil {
		status.Slug = *req.Slug
	}
	if req.Color != nil {
		status.Color = *req.Color
	}
	if req.Category != nil {
		status.Category = *req.Category
	}

	var defaultChange []bool
	if req.IsDefault != nil {
		defaultChange = []bool{*req.IsDefault}
	}
	if err := h.statusService.Update(c.Request().Context(), status, defaultChange...); err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, status)
}

// Reorder handles PUT /projects/:proj_id/statuses/reorder
func (h *TaskStatusHandler) Reorder(c echo.Context) error {
	projIDStr := c.Param("proj_id")
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
	}

	var req reorderStatusesRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if len(req.StatusIDs) == 0 {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"status_ids": "status_ids is required",
		}))
	}

	if err := h.statusService.Reorder(c.Request().Context(), projID, req.StatusIDs); err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}
