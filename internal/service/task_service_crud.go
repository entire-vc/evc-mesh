package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// Create validates and persists a new task.
// dupCandidateLabel marks a newly created task whose title scored ≥0.9
// similar (titleSimilarity) against an already-open task in the same project.
const dupCandidateLabel = "dup-candidate"

// hasDupCandidateLabel reports whether labels already carries the dup hint,
// case-insensitively. Was the generic hasLabel in
// comment_closed_task_followup.go; renamed when the follow-up's label-scan
// dedup died and this became its only caller shape.
func hasDupCandidateLabel(labels []string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), dupCandidateLabel) {
			return true
		}
	}
	return false
}

// dupTitleSimilarityThreshold is deliberately high (not a fuzzy "sounds
// related" bar): it exists to catch near-verbatim retitles — the recurring-
// check duplicate class this ships alongside, and a human accidentally
// re-filing the same ask — not to second-guess two genuinely different tasks
// that happen to share vocabulary.
const dupTitleSimilarityThreshold = 0.9

// titleSimilarity returns the Dice coefficient of character trigrams between
// a and b, in [0,1] — 1.0 only when both normalize to the same string (case,
// whitespace-collapse insensitive). Computed in application code rather than
// via a Postgres extension (pg_trgm) — this codebase already computes its
// other fuzzy-match metric, memory embedding cosine similarity, in Go for the
// same reason (see memory_repo.go's VectorSearch): no new extension to
// install, and the score is easy to unit-test in isolation from the DB.
func titleSimilarity(a, b string) float64 {
	na, nb := normalizeForSimilarity(a), normalizeForSimilarity(b)
	if na == nb {
		return 1.0
	}
	ta, tb := trigramSet(na), trigramSet(nb)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	common := 0
	for k := range ta {
		if tb[k] {
			common++
		}
	}
	return 2.0 * float64(common) / float64(len(ta)+len(tb))
}

// normalizeForSimilarity lowercases and collapses internal whitespace so
// "Fix   the Bug" and "fix the bug" compare as identical before trigrams are
// even computed.
func normalizeForSimilarity(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// trigramSet returns the set of overlapping 3-rune windows of s. A string
// shorter than 3 runes becomes its own single "trigram" (whatever it is) so a
// short title can still self-match rather than trivially scoring 0 against
// everything, itself included.
func trigramSet(s string) map[string]bool {
	runes := []rune(s)
	set := make(map[string]bool)
	if len(runes) == 0 {
		return set
	}
	if len(runes) < 3 {
		set[string(runes)] = true
		return set
	}
	for i := 0; i+3 <= len(runes); i++ {
		set[string(runes[i:i+3])] = true
	}
	return set
}

// findPossibleDuplicateTitle returns the id of the first open (non-done/
// cancelled) task in projectID whose title is ≥dupTitleSimilarityThreshold
// similar to title, or nil if none crosses the bar. Best-effort: nil on any
// lookup failure rather than blocking task creation over a warning that
// couldn't be computed — a missed duplicate flag costs a human noticing three
// cards later; a create refused over it would cost the work itself.
func (s *taskService) findPossibleDuplicateTitle(ctx context.Context, projectID uuid.UUID, title string, excludeTaskID uuid.UUID) *uuid.UUID {
	open, err := s.openTasksInProject(ctx, projectID)
	if err != nil {
		slog.Warn("task: findPossibleDuplicateTitle openTasksInProject failed", "project_id", projectID, "error", err)
		return nil
	}
	for _, t := range open {
		if t.ID == excludeTaskID {
			continue
		}
		if titleSimilarity(title, t.Title) >= dupTitleSimilarityThreshold {
			id := t.ID
			return &id
		}
	}
	return nil
}

// openTasksInProject returns every non-terminal (not done/cancelled) task in
// projectID. Same category-map-over-List pattern as SupersedeRecurringInstances
// above — there is no repository method for "list open tasks in a project"
// directly, only per-status-id and per-single-category variants.
func (s *taskService) openTasksInProject(ctx context.Context, projectID uuid.UUID) ([]domain.Task, error) {
	statuses, err := s.statusRepo.ListByProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("openTasksInProject ListByProject: %w", err)
	}
	terminal := make(map[uuid.UUID]bool, len(statuses))
	for _, st := range statuses {
		if st.Category == domain.StatusCategoryDone || st.Category == domain.StatusCategoryCancelled {
			terminal[st.ID] = true
		}
	}
	// PageSize caps how many open tasks a single project's dedup check looks
	// at — a best-effort warning, not a correctness guarantee, so a project
	// with more open tasks than this simply checks its most recent 500 rather
	// than refusing to create anything.
	page, err := s.taskRepo.List(ctx, projectID, repository.TaskFilter{}, pagination.Params{PageSize: 500})
	if err != nil {
		return nil, fmt.Errorf("openTasksInProject List: %w", err)
	}
	open := make([]domain.Task, 0, len(page.Items))
	for _, t := range page.Items {
		if !terminal[t.StatusID] {
			open = append(open, t)
		}
	}
	return open, nil
}

func (s *taskService) Create(ctx context.Context, task *domain.Task) error {
	if strings.TrimSpace(task.Title) == "" {
		return apierror.ValidationError(map[string]string{
			"title": "title is required",
		})
	}
	if err := s.prepareStartAfter(ctx, nil, task); err != nil {
		return err
	}

	// Validate custom field values if a custom field service is available.
	if s.customFieldSvc != nil && len(task.CustomFields) > 0 && string(task.CustomFields) != "{}" && string(task.CustomFields) != "null" {
		var vals map[string]interface{}
		if err := json.Unmarshal(task.CustomFields, &vals); err == nil && len(vals) > 0 {
			if err := s.customFieldSvc.ValidateValues(ctx, task.ProjectID, vals, true); err != nil {
				return err
			}
		}
	}

	// Apply auto-assign rules only when no explicit assignee was given.
	// Guarding on AssigneeID ensures a caller who passes assignee_id without
	// assignee_type is never silently rerouted to the auto-assign default.
	if (task.AssigneeType == domain.AssigneeTypeUnassigned || task.AssigneeType == "") && task.AssigneeID == nil {
		s.applyAutoAssign(ctx, task)
	}
	// Normalize: look up assignee in agent/user directory to correct assignee_type.
	if task.AssigneeID != nil {
		task.AssigneeType = s.resolveAssigneeType(ctx, task.AssigneeID, task.AssigneeType)
	}
	if err := s.requireHumanGateForUserAssignee(ctx, task, task.AssigneeType, true); err != nil {
		return err
	}
	// Normalize: look up reviewer in agent/user directory to correct reviewer_type.
	// Mirrors the assignee normalization above and Update's reviewer handling (:358-365).
	if task.ReviewerID != nil {
		fallback := domain.AssigneeTypeUser
		if task.ReviewerType != nil {
			fallback = *task.ReviewerType
		}
		resolved := s.resolveAssigneeType(ctx, task.ReviewerID, fallback)
		task.ReviewerType = &resolved
	}

	if task.ID == uuid.Nil {
		task.ID = uuid.New()
	}

	now := timeNow()
	task.CreatedAt = now
	task.UpdatedAt = now

	// Auto-enroll creator agent into project members.
	actorID, actorType := actorctx.FromContext(ctx)
	if actorType == domain.ActorTypeAgent && actorID != uuid.Nil {
		s.ensureAgentProjectMember(ctx, task.ProjectID, actorID)
	}
	// Auto-enroll assignee into project members — and refuse a foreign one. This
	// runs before taskRepo.Create, so a refused assignment creates no task at all
	// rather than a task the caller then has to notice is unassigned.
	if err := s.ensureAssigneeProjectMember(ctx, task.ProjectID, task.AssigneeID, task.AssigneeType); err != nil {
		return err
	}
	// Auto-enroll reviewer into project members — same contract as the assignee
	// path above (see Update's reviewer comment at :339-357 for why this matters:
	// a reviewer left off project_members follows a notification into a task
	// whose status transitions all 403). Reviewer-at-creation landed on main
	// while this branch was open: it is a write path that names a principal by
	// id, so it carries the same refusal, and the error is propagated for the
	// same reason Update's is — a discarded error here is exactly how the
	// reviewer path stayed unguarded the first time.
	if task.ReviewerID != nil && task.ReviewerType != nil {
		if err := s.ensureAssigneeProjectMember(ctx, task.ProjectID, task.ReviewerID, *task.ReviewerType); err != nil {
			return err
		}
	}

	// Duplicate-title warning (server-side dedup hint): an open task in the same
	// project with a near-identical title flags the new one at creation time
	// instead of a human noticing three near-duplicate cards later.
	if dup := s.findPossibleDuplicateTitle(ctx, task.ProjectID, task.Title, task.ID); dup != nil && !skipDuplicateTitleHint(ctx) {
		task.PossibleDuplicate = dup
		if !hasDupCandidateLabel(task.Labels) {
			task.Labels = append(task.Labels, dupCandidateLabel)
		}
	}

	// Resolve workspace_id BEFORE creating the task, so the task.created audit
	// entry can be written atomically with the task itself — same DB transaction,
	// see TaskRepo.Create. A task must never exist without the event that records
	// its creation: the previous fire-and-forget, post-commit, non-retried write
	// here silently dropped 8.47% of system-created tasks' task.created rows under
	// concurrent recurring-tick load, with no error surfaced anywhere.
	// project_id is NOT NULL REFERENCES projects(id), so a missing project was
	// already fatal to task creation (a raw FK violation from taskRepo.Create) —
	// this just surfaces that earlier, with a clean error.
	if s.projectRepo == nil {
		return fmt.Errorf("task_service.Create: no project repository configured, cannot log task.created")
	}
	proj, err := s.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil {
		return fmt.Errorf("task_service.Create: resolving workspace for project %s: %w", task.ProjectID, err)
	}
	if proj == nil {
		return apierror.NotFound("Project")
	}
	wsID := proj.WorkspaceID

	// actorID/actorType were already resolved above (auto-enroll block).
	//
	// Defense in depth: activity_log.actor_type is a NOT NULL enum
	// with no DEFAULT, so an empty actorType (any caller on a bare
	// context.Background() — the recurring ticker being the one that actually
	// hit this, cmd/api/main.go now wraps that one explicitly too) makes this
	// INSERT fail with SQLSTATE 22P02 and rolls back the whole transaction,
	// including the task row itself. Falling back here means every current and
	// future unauthenticated/background caller of Create is covered, not just
	// the one ticker this incident happened to surface.
	if actorType == "" {
		actorType = domain.ActorTypeSystem
	}
	changes := map[string]interface{}{
		"title":    map[string]interface{}{"old": nil, "new": task.Title},
		"priority": map[string]interface{}{"old": nil, "new": string(task.Priority)},
	}
	changesJSON, _ := json.Marshal(changes)
	activityEntry := &domain.ActivityLog{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EntityType:  "task",
		EntityID:    task.ID,
		Action:      "task.created",
		ActorID:     actorID,
		ActorType:   actorType,
		Changes:     changesJSON,
		CreatedAt:   now,
	}

	if s.quotaSvc != nil {
		if err := s.quotaSvc.WithCreateTaskQuota(ctx, wsID, func(txCtx context.Context) error {
			return s.taskRepo.Create(txCtx, task, activityEntry)
		}); err != nil {
			return err
		}
	} else if err := s.taskRepo.Create(ctx, task, activityEntry); err != nil {
		return err
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
	s.publishTaskEvent(ctx, wsID, task.ProjectID, task.ID, actorID, actorType, "task.created", changes)

	s.bindReviewSubject(ctx, task)

	// Dispatch webhook for task.created (agent wakeup pipeline).
	if s.webhookSvc != nil {
		go s.webhookSvc.Dispatch(ctx, wsID, "task.created", map[string]interface{}{
			"task_id":     task.ID,
			"project_id":  task.ProjectID,
			"title":       task.Title,
			"priority":    string(task.Priority),
			"assignee_id": task.AssigneeID,
			"status_id":   task.StatusID,
		})
	}
	if task.AssigneeID != nil {
		s.dispatchTaskAssigned(ctx, wsID, task)
	}

	// Notify assigned agent via push mechanisms (callback_url, SSE, long-poll).
	s.notifyAssignedAgent(ctx, task, "task.assigned", map[string]any{
		"assignee_id": map[string]any{"old": nil, "new": task.AssigneeID},
	})

	// Notify the assignee, and only the assignee — see notifyAssignee for why a
	// user-typed assignee gets this and an agent-typed one doesn't.
	s.notifyAssignee(ctx, task, "Task assigned: "+task.Title)

	// Tell the reviewer, and only the reviewer — notifyReviewer no-ops when no
	// reviewer was set, so this stays silent for the (still) common no-reviewer
	// case rather than repeating the task.assigned-always-fires bug this task
	// exists to not reintroduce (see the task description's own warning).
	s.notifyReviewer(ctx, task, "task.reviewer_assigned", "Review requested: "+task.Title)

	return nil
}

// bindReviewSubject links a freshly created review card to the one PR/MR its
// description names, so the merge webhook can find the card and close it
// (before this a self-filed review card was never linked and sat
// open after its subject merged, e.g. an internal ticket). Exactly one distinct URL is
// required: several are prose about other changes, and a wrong binding would
// close a card for the wrong merge. Best-effort — a failure is logged, never
// fails the create.
func (s *taskService) bindReviewSubject(ctx context.Context, task *domain.Task) {
	if s.vcsLinkRepo == nil || !slices.Contains([]string(task.Labels), "review") {
		return
	}
	refs := domain.ExtractChangeRequestRefs(task.Description)
	if len(refs) != 1 {
		return
	}
	ref := refs[0]
	link := &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     task.ID,
		Provider:   ref.Provider,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: ref.ExternalID,
		URL:        ref.URL,
		Title:      task.Title,
		Status:     domain.VCSLinkStatusOpen,
		Metadata:   []byte(`{"role":"review","source":"description"}`),
		CreatedAt:  timeNow(),
	}
	if err := s.vcsLinkRepo.Create(ctx, link); err != nil {
		slog.Warn("review-bind: create vcs link failed", "task_id", task.ID, "url", ref.URL, "error", err)
	}
}

// GetDefaultStatus returns the default task status for a project.
func (s *taskService) GetDefaultStatus(ctx context.Context, projectID uuid.UUID) (*domain.TaskStatus, error) {
	return s.statusRepo.GetDefaultForProject(ctx, projectID)
}

// GetStatusByID retrieves a task status by its ID.
func (s *taskService) GetStatusByID(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
	return s.statusRepo.GetByID(ctx, id)
}

// GetByID retrieves a task by its ID.
func (s *taskService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
	task, err := s.taskRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, apierror.NotFound("Task")
	}
	return task, nil
}

// Update validates that the task exists and persists changes.
func (s *taskService) Update(ctx context.Context, task *domain.Task) error {
	existing, err := s.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Task")
	}
	if err := s.prepareStartAfter(ctx, existing, task); err != nil {
		return err
	}

	// Validate custom field values if a custom field service is available.
	if s.customFieldSvc != nil && len(task.CustomFields) > 0 && string(task.CustomFields) != "{}" && string(task.CustomFields) != "null" {
		var vals map[string]interface{}
		if err := json.Unmarshal(task.CustomFields, &vals); err == nil && len(vals) > 0 {
			if err := s.customFieldSvc.ValidateValues(ctx, task.ProjectID, vals, false); err != nil {
				return err
			}
		}
	}

	// Normalize assignee_type before write.
	if task.AssigneeID != nil {
		task.AssigneeType = s.resolveAssigneeType(ctx, task.AssigneeID, task.AssigneeType)
	}
	if err := s.requireHumanGateForUserAssignee(ctx, task, task.AssigneeType, false); err != nil {
		return err
	}
	// Auto-enroll the assignee — PATCH can change assignee_id just like assign_task.
	assigneeChanged := uuidPtrChanged(existing.AssigneeID, task.AssigneeID)
	if assigneeChanged {
		if err := s.prepareTaskPrincipal(ctx, task, task.AssigneeID, task.AssigneeType); err != nil {
			return err
		}
	}

	// Reviewer is the eighth write path that puts a principal on a task, and it needs
	// the same two guarantees as the assignee ones — see ensureAssigneeProjectMember's
	// contract. reviewer_type arrives caller-supplied from updateTaskRequest (and may be
	// nil), so it is resolved against the directories rather than trusted: enrolment
	// dispatches on the type, and a user UUID typed "agent" is rejected by the
	// project_members.agent_id foreign key and then swallowed, leaving no membership row.
	// Without enrolment the reviewer lands in exactly the dead end the assignee paths
	// were fixed to prevent — worse here, because being made reviewer *sends them a
	// notification*, so they follow it to a task whose status transitions all 403.
	//
	// The workspace gap this comment used to record as KNOWN and deliberately unfixed
	// ("it needs one change covering all eight paths, and a user-side check needs a
	// workspace-membership repo this service does not yet hold") is now closed, by
	// exactly that one change: ensureAssigneeProjectMember calls
	// assertAssigneeInProjectWorkspace first, and the membership repo it was waiting
	// for is WorkspaceMembershipReader. Reviewer stays consistent with assignee, which
	// now means checked rather than unchecked.
	//
	// Propagating the error is the whole point — this call already existed and already
	// went through the funnel, but dropped what the funnel returned, so a refusal here
	// would have been logged into the void and the reviewer written anyway.
	reviewerChanged := uuidPtrChanged(existing.ReviewerID, task.ReviewerID)
	if reviewerChanged && task.ReviewerID != nil {
		fallback := domain.AssigneeTypeUser
		if task.ReviewerType != nil {
			fallback = *task.ReviewerType
		}
		resolved := s.resolveAssigneeType(ctx, task.ReviewerID, fallback)
		task.ReviewerType = &resolved
		if err := s.prepareTaskPrincipal(ctx, task, task.ReviewerID, resolved); err != nil {
			return err
		}
	}

	// Park-alarm gate, PATCH side. MoveTask guards the move INTO backlog; this guards
	// the other two ways to reach the same broken state on a card already sitting
	// there: adding a passive-wait label to it, or clearing/back-dating the due_date
	// that was its only wake-up.
	//
	// Refuses ONLY when this update CHANGES the alarm verdict — see alarmStateUnchanged.
	// A card that is already an alarmless park stays fully editable: the audit found 34
	// live ones, and a gate that refused every write to them would make the only route
	// to fixing a title or an assignee "first satisfy a rule about a field you are not
	// touching". The gate exists to stop the population growing, not to hold its
	// existing members hostage.
	if s.midPipelineConfig(ctx, task.ProjectID).ParkAlarmRequired() {
		if label, alarmless := wouldBeAlarmlessPark(task.Labels, task.DueDate); alarmless &&
			!alarmStateUnchanged(existing.Labels, existing.DueDate, task.Labels, task.DueDate) {
			// Status lookup is deliberately last: it is the only query this gate
			// adds, and it runs only for an update that has already been shown to
			// create an alarmless-park shape.
			if st, stErr := s.statusRepo.GetByID(ctx, existing.StatusID); stErr == nil && st != nil &&
				isBacklogCategory(st.Category) {
				return &ParkAlarmError{Label: label}
			}
		}
	}

	task.UpdatedAt = timeNow()
	if err := s.taskRepo.Update(ctx, task); err != nil {
		return err
	}
	if existing.HumanGate && !task.HumanGate {
		s.afterGateClear(ctx, existing)
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}

	// Build diff between existing and updated task.
	changes := map[string]interface{}{}
	if existing.Title != task.Title {
		changes["title"] = map[string]interface{}{"old": existing.Title, "new": task.Title}
	}
	if existing.Description != task.Description {
		changes["description"] = map[string]interface{}{"old": existing.Description, "new": task.Description}
	}
	if existing.Priority != task.Priority {
		changes["priority"] = map[string]interface{}{"old": string(existing.Priority), "new": string(task.Priority)}
	}
	if uuidPtrChanged(existing.ParentTaskID, task.ParentTaskID) {
		changes["parent_task_id"] = map[string]interface{}{"old": existing.ParentTaskID, "new": task.ParentTaskID}
	}
	if assigneeChanged {
		changes["assignee_id"] = map[string]interface{}{"old": existing.AssigneeID, "new": task.AssigneeID}
	}
	if existing.AssigneeType != task.AssigneeType {
		changes["assignee_type"] = map[string]interface{}{"old": string(existing.AssigneeType), "new": string(task.AssigneeType)}
	}
	if timePtrChanged(existing.DueDate, task.DueDate) {
		changes["due_date"] = map[string]interface{}{"old": existing.DueDate, "new": task.DueDate}
	}
	if timePtrChanged(existing.StartAfter, task.StartAfter) {
		changes["start_after"] = map[string]interface{}{"old": existing.StartAfter, "new": task.StartAfter}
		changes["start_after_origin"] = map[string]interface{}{"old": existing.StartAfterOrigin, "new": task.StartAfterOrigin}
		if task.StartAfterSet != nil {
			changes["start_after_receipt_id"] = task.StartAfterSet.ID
		}
	}
	if floatPtrChanged(existing.EstimatedHours, task.EstimatedHours) {
		changes["estimated_hours"] = map[string]interface{}{"old": existing.EstimatedHours, "new": task.EstimatedHours}
	}
	delegationLevelChanged := existing.DelegationLevel != task.DelegationLevel
	if delegationLevelChanged {
		changes["delegation_level"] = map[string]interface{}{
			"old": string(existing.DelegationLevel),
			"new": string(task.DelegationLevel),
		}
	}
	if reviewerChanged {
		changes["reviewer_id"] = map[string]interface{}{"old": existing.ReviewerID, "new": task.ReviewerID}
		changes["reviewer_type"] = map[string]interface{}{"old": existing.ReviewerType, "new": task.ReviewerType}
	}
	if len(changes) > 0 {
		s.logActivity(ctx, task.ProjectID, task.ID, "task.updated", changes)
		// Public event task.updated for webhook receivers and extension
		// subscriptions; status moves go out as task.moved from MoveTask.
		if s.webhookSvc != nil && s.projectRepo != nil {
			if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
				go s.webhookSvc.Dispatch(ctx, proj.WorkspaceID, "task.updated", map[string]interface{}{
					"task_id":    task.ID,
					"project_id": task.ProjectID,
					"changes":    changes,
				})
			}
		}
	}

	// Dispatch webhook for task.assigned when the assignee changes (agent wakeup pipeline).
	if assigneeChanged {
		s.dispatchTaskAssigned(ctx, uuid.Nil, task)
	}

	// Notify newly assigned agent via push mechanisms (callback_url, SSE, long-poll).
	if assigneeChanged {
		s.notifyAssignedAgent(ctx, task, "task.assigned", map[string]any{
			"assignee_id": map[string]any{"old": existing.AssigneeID, "new": task.AssigneeID},
		})

		// Notify the assignee, and only the assignee — Create and AssignTask
		// already do this, Update never did.
		s.notifyAssignee(ctx, task, "Task assigned: "+task.Title)
	}

	// Notify assignee agent when delegation_level changes (e.g. task becomes supervised).
	if delegationLevelChanged {
		s.notifyAssignedAgent(ctx, task, "task.delegation_changed", map[string]any{
			"delegation_level": map[string]any{
				"old": string(existing.DelegationLevel),
				"new": string(task.DelegationLevel),
			},
		})
	}

	// Tell the newly set reviewer, and only the reviewer — this event is about one
	// specific person, not workspace-wide news.
	if reviewerChanged && task.ReviewerID != nil {
		s.notifyReviewer(ctx, task, "task.reviewer_assigned", "Review requested: "+task.Title)
	}

	return nil
}

// Delete removes a task after verifying it exists.
func (s *taskService) Delete(ctx context.Context, id uuid.UUID) error {
	existing, err := s.taskRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Task")
	}

	parentID := existing.ParentTaskID

	if err := s.taskRepo.Delete(ctx, id); err != nil {
		return err
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, id)
	}
	s.logActivity(ctx, existing.ProjectID, id, "task.deleted", nil)

	// After deleting a subtask, re-check whether the parent's remaining
	// subtasks are all complete and an auto-transition should fire.
	if parentID != nil && s.autoTransSvc != nil {
		if atErr := s.autoTransSvc.CheckSubtaskCompletion(ctx, *parentID); atErr != nil {
			slog.Warn("auto-transition: CheckSubtaskCompletion after delete failed", "parent_id", *parentID, "error", atErr)
		}
	}

	return nil
}

// List returns a paginated list of tasks for the given project.
func (s *taskService) GetByShortID(ctx context.Context, prefix string) (*domain.Task, error) {
	return s.taskRepo.GetByShortID(ctx, prefix)
}

func (s *taskService) List(ctx context.Context, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	pg.NormalizeWithDefaultSort("updated_at", "desc")

	// Snapshot continuations deliberately ignore the global revision counter:
	// their membership, order and payload are frozen in the repository.
	if pg.Snapshot || pg.Cursor != "" {
		return s.taskRepo.List(ctx, projectID, filter, pg)
	}

	// Revision validation (ADR-0004): only runs when the repo is wired AND the
	// caller sent a nonzero list_revision (i.e. this isn't page 1 of a fresh
	// walk). No repo wired means no wiring done yet, not "not applicable" —
	// but that's a deploy-ordering concern, not something List can fix, so it
	// degrades to "no check" rather than erroring every call.
	var currentRevision int64
	if s.listRevisionRepo != nil {
		var err error
		currentRevision, err = s.listRevisionRepo.GetRevision(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if pg.ListRevision != 0 && pg.ListRevision != currentRevision {
			return nil, &ListRevisionStaleError{
				Requested: pg.ListRevision,
				Current:   currentRevision,
			}
		}
	}

	page, err := s.taskRepo.List(ctx, projectID, filter, pg)
	if err != nil {
		return nil, err
	}
	if s.listRevisionRepo != nil {
		page.ListRevision = currentRevision
	}
	return page, nil
}

func (s *taskService) Search(ctx context.Context, workspaceID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	pg.NormalizeWithDefaultSort("updated_at", "desc")
	return s.taskRepo.Search(ctx, workspaceID, filter, pg)
}
