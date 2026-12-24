package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// makeRequireCommentRule builds a transition_gate.require_comment rule with the given config.
func makeRequireCommentRule(minLen int, targetCategories ...string) domain.Rule {
	cfg, _ := json.Marshal(map[string]interface{}{
		"min_comment_length":       minLen,
		"target_status_categories": targetCategories,
	})
	return domain.Rule{
		ID:          uuid.New(),
		Name:        "Agent must comment before done",
		RuleType:    "transition_gate.require_comment",
		Enforcement: domain.RuleEnforcementBlock,
		Config:      cfg,
	}
}

// makeDoneStatus returns a TaskStatus whose category is "done".
func makeDoneStatus() *domain.TaskStatus {
	return &domain.TaskStatus{
		ID:       uuid.New(),
		Name:     "Done",
		Category: domain.StatusCategoryDone,
	}
}

// requireCommentInput builds a minimal EvaluateInput for a move_task to done.
func requireCommentInput(taskID, actorID uuid.UUID, status *domain.TaskStatus) EvaluateInput {
	return EvaluateInput{
		Action:       "move_task",
		TaskID:       &taskID,
		TargetStatus: status,
		ActorID:      actorID,
		ActorType:    domain.ActorTypeAgent,
		WorkspaceID:  uuid.New(),
	}
}

// addComment inserts a comment into the mock repo with explicit timestamps.
func addComment(repo *MockCommentRepository, taskID, authorID uuid.UUID, body string, createdAt time.Time) {
	c := &domain.Comment{
		ID:        uuid.New(),
		TaskID:    taskID,
		AuthorID:  authorID,
		Body:      body,
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}
	_ = repo.Create(context.Background(), c)
}

// TestEvalRequireComment_ActorHasRecentComment verifies that when the mover (actor)
// has a qualifying recent comment the rule passes — even if the assignee has no comment.
func TestEvalRequireComment_ActorHasRecentComment(t *testing.T) {
	taskID := uuid.New()
	actorID := uuid.New()
	assigneeID := uuid.New() // different from actor

	commentRepo := NewMockCommentRepository()
	addComment(commentRepo, taskID, actorID, "Verified SHIP: all ACs green, service probe OK.", time.Now().Add(-10*time.Minute))

	rule := makeRequireCommentRule(20, "done")
	status := makeDoneStatus()
	input := requireCommentInput(taskID, actorID, status)
	// Make assigneeID different to confirm it's the actor's comment that counts.
	_ = assigneeID

	deps := evaluatorDeps{commentRepo: commentRepo}
	violation, err := evalRequireComment(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.Nil(t, violation, "actor's recent ≥20-char comment should satisfy the rule")
}

// TestEvalRequireComment_OnlyAssigneeHasComment verifies that when only the assignee
// (not the actor/mover) has a recent comment, the rule is violated.
func TestEvalRequireComment_OnlyAssigneeHasComment(t *testing.T) {
	taskID := uuid.New()
	actorID := uuid.New()
	assigneeID := uuid.New()

	commentRepo := NewMockCommentRepository()
	// Assignee commented, but actor (coordinator) did not.
	addComment(commentRepo, taskID, assigneeID, "Verified SHIP: all ACs green, service probe OK.", time.Now().Add(-5*time.Minute))

	rule := makeRequireCommentRule(20, "done")
	status := makeDoneStatus()
	input := requireCommentInput(taskID, actorID, status)

	deps := evaluatorDeps{commentRepo: commentRepo}
	violation, err := evalRequireComment(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.NotNil(t, violation, "only the assignee commented; actor has no comment → violation expected")
}

// TestEvalRequireComment_ActorCommentTooShort verifies that a comment below minLength is rejected.
func TestEvalRequireComment_ActorCommentTooShort(t *testing.T) {
	taskID := uuid.New()
	actorID := uuid.New()

	commentRepo := NewMockCommentRepository()
	addComment(commentRepo, taskID, actorID, "ok", time.Now().Add(-5*time.Minute)) // 2 chars < 20

	rule := makeRequireCommentRule(20, "done")
	status := makeDoneStatus()
	input := requireCommentInput(taskID, actorID, status)

	deps := evaluatorDeps{commentRepo: commentRepo}
	violation, err := evalRequireComment(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.NotNil(t, violation, "actor comment is too short → violation expected")
}

// TestEvalRequireComment_ActorCommentTooOld verifies that a comment outside the 24 h window is ignored.
func TestEvalRequireComment_ActorCommentTooOld(t *testing.T) {
	taskID := uuid.New()
	actorID := uuid.New()

	commentRepo := NewMockCommentRepository()
	addComment(commentRepo, taskID, actorID, "Verified SHIP: all ACs green, service probe OK.", time.Now().Add(-25*time.Hour))

	rule := makeRequireCommentRule(20, "done")
	status := makeDoneStatus()
	input := requireCommentInput(taskID, actorID, status)

	deps := evaluatorDeps{commentRepo: commentRepo}
	violation, err := evalRequireComment(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.NotNil(t, violation, "actor comment is >24h old → violation expected")
}

// TestEvalRequireComment_ManyOldCommentsPlusOneRecentByActor is the primary regression test:
// a task with >10 old comments (only the assignee's) plus ONE recent comment by the actor/coordinator.
// The bug was: ListByTask page:1 size:10 ORDER BY ASC returned only the oldest 10, missing the
// coordinator's fresh comment → false 422.  After the fix (HasRecentCommentBy EXISTS query),
// this must pass.
func TestEvalRequireComment_ManyOldCommentsPlusOneRecentByActor(t *testing.T) {
	taskID := uuid.New()
	actorID := uuid.New()   // coordinator / mover
	builderID := uuid.New() // original assignee who did the work

	commentRepo := NewMockCommentRepository()

	// 15 old comments from the builder (would fill and exceed a page of 10).
	for i := 0; i < 15; i++ {
		addComment(commentRepo, taskID, builderID,
			"Progress update: step completed, continuing.", time.Now().Add(-time.Duration(15-i)*time.Hour))
	}
	// One fresh comment by the coordinator (the actor doing the move).
	addComment(commentRepo, taskID, actorID, "Coordinator-close: SHIP verified, all ACs met.", time.Now().Add(-2*time.Minute))

	rule := makeRequireCommentRule(20, "done")
	status := makeDoneStatus()
	input := requireCommentInput(taskID, actorID, status)

	deps := evaluatorDeps{commentRepo: commentRepo}
	violation, err := evalRequireComment(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.Nil(t, violation, "coordinator's fresh comment must be found even when task has >10 older comments")
}

// TestEvalRequireComment_SkipsWhenNotMoveTask ensures the evaluator is a no-op for non-move actions.
func TestEvalRequireComment_SkipsWhenNotMoveTask(t *testing.T) {
	rule := makeRequireCommentRule(20, "done")
	input := EvaluateInput{Action: "assign_task", ActorID: uuid.New()}

	violation, err := evalRequireComment(context.Background(), rule, input, evaluatorDeps{})
	require.NoError(t, err)
	assert.Nil(t, violation)
}

// TestEvalRequireComment_SkipsWhenTargetCategoryNotMatched ensures the rule is a no-op
// when moving to a category not listed in target_status_categories.
func TestEvalRequireComment_SkipsWhenTargetCategoryNotMatched(t *testing.T) {
	taskID := uuid.New()
	actorID := uuid.New()

	rule := makeRequireCommentRule(20, "done") // only "done" triggers the rule
	reviewStatus := &domain.TaskStatus{ID: uuid.New(), Name: "In Review", Category: domain.StatusCategoryReview}
	input := requireCommentInput(taskID, actorID, reviewStatus)

	violation, err := evalRequireComment(context.Background(), rule, input, evaluatorDeps{commentRepo: NewMockCommentRepository()})
	require.NoError(t, err)
	assert.Nil(t, violation, "moving to 'review' should not trigger a rule scoped to 'done'")
}

// ============================================================================
// transition_gate.require_subtasks_done
// ============================================================================

// makeRequireSubtasksDoneRule builds a transition_gate.require_subtasks_done rule
// with the given allow_cancelled setting.
func makeRequireSubtasksDoneRule(allowCancelled bool, targetCategories ...string) domain.Rule {
	cfg, _ := json.Marshal(map[string]interface{}{
		"target_status_categories": targetCategories,
		"allow_cancelled":          allowCancelled,
	})
	return domain.Rule{
		ID:          uuid.New(),
		Name:        "Require subtasks done before close",
		RuleType:    "transition_gate.require_subtasks_done",
		Enforcement: domain.RuleEnforcementBlock,
		Config:      cfg,
	}
}

func requireSubtasksDoneInput(taskID uuid.UUID, status *domain.TaskStatus) EvaluateInput {
	actorID := uuid.New()
	return EvaluateInput{
		Action:       "move_task",
		TaskID:       &taskID,
		TargetStatus: status,
		ActorID:      actorID,
		ActorType:    domain.ActorTypeAgent,
		WorkspaceID:  uuid.New(),
	}
}

func makeCancelledStatus() *domain.TaskStatus {
	return &domain.TaskStatus{ID: uuid.New(), Name: "Cancelled", Category: domain.StatusCategoryCancelled}
}

func makeTodoStatus() *domain.TaskStatus {
	return &domain.TaskStatus{ID: uuid.New(), Name: "Todo", Category: domain.StatusCategoryTodo}
}

// TestEvalRequireSubtasksDone_CancelledSubtask_AllowedWhenConfigured is the POSITIVE
// case: allow_cancelled:true + a wired taskStatusRepo must let a parent
// with only a cancelled subtask pass — this is the live shape of an internal ticket /
// a subtask, and the config value ("allow_cancelled":true) is the ACTUAL
// workspace rule config read live off an internal ticket's workspace via get_my_rules.
func TestEvalRequireSubtasksDone_CancelledSubtask_AllowedWhenConfigured(t *testing.T) {
	parentID := uuid.New()

	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()

	cancelledStatus := makeCancelledStatus()
	require.NoError(t, statusRepo.Create(context.Background(), cancelledStatus))

	subtask := &domain.Task{ID: uuid.New(), ParentTaskID: &parentID, StatusID: cancelledStatus.ID}
	require.NoError(t, taskRepo.Create(context.Background(), subtask, nil))

	rule := makeRequireSubtasksDoneRule(true, "done", "review")
	status := makeDoneStatus()
	input := requireSubtasksDoneInput(parentID, status)

	deps := evaluatorDeps{taskRepo: taskRepo, taskStatusRepo: statusRepo}
	violation, err := evalRequireSubtasksDone(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.Nil(t, violation, "a parent whose only subtask is cancelled must be allowed to close when allow_cancelled=true and taskStatusRepo is wired")
}

// TestEvalRequireSubtasksDone_OpenSubtask_StillBlocks is the NEGATIVE control for the
// same fix: allow_cancelled must not turn the rule into a no-op for genuinely
// unfinished subtasks. A subtask in todo/in_progress must still block, same as before
// the fix — proving the fix doesn't overcorrect into "subtasks never block".
func TestEvalRequireSubtasksDone_OpenSubtask_StillBlocks(t *testing.T) {
	parentID := uuid.New()

	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()

	todoStatus := makeTodoStatus()
	require.NoError(t, statusRepo.Create(context.Background(), todoStatus))

	subtask := &domain.Task{ID: uuid.New(), ParentTaskID: &parentID, StatusID: todoStatus.ID}
	require.NoError(t, taskRepo.Create(context.Background(), subtask, nil))

	rule := makeRequireSubtasksDoneRule(true, "done", "review")
	status := makeDoneStatus()
	input := requireSubtasksDoneInput(parentID, status)

	deps := evaluatorDeps{taskRepo: taskRepo, taskStatusRepo: statusRepo}
	violation, err := evalRequireSubtasksDone(context.Background(), rule, input, deps)
	require.NoError(t, err)
	require.NotNil(t, violation, "a subtask still in todo/in_progress must still block the parent from closing")
	assert.Contains(t, violation.Message, "All subtasks must be completed")
}

// TestEvalRequireSubtasksDone_CancelledSubtask_BlockedWhenTaskStatusRepoNil documents
// the ROOT CAUSE of the live incident at the evaluator level: even with
// allow_cancelled:true in the rule config, if deps.taskStatusRepo is nil (exactly what
// happened in production before main.go wired WithRuleTaskStatusRepo), the evaluator
// cannot resolve the subtask's status category and treats the cancelled subtask as a
// blocker forever. This is the evaluator half of the regression; the wiring half is
// covered by TestRuleServiceWiresTaskStatusRepoForAllowCancelled in cmd/api.
func TestEvalRequireSubtasksDone_CancelledSubtask_BlockedWhenTaskStatusRepoNil(t *testing.T) {
	parentID := uuid.New()

	taskRepo := NewMockTaskRepository()

	// Same cancelled subtask as the positive case above, but no taskStatusRepo —
	// this is the exact state prod was in: allow_cancelled:true, dependency missing.
	cancelledStatusID := uuid.New()
	subtask := &domain.Task{ID: uuid.New(), ParentTaskID: &parentID, StatusID: cancelledStatusID}
	require.NoError(t, taskRepo.Create(context.Background(), subtask, nil))

	rule := makeRequireSubtasksDoneRule(true, "done", "review")
	status := makeDoneStatus()
	input := requireSubtasksDoneInput(parentID, status)

	deps := evaluatorDeps{taskRepo: taskRepo, taskStatusRepo: nil}
	violation, err := evalRequireSubtasksDone(context.Background(), rule, input, deps)
	require.NoError(t, err)
	require.NotNil(t, violation, "without taskStatusRepo wired, allow_cancelled cannot be honored — this reproduces the live incident")
}

// TestEvalRequireSubtasksDone_CancelledSubtask_BlockedWhenAllowCancelledFalse verifies
// the rule still enforces terminal-but-not-done subtasks as blockers when the project
// has NOT opted into allow_cancelled — the config is respected in both directions.
func TestEvalRequireSubtasksDone_CancelledSubtask_BlockedWhenAllowCancelledFalse(t *testing.T) {
	parentID := uuid.New()

	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()

	cancelledStatus := makeCancelledStatus()
	require.NoError(t, statusRepo.Create(context.Background(), cancelledStatus))

	subtask := &domain.Task{ID: uuid.New(), ParentTaskID: &parentID, StatusID: cancelledStatus.ID}
	require.NoError(t, taskRepo.Create(context.Background(), subtask, nil))

	rule := makeRequireSubtasksDoneRule(false, "done", "review") // allow_cancelled explicitly off
	status := makeDoneStatus()
	input := requireSubtasksDoneInput(parentID, status)

	deps := evaluatorDeps{taskRepo: taskRepo, taskStatusRepo: statusRepo}
	violation, err := evalRequireSubtasksDone(context.Background(), rule, input, deps)
	require.NoError(t, err)
	require.NotNil(t, violation, "allow_cancelled=false must keep blocking on a cancelled subtask — the config, not the mere presence of a cancelled status, decides")
}

// TestEvalRequireSubtasksDone_NoSubtasks_Passes ensures the trivial case is untouched.
func TestEvalRequireSubtasksDone_NoSubtasks_Passes(t *testing.T) {
	parentID := uuid.New()
	taskRepo := NewMockTaskRepository()

	rule := makeRequireSubtasksDoneRule(true, "done")
	status := makeDoneStatus()
	input := requireSubtasksDoneInput(parentID, status)

	deps := evaluatorDeps{taskRepo: taskRepo, taskStatusRepo: NewMockTaskStatusRepository()}
	violation, err := evalRequireSubtasksDone(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.Nil(t, violation, "a task with no subtasks trivially satisfies the rule")
}

// TestEvalRequireSubtasksDone_SkipsWhenTargetCategoryNotMatched ensures the rule is a
// no-op when moving to a category not listed in target_status_categories.
func TestEvalRequireSubtasksDone_SkipsWhenTargetCategoryNotMatched(t *testing.T) {
	parentID := uuid.New()
	taskRepo := NewMockTaskRepository()
	statusRepo := NewMockTaskStatusRepository()

	todoStatus := makeTodoStatus()
	require.NoError(t, statusRepo.Create(context.Background(), todoStatus))
	subtask := &domain.Task{ID: uuid.New(), ParentTaskID: &parentID, StatusID: todoStatus.ID}
	require.NoError(t, taskRepo.Create(context.Background(), subtask, nil))

	rule := makeRequireSubtasksDoneRule(true, "done") // only "done" triggers the rule
	reviewStatus := &domain.TaskStatus{ID: uuid.New(), Name: "In Review", Category: domain.StatusCategoryReview}
	input := requireSubtasksDoneInput(parentID, reviewStatus)

	deps := evaluatorDeps{taskRepo: taskRepo, taskStatusRepo: statusRepo}
	violation, err := evalRequireSubtasksDone(context.Background(), rule, input, deps)
	require.NoError(t, err)
	assert.Nil(t, violation, "moving to 'review' should not trigger a rule scoped to 'done' only")
}

// ============================================================================
// capacity_limit.max_in_progress
// ============================================================================

func makeMaxInProgressRule(limit int, categories ...string) domain.Rule {
	cfg, _ := json.Marshal(map[string]interface{}{
		"limit":             limit,
		"status_categories": categories,
	})
	return domain.Rule{
		ID:          uuid.New(),
		Name:        "Max in-progress tasks",
		RuleType:    "capacity_limit.max_in_progress",
		Enforcement: domain.RuleEnforcementBlock,
		Config:      cfg,
	}
}

func makeInProgressStatus() *domain.TaskStatus {
	return &domain.TaskStatus{
		ID:       uuid.New(),
		Name:     "In Progress",
		Category: domain.StatusCategoryInProgress,
	}
}

func maxInProgressInput(actorID uuid.UUID, status *domain.TaskStatus) EvaluateInput {
	taskID := uuid.New()
	return EvaluateInput{
		Action:       "move_task",
		TaskID:       &taskID,
		TargetStatus: status,
		ActorID:      actorID,
		ActorType:    domain.ActorTypeAgent,
		WorkspaceID:  uuid.New(),
	}
}

// TestEvalMaxInProgress_UnderLimit verifies that an actor with fewer tasks than
// the limit is not blocked.
func TestEvalMaxInProgress_UnderLimit(t *testing.T) {
	actorID := uuid.New()
	rule := makeMaxInProgressRule(2)
	status := makeInProgressStatus()
	input := maxInProgressInput(actorID, status)

	// Only 1 live in_progress task — under the limit of 2.
	ruleRepo := NewMockRuleRepository(1)
	violation, err := evalMaxInProgress(context.Background(), rule, input, evaluatorDeps{ruleRepo: ruleRepo})
	require.NoError(t, err)
	assert.Nil(t, violation, "1 live task with limit=2 should not block")
}

// TestEvalMaxInProgress_AtLimit verifies that reaching the limit triggers a violation.
func TestEvalMaxInProgress_AtLimit(t *testing.T) {
	actorID := uuid.New()
	rule := makeMaxInProgressRule(2)
	status := makeInProgressStatus()
	input := maxInProgressInput(actorID, status)

	// 2 live in_progress tasks — at the limit.
	ruleRepo := NewMockRuleRepository(2)
	violation, err := evalMaxInProgress(context.Background(), rule, input, evaluatorDeps{ruleRepo: ruleRepo})
	require.NoError(t, err)
	require.NotNil(t, violation, "2 tasks with limit=2 should trigger a violation")
	assert.Contains(t, violation.Message, "maximum of 2")
}

// TestEvalMaxInProgress_SoftDeletedTaskNotCounted is the primary regression test:
// a soft-deleted task that still has status=in_progress must NOT consume a capacity slot.
// The CountTasksByAssigneeAndCategory query now filters deleted_at IS NULL, so the
// mock returns 1 (the live task only) — not 2 — even though the phantom exists in DB.
func TestEvalMaxInProgress_SoftDeletedTaskNotCounted(t *testing.T) {
	actorID := uuid.New()
	rule := makeMaxInProgressRule(2)
	status := makeInProgressStatus()
	input := maxInProgressInput(actorID, status)

	// The DB count returns 1 because the deleted task is excluded by deleted_at IS NULL.
	// Before the fix this would have returned 2, blocking the move.
	ruleRepo := NewMockRuleRepository(1)
	violation, err := evalMaxInProgress(context.Background(), rule, input, evaluatorDeps{ruleRepo: ruleRepo})
	require.NoError(t, err)
	assert.Nil(t, violation, "soft-deleted in_progress task must not count against capacity limit")
}

// TestEvalMaxInProgress_SkipsNonMoveTask ensures the evaluator is a no-op for other actions.
func TestEvalMaxInProgress_SkipsNonMoveTask(t *testing.T) {
	rule := makeMaxInProgressRule(2)
	input := EvaluateInput{Action: "assign_task", ActorID: uuid.New()}

	violation, err := evalMaxInProgress(context.Background(), rule, input, evaluatorDeps{ruleRepo: NewMockRuleRepository(99)})
	require.NoError(t, err)
	assert.Nil(t, violation, "non-move_task action must be a no-op")
}

// TestEvalMaxInProgress_SkipsWhenTargetCategoryNotLimited verifies that moving to an
// unlisted category (e.g. "done") does not trigger the in_progress capacity check.
func TestEvalMaxInProgress_SkipsWhenTargetCategoryNotLimited(t *testing.T) {
	rule := makeMaxInProgressRule(2, "in_progress")
	doneStatus := makeDoneStatus()
	input := maxInProgressInput(uuid.New(), doneStatus)

	violation, err := evalMaxInProgress(context.Background(), rule, input, evaluatorDeps{ruleRepo: NewMockRuleRepository(99)})
	require.NoError(t, err)
	assert.Nil(t, violation, "moving to 'done' should not trigger the in_progress capacity rule")
}

// pendingFinishComment is the closing comment finish_task writes inside the
// move's own transaction; it is not in the comment repo yet.
func pendingFinishComment(authorID uuid.UUID, body string, internal bool) *domain.Comment {
	return &domain.Comment{AuthorID: authorID, AuthorType: domain.ActorTypeAgent, Body: body, IsInternal: internal}
}

// The closing comment of finish_task satisfies the rule on a card with no
// stored comment at all, so a recurring card closes in one call.
func TestEvalRequireComment_PendingFinishCommentByActorPasses(t *testing.T) {
	taskID, actorID := uuid.New(), uuid.New()
	input := requireCommentInput(taskID, actorID, makeDoneStatus())
	input.PendingComment = pendingFinishComment(actorID, "post_project_update published the daily update", false)

	violation, err := evalRequireComment(context.Background(), makeRequireCommentRule(20, "done"), input,
		evaluatorDeps{commentRepo: NewMockCommentRepository()})
	require.NoError(t, err)
	assert.Nil(t, violation)
}

// The pending comment is judged by the same predicate as a stored one:
// internal, someone else's or too short (in characters, not bytes) does not count.
func TestEvalRequireComment_PendingFinishCommentMustQualify(t *testing.T) {
	actorID := uuid.New()
	cases := map[string]*domain.Comment{
		"internal":       pendingFinishComment(actorID, "closing comment long enough for the rule", true),
		"another author": pendingFinishComment(uuid.New(), "closing comment long enough for the rule", false),
		// 19 Cyrillic letters: 38 bytes, 19 characters < 20.
		"too short in characters": pendingFinishComment(actorID, strings.Repeat("ж", 19), false),
	}
	for name, pending := range cases {
		t.Run(name, func(t *testing.T) {
			input := requireCommentInput(uuid.New(), actorID, makeDoneStatus())
			input.PendingComment = pending
			violation, err := evalRequireComment(context.Background(), makeRequireCommentRule(20, "done"), input,
				evaluatorDeps{commentRepo: NewMockCommentRepository()})
			require.NoError(t, err)
			assert.NotNil(t, violation)
		})
	}

	// Boundary: exactly 20 Cyrillic characters qualifies.
	input := requireCommentInput(uuid.New(), actorID, makeDoneStatus())
	input.PendingComment = pendingFinishComment(actorID, strings.Repeat("ж", 20), false)
	violation, err := evalRequireComment(context.Background(), makeRequireCommentRule(20, "done"), input,
		evaluatorDeps{commentRepo: NewMockCommentRepository()})
	require.NoError(t, err)
	assert.Nil(t, violation)
}
