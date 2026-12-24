package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

// ---------------------------------------------------------------------------
// Auto-transition service tests.
//
// Contract:
//   - When ALL subtasks of a parent task reach "done" or "cancelled" category,
//     the parent task automatically moves to "review" (or "done" if no review).
//   - Only triggers if the parent is currently "in_progress".
//   - When a blocking dependency is resolved (moved to "done"),
//     dependent tasks in "backlog" are moved to "todo".
//   - No transition occurs when some subtasks are still in progress.
//   - No transition occurs when the parent is already in a terminal state.
// ---------------------------------------------------------------------------

// buildAutoTransitionFixture creates a fresh set of mocks and a wired AutoTransitionService
// along with a TaskService (so MoveTask actually writes to the mock task repo).
func buildAutoTransitionFixture() (
	AutoTransitionService,
	*MockTaskRepository,
	*MockTaskStatusRepository,
	*MockTaskDependencyRepository,
) {
	atSvc, taskRepo, statusRepo, depRepo, _ := buildAutoTransitionFixtureWithComments()
	return atSvc, taskRepo, statusRepo, depRepo
}

// buildAutoTransitionFixtureWithComments is buildAutoTransitionFixture plus a
// MockCommentRepository wired in, for tests that need to assert on the
// umbrella-close system comment.
func buildAutoTransitionFixtureWithComments() (
	AutoTransitionService,
	*MockTaskRepository,
	*MockTaskStatusRepository,
	*MockTaskDependencyRepository,
	*MockCommentRepository,
) {
	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()
	depRepo := NewMockTaskDependencyRepository()
	activityRepo := NewMockActivityLogRepository()
	commentRepo := NewMockCommentRepository()

	// Create a real taskService so that MoveTask writes back to taskRepo.
	taskSvc := newTestTaskService(taskRepo, statusRepo, depRepo, activityRepo)
	// Pass nil ruleRepo — falls back to hardcoded category lookup (backward compat).
	atSvc := NewAutoTransitionService(taskRepo, statusRepo, depRepo, taskSvc, nil, commentRepo)

	return atSvc, taskRepo, statusRepo, depRepo, commentRepo
}

// seedStatus creates and stores a TaskStatus in the mock repo.
func seedStatus(repo *MockTaskStatusRepository, projectID uuid.UUID, category domain.StatusCategory, name string) *domain.TaskStatus {
	s := &domain.TaskStatus{
		ID:        uuid.New(),
		ProjectID: projectID,
		Category:  category,
		Name:      name,
	}
	repo.items[s.ID] = s
	return s
}

// seedTask creates and stores a Task in the mock repo.
func seedTask(repo *MockTaskRepository, projectID, statusID uuid.UUID, parentID *uuid.UUID, title string) *domain.Task {
	t := &domain.Task{
		ID:           uuid.New(),
		ProjectID:    projectID,
		StatusID:     statusID,
		Title:        title,
		ParentTaskID: parentID,
		AssigneeType: domain.AssigneeTypeUnassigned,
	}
	repo.items[t.ID] = t
	return t
}

// ---------------------------------------------------------------------------
// CheckSubtaskCompletion tests
// ---------------------------------------------------------------------------

func TestAutoTransition_AllSubtasksDone_TriggersParentMove(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")

	// Parent task in "in_progress".
	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Parent Task")

	// Three subtasks all in "done".
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask B")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask C")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	// Parent should have moved to "review".
	updated := taskRepo.items[parent.ID]
	require.NotNil(t, updated)
	assert.Equal(t, reviewStatus.ID, updated.StatusID, "parent should move to review when all subtasks are done")
}

func TestAutoTransition_AllSubtasksDone_FallsToDoneWhenNoReview(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	// No "review" status in this project.

	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Parent Task")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, doneStatus.ID, updated.StatusID, "should fall back to done when no review status exists")
}

func TestAutoTransition_NotAllSubtasksDone_NoTransition(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	todoStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")
	seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")

	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Parent Task")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")
	seedTask(taskRepo, projectID, todoStatus.ID, &parent.ID, "Subtask B") // not done

	originalStatusID := parent.StatusID

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, originalStatusID, updated.StatusID, "parent should NOT move when some subtasks are still pending")
}

func TestAutoTransition_CancelledSubtasksCountAsDone(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	cancelledStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryCancelled, "Cancelled")
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")

	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Parent Task")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")
	seedTask(taskRepo, projectID, cancelledStatus.ID, &parent.ID, "Subtask B") // cancelled counts as terminal

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, reviewStatus.ID, updated.StatusID, "cancelled subtasks should count as terminal for auto-transition")
}

func TestAutoTransition_ParentAlreadyDone_NoTransition(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")

	// Parent already in "done" — should not be touched.
	parent := seedTask(taskRepo, projectID, doneStatus.ID, nil, "Parent Task")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, doneStatus.ID, updated.StatusID, "parent already done — should not be moved")
}

func TestAutoTransition_NoSubtasks_NoTransition(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")

	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Leaf Task")
	// No subtasks.

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, inProgressStatus.ID, updated.StatusID, "task with no subtasks should not be auto-transitioned")
}

// ---------------------------------------------------------------------------
// review -> done for a labeled umbrella (2026-09-07)
// ---------------------------------------------------------------------------

func TestAutoTransition_ReviewParentLabeledUmbrella_AllSubtasksTerminal_ClosesToDone(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _, commentRepo := buildAutoTransitionFixtureWithComments()

	projectID := uuid.New()
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")

	// Parent already sitting in "review" (e.g. it made this trip once already, then
	// gained more subtasks later — the exact shape of an internal ticket and friends).
	parent := seedTask(taskRepo, projectID, reviewStatus.ID, nil, "Umbrella")
	parent.Labels = []string{"sprint", "kind:epic"}
	sub := seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, doneStatus.ID, updated.StatusID, "labeled umbrella in review with all subtasks terminal should close to done")

	// A system comment listing the subtask should have been posted.
	var found *domain.Comment
	for _, c := range commentRepo.items {
		if c.TaskID == parent.ID {
			found = c
		}
	}
	require.NotNil(t, found, "expected an umbrella-close system comment")
	assert.Equal(t, domain.ActorTypeSystem, found.AuthorType)
	assert.Contains(t, found.Body, sub.ID.String()[:8])
	assert.Contains(t, found.Body, "Subtask A")
	require.NotNil(t, found.SystemCode)
	assert.Equal(t, SysCodeUmbrellaAutoClosed, *found.SystemCode)
	assert.Contains(t, string(found.SystemParams), sub.ID.String()[:8])
	assert.Contains(t, found.Body, "Auto-close")
}

func TestAutoTransition_ReviewParentUnlabeled_AllSubtasksTerminal_NoTransition(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")

	// Parent in review, own evidence obligation implied by having no umbrella label —
	// e.g. a plain task with subtasks and its own AC, not a captain/epic
	// (In the live measurement — none of
	// them carried kind:epic/kind:umbrella). Must stay exactly as before this change.
	parent := seedTask(taskRepo, projectID, reviewStatus.ID, nil, "Real task with subtasks")
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, reviewStatus.ID, updated.StatusID, "unlabeled parent in review must NOT auto-close — fail-closed")
}

func TestAutoTransition_ReviewParentLabeledUmbrella_NotAllSubtasksTerminal_NoTransition(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	todoStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	parent := seedTask(taskRepo, projectID, reviewStatus.ID, nil, "Umbrella")
	parent.Labels = []string{"kind:umbrella"}
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")
	seedTask(taskRepo, projectID, todoStatus.ID, &parent.ID, "Subtask B (still open)")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, reviewStatus.ID, updated.StatusID, "must not close while a subtask is still open, even if labeled")
}

func TestAutoTransition_ReviewParentSupervised_NoTransition(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")

	parent := seedTask(taskRepo, projectID, reviewStatus.ID, nil, "Umbrella")
	parent.Labels = []string{"kind:epic"}
	parent.DelegationLevel = domain.DelegationLevelSupervised
	seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "Subtask A")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	updated := taskRepo.items[parent.ID]
	assert.Equal(t, reviewStatus.ID, updated.StatusID, "supervised umbrella still requires a human signoff")
}

func TestHasUmbrellaLabel(t *testing.T) {
	assert.True(t, hasUmbrellaLabel([]string{"kind:epic"}))
	assert.True(t, hasUmbrellaLabel([]string{"sprint", "kind:umbrella", "captain"}))
	assert.False(t, hasUmbrellaLabel([]string{"epic"}), "bare 'epic' without the kind: prefix does not count")
	assert.False(t, hasUmbrellaLabel([]string{"sprint", "captain"}))
	assert.False(t, hasUmbrellaLabel(nil))
}

// ---------------------------------------------------------------------------
// CheckDependencyResolution tests
// ---------------------------------------------------------------------------

func TestAutoTransition_BlockingDepResolved_UnblocksDependent(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, depRepo := buildAutoTransitionFixture()

	projectID := uuid.New()
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	backlogStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryBacklog, "Backlog")
	todoStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	// Task A (blocker) is now done.
	taskA := seedTask(taskRepo, projectID, doneStatus.ID, nil, "Task A (blocker)")
	// Task B depends on Task A and is in backlog.
	taskB := seedTask(taskRepo, projectID, backlogStatus.ID, nil, "Task B (blocked)")
	taskB.Labels = []string{"park:dependency"}

	// Dependency: B blocks depends on A.
	dep := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskB.ID,
		DependsOnTaskID: taskA.ID,
		DependencyType:  domain.DependencyTypeBlocks,
	}
	depRepo.items[dep.ID] = dep

	err := svc.CheckDependencyResolution(ctx, taskA.ID)
	require.NoError(t, err)

	updated := taskRepo.items[taskB.ID]
	require.NotNil(t, updated)
	assert.Equal(t, todoStatus.ID, updated.StatusID, "task B should move to todo when its blocker is resolved")
}

// Canonical dep-clear rule (P3 #9): a CANCELLED blocker is terminal and must
// clear the dependency, unblocking the dependent backlog→todo — matching
// intake-sweep all_deps_cleared. Before the fix, a cancelled blocker left the
// dependent stuck in backlog server-side (only `done` cleared).

func TestAutoTransition_CancelledBlocker_UnblocksDependent(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, depRepo := buildAutoTransitionFixture()

	projectID := uuid.New()
	cancelledStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryCancelled, "Cancelled")
	backlogStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryBacklog, "Backlog")
	todoStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	// Task A (blocker) was cancelled (abandoned/obsoleted).
	taskA := seedTask(taskRepo, projectID, cancelledStatus.ID, nil, "Task A (cancelled blocker)")
	// Task B depends on Task A and is in backlog.
	taskB := seedTask(taskRepo, projectID, backlogStatus.ID, nil, "Task B (blocked)")
	taskB.Labels = []string{"park:dependency"}

	dep := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskB.ID,
		DependsOnTaskID: taskA.ID,
		DependencyType:  domain.DependencyTypeBlocks,
	}
	depRepo.items[dep.ID] = dep

	err := svc.CheckDependencyResolution(ctx, taskA.ID)
	require.NoError(t, err)

	updated := taskRepo.items[taskB.ID]
	require.NotNil(t, updated)
	assert.Equal(t, todoStatus.ID, updated.StatusID, "task B should move to todo when its blocker is cancelled (terminal clears dep)")
}

func TestAutoTransition_PartialDepResolved_NoUnblock(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, depRepo := buildAutoTransitionFixture()

	projectID := uuid.New()
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	backlogStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryBacklog, "Backlog")
	seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	// Task A is done, Task C is still in progress.
	taskA := seedTask(taskRepo, projectID, doneStatus.ID, nil, "Task A")
	taskC := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Task C")
	// Task B depends on BOTH A and C.
	taskB := seedTask(taskRepo, projectID, backlogStatus.ID, nil, "Task B")
	taskB.Labels = []string{"park:dependency"}

	dep1 := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskB.ID,
		DependsOnTaskID: taskA.ID,
		DependencyType:  domain.DependencyTypeBlocks,
	}
	dep2 := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskB.ID,
		DependsOnTaskID: taskC.ID,
		DependencyType:  domain.DependencyTypeBlocks,
	}
	depRepo.items[dep1.ID] = dep1
	depRepo.items[dep2.ID] = dep2

	// Resolving A alone should NOT unblock B (C is still in progress).
	err := svc.CheckDependencyResolution(ctx, taskA.ID)
	require.NoError(t, err)

	updated := taskRepo.items[taskB.ID]
	assert.Equal(t, backlogStatus.ID, updated.StatusID, "task B should remain in backlog while task C is still blocking")
}

func TestAutoTransition_RelatesToDepResolved_NoUnblock(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, depRepo := buildAutoTransitionFixture()

	projectID := uuid.New()
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	backlogStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryBacklog, "Backlog")
	seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	taskA := seedTask(taskRepo, projectID, doneStatus.ID, nil, "Task A")
	taskB := seedTask(taskRepo, projectID, backlogStatus.ID, nil, "Task B")

	// relates_to dependency should NOT trigger unblocking.
	dep := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskB.ID,
		DependsOnTaskID: taskA.ID,
		DependencyType:  domain.DependencyTypeRelatesTo,
	}
	depRepo.items[dep.ID] = dep

	err := svc.CheckDependencyResolution(ctx, taskA.ID)
	require.NoError(t, err)

	updated := taskRepo.items[taskB.ID]
	assert.Equal(t, backlogStatus.ID, updated.StatusID, "relates_to deps should not trigger unblocking")
}

func TestAutoTransition_DependentNotInBacklog_NoUnblock(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, depRepo := buildAutoTransitionFixture()

	projectID := uuid.New()
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	taskA := seedTask(taskRepo, projectID, doneStatus.ID, nil, "Task A")
	// Task B is in "in_progress" (not "backlog") — should not be touched.
	taskB := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Task B")

	dep := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskB.ID,
		DependsOnTaskID: taskA.ID,
		DependencyType:  domain.DependencyTypeBlocks,
	}
	depRepo.items[dep.ID] = dep

	err := svc.CheckDependencyResolution(ctx, taskA.ID)
	require.NoError(t, err)

	updated := taskRepo.items[taskB.ID]
	assert.Equal(t, inProgressStatus.ID, updated.StatusID, "dependent task not in backlog should not be moved")
}

// ---------------------------------------------------------------------------
// EvaluateOnTaskMove integration test
// ---------------------------------------------------------------------------

func TestAutoTransition_EvaluateOnTaskMove_TriggersBothChecks(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, depRepo := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "Done")
	backlogStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryBacklog, "Backlog")
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")
	todoStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryTodo, "To Do")

	// Parent with one subtask (the task being moved).
	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Parent")
	subtask := seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "The subtask")

	// Dependent task blocked by the subtask.
	dependent := seedTask(taskRepo, projectID, backlogStatus.ID, nil, "Dependent")
	dependent.Labels = []string{"park:dependency"}
	dep := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          dependent.ID,
		DependsOnTaskID: subtask.ID,
		DependencyType:  domain.DependencyTypeBlocks,
	}
	depRepo.items[dep.ID] = dep

	// EvaluateOnTaskMove should trigger both parent and dependency checks.
	err := svc.EvaluateOnTaskMove(ctx, subtask.ID, domain.StatusCategoryDone)
	require.NoError(t, err)

	// Parent should move to review.
	updatedParent := taskRepo.items[parent.ID]
	assert.Equal(t, reviewStatus.ID, updatedParent.StatusID, "parent should move to review")

	// Dependent should move to todo.
	updatedDependent := taskRepo.items[dependent.ID]
	assert.Equal(t, todoStatus.ID, updatedDependent.StatusID, "dependent should move to todo")
}

func TestAutoTransition_EvaluateOnTaskMove_NonDoneCategory_NoTrigger(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "In Progress")
	seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "Review")

	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "Parent")
	subtask := seedTask(taskRepo, projectID, inProgressStatus.ID, &parent.ID, "Subtask")

	// Moving to "in_progress" should not trigger any auto-transition.
	err := svc.EvaluateOnTaskMove(ctx, subtask.ID, domain.StatusCategoryInProgress)
	require.NoError(t, err)

	updatedParent := taskRepo.items[parent.ID]
	assert.Equal(t, inProgressStatus.ID, updatedParent.StatusID, "parent should not move when subtask is not done")
}

// ---------------------------------------------------------------------------
// Rule management tests (using nil ruleRepo — in-memory no-op)
// ---------------------------------------------------------------------------

func TestAutoTransition_CreateAndListRules(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	rule := &domain.AutoTransitionRule{
		ProjectID:      projectID,
		Trigger:        domain.TriggerAllSubtasksDone,
		TargetStatusID: uuid.New(),
		IsEnabled:      true,
	}

	err := svc.CreateRule(ctx, rule)
	require.NoError(t, err)
	assert.NotEqual(t, uuid.Nil, rule.ID, "rule ID should be auto-generated")

	// With nil ruleRepo the list always returns empty — no-op path.
	rules, err := svc.ListRules(ctx, projectID)
	require.NoError(t, err)
	assert.Empty(t, rules, "nil ruleRepo returns empty list")
}

func TestAutoTransition_DeleteRule(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	rule := &domain.AutoTransitionRule{
		ProjectID:      projectID,
		Trigger:        domain.TriggerBlockingDepResolved,
		TargetStatusID: uuid.New(),
		IsEnabled:      true,
	}
	require.NoError(t, svc.CreateRule(ctx, rule))

	// Delete it — no-op with nil ruleRepo.
	err := svc.DeleteRule(ctx, rule.ID)
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// AutoTransitionRule domain logic (pure, no service needed)
// ---------------------------------------------------------------------------

func TestAutoTransitionRule_DomainLogic(t *testing.T) {
	t.Run("rule with valid trigger and target is valid", func(t *testing.T) {
		rule := domain.AutoTransitionRule{
			ID:             uuid.New(),
			ProjectID:      uuid.New(),
			Trigger:        domain.TriggerAllSubtasksDone,
			TargetStatusID: uuid.New(),
			IsEnabled:      true,
		}
		assert.Equal(t, domain.TriggerAllSubtasksDone, rule.Trigger)
		assert.True(t, rule.IsEnabled)
		assert.NotEqual(t, uuid.Nil, rule.ID)
		assert.NotEqual(t, uuid.Nil, rule.ProjectID)
		assert.NotEqual(t, uuid.Nil, rule.TargetStatusID)
	})

	t.Run("disabled rule has IsEnabled=false", func(t *testing.T) {
		rule := domain.AutoTransitionRule{
			ID:             uuid.New(),
			ProjectID:      uuid.New(),
			Trigger:        domain.TriggerBlockingDepResolved,
			TargetStatusID: uuid.New(),
			IsEnabled:      false,
		}
		assert.False(t, rule.IsEnabled)
	})
}

// ---------------------------------------------------------------------------
// Pure logic helper tests (run without service)
// ---------------------------------------------------------------------------

// allSubtasksDone mirrors the logic used in CheckSubtaskCompletion for testing.
func allSubtasksDone(subtasks []domain.Task, statusCategoryByID map[uuid.UUID]domain.StatusCategory) bool {
	if len(subtasks) == 0 {
		return false
	}
	for _, st := range subtasks {
		cat, ok := statusCategoryByID[st.StatusID]
		if !ok || cat != domain.StatusCategoryDone {
			return false
		}
	}
	return true
}

func TestAllSubtasksDone_Logic(t *testing.T) {
	doneStatusID := uuid.New()
	inProgressStatusID := uuid.New()
	todoStatusID := uuid.New()

	categoryMap := map[uuid.UUID]domain.StatusCategory{
		doneStatusID:       domain.StatusCategoryDone,
		inProgressStatusID: domain.StatusCategoryInProgress,
		todoStatusID:       domain.StatusCategoryTodo,
	}

	t.Run("all done returns true", func(t *testing.T) {
		subtasks := []domain.Task{
			{ID: uuid.New(), StatusID: doneStatusID},
			{ID: uuid.New(), StatusID: doneStatusID},
			{ID: uuid.New(), StatusID: doneStatusID},
		}
		assert.True(t, allSubtasksDone(subtasks, categoryMap))
	})

	t.Run("some in_progress returns false", func(t *testing.T) {
		subtasks := []domain.Task{
			{ID: uuid.New(), StatusID: doneStatusID},
			{ID: uuid.New(), StatusID: inProgressStatusID},
		}
		assert.False(t, allSubtasksDone(subtasks, categoryMap))
	})

	t.Run("all todo returns false", func(t *testing.T) {
		subtasks := []domain.Task{
			{ID: uuid.New(), StatusID: todoStatusID},
		}
		assert.False(t, allSubtasksDone(subtasks, categoryMap))
	})

	t.Run("empty subtask list returns false (no trigger)", func(t *testing.T) {
		assert.False(t, allSubtasksDone([]domain.Task{}, categoryMap))
	})

	t.Run("single done subtask returns true", func(t *testing.T) {
		subtasks := []domain.Task{
			{ID: uuid.New(), StatusID: doneStatusID},
		}
		assert.True(t, allSubtasksDone(subtasks, categoryMap))
	})
}

func TestHasUnresolvedBlockingDeps_Logic(t *testing.T) {
	blockerDoneID := uuid.New()
	blockerCancelledID := uuid.New()
	blockerInProgressID := uuid.New()

	categoryMap := map[uuid.UUID]domain.StatusCategory{
		blockerDoneID:       domain.StatusCategoryDone,
		blockerCancelledID:  domain.StatusCategoryCancelled,
		blockerInProgressID: domain.StatusCategoryInProgress,
	}

	t.Run("all blockers done returns false (no unresolved deps)", func(t *testing.T) {
		deps := []domain.TaskDependency{
			{ID: uuid.New(), DependsOnTaskID: blockerDoneID, DependencyType: domain.DependencyTypeBlocks},
		}
		assert.False(t, hasUnresolvedBlockers(deps, catStates(categoryMap)))
	})

	// Canonical dep-clear rule (P3 #9): a cancelled blocker is terminal → clears
	// the dependency, matching intake-sweep all_deps_cleared (done OR cancelled).
	t.Run("cancelled blocker returns false (terminal clears dep)", func(t *testing.T) {
		deps := []domain.TaskDependency{
			{ID: uuid.New(), DependsOnTaskID: blockerCancelledID, DependencyType: domain.DependencyTypeBlocks},
		}
		assert.False(t, hasUnresolvedBlockers(deps, catStates(categoryMap)))
	})

	t.Run("mixed done + cancelled blockers returns false", func(t *testing.T) {
		deps := []domain.TaskDependency{
			{ID: uuid.New(), DependsOnTaskID: blockerDoneID, DependencyType: domain.DependencyTypeBlocks},
			{ID: uuid.New(), DependsOnTaskID: blockerCancelledID, DependencyType: domain.DependencyTypeBlocks},
		}
		assert.False(t, hasUnresolvedBlockers(deps, catStates(categoryMap)))
	})

	t.Run("one blocker still in_progress returns true", func(t *testing.T) {
		deps := []domain.TaskDependency{
			{ID: uuid.New(), DependsOnTaskID: blockerDoneID, DependencyType: domain.DependencyTypeBlocks},
			{ID: uuid.New(), DependsOnTaskID: blockerInProgressID, DependencyType: domain.DependencyTypeBlocks},
		}
		assert.True(t, hasUnresolvedBlockers(deps, catStates(categoryMap)))
	})

	t.Run("relates_to dep does not block", func(t *testing.T) {
		deps := []domain.TaskDependency{
			{ID: uuid.New(), DependsOnTaskID: blockerInProgressID, DependencyType: domain.DependencyTypeRelatesTo},
		}
		assert.False(t, hasUnresolvedBlockers(deps, catStates(categoryMap)))
	})

	t.Run("no deps returns false", func(t *testing.T) {
		assert.False(t, hasUnresolvedBlockers([]domain.TaskDependency{}, catStates(categoryMap)))
	})
}

// ---------------------------------------------------------------------------
// Integration sketch using existing mock repos
// ---------------------------------------------------------------------------

func TestAutoTransition_WithExistingMocks_SubtaskStatusCheck(t *testing.T) {
	ctx := context.Background()
	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()

	projectID := uuid.New()
	doneStatusID := uuid.New()
	todoStatusID := uuid.New()

	statusRepo.items[doneStatusID] = &domain.TaskStatus{
		ID:        doneStatusID,
		ProjectID: projectID,
		Category:  domain.StatusCategoryDone,
		Name:      "Done",
	}
	statusRepo.items[todoStatusID] = &domain.TaskStatus{
		ID:        todoStatusID,
		ProjectID: projectID,
		Category:  domain.StatusCategoryTodo,
		Name:      "To Do",
	}

	parentID := uuid.New()
	taskRepo.items[parentID] = &domain.Task{
		ID:        parentID,
		ProjectID: projectID,
		StatusID:  todoStatusID,
		Title:     "Parent Task",
	}

	for i := 0; i < 3; i++ {
		childID := uuid.New()
		taskRepo.items[childID] = &domain.Task{
			ID:           childID,
			ProjectID:    projectID,
			StatusID:     doneStatusID,
			Title:        "Subtask",
			ParentTaskID: &parentID,
		}
	}

	subtasks, err := taskRepo.ListSubtasks(ctx, parentID)
	require.NoError(t, err)
	assert.Len(t, subtasks, 3, "should have 3 subtasks")

	statusByID := map[uuid.UUID]domain.StatusCategory{}
	for id, s := range statusRepo.items {
		statusByID[id] = s.Category
	}

	result := allSubtasksDone(subtasks, statusByID)
	assert.True(t, result, "all subtasks are done — auto-transition should fire")

	for id, t2 := range taskRepo.items {
		if t2.ParentTaskID != nil && *t2.ParentTaskID == parentID {
			taskRepo.items[id].StatusID = todoStatusID
			break
		}
	}

	subtasks2, err := taskRepo.ListSubtasks(ctx, parentID)
	require.NoError(t, err)
	result2 := allSubtasksDone(subtasks2, statusByID)
	assert.False(t, result2, "not all subtasks done — no auto-transition should fire")
}

// TestAutoTransition_SupervisedParent_SkipsAutoMove verifies that when all subtasks
// of a supervised parent complete, the parent is NOT auto-moved to review/done.
func TestAutoTransition_SupervisedParent_SkipsAutoMove(t *testing.T) {
	ctx := context.Background()
	svc, taskRepo, statusRepo, _ := buildAutoTransitionFixture()

	projectID := uuid.New()
	inProgressStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryInProgress, "in_progress")
	doneStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryDone, "done")
	reviewStatus := seedStatus(statusRepo, projectID, domain.StatusCategoryReview, "review")
	_ = reviewStatus

	// Supervised parent in in_progress
	parent := seedTask(taskRepo, projectID, inProgressStatus.ID, nil, "supervised parent")
	parent.DelegationLevel = domain.DelegationLevelSupervised
	taskRepo.items[parent.ID] = parent

	// One subtask — done
	_ = seedTask(taskRepo, projectID, doneStatus.ID, &parent.ID, "subtask 1")

	err := svc.CheckSubtaskCompletion(ctx, parent.ID)
	require.NoError(t, err)

	// Parent must still be in in_progress (not moved to review)
	updated := taskRepo.items[parent.ID]
	assert.Equal(t, inProgressStatus.ID, updated.StatusID, "supervised parent must stay in in_progress")
}

type failingReorderStatusRepo struct {
	*MockTaskStatusRepository
	reorderErr error
}

func (r *failingReorderStatusRepo) Reorder(_ context.Context, _ uuid.UUID, _ []uuid.UUID) error {
	return r.reorderErr
}

type failingSubtaskRepo struct {
	*MockTaskRepository
	listSubtasksErr error
}

func (r *failingSubtaskRepo) ListSubtasks(_ context.Context, _ uuid.UUID) ([]domain.Task, error) {
	return nil, r.listSubtasksErr
}

var _ repository.TaskStatusRepository = (*failingReorderStatusRepo)(nil)

func TestAutoTransition_LoggingAndHoldPaths(t *testing.T) {
	ctx := context.Background()

	// 1. EvaluateOnTaskMove logs errors from checkSubtaskCompletion and CheckDependencyResolution.
	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()
	depRepo := NewMockTaskDependencyRepository()
	depRepo.errToReturn = errors.New("dep list failed")
	projID := uuid.New()
	inProg := seedStatus(statusRepo, projID, domain.StatusCategoryInProgress, "in_progress")
	done := seedStatus(statusRepo, projID, domain.StatusCategoryDone, "done")
	parent := seedTask(taskRepo, projID, inProg.ID, nil, "parent")
	child := seedTask(taskRepo, projID, done.ID, &parent.ID, "child")
	failingTasks := &failingSubtaskRepo{MockTaskRepository: taskRepo, listSubtasksErr: errors.New("subtask list boom")}
	errAt := NewAutoTransitionService(failingTasks, statusRepo, depRepo, newTestTaskService(taskRepo, statusRepo, depRepo, NewMockActivityLogRepository()), nil, nil)
	require.NoError(t, errAt.EvaluateOnTaskMove(ctx, child.ID, domain.StatusCategoryDone))

	// 2. Parent hold branches: post_merge_ac_pending, HasActiveWait, live checkout (with CheckedOutBy), ownerWaitOnSubtask.
	svc, tRepo, sRepo, dRepo, cRepo := buildAutoTransitionFixtureWithComments()
	p2 := uuid.New()
	inProg2 := seedStatus(sRepo, p2, domain.StatusCategoryInProgress, "in_progress")
	rev2 := seedStatus(sRepo, p2, domain.StatusCategoryReview, "review")
	done2 := seedStatus(sRepo, p2, domain.StatusCategoryDone, "done")

	parentAC := seedTask(tRepo, p2, inProg2.ID, nil, "parent-ac")
	parentAC.Labels = []string{LabelPostMergeAC}
	_ = seedTask(tRepo, p2, done2.ID, &parentAC.ID, "sub-ac")
	require.NoError(t, svc.CheckSubtaskCompletion(ctx, parentAC.ID))
	assert.Equal(t, inProg2.ID, tRepo.items[parentAC.ID].StatusID)

	parentWait := seedTask(tRepo, p2, inProg2.ID, nil, "parent-wait")
	parentWait.HasActiveWait = true
	_ = seedTask(tRepo, p2, done2.ID, &parentWait.ID, "sub-wait")
	require.NoError(t, svc.CheckSubtaskCompletion(ctx, parentWait.ID))
	assert.Equal(t, inProg2.ID, tRepo.items[parentWait.ID].StatusID)

	agentID := uuid.New()
	future := time.Now().Add(time.Hour)
	parentLease := seedTask(tRepo, p2, inProg2.ID, nil, "parent-lease")
	parentLease.CheckedOutBy = &agentID
	parentLease.CheckoutExpires = &future
	_ = seedTask(tRepo, p2, done2.ID, &parentLease.ID, "sub-lease")
	require.NoError(t, svc.CheckSubtaskCompletion(ctx, parentLease.ID))
	assert.Equal(t, inProg2.ID, tRepo.items[parentLease.ID].StatusID)

	waitID := uuid.New()
	parentDepWait := seedTask(tRepo, p2, inProg2.ID, nil, "parent-dep-wait")
	subDepWait := seedTask(tRepo, p2, done2.ID, &parentDepWait.ID, "sub-dep-wait")
	dRepo.items[uuid.New()] = &domain.TaskDependency{
		ID: uuid.New(), TaskID: parentDepWait.ID, DependsOnTaskID: subDepWait.ID,
		DependencyType: domain.DependencyTypeBlocks, OwnerWaitID: &waitID,
	}
	require.NoError(t, svc.CheckSubtaskCompletion(ctx, parentDepWait.ID))
	assert.Equal(t, inProg2.ID, tRepo.items[parentDepWait.ID].StatusID)

	// 3. Umbrella close comment error is logged without failing transition.
	umbrella := seedTask(tRepo, p2, rev2.ID, nil, "umbrella")
	umbrella.Labels = []string{"kind:umbrella"}
	_ = seedTask(tRepo, p2, done2.ID, &umbrella.ID, "umbrella-child")
	cRepo.errToReturn = errors.New("comment insert failed")
	require.NoError(t, svc.CheckSubtaskCompletion(ctx, umbrella.ID))
	assert.Equal(t, done2.ID, tRepo.items[umbrella.ID].StatusID)

	// 4. ensureTriageStatusID logs Reorder error and returns created ID.
	reorderFailRepo := &failingReorderStatusRepo{MockTaskStatusRepository: NewMockTaskStatusRepository(), reorderErr: errors.New("reorder failed")}
	triageID, err := ensureTriageStatusID(ctx, reorderFailRepo, uuid.New())
	require.NoError(t, err)
	assert.NotEqual(t, uuid.Nil, triageID)
}
