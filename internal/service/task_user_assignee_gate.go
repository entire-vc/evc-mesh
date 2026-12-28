package service

import (
	"context"
	"fmt"
	"net/http"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// requireHumanGateForUserAssignee checks the final status and normalized assignee
// before an agent write. Existing human gates take the ordinary arming path.
func (s *taskService) requireHumanGateForUserAssignee(ctx context.Context, task *domain.Task, assigneeType domain.AssigneeType, creating bool) error {
	_, actorType := actorctx.FromContext(ctx)
	if actorType != domain.ActorTypeAgent || assigneeType != domain.AssigneeTypeUser || task.HumanGate {
		return nil
	}

	status, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil {
		return fmt.Errorf("check user assignee status: %w", err)
	}
	if status == nil {
		return apierror.NotFound("TaskStatus")
	}
	if status.Category != domain.StatusCategoryTodo && status.Category != domain.StatusCategoryInProgress {
		return nil
	}

	if s.projectRepo != nil {
		project, err := s.projectRepo.GetByID(ctx, task.ProjectID)
		if err != nil {
			return fmt.Errorf("check user assignee project: %w", err)
		}
		if project == nil {
			return apierror.NotFound("Project")
		}
		if project.Slug == "crm" || project.GetSettings().AllowUngatedUserAssignee {
			// A new card cannot be the target of an existing dependency or wait.
			if creating {
				return nil
			}
			if s.depRepo != nil {
				active, err := s.depRepo.HasActiveAgentWaiters(ctx, task.ID, status.Category)
				if err != nil {
					return fmt.Errorf("check CRM task agent waiters: %w", err)
				}
				if !active {
					return nil
				}
			}
		}
	}

	return &apierror.Error{
		Code:      http.StatusUnprocessableEntity,
		ErrorCode: apierror.CodeUserAssigneeRequiresHumanGate,
		Message:   "Use set_human_gate before assigning an active task to a user, assign an agent, or use backlog.",
	}
}
