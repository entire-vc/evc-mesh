package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// resolveSubtaskStatusID picks the status a new subtask is born into: the caller's
// explicit choice when given, otherwise the project's default status. It mirrors the
// resolution Create() performs for top-level tasks, including the guard against
// birthing work directly in a review status.
func (s *taskService) resolveSubtaskStatusID(ctx context.Context, projectID uuid.UUID, requested *uuid.UUID) (uuid.UUID, error) {
	if requested == nil {
		defaultStatus, err := s.statusRepo.GetDefaultForProject(ctx, projectID)
		if err != nil {
			return uuid.Nil, err
		}
		if defaultStatus == nil {
			return uuid.Nil, apierror.BadRequest("project has no default status; provide status_id")
		}
		return defaultStatus.ID, nil
	}

	status, err := s.statusRepo.GetByID(ctx, *requested)
	if err != nil {
		return uuid.Nil, err
	}
	if status == nil || status.ProjectID != projectID {
		return uuid.Nil, apierror.BadRequest("status_id does not belong to the parent task's project")
	}
	if status.Category == domain.StatusCategoryReview {
		return uuid.Nil, apierror.BadRequest(
			"Cannot create task in review status. Use 'todo' or 'in_progress'. Review is for tasks with completed work awaiting check.")
	}
	return status.ID, nil
}

// CreateSubtask creates a child task under the given parent.
func (s *taskService) CreateSubtask(ctx context.Context, parentTaskID uuid.UUID, input CreateSubtaskInput) (*domain.Task, error) {
	parent, err := s.taskRepo.GetByID(ctx, parentTaskID)
	if err != nil {
		return nil, err
	}
	if parent == nil {
		return nil, apierror.NotFound("Task")
	}

	// Resolve the child's status. The parent's status must never leak into the
	// child: a subtask born under an in_progress/done parent is invisible to the
	// todo-only agent feed and silently never gets worked.
	statusID, err := s.resolveSubtaskStatusID(ctx, parent.ProjectID, input.StatusID)
	if err != nil {
		return nil, err
	}

	now := timeNow()
	assigneeType := input.AssigneeType
	if assigneeType == "" {
		assigneeType = domain.AssigneeTypeUnassigned
	}
	child := &domain.Task{
		ID:              uuid.New(),
		ProjectID:       parent.ProjectID,
		StatusID:        statusID,
		Title:           input.Title,
		Priority:        input.Priority,
		Description:     input.Description,
		ParentTaskID:    &parentTaskID,
		AssigneeID:      input.AssigneeID,
		AssigneeType:    assigneeType,
		Labels:          pq.StringArray(input.Labels),
		CustomFields:    input.CustomFields,
		DueDate:         input.DueDate,
		StartAfter:      input.StartAfter,
		StartAfterWrite: input.StartAfterWrite,
		EstimatedHours:  input.EstimatedHours,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	// Apply auto-assign rules if the subtask has no assignee.
	if child.AssigneeType == domain.AssigneeTypeUnassigned || child.AssigneeType == "" {
		s.applyAutoAssign(ctx, child)
	}

	// Set creator from context (required: created_by NOT NULL, created_by_type enum).
	creatorID, creatorType := actorctx.FromContext(ctx)
	child.CreatedBy = creatorID
	child.CreatedByType = creatorType
	if child.CreatedByType == "" {
		child.CreatedByType = domain.ActorTypeUser
	}
	if err := s.prepareStartAfter(ctx, nil, child); err != nil {
		return nil, err
	}

	// Auto-enroll creator agent into project members.
	if creatorType == domain.ActorTypeAgent && creatorID != uuid.Nil {
		s.ensureAgentProjectMember(ctx, parent.ProjectID, creatorID)
	}
	// Resolve the assignee's real type before enrolling. This is the only enrolment
	// site whose type is caller-supplied and therefore untrustworthy: the HTTP handler
	// defaults an omitted assignee_type to "agent", so a subtask assigned to a human
	// arrived here typed as an agent. ensureAssigneeProjectMember switches on that
	// type, so the enrolment went to ensureAgentProjectMember with a user UUID, the
	// project_members.agent_id foreign key rejected the insert, and the error was
	// logged and swallowed — no enrolment, no signal, and the assignee left holding a
	// task they could not transition. Resolving by directory lookup also stores the
	// correct type on the row instead of persisting the handler's guess.
	//
	// The other six enrolment sites do not need this: Create, Update, MoveTask and
	// AssignTask already resolve, applyReviewAssignee gets its type from
	// resolveSetReviewer's own agent lookup, and restorePreReviewAssignee restores a
	// type that was resolved when it was stashed.
	child.AssigneeType = s.resolveAssigneeType(ctx, child.AssigneeID, child.AssigneeType)
	if err := s.requireHumanGateForUserAssignee(ctx, child, child.AssigneeType, true); err != nil {
		return nil, err
	}

	// ...and the assignee, who is usually NOT the creator here: decomposing an epic
	// means creating subtasks owned by whoever will do the work. Enrolling only the
	// creator leaves that owner able to comment on a task they cannot transition.
	// Placed after applyAutoAssign so a rule-assigned subtask is covered too.
	if err := s.ensureAssigneeProjectMember(ctx, parent.ProjectID, child.AssigneeID, child.AssigneeType); err != nil {
		return nil, err
	}

	// Same atomicity contract as Create (see the comment there / an internal ticket): the
	// task.created audit entry is written in the SAME transaction as the subtask
	// insert, so a subtask can never exist without its creation event.
	if s.projectRepo == nil {
		return nil, fmt.Errorf("task_service.CreateSubtask: no project repository configured, cannot log task.created")
	}
	proj, projErr := s.projectRepo.GetByID(ctx, child.ProjectID)
	if projErr != nil {
		return nil, fmt.Errorf("task_service.CreateSubtask: resolving workspace for project %s: %w", child.ProjectID, projErr)
	}
	if proj == nil {
		return nil, apierror.NotFound("Project")
	}
	changesJSON, _ := json.Marshal(map[string]interface{}{
		"title":          map[string]interface{}{"old": nil, "new": child.Title},
		"parent_task_id": map[string]interface{}{"old": nil, "new": parentTaskID.String()},
	})
	activityEntry := &domain.ActivityLog{
		ID:          uuid.New(),
		WorkspaceID: proj.WorkspaceID,
		EntityType:  "task",
		EntityID:    child.ID,
		Action:      "task.created",
		ActorID:     creatorID,
		// child.CreatedByType, not the raw creatorType: it already carries the
		// "" -> ActorTypeUser fallback applied above, so this can never write
		// activity_log's NOT NULL, no-DEFAULT enum column an empty value on a
		// background/unauthenticated ctx — same class of bug as Create's own
		// fallback.
		ActorType: child.CreatedByType,
		Changes:   changesJSON,
		CreatedAt: now,
	}
	if s.quotaSvc != nil {
		if err := s.quotaSvc.WithCreateTaskQuota(ctx, proj.WorkspaceID, func(txCtx context.Context) error {
			return s.taskRepo.Create(txCtx, child, activityEntry)
		}); err != nil {
			return nil, err
		}
	} else if err := s.taskRepo.Create(ctx, child, activityEntry); err != nil {
		return nil, err
	}
	s.publishTaskEvent(ctx, proj.WorkspaceID, child.ProjectID, child.ID, creatorID, creatorType, "task.created", map[string]interface{}{
		"title":          map[string]interface{}{"old": nil, "new": child.Title},
		"parent_task_id": map[string]interface{}{"old": nil, "new": parentTaskID.String()},
	})

	// Same two-channel contract as Create: push-wake an agent assignee,
	// targeted in-app notify a user assignee. Both no-op on no assignee or
	// self-assignment — this path had neither, which is the bug this fixes.
	// CreateSubtaskInput carries no reviewer field, so there is no reviewer
	// notification to send here.
	if child.AssigneeID != nil {
		s.dispatchTaskAssigned(ctx, proj.WorkspaceID, child)
	}
	s.notifyAssignedAgent(ctx, child, "task.assigned", map[string]any{
		"assignee_id": map[string]any{"old": nil, "new": child.AssigneeID},
	})
	s.notifyAssignee(ctx, child, "Task assigned: "+child.Title)

	return child, nil
}

// ListSubtasks returns all direct child tasks of the given parent.
func (s *taskService) ListSubtasks(ctx context.Context, parentTaskID uuid.UUID) ([]domain.Task, error) {
	return s.taskRepo.ListSubtasks(ctx, parentTaskID)
}

// BulkUpdate applies a set of field changes to multiple tasks within a project.
// Each task is processed independently: failures are collected and returned without
// aborting the batch. Only tasks that belong to projectID are modified.
func (s *taskService) BulkUpdate(ctx context.Context, projectID uuid.UUID, input BulkUpdateTasksInput) BulkUpdateTasksResult {
	result := BulkUpdateTasksResult{}

	for _, taskID := range input.TaskIDs {
		if err := s.bulkUpdateOne(ctx, projectID, taskID, input); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("task %s: %v", taskID, err))
		} else {
			result.Updated++
		}
	}

	return result
}

// bulkUpdateOne applies updates to a single task, verifying project membership.
func (s *taskService) bulkUpdateOne(ctx context.Context, projectID, taskID uuid.UUID, input BulkUpdateTasksInput) error {
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return apierror.NotFound("Task")
	}
	if task.ProjectID != projectID {
		return apierror.BadRequest("task does not belong to the project")
	}

	// If status_id is provided, delegate to MoveTask which handles CompletedAt,
	// activity logging, and auto-transitions.
	if input.StatusID != nil {
		if err := s.MoveTask(ctx, taskID, MoveTaskInput{StatusID: input.StatusID}); err != nil {
			return err
		}
		// Re-fetch so the subsequent Update call works on the latest state.
		var fetchErr error
		task, fetchErr = s.taskRepo.GetByID(ctx, taskID)
		if fetchErr != nil {
			return fetchErr
		}
		if task == nil {
			return apierror.NotFound("Task")
		}
	}

	// Apply remaining scalar fields (priority, assignee, labels).
	changed := false
	if input.Priority != nil {
		task.Priority = *input.Priority
		changed = true
	}
	if input.AssigneeID != nil {
		task.AssigneeID = input.AssigneeID
		changed = true
	}
	if input.AssigneeType != nil {
		task.AssigneeType = *input.AssigneeType
		changed = true
	}
	if input.Labels != nil {
		task.Labels = *input.Labels
		changed = true
	}

	if changed {
		if err := s.Update(ctx, task); err != nil {
			return err
		}
	}

	return nil
}

// GetMyTasks returns the actor's tasks within workspaceID, narrowed in SQL by
// filter, along with the total number of matches before filter.Limit.
func (s *taskService) GetMyTasks(
	ctx context.Context,
	workspaceID, assigneeID uuid.UUID,
	assigneeType domain.AssigneeType,
	filter repository.AssigneeTaskFilter,
) ([]domain.Task, int, error) {
	return s.taskRepo.ListByAssignee(ctx, workspaceID, assigneeID, assigneeType, filter)
}

// GetUserActiveTasks returns non-done/cancelled tasks for a human user in a workspace.
func (s *taskService) GetUserActiveTasks(ctx context.Context, workspaceID, userID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	return s.taskRepo.ListByUserActive(ctx, workspaceID, userID, pg)
}

// MoveToProject moves a task to a different project. It finds the default status
// for the target project, validates the task is not already there, calls the
// repository to atomically update project_id/status_id/task_number, logs activity,
// invalidates the context cache, and returns the freshly fetched task.
func (s *taskService) MoveToProject(ctx context.Context, taskID, targetProjectID uuid.UUID) (*domain.Task, error) {
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, apierror.NotFound("Task")
	}

	if task.ProjectID == targetProjectID {
		return nil, apierror.ValidationError(map[string]string{
			"project_id": "task is already in the target project",
		})
	}

	// The target project has to be in the same workspace as the task.
	//
	// project_id arrives in the request body, so no route parameter names it and
	// the workspace guard cannot see it — it checks :task_id, which is the
	// caller's own task. Until this check existed, a member of any workspace could
	// move their task (and, by cascade, its whole subtree) into a stranger's
	// project, where it showed up on that tenant's board and pulled their status
	// ids into it.
	if s.projectRepo == nil {
		// Fail closed. Without the project repository there is no way to tell the
		// two workspaces apart, and "cannot check" must not read as "allowed" on
		// the one code path whose whole job is to decide where a task lands.
		return nil, apierror.InternalError("project lookup unavailable")
	}
	source, err := s.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil {
		return nil, err
	}
	target, err := s.projectRepo.GetByID(ctx, targetProjectID)
	if err != nil {
		return nil, err
	}
	if source == nil || target == nil {
		return nil, apierror.NotFound("Project")
	}
	if source.WorkspaceID != target.WorkspaceID {
		return nil, apierror.BadRequest("target project belongs to a different workspace")
	}
	// Capture sourceProjectID before the repo call mutates the task in-memory.
	sourceProjectID := task.ProjectID

	// Find the default status for the target project.
	statuses, err := s.statusRepo.ListByProject(ctx, targetProjectID)
	if err != nil {
		return nil, err
	}
	if len(statuses) == 0 {
		return nil, apierror.BadRequest("target project has no statuses")
	}
	// Pick the status with the lowest position (first column on the board).
	defaultStatus := statuses[0]
	for _, st := range statuses[1:] {
		if st.Position < defaultStatus.Position {
			defaultStatus = st
		}
	}

	if err = s.taskRepo.MoveToProject(ctx, taskID, targetProjectID, defaultStatus.ID); err != nil { //nolint:gocritic // using = to avoid govet shadow
		return nil, err
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, taskID)
	}
	s.logActivity(ctx, targetProjectID, taskID, "task.moved_to_project", map[string]interface{}{
		"from_project_id": map[string]interface{}{"old": sourceProjectID.String(), "new": targetProjectID.String()},
	})

	// Build category→status map for the target project (used by subtask cascade).
	targetCatMap := make(map[domain.StatusCategory]uuid.UUID)
	for _, st := range statuses {
		if _, exists := targetCatMap[st.Category]; !exists {
			targetCatMap[st.Category] = st.ID
		}
	}

	// Fetch source project statuses to map each subtask's statusID → category.
	sourceStatuses, err := s.statusRepo.ListByProject(ctx, sourceProjectID)
	if err != nil {
		return nil, err
	}
	sourceCatMap := make(map[uuid.UUID]domain.StatusCategory)
	for _, st := range sourceStatuses {
		sourceCatMap[st.ID] = st.Category
	}

	// Cascade move to all direct and nested subtasks.
	cascadeErr := s.moveSubtasksToProject(ctx, taskID, sourceProjectID, targetProjectID, sourceCatMap, targetCatMap, defaultStatus.ID)
	if cascadeErr != nil {
		return nil, cascadeErr
	}

	// Re-fetch the updated task so the caller has the new project_id/status_id/task_number.
	updated, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, apierror.NotFound("Task")
	}
	return updated, nil
}

// MoveToProjectBatch moves the given tasks into one project atomically: all or
// nothing, with the connected-task guard opened only inside the repository's
// transaction. workspaceID is the caller's authenticated workspace; both the
// destination project and every source task must belong to it.
func (s *taskService) MoveToProjectBatch(ctx context.Context, in domain.MoveBatchInput) (*domain.MoveBatchResult, error) {
	if s.batchMover == nil {
		return nil, apierror.InternalError("batch move unavailable")
	}
	if len(in.TaskIDs) == 0 || len(in.TaskIDs) > 50 {
		return nil, apierror.BadRequest("task_ids must contain 1..50 ids")
	}
	if len(in.StatusMapping) == 0 {
		return nil, apierror.ValidationError(map[string]string{"status_mapping": "required"})
	}
	switch in.LeafMode {
	case "":
		in.LeafMode = domain.MoveLeafRefuse
	case domain.MoveLeafRefuse, domain.MoveLeafDetachKeepBlocks:
	default:
		return nil, apierror.ValidationError(map[string]string{"leaf_mode": "must be detach_parent_keep_blocks or refuse"})
	}
	res, err := s.batchMover.MoveBatchToProject(ctx, in)
	if err != nil {
		return nil, err
	}
	if res.DryRun {
		return res, nil
	}
	for _, snap := range res.After {
		if s.ctxCacheInv != nil {
			s.ctxCacheInv.Invalidate(ctx, snap.TaskID)
		}
		for _, d := range res.Detached {
			if d.OldParentID != uuid.Nil && s.ctxCacheInv != nil {
				s.ctxCacheInv.Invalidate(ctx, d.OldParentID)
			}
		}
		s.logActivity(ctx, in.ProjectID, snap.TaskID, "task.moved_to_project", map[string]interface{}{
			"from_project_id": map[string]interface{}{"old": res.SourceProjects[snap.TaskID].String(), "new": in.ProjectID.String()},
			"atomic_batch":    true,
		})
	}
	return res, nil
}

// moveSubtasksToProject recursively moves all subtasks of parentID to targetProjectID,
// remapping each subtask's status by semantic category. Falls back to fallbackStatusID
// when the target project has no status with the matching category.
func (s *taskService) moveSubtasksToProject(
	ctx context.Context,
	parentID, sourceProjectID, targetProjectID uuid.UUID,
	sourceCatMap map[uuid.UUID]domain.StatusCategory,
	targetCatMap map[domain.StatusCategory]uuid.UUID,
	fallbackStatusID uuid.UUID,
) error {
	subtasks, err := s.taskRepo.ListSubtasks(ctx, parentID)
	if err != nil {
		return err
	}
	for _, sub := range subtasks {
		targetStatusID := fallbackStatusID
		if cat, ok := sourceCatMap[sub.StatusID]; ok {
			if tgtID, ok := targetCatMap[cat]; ok {
				targetStatusID = tgtID
			}
		}
		if err := s.taskRepo.MoveToProject(ctx, sub.ID, targetProjectID, targetStatusID); err != nil {
			return err
		}
		if s.ctxCacheInv != nil {
			s.ctxCacheInv.Invalidate(ctx, sub.ID)
		}
		s.logActivity(ctx, targetProjectID, sub.ID, "task.moved_to_project", map[string]interface{}{
			"from_project_id":      map[string]interface{}{"old": sourceProjectID.String(), "new": targetProjectID.String()},
			"cascaded_from_parent": parentID.String(),
		})
		// Recurse for deeper nesting.
		if err := s.moveSubtasksToProject(ctx, sub.ID, sourceProjectID, targetProjectID, sourceCatMap, targetCatMap, fallbackStatusID); err != nil {
			return err
		}
	}
	return nil
}
