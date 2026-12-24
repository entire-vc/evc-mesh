package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// buildTaskSnapshot creates a map representation of a task for webhook payloads.
// Description is truncated to 500 characters per spec.
func (s *taskService) buildTaskSnapshot(ctx context.Context, task *domain.Task) map[string]any {
	desc := task.Description
	if len(desc) > 500 {
		desc = desc[:500]
	}

	snap := map[string]any{
		"id":            task.ID,
		"project_id":    task.ProjectID,
		"title":         task.Title,
		"priority":      string(task.Priority),
		"description":   desc,
		"assignee_id":   task.AssigneeID,
		"assignee_type": string(task.AssigneeType),
		"labels":        task.Labels,
	}

	// Resolve status info.
	if status, err := s.statusRepo.GetByID(ctx, task.StatusID); err == nil && status != nil {
		snap["status"] = map[string]any{
			"id":       status.ID,
			"name":     status.Name,
			"category": string(status.Category),
		}
	}

	// Include assignee_name if available from enriched query.
	if task.AssigneeName != nil {
		snap["assignee_name"] = *task.AssigneeName
	}

	// Include recurring context when the task is part of a recurring series.
	if task.RecurringScheduleID != nil {
		snap["recurring_schedule_id"] = task.RecurringScheduleID
		snap["recurring_instance_number"] = task.RecurringInstanceNumber
		snap["recurring_context"] = map[string]any{
			"instance_number": task.RecurringInstanceNumber,
			"history_url":     fmt.Sprintf("/api/v1/recurring/%s/history", task.RecurringScheduleID),
		}
	}

	return snap
}

// dispatchTaskAssigned sends the public task.assigned event to webhook receivers
// and extension subscriptions. Every path that changes the assignee calls it:
// Update, AssignTask, a move that reassigns, Create and CreateSubtask with an
// assignee. Before an internal ticket only Update did, so assignments made the way the
// fleet makes them never reached a subscription. wsID may be uuid.Nil when the
// caller has not resolved the workspace; it is then looked up from the project.
func (s *taskService) dispatchTaskAssigned(ctx context.Context, wsID uuid.UUID, task *domain.Task) {
	if s.webhookSvc == nil {
		return
	}
	if wsID == uuid.Nil {
		if s.projectRepo == nil {
			return
		}
		proj, err := s.projectRepo.GetByID(ctx, task.ProjectID)
		if err != nil || proj == nil {
			return
		}
		wsID = proj.WorkspaceID
	}
	go s.webhookSvc.Dispatch(ctx, wsID, "task.assigned", map[string]interface{}{
		"task_id":       task.ID,
		"project_id":    task.ProjectID,
		"assignee_id":   task.AssigneeID,
		"assignee_type": string(task.AssigneeType),
	})
}

// notifyAssignedAgent sends a push notification to the assigned agent if it's an agent type.
func (s *taskService) notifyAssignedAgent(ctx context.Context, task *domain.Task, eventType string, changes map[string]any) {
	if s.agentNotifySvc == nil || task.AssigneeType != domain.AssigneeTypeAgent || task.AssigneeID == nil {
		return
	}

	var wsID uuid.UUID
	if s.projectRepo != nil {
		if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
			wsID = proj.WorkspaceID
		}
	}

	// Extract actor info from request context (set by auth middleware).
	actorID, actorType := actorctx.FromContext(ctx)
	actorName := actorctx.NameFromContext(ctx)

	s.agentNotifySvc.NotifyAgent(ctx, *task.AssigneeID, AgentNotification{
		EventType:   eventType,
		Timestamp:   timeNow(),
		WorkspaceID: wsID,
		Task:        s.buildTaskSnapshot(ctx, task),
		AgentID:     *task.AssigneeID,
		ActorID:     actorID,
		ActorType:   string(actorType),
		ActorName:   actorName,
		Changes:     changes,
		TaskID:      task.ID,
		ProjectID:   task.ProjectID,
	})
}

// notifyReviewerAgent sends a push notification to the reviewer if it's an agent type.
// Mirrors notifyAssignedAgent but targets ReviewerID/ReviewerType instead of the assignee.
func (s *taskService) notifyReviewerAgent(ctx context.Context, task *domain.Task, eventType string, changes map[string]any) {
	if s.agentNotifySvc == nil || task.ReviewerType == nil || *task.ReviewerType != domain.AssigneeTypeAgent || task.ReviewerID == nil {
		return
	}

	var wsID uuid.UUID
	if s.projectRepo != nil {
		if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
			wsID = proj.WorkspaceID
		}
	}

	actorID, actorType := actorctx.FromContext(ctx)
	actorName := actorctx.NameFromContext(ctx)

	s.agentNotifySvc.NotifyAgent(ctx, *task.ReviewerID, AgentNotification{
		EventType:   eventType,
		Timestamp:   timeNow(),
		WorkspaceID: wsID,
		Task:        s.buildTaskSnapshot(ctx, task),
		AgentID:     *task.ReviewerID,
		ActorID:     actorID,
		ActorType:   string(actorType),
		ActorName:   actorName,
		Changes:     changes,
		TaskID:      task.ID,
		ProjectID:   task.ProjectID,
	})
}

// dispatchTargetedUserNotification is dispatchUserNotification restricted to one
// specific user, for events that are inherently about that one person (e.g. "you
// were made reviewer") rather than workspace-wide news. Broadcasting those via the
// plain dispatchUserNotification would tell every subscribed workspace member
// about someone else's reviewer assignment.
func (s *taskService) dispatchTargetedUserNotification(ctx context.Context, task *domain.Task, eventType, messageCode, title, body string, targetUserID uuid.UUID, extraMeta map[string]any) {
	if s.notifySvc == nil || s.projectRepo == nil {
		return
	}
	var wsID uuid.UUID
	if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
		wsID = proj.WorkspaceID
	}
	if wsID == uuid.Nil {
		return
	}
	taskIDCopy := task.ID
	projIDCopy := task.ProjectID
	targetCopy := targetUserID
	meta := map[string]any{
		"task_id":    task.ID,
		"task_title": task.Title,
		"project_id": task.ProjectID,
	}
	for k, v := range extraMeta {
		meta[k] = v
	}
	s.notifySvc.Notify(ctx, domain.NotificationEvent{
		WorkspaceID:   wsID,
		TaskID:        &taskIDCopy,
		ProjectID:     &projIDCopy,
		EventType:     eventType,
		Title:         title,
		Body:          body,
		MessageCode:   messageCode,
		MessageParams: map[string]any{"task": task.Title},
		TargetUserID:  &targetCopy,
		Labels:        []string(task.Labels),
		Metadata:      meta,
	})
}

// notifyAssignee delivers an in-app notification to the newly assigned user, and
// only that user — the targeted counterpart to notifyReviewer, replacing the
// workspace-wide dispatchUserNotification("task.assigned") broadcast every
// subscriber used to receive regardless of whether the task was theirs.
// No-ops in two cases:
//   - agent assignee: notifyAssignedAgent already woke them via push/SSE/callback,
//     and only user rows exist in the notifications table.
//   - self-assignment: the actor already knows what they just did.
func (s *taskService) notifyAssignee(ctx context.Context, task *domain.Task, title string) {
	if task.AssigneeID == nil || task.AssigneeType != domain.AssigneeTypeUser {
		return
	}
	if actorID, _ := actorctx.FromContext(ctx); actorID != uuid.Nil && actorID == *task.AssigneeID {
		return
	}
	s.dispatchTargetedUserNotification(ctx, task, "task.assigned", "notif.task.assigned", title, "", *task.AssigneeID,
		map[string]any{"assignee_id": *task.AssigneeID})
}

// notifyReviewer delivers a reviewer-targeted notification through whichever
// channel matches the reviewer's type: agent push for an agent reviewer,
// targeted in-app notification for a human one. No-op if no reviewer is set.
func (s *taskService) notifyReviewer(ctx context.Context, task *domain.Task, eventType, title string) {
	if task.ReviewerID == nil || task.ReviewerType == nil {
		return
	}
	switch *task.ReviewerType {
	case domain.AssigneeTypeAgent:
		s.notifyReviewerAgent(ctx, task, eventType, nil)
	case domain.AssigneeTypeUser:
		// Nobody needs a notification about what they themselves just did.
		if actorID, _ := actorctx.FromContext(ctx); actorID != uuid.Nil && actorID == *task.ReviewerID {
			return
		}
		s.dispatchTargetedUserNotification(ctx, task, eventType, "notif."+eventType, title, "", *task.ReviewerID, nil)
	}
}

// logActivity writes an activity log entry and publishes an event bus message.
// Failures are logged but not propagated.
// logTransitionViolation records a workflow-transition breach in rule_violation_logs
// (advisory: action_taken "allowed", strict: "blocked"). Best-effort: a journal
// failure never fails or changes the move.
func (s *taskService) logTransitionViolation(ctx context.Context, task *domain.Task, fromStatusID, toStatusID uuid.UUID, msg, action string) {
	if s.rulesConfigSvc == nil || s.projectRepo == nil {
		return
	}
	proj, err := s.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil || proj == nil {
		slog.Warn("rule violation: cannot resolve workspace for project", "project_id", task.ProjectID, "error", err)
		return
	}
	actorID, actorType := actorctx.FromContext(ctx)
	detail, _ := json.Marshal(map[string]interface{}{
		"task_id":        task.ID.String(),
		"violation":      msg,
		"from_status_id": fromStatusID.String(),
		"to_status_id":   toStatusID.String(),
	})
	projectID := task.ProjectID
	if err := s.rulesConfigSvc.LogViolation(ctx, &domain.RuleViolationLog{
		WorkspaceID:     proj.WorkspaceID,
		ProjectID:       &projectID,
		ActorID:         actorID,
		ActorType:       string(actorType),
		RuleType:        domain.RuleConfigTypeWorkflow,
		ViolationDetail: detail,
		ActionTaken:     action,
	}); err != nil {
		slog.Warn("rule violation: log failed", "task_id", task.ID, "error", err)
	}
}

// logActivity writes the audit row (when an activity repository is wired) and
// publishes the same action to the event bus (when one is wired). Callers must
// not publish the action again: that put every turn command in the feed twice.
func (s *taskService) logActivity(ctx context.Context, projectID, entityID uuid.UUID, action string, changes map[string]interface{}) {
	s.logTaskEvent(ctx, projectID, entityID, action, changes, true)
}

func (s *taskService) logTaskEvent(ctx context.Context, projectID, entityID uuid.UUID, action string, changes map[string]interface{}, recordActivity bool) {
	if (!recordActivity || s.activityRepo == nil) && s.eventBusSvc == nil {
		return
	}

	// Resolve workspace_id from project.
	var wsID uuid.UUID
	if s.projectRepo != nil {
		if proj, err := s.projectRepo.GetByID(ctx, projectID); err == nil && proj != nil {
			wsID = proj.WorkspaceID
		}
	}
	if wsID == uuid.Nil {
		slog.Warn("activity: could not resolve workspace_id for project, skipping", "project_id", projectID)
		return
	}

	// Extract actor from Go context (set by auth middleware).
	actorID, actorType := actorctx.FromContext(ctx)

	if recordActivity && s.activityRepo != nil {
		changesJSON, _ := json.Marshal(changes)
		entry := &domain.ActivityLog{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EntityType:  "task",
			EntityID:    entityID,
			Action:      action,
			ActorID:     actorID,
			ActorType:   actorType,
			Changes:     changesJSON,
			CreatedAt:   timeNow(),
		}
		if err := s.activityRepo.Create(ctx, entry); err != nil {
			slog.Warn("activity: failed to log task activity", "action", action, "task_id", entityID, "error", err)
		}
	}

	// Also publish to the event bus so the Events page shows task activity.
	s.publishTaskEvent(ctx, wsID, projectID, entityID, actorID, actorType, action, changes)
}

// publishTaskEvent publishes a task mutation as an event bus message.
// This bridges the gap between activity_log (audit) and event_bus_messages (feed).
func (s *taskService) publishTaskEvent(ctx context.Context, wsID, projectID, taskID, actorID uuid.UUID, actorType domain.ActorType, action string, changes map[string]interface{}) {
	if s.eventBusSvc == nil {
		return
	}

	// Map activity actions to event types.
	eventType := domain.EventTypeCustom
	switch action {
	case "task.created", "task.deleted":
		eventType = domain.EventTypeStatusChange
	case "task.moved", "task.assigned":
		eventType = domain.EventTypeStatusChange
	case "task.updated":
		eventType = domain.EventTypeContextUpdate
	}

	payload := map[string]any{
		"task_id":    taskID.String(),
		"action":     action,
		"actor_id":   actorID,
		"actor_type": actorType,
	}
	// Merge changes into payload.
	for k, v := range changes {
		payload[k] = v
	}

	taskIDPtr := &taskID
	input := PublishEventInput{
		WorkspaceID: wsID,
		ProjectID:   projectID,
		TaskID:      taskIDPtr,
		EventType:   eventType,
		Subject:     action,
		Payload:     payload,
		Tags:        []string{"auto", "task"},
		TTLSeconds:  86400, // 24h
	}

	if _, err := s.eventBusSvc.Publish(ctx, input); err != nil {
		slog.Warn("event bus: failed to publish task event", "action", action, "task_id", taskID, "error", err)
	}
}

// dispatchUserNotification sends a notification to the given people (relevant:
// the task's participants minus the actor) who subscribed to eventType. It
// resolves workspace_id from the project, then fires NotificationService.Notify
// asynchronously. An empty relevant set reaches nobody — see
// NotificationEvent.Broadcast.
//
// It takes no body: all four call sites passed "", and unparam flags a parameter
// that is provably always the same constant. NotificationEvent.Body stays in the
// domain type — dispatchTargetedUserNotification still carries one — so a caller
// that needs a body can pass it there rather than reviving a dead parameter here.
func (s *taskService) dispatchUserNotification(ctx context.Context, task *domain.Task, eventType, title string, relevant []uuid.UUID) {
	if s.notifySvc == nil || s.projectRepo == nil {
		return
	}
	var wsID uuid.UUID
	if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
		wsID = proj.WorkspaceID
	}
	if wsID == uuid.Nil {
		return
	}
	taskIDCopy := task.ID
	projIDCopy := task.ProjectID
	s.notifySvc.Notify(ctx, domain.NotificationEvent{
		WorkspaceID:     wsID,
		TaskID:          &taskIDCopy,
		ProjectID:       &projIDCopy,
		EventType:       eventType,
		Title:           title,
		RelevantUserIDs: relevant,
		ActorUserID:     humanActor(actorctx.FromContext(ctx)),
		// eventType is task.status_changed here, the only caller.
		MessageCode:   "notif." + eventType,
		MessageParams: map[string]any{"task": task.Title},
		Labels:        []string(task.Labels),
		Metadata: map[string]any{
			"task_id":    task.ID,
			"task_title": task.Title,
			"project_id": task.ProjectID,
		},
	})
}
