package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type taskStatusService struct {
	statusRepo   repository.TaskStatusRepository
	taskRepo     repository.TaskRepository
	activityRepo repository.ActivityLogRepository
}

// NewTaskStatusService returns a new TaskStatusService backed by the given repositories.
func NewTaskStatusService(
	statusRepo repository.TaskStatusRepository,
	taskRepo repository.TaskRepository,
	activityRepo repository.ActivityLogRepository,
) TaskStatusService {
	return &taskStatusService{
		statusRepo:   statusRepo,
		taskRepo:     taskRepo,
		activityRepo: activityRepo,
	}
}

// Create validates and persists a new task status.
// It generates a slug from the name and assigns the next available position.
func (s *taskStatusService) Create(ctx context.Context, status *domain.TaskStatus) error {
	if strings.TrimSpace(status.Name) == "" {
		return apierror.ValidationError(map[string]string{
			"name": "name is required",
		})
	}

	if status.Slug == "" {
		status.Slug = slugify(status.Name)
	}

	if status.ID == uuid.Nil {
		status.ID = uuid.New()
	}

	// Assign the next position by counting existing statuses in the project.
	existing, err := s.statusRepo.ListByProject(ctx, status.ProjectID)
	if err != nil {
		return err
	}
	maxPos := -1
	for _, es := range existing {
		if es.Position > maxPos {
			maxPos = es.Position
		}
	}
	status.Position = maxPos + 1

	return s.statusRepo.Create(ctx, status)
}

// Update validates that the status exists and persists changes.
// It merges non-zero fields. defaultChange, when supplied, explicitly sets the
// default; omission preserves the persisted value, including concurrent transfers.
func (s *taskStatusService) Update(ctx context.Context, status *domain.TaskStatus, defaultChange ...bool) error {
	existing, err := s.statusRepo.GetByID(ctx, status.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("TaskStatus")
	}

	// Merge: apply non-zero incoming fields onto existing.
	if status.Name != "" {
		existing.Name = status.Name
		// Auto-regenerate slug when name changes (unless slug is explicitly set).
		if status.Slug == "" {
			existing.Slug = slugify(status.Name)
		}
	}
	if status.Slug != "" {
		existing.Slug = status.Slug
	}
	if status.Color != "" {
		existing.Color = status.Color
	}
	if status.Category != "" {
		existing.Category = status.Category
	}
	if status.AutoTransition != nil {
		existing.AutoTransition = status.AutoTransition
	}

	if err := s.statusRepo.Update(ctx, existing, defaultChange...); err != nil {
		return err
	}

	// Copy merged state back so the handler can return the full record.
	*status = *existing
	return nil
}

// Delete removes a non-default task status after checking task usage.
func (s *taskStatusService) Delete(ctx context.Context, id uuid.UUID) error {
	existing, err := s.statusRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("TaskStatus")
	}
	if existing.IsDefault {
		return &apierror.Error{Code: http.StatusBadRequest, ErrorCode: apierror.CodeTaskStatusDefault, Message: "cannot delete the default status; choose another default first"}
	}

	// Check that no tasks use this status.
	counts, err := s.taskRepo.CountByStatus(ctx, existing.ProjectID)
	if err != nil {
		return err
	}
	if counts[id] > 0 {
		return &apierror.Error{Code: http.StatusBadRequest, ErrorCode: apierror.CodeTaskStatusInUse, Message: "cannot delete status that is still used by tasks"}
	}

	return s.statusRepo.Delete(ctx, id)
}

// ListByProject returns all task statuses for the given project.
func (s *taskStatusService) ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error) {
	return s.statusRepo.ListByProject(ctx, projectID)
}

// ListByTask returns the statuses of the project the given task belongs to.
//
// This exists so that resolving a status slug carries the same access gate as the
// transition it serves: POST /tasks/:task_id/move is workspace-gated, so the lookup
// that tells a caller which statuses that move may target must not be project-gated.
// A read that a write cannot complete without must never be stricter than the write.
func (s *taskStatusService) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskStatus, error) {
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, apierror.NotFound("Task")
	}
	return s.statusRepo.ListByProject(ctx, task.ProjectID)
}

// Reorder sets the order of statuses within a project.
// All provided IDs must belong to the same project.
func (s *taskStatusService) Reorder(ctx context.Context, projectID uuid.UUID, statusIDs []uuid.UUID) error {
	// Validate all IDs belong to the given project.
	existing, err := s.statusRepo.ListByProject(ctx, projectID)
	if err != nil {
		return err
	}
	existingSet := make(map[uuid.UUID]bool, len(existing))
	for _, es := range existing {
		existingSet[es.ID] = true
	}

	for _, sid := range statusIDs {
		if !existingSet[sid] {
			return apierror.BadRequest("status ID does not belong to the specified project")
		}
	}

	return s.statusRepo.Reorder(ctx, projectID, statusIDs)
}
