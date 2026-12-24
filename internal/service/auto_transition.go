package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// AutoTransitionService checks and applies automatic status transitions.
type AutoTransitionService interface {
	// EvaluateOnTaskMove checks and applies any auto-transition rules triggered
	// by a task being moved to a new status category.
	EvaluateOnTaskMove(ctx context.Context, taskID uuid.UUID, newStatusCategory domain.StatusCategory) error
	// CheckSubtaskCompletion checks if all subtasks of a parent task are done.
	// If so, moves the parent to the first "review" status (or "done" if no review exists).
	CheckSubtaskCompletion(ctx context.Context, parentTaskID uuid.UUID) error
	// CheckDependencyResolution checks if all blocking dependencies of dependent tasks
	// are resolved and moves them from "backlog" to "todo" accordingly.
	CheckDependencyResolution(ctx context.Context, resolvedTaskID uuid.UUID) error
	// ListRules returns all auto-transition rules for a project.
	ListRules(ctx context.Context, projectID uuid.UUID) ([]domain.AutoTransitionRule, error)
	// CreateRule creates a new auto-transition rule.
	CreateRule(ctx context.Context, rule *domain.AutoTransitionRule) error
	// UpdateRule updates an existing auto-transition rule.
	UpdateRule(ctx context.Context, rule *domain.AutoTransitionRule) error
	// DeleteRule removes an auto-transition rule.
	DeleteRule(ctx context.Context, ruleID uuid.UUID) error
}

// autoTransitionService implements AutoTransitionService.
type autoTransitionService struct {
	taskRepo    repository.TaskRepository
	statusRepo  repository.TaskStatusRepository
	depRepo     repository.TaskDependencyRepository
	taskSvc     TaskService
	ruleRepo    repository.AutoTransitionRuleRepository
	commentRepo repository.CommentRepository
}

// NewAutoTransitionService creates a new AutoTransitionService.
// ruleRepo and commentRepo may both be nil for backwards compatibility (ruleRepo falls
// back to hardcoded category lookup; commentRepo just means the umbrella-close system
// comment in postUmbrellaCloseComment is skipped — never a hard failure, see there).
func NewAutoTransitionService(
	taskRepo repository.TaskRepository,
	statusRepo repository.TaskStatusRepository,
	depRepo repository.TaskDependencyRepository,
	taskSvc TaskService,
	ruleRepo repository.AutoTransitionRuleRepository,
	commentRepo repository.CommentRepository,
) AutoTransitionService {
	return &autoTransitionService{
		taskRepo:    taskRepo,
		statusRepo:  statusRepo,
		depRepo:     depRepo,
		taskSvc:     taskSvc,
		ruleRepo:    ruleRepo,
		commentRepo: commentRepo,
	}
}

// EvaluateOnTaskMove is the main entry point called after a task status change.
// It checks all relevant auto-transition conditions based on the new status category.
func (s *autoTransitionService) EvaluateOnTaskMove(ctx context.Context, taskID uuid.UUID, newStatusCategory domain.StatusCategory) error {
	// When a task is moved to "done" or "cancelled":
	// 1. Check if its parent should be transitioned (all siblings done).
	// 2. Check if tasks that depend on this task can be unblocked.
	if newStatusCategory == domain.StatusCategoryDone || newStatusCategory == domain.StatusCategoryCancelled {
		task, err := s.taskRepo.GetByID(ctx, taskID)
		if err != nil {
			return err
		}
		if task == nil {
			return nil
		}

		// Check parent subtask completion.
		if task.ParentTaskID != nil {
			if err := s.checkSubtaskCompletion(ctx, *task.ParentTaskID, taskID); err != nil {
				slog.Warn("auto-transition: CheckSubtaskCompletion failed", "parent_id", *task.ParentTaskID, "error", err)
			}
		}

		// Check if tasks that depend on this task can now be unblocked.
		if err := s.CheckDependencyResolution(ctx, taskID); err != nil {
			slog.Warn("auto-transition: CheckDependencyResolution failed", "task_id", taskID, "error", err)
		}
	}
	return nil
}

// CheckSubtaskCompletion checks if all subtasks of a parent task are done/cancelled.
// If so, and the parent is in "in_progress" category, it moves the parent to "review"
// (or "done" if no "review" status exists in the project).
func (s *autoTransitionService) CheckSubtaskCompletion(ctx context.Context, parentTaskID uuid.UUID) error {
	return s.checkSubtaskCompletion(ctx, parentTaskID, parentTaskID)
}

func (s *autoTransitionService) checkSubtaskCompletion(ctx context.Context, parentTaskID, triggerTaskID uuid.UUID) error {
	candidate := func() (*domain.Task, uuid.UUID, error) { return s.parentTransitionCandidate(ctx, parentTaskID) }
	return s.moveAutomatic(ctx, parentTaskID, triggerTaskID, domain.TriggerAllSubtasksDone, candidate)
}

func (s *autoTransitionService) parentTransitionCandidate(ctx context.Context, taskID uuid.UUID) (*domain.Task, uuid.UUID, error) {
	parent, err := s.taskSnapshot(ctx, taskID)
	if err != nil || parent == nil {
		return nil, uuid.Nil, err
	}
	if reason := autoTransitionGate(parent, timeNow()); reason != "" {
		slog.Info("auto-transition: holding parent", "task_id", taskID, "reason", reason)
		return nil, uuid.Nil, nil
	}
	status, err := s.statusRepo.GetByID(ctx, parent.StatusID)
	if err != nil || status == nil {
		return nil, uuid.Nil, err
	}
	fromReview := status.Category == domain.StatusCategoryReview
	if (fromReview && !hasUmbrellaLabel(parent.Labels)) || (!fromReview && status.Category != domain.StatusCategoryInProgress) {
		return nil, uuid.Nil, nil
	}
	// Completing component/reviewer subtasks does not satisfy the parent's
	// remaining delivery checks. An explicit handoff to review stays available.
	if !fromReview {
		if match := postMergeACMatch(parent); match != "" {
			slog.Info("auto-transition: holding parent, post_merge_ac_pending", "task_id", taskID, "match", match)
			return nil, uuid.Nil, nil
		}
	}
	subtasks, err := s.taskRepo.ListSubtasks(ctx, taskID)
	if err != nil {
		return nil, uuid.Nil, err
	}
	categories := make(map[uuid.UUID]domain.StatusCategory)
	for _, sub := range subtasks {
		st, statusErr := s.statusRepo.GetByID(ctx, sub.StatusID)
		if statusErr != nil {
			return nil, uuid.Nil, statusErr
		}
		if st != nil {
			categories[sub.StatusID] = st.Category
		}
	}
	if !allSubtasksTerminal(subtasks, categories) {
		return nil, uuid.Nil, nil
	}
	// Any wait the owner still has in force, whatever its kind or target,
	// says the parent is not finished: the closed subtask was a step (for an
	// acceptance card, a defect fix to re-check), and handing the card to
	// review would cancel the wait that is to wake the owner.
	if parent.HasActiveWait {
		slog.Info("auto-transition: holding parent, owner has active wait", "task_id", taskID)
		return nil, uuid.Nil, nil
	}
	// A live checkout is a turn in progress on the parent. Moving it to
	// review/done releases that checkout mid-turn, so the turn's own outcome
	// (wait_for, finish_task) is refused on a lost lock and the unfinished
	// parent goes to acceptance. The holder decides when its turn ends; an
	// expired lease protects nobody and the rule still applies. A lease taken
	// after this read fails moveAutomatic's ExpectedUpdatedAt check.
	if hasLiveCheckout(parent) {
		slog.Info("auto-transition: holding parent, live checkout held", "task_id", taskID, "checked_out_by", slogUUID(parent.CheckedOutBy))
		return nil, uuid.Nil, nil
	}
	// The parent's own typed card wait on a subtask means that subtask was
	// something the owner waited for (an unblock), not the rest of the
	// parent's result: releasing the wait must wake the owner, not hand the
	// unfinished parent to review.
	if s.depRepo != nil {
		deps, depErr := s.depRepo.ListByTask(ctx, taskID)
		if depErr != nil {
			return nil, uuid.Nil, depErr
		}
		if dep := ownerWaitOnSubtask(deps, subtasks); dep != nil {
			slog.Info("auto-transition: holding parent, owner wait on subtask", "task_id", taskID, "wait_id", *dep.OwnerWaitID, "subtask_id", dep.DependsOnTaskID)
			return nil, uuid.Nil, nil
		}
	}
	target, exists, err := s.resolveTargetFromRule(ctx, parent.ProjectID, domain.TriggerAllSubtasksDone)
	if err != nil {
		return nil, uuid.Nil, err
	}
	if exists && target == uuid.Nil {
		return nil, uuid.Nil, nil
	}
	if fromReview {
		// Only explicitly labelled umbrellas may finish a prior review cycle.
		target, err = s.findTargetStatus(ctx, parent.ProjectID, domain.StatusCategoryDone)
	} else if !exists {
		target, err = s.findTargetStatus(ctx, parent.ProjectID, domain.StatusCategoryReview, domain.StatusCategoryDone)
	}
	return parent, target, err
}

// ownerWaitOnSubtask returns the parent's blocks edge owned by a typed card
// wait (owner_wait_id) whose blocker is one of its subtasks, or nil.
func ownerWaitOnSubtask(deps []domain.TaskDependency, subtasks []domain.Task) *domain.TaskDependency {
	children := make(map[uuid.UUID]bool, len(subtasks))
	for _, sub := range subtasks {
		children[sub.ID] = true
	}
	for i := range deps {
		dep := &deps[i]
		if dep.DependencyType == domain.DependencyTypeBlocks && dep.OwnerWaitID != nil && children[dep.DependsOnTaskID] {
			return dep
		}
	}
	return nil
}

// taskSnapshot prevents mutable repository test doubles/caches from changing the
// preconditions after eligibility has been evaluated.
func (s *autoTransitionService) taskSnapshot(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
	task, err := s.taskRepo.GetByID(ctx, id)
	if err != nil || task == nil {
		return nil, err
	}
	snapshot := *task
	snapshot.Labels = append([]string(nil), task.Labels...)
	snapshot.CustomFields = append([]byte(nil), task.CustomFields...)
	return &snapshot, nil
}

// moveAutomatic owns a fresh read immediately before moving. Re-evaluating the
// full candidate also catches reblocks, new children and rule/gate changes that
// do not necessarily update the candidate task's timestamp.
func (s *autoTransitionService) moveAutomatic(ctx context.Context, taskID, triggerTaskID uuid.UUID, reason domain.AutoTransitionTrigger, candidate func() (*domain.Task, uuid.UUID, error)) error {
	initial, target, err := candidate()
	if err != nil || initial == nil || target == uuid.Nil {
		return err
	}
	fresh, freshTarget, err := candidate()
	if err != nil {
		return err
	}
	if fresh == nil || freshTarget != target || fresh.StatusID != initial.StatusID || !fresh.UpdatedAt.Equal(initial.UpdatedAt) {
		slog.Info("auto-transition: holding task, candidate changed before move", "task_id", taskID)
		return nil
	}
	sysCtx := actorctx.WithActor(ctx, uuid.Nil, domain.ActorTypeSystem)
	if err := s.taskSvc.MoveTask(sysCtx, taskID, MoveTaskInput{
		StatusID: &target, ExpectedStatusID: &fresh.StatusID, ExpectedUpdatedAt: &fresh.UpdatedAt,
		Source: "auto_transition", Reason: string(reason), TriggerTaskID: &triggerTaskID,
	}); err != nil {
		return err
	}
	if reason == domain.TriggerAllSubtasksDone {
		oldStatus, err := s.statusRepo.GetByID(ctx, fresh.StatusID)
		if err == nil && oldStatus != nil && oldStatus.Category == domain.StatusCategoryReview {
			subtasks, err := s.taskRepo.ListSubtasks(ctx, taskID)
			if err == nil {
				s.postUmbrellaCloseComment(ctx, fresh, subtasks)
			}
		}
	}
	return nil
}

// umbrellaLabels are the ONLY labels that authorize a parent already sitting in
// "review" to auto-close to "done" once every subtask is terminal. Deliberately
// narrow and exact-match — not the free-form "epic"/"sprint"/"captain" labels
// already in casual use on real umbrellas. Measured live against the 10 stale
// umbrellas an internal ticket was written for (07.09.2026): 0 of 10 carried either of
// these two tags (3 had a bare "epic" label, 2 had "sprint"+"captain", 5 had
// neither) — so adopting the label going forward, not just shipping this switch,
// is what makes the rule fire on the next case. See CheckSubtaskCompletion.
var umbrellaLabels = map[string]bool{
	"kind:epic":     true,
	"kind:umbrella": true,
}

// hasUmbrellaLabel reports whether labels contains kind:epic or kind:umbrella.
func hasUmbrellaLabel(labels []string) bool {
	for _, l := range labels {
		if umbrellaLabels[strings.ToLower(strings.TrimSpace(l))] {
			return true
		}
	}
	return false
}

// postUmbrellaCloseComment records why an umbrella auto-closed and what it closed
// over — the parent had no chance to say so itself, since nothing moved it here by
// hand. Best-effort: a failure here must never unwind the move that already
// happened, only log loudly (same convention as postMarkerDefaultAppliedComment in
// task_service.go). No-ops if commentRepo wasn't wired in (nil-safe, matches
// ruleRepo's backward-compat contract on this same constructor).
func (s *autoTransitionService) postUmbrellaCloseComment(ctx context.Context, parent *domain.Task, subtasks []domain.Task) {
	if s.commentRepo == nil {
		return
	}
	var b strings.Builder
	children := make([]map[string]string, 0, len(subtasks))
	fmt.Fprintf(&b, "🤖 Auto-close: all %d descendants are in a terminal status (done/cancelled) and the card is labelled kind:epic/kind:umbrella — moving review → done without waiting for a second acceptance.\n\nDescendants:\n", len(subtasks))
	for _, sub := range subtasks {
		fmt.Fprintf(&b, "- #%s %s\n", sub.ID.String()[:8], sub.Title)
		children = append(children, map[string]string{"id": sub.ID.String()[:8], "title": sub.Title})
	}
	now := timeNow()
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       parent.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeUmbrellaAutoClosed),
		SystemParams: SysParamsJSON(map[string]any{"children": children}),
		Body:         b.String(),
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("auto-transition: create umbrella-close comment failed", "task_id", parent.ID, "error", err)
	}
}

// CheckDependencyResolution checks if tasks that depend on resolvedTaskID can now be
// unblocked. For each dependent task: if ALL its blocking dependencies are now done,
// and the dependent task is in "backlog" category, it moves it to "todo".
func (s *autoTransitionService) CheckDependencyResolution(ctx context.Context, resolvedTaskID uuid.UUID) error {
	// 1. Get all tasks that depend ON this task (reverse lookup).
	dependents, err := s.depRepo.ListDependents(ctx, resolvedTaskID)
	if err != nil {
		return err
	}

	for _, dep := range dependents {
		// Only handle "blocks" dependency type.
		if dep.DependencyType != domain.DependencyTypeBlocks {
			continue
		}

		if err := s.tryUnblockTask(ctx, dep.TaskID, resolvedTaskID); err != nil {
			slog.Warn("auto-transition: tryUnblockTask failed", "task_id", dep.TaskID, "error", err)
		}
	}
	return nil
}

// tryUnblockTask checks if a specific task can be moved from "backlog" to "todo".
func (s *autoTransitionService) tryUnblockTask(ctx context.Context, taskID, triggerTaskID uuid.UUID) error {
	candidate := func() (*domain.Task, uuid.UUID, error) { return s.dependencyTransitionCandidate(ctx, taskID) }
	return s.moveAutomatic(ctx, taskID, triggerTaskID, domain.TriggerBlockingDepResolved, candidate)
}

func (s *autoTransitionService) dependencyTransitionCandidate(ctx context.Context, taskID uuid.UUID) (*domain.Task, uuid.UUID, error) {
	task, err := s.taskSnapshot(ctx, taskID)
	if err != nil || task == nil {
		return nil, uuid.Nil, err
	}
	status, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil || status == nil {
		return nil, uuid.Nil, err
	}
	if status.Category != domain.StatusCategoryBacklog {
		return nil, uuid.Nil, nil
	}
	if reason := dependencyParkIneligibility(task, timeNow()); reason != "" {
		slog.Info("auto-transition: holding task", "task_id", taskID, "reason", reason)
		return nil, uuid.Nil, nil
	}
	deps, err := s.depRepo.ListByTask(ctx, taskID)
	if err != nil {
		return nil, uuid.Nil, err
	}
	states := make(map[uuid.UUID]domain.BlockerState)
	blockers := 0
	for _, dep := range deps {
		if dep.DependencyType != domain.DependencyTypeBlocks {
			continue
		}
		blockers++
		blocker, blockerErr := s.taskRepo.GetByID(ctx, dep.DependsOnTaskID)
		if blockerErr != nil {
			return nil, uuid.Nil, blockerErr
		}
		if blocker == nil {
			continue
		}
		st, statusErr := s.statusRepo.GetByID(ctx, blocker.StatusID)
		if statusErr != nil {
			return nil, uuid.Nil, statusErr
		}
		if st != nil {
			states[blocker.ID] = domain.BlockerState{Category: st.Category, IsShipped: blocker.IsShipped}
		}
	}
	if depErr := fillDeployments(ctx, s.depRepo, deps, states); depErr != nil {
		return nil, uuid.Nil, depErr
	}
	// An event whose edge has since been deleted is not proof of resolution.
	if blockers == 0 || hasUnresolvedBlockers(deps, states) {
		return nil, uuid.Nil, nil
	}
	target, exists, err := s.resolveTargetFromRule(ctx, task.ProjectID, domain.TriggerBlockingDepResolved)
	if err != nil {
		return nil, uuid.Nil, err
	}
	if !exists {
		target, err = s.findTargetStatus(ctx, task.ProjectID, domain.StatusCategoryTodo)
	}
	return task, target, err
}

// One configuration read distinguishes absent (fallback allowed) from disabled
// (explicit opt-out). Errors and conflicting duplicate rules fail closed.
func (s *autoTransitionService) resolveTargetFromRule(ctx context.Context, projectID uuid.UUID, trigger domain.AutoTransitionTrigger) (uuid.UUID, bool, error) {
	if s.ruleRepo == nil {
		return uuid.Nil, false, nil
	}
	rules, err := s.ruleRepo.List(ctx, projectID)
	if err != nil {
		return uuid.Nil, false, err
	}
	var matching *domain.AutoTransitionRule
	for i := range rules {
		if rules[i].Trigger != trigger {
			continue
		}
		if matching != nil {
			return uuid.Nil, true, fmt.Errorf("conflicting auto-transition rules for %s", trigger)
		}
		matching = &rules[i]
	}
	if matching == nil {
		return uuid.Nil, false, nil
	}
	if !matching.IsEnabled {
		return uuid.Nil, true, nil
	}
	if matching.TargetStatusID == uuid.Nil {
		return uuid.Nil, true, fmt.Errorf("auto-transition rule %s has no target", matching.ID)
	}
	return matching.TargetStatusID, true, nil
}

// findTargetStatus returns the first status in a project matching any of the given
// categories (in priority order). Returns uuid.Nil if none found.
func (s *autoTransitionService) findTargetStatus(ctx context.Context, projectID uuid.UUID, categories ...domain.StatusCategory) (uuid.UUID, error) {
	return findStatusIDByCategory(ctx, s.statusRepo, projectID, categories...)
}

// findStatusIDByCategory returns the first status in a project matching any of the
// given categories (in priority order). Returns uuid.Nil if none found. Shared by
// the auto-transition and comment-triage enforcement paths.
func findStatusIDByCategory(ctx context.Context, statusRepo repository.TaskStatusRepository, projectID uuid.UUID, categories ...domain.StatusCategory) (uuid.UUID, error) {
	statuses, err := statusRepo.ListByProject(ctx, projectID)
	if err != nil {
		return uuid.Nil, err
	}

	// Build a map from category to first matching status ID.
	categoryToStatus := make(map[domain.StatusCategory]uuid.UUID)
	for _, st := range statuses {
		if _, exists := categoryToStatus[st.Category]; !exists {
			categoryToStatus[st.Category] = st.ID
		}
	}

	for _, cat := range categories {
		if id, ok := categoryToStatus[cat]; ok {
			return id, nil
		}
	}
	return uuid.Nil, nil
}

// ensureTriageStatusID returns the project's triage status, adding the standard
// one when the project has none. It is idempotent and safe against a concurrent
// caller: the (project, slug) unique key makes the loser re-read the winner's
// row. The new status goes first on the board; existing statuses, tasks, gates
// and assignees are untouched.
func ensureTriageStatusID(ctx context.Context, statusRepo repository.TaskStatusRepository, projectID uuid.UUID) (uuid.UUID, error) {
	id, err := findStatusIDByCategory(ctx, statusRepo, projectID, domain.StatusCategoryTriage)
	if err != nil || id != uuid.Nil {
		return id, err
	}
	existing, err := statusRepo.ListByProject(ctx, projectID)
	if err != nil {
		return uuid.Nil, err
	}
	position := 0
	for _, st := range existing {
		position = max(position, st.Position+1)
	}
	created := &domain.TaskStatus{ID: uuid.New(), ProjectID: projectID, Name: "Triage", Slug: "triage", Color: "#EF4444", Category: domain.StatusCategoryTriage, Position: position}
	if createErr := statusRepo.Create(ctx, created); createErr != nil {
		id, err = findStatusIDByCategory(ctx, statusRepo, projectID, domain.StatusCategoryTriage)
		if err == nil && id != uuid.Nil {
			return id, nil
		}
		return uuid.Nil, createErr
	}
	order := make([]uuid.UUID, 0, len(existing)+1)
	order = append(order, created.ID)
	for _, st := range existing {
		order = append(order, st.ID)
	}
	if reorderErr := statusRepo.Reorder(ctx, projectID, order); reorderErr != nil {
		slog.Warn("triage stage: reorder after adding triage failed", "project_id", projectID, "error", reorderErr)
	}
	return created.ID, nil
}

// allSubtasksTerminal returns true if every subtask has a "done" or "cancelled" category.
func allSubtasksTerminal(subtasks []domain.Task, categoryByStatusID map[uuid.UUID]domain.StatusCategory) bool {
	if len(subtasks) == 0 {
		return false
	}
	for _, sub := range subtasks {
		cat, ok := categoryByStatusID[sub.StatusID]
		if !ok {
			return false // unknown status — treat as not done
		}
		if cat != domain.StatusCategoryDone && cat != domain.StatusCategoryCancelled {
			return false
		}
	}
	return true
}

// hasUnresolvedBlockers returns true if any "blocks" dependency still holds its
// dependent, judged by domain.TaskDependency.Released against the blocker's state.
//
// Canonical dep-clear rule (P3 #9, 2026-06-16), which a default (task_done) edge
// keeps: a blocking dependency is CLEARED when its blocker reaches a TERMINAL
// status — `done` OR `cancelled`. A cancelled blocker is abandoned/obsoleted work
// that will never complete, so keeping the dependent blocked on it forever is
// wrong; the dependent is free to proceed. This brings hasUnresolvedBlockers in
// line with the rest of the system, which already treated both terminal
// categories as clearing:
//   - EvaluateOnTaskMove fires CheckDependencyResolution on done OR cancelled.
//   - allSubtasksTerminal counts a subtask terminal on done OR cancelled.
//   - mesh-intake-sweep all_deps_cleared promotes on done OR cancelled.
//
// A typed edge follows its own condition instead (shipped, deployed, accepted:
// see Released), and an edge released by evidence never holds.
func hasUnresolvedBlockers(deps []domain.TaskDependency, stateByTaskID map[uuid.UUID]domain.BlockerState) bool {
	for _, dep := range deps {
		if dep.DependencyType != domain.DependencyTypeBlocks {
			continue
		}
		if dep.EvidenceSatisfied() {
			continue
		}
		st, ok := stateByTaskID[dep.DependsOnTaskID]
		if !ok || !dep.Released(st) {
			return true
		}
	}
	return false
}

// fillDeployments sets HasDeployment on the states of blockers behind a
// "deployed" edge, with one vcs_links query for all of them. Edges of any other
// condition never read it, so they cost nothing.
func fillDeployments(ctx context.Context, depRepo repository.TaskDependencyRepository, deps []domain.TaskDependency, states map[uuid.UUID]domain.BlockerState) error {
	var ids []uuid.UUID
	for _, dep := range deps {
		if _, known := states[dep.DependsOnTaskID]; known && dep.NeedsDeploymentLookup() {
			ids = append(ids, dep.DependsOnTaskID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	deployed, err := depRepo.DeployedTasks(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		st := states[id]
		st.HasDeployment = deployed[id]
		states[id] = st
	}
	return nil
}

// ---------------------------------------------------------------------------
// Rule management — backed by AutoTransitionRuleRepository
// ---------------------------------------------------------------------------

// ListRules returns all auto-transition rules for a project.
func (s *autoTransitionService) ListRules(ctx context.Context, projectID uuid.UUID) ([]domain.AutoTransitionRule, error) {
	if s.ruleRepo == nil {
		return []domain.AutoTransitionRule{}, nil
	}
	return s.ruleRepo.List(ctx, projectID)
}

// CreateRule creates a new auto-transition rule.
func (s *autoTransitionService) CreateRule(ctx context.Context, rule *domain.AutoTransitionRule) error {
	if rule.ID == uuid.Nil {
		rule.ID = uuid.New()
	}
	now := time.Now()
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = now
	}
	if rule.UpdatedAt.IsZero() {
		rule.UpdatedAt = now
	}
	if s.ruleRepo == nil {
		return nil // no-op for backward compat
	}
	return s.ruleRepo.Create(ctx, rule)
}

// UpdateRule persists changes to an existing auto-transition rule.
func (s *autoTransitionService) UpdateRule(ctx context.Context, rule *domain.AutoTransitionRule) error {
	if s.ruleRepo == nil {
		return nil
	}
	return s.ruleRepo.Update(ctx, rule)
}

// DeleteRule removes an auto-transition rule.
func (s *autoTransitionService) DeleteRule(ctx context.Context, ruleID uuid.UUID) error {
	if s.ruleRepo == nil {
		return nil
	}
	return s.ruleRepo.Delete(ctx, ruleID)
}
