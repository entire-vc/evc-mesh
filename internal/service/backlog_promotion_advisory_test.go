package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// ---------------------------------------------------------------------------
// Backlog promotion advisory rule tests.
//
// Contract under test — mirroring <ops-repo>/scripts/mesh-intake-sweep.py:
//   - A task DEMOTED into backlog from a working status, with NO dependencies, is a
//     deliberate park and must NOT be advised as promotable (vacuously-true
//     empty-dep-set undid a park in 26 minutes).
//   - A task BORN in backlog (never moved), with no dependencies, IS promotable —
//     that is genuine intake, the positive control.
//   - The demotion-park guard must NOT protect a task that HAS dependencies, even one
//     with a parent_task_id and a real (cleared) dependency — was_deliberately_parked's
//     own dep_ids-empty gate means such a card is judged on dependency-clear alone
//     (a naive "last transition = demotion" check WITHOUT this gate would
//     wrongly protect this exact class of card, diverging from the live sweep, which
//     re-promoted it twice over 7.5h before the label route was added).
//   - Advisory only: SweepAdvisory never calls MoveTask (there is no mover wired in at
//     all — the type doesn't expose one).
// ---------------------------------------------------------------------------

type backlogHarness struct {
	taskRepo     *MockTaskRepository
	statusRepo   *MockTaskStatusRepository
	depRepo      *MockTaskDependencyRepository
	activityRepo *MockActivityLogRepository
	projectRepo  *MockProjectRepository
	svc          BacklogPromotionAdvisoryService
}

var testBacklogScopeWorkspaceID = uuid.MustParse("11111111-1111-4111-8111-111111111111")

func newBacklogHarness() *backlogHarness {
	h := &backlogHarness{
		taskRepo:     NewMockTaskRepository(),
		statusRepo:   NewMockTaskStatusRepository(),
		depRepo:      NewMockTaskDependencyRepository(),
		activityRepo: NewMockActivityLogRepository(),
		projectRepo:  NewMockProjectRepository(),
	}
	h.taskRepo.WithStatusCategoryLookup(h.statusRepo)
	h.projectRepo.WithDefaultWorkspace(testBacklogScopeWorkspaceID)
	h.svc = NewBacklogPromotionAdvisoryService(
		h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo,
		withBacklogPromotionWorkspaceID(testBacklogScopeWorkspaceID),
	)
	return h
}

func (h *backlogHarness) addStatus(t *testing.T, projectID uuid.UUID, name string, category domain.StatusCategory) *domain.TaskStatus {
	t.Helper()
	st := &domain.TaskStatus{ID: uuid.New(), ProjectID: projectID, Name: name, Category: category}
	if err := h.statusRepo.Create(context.Background(), st); err != nil {
		t.Fatalf("addStatus: %v", err)
	}
	return st
}

func (h *backlogHarness) addTask(t *testing.T, projectID, statusID uuid.UUID) *domain.Task {
	t.Helper()
	task := &domain.Task{
		ID:           uuid.New(),
		ProjectID:    projectID,
		StatusID:     statusID,
		Title:        "backlog task",
		AssigneeType: domain.AssigneeTypeAgent,
	}
	if err := h.taskRepo.Create(context.Background(), task, nil); err != nil {
		t.Fatalf("addTask: %v", err)
	}
	return task
}

// addMove records a task.moved activity-log entry (old status name -> new status name).
func (h *backlogHarness) addMove(t *testing.T, task *domain.Task, oldName, newName string, when time.Time) {
	t.Helper()
	changes, err := json.Marshal(map[string]any{
		"status": map[string]string{"old": oldName, "new": newName},
	})
	if err != nil {
		t.Fatalf("marshal changes: %v", err)
	}
	entry := &domain.ActivityLog{
		ID:         uuid.New(),
		EntityType: "task",
		EntityID:   task.ID,
		Action:     "task.moved",
		ActorType:  domain.ActorTypeSystem,
		Changes:    changes,
		CreatedAt:  when,
	}
	if err := h.activityRepo.Create(context.Background(), entry); err != nil {
		t.Fatalf("addMove: %v", err)
	}
}

func (h *backlogHarness) addDependency(t *testing.T, taskID, dependsOnID uuid.UUID) {
	t.Helper()
	dep := &domain.TaskDependency{
		ID:              uuid.New(),
		TaskID:          taskID,
		DependsOnTaskID: dependsOnID,
		DependencyType:  domain.DependencyTypeBlocks,
		CreatedAt:       time.Now(),
	}
	if err := h.depRepo.Create(context.Background(), dep); err != nil {
		t.Fatalf("addDependency: %v", err)
	}
}

func decisionFor(t *testing.T, decisions []BacklogPromotionDecision, taskID uuid.UUID) BacklogPromotionDecision {
	t.Helper()
	for _, d := range decisions {
		if d.TaskID == taskID {
			return d
		}
	}
	t.Fatalf("no decision logged for task %s", taskID)
	return BacklogPromotionDecision{}
}

// --- Positive control: born in backlog, no deps → promotable ---------------------

func TestBacklogPromotionAdvisory_BornInBacklog_NoDeps_Promotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	h.addStatus(t, projectID, "Todo", domain.StatusCategoryTodo)

	task := h.addTask(t, projectID, backlog.ID)
	// No activity-log entries at all — genuinely never moved.

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if !got.Promote {
		t.Fatalf("expected promote=true (born in backlog, no deps), got false, reason=%q", got.Reason)
	}
}

// --- Negative control 1: parked via demotion, no deps → NOT promotable -----------

func TestBacklogPromotionAdvisory_DemotedNoDeps_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	h.addStatus(t, projectID, "In Progress", domain.StatusCategoryInProgress)
	h.addStatus(t, projectID, "Todo", domain.StatusCategoryTodo)

	task := h.addTask(t, projectID, backlog.ID)
	h.addMove(t, task, "In Progress", "Backlog", time.Now().Add(-26*time.Minute))
	// No dependencies — all_deps_cleared([]) would be vacuously true; this is
	// EXACTLY the shape (demoted, zero deps).

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected promote=false (demoted, no deps = deliberate park), got true, reason=%q", got.Reason)
	}
}

// --- Negative control 2 (the trap): demoted + parented + real cleared
// dependency → the demotion-park guard must NOT fire; the card is judged on its
// (cleared) dependency alone, matching the live sweep's actual behaviour. This test
// specifically guards against a NAIVE port that checks "last transition = demotion"
// without was_deliberately_parked's own dep_ids-empty short-circuit — such a port
// would wrongly return promote=false here, diverging from the sweep. ---------------

func TestBacklogPromotionAdvisory_DemotedParentedWithClearedDep_StillPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	h.addStatus(t, projectID, "In Progress", domain.StatusCategoryInProgress)
	done := h.addStatus(t, projectID, "Done", domain.StatusCategoryDone)

	parent := h.addTask(t, projectID, backlog.ID)
	blocker := h.addTask(t, projectID, done.ID) // already cleared

	task := h.addTask(t, projectID, backlog.ID)
	task.ParentTaskID = &parent.ID
	if err := h.taskRepo.Update(context.Background(), task); err != nil {
		t.Fatalf("set parent: %v", err)
	}
	h.addDependency(t, task.ID, blocker.ID)
	// Demoted from a working status, same shape as the plain park case above — but
	// THIS card has a parent AND a real (cleared) dependency.
	h.addMove(t, task, "In Progress", "Backlog", time.Now().Add(-7*time.Hour))

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if !got.Promote {
		t.Fatalf("expected promote=true (dependency-bearing card judged by dep-clear, not demotion) — "+
			"a false here means the demotion-park guard incorrectly fired on a card WITH dependencies "+
			"(the known trap), got false, reason=%q", got.Reason)
	}
}

// --- Negative control variant: same shape, but the dependency is NOT yet cleared —
// must still not-promote, for the ordinary reason (unresolved dependency), not via
// the park guard. Distinguishes "correctly blocked" from "blocked for the wrong
// reason" (the two must not be conflated). ------------------------------------------

func TestBacklogPromotionAdvisory_DemotedParentedWithOpenDep_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	h.addStatus(t, projectID, "In Progress", domain.StatusCategoryInProgress)

	parent := h.addTask(t, projectID, backlog.ID)
	blocker := h.addTask(t, projectID, backlog.ID) // still open, not cleared

	task := h.addTask(t, projectID, backlog.ID)
	task.ParentTaskID = &parent.ID
	if err := h.taskRepo.Update(context.Background(), task); err != nil {
		t.Fatalf("set parent: %v", err)
	}
	h.addDependency(t, task.ID, blocker.ID)
	h.addMove(t, task, "In Progress", "Backlog", time.Now().Add(-7*time.Hour))

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected promote=false (open dependency), got true, reason=%q", got.Reason)
	}
}

// --- Label-based park (freeze/no-promote/etc.) is respected even with no move
// history at all — the other real-world park mechanism, and how an internal ticket was
// actually remediated (labels added to the card). -----------------------------------

func TestBacklogPromotionAdvisory_FreezeLabel_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

	task := h.addTask(t, projectID, backlog.ID)
	task.Labels = []string{"freeze"}
	if err := h.taskRepo.Update(context.Background(), task); err != nil {
		t.Fatalf("set labels: %v", err)
	}

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected promote=false (freeze label), got true, reason=%q", got.Reason)
	}
}

// --- Human-gate is respected, read directly off the task (server-authoritative). ---

func TestBacklogPromotionAdvisory_HumanGate_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

	task := h.addTask(t, projectID, backlog.ID)
	task.HumanGate = true
	if err := h.taskRepo.Update(context.Background(), task); err != nil {
		t.Fatalf("set human_gate: %v", err)
	}

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected promote=false (human_gate armed), got true, reason=%q", got.Reason)
	}
}

// --- Terminal-blocker-via-cancelled also clears the dependency (kept in lockstep
// with auto_transition.go's hasUnresolvedBlockers per the canonical dep-clear rule). -

func TestBacklogPromotionAdvisory_CancelledBlocker_ClearsDep(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	cancelled := h.addStatus(t, projectID, "Cancelled", domain.StatusCategoryCancelled)

	blocker := h.addTask(t, projectID, cancelled.ID)
	task := h.addTask(t, projectID, backlog.ID)
	h.addDependency(t, task.ID, blocker.ID)

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if !got.Promote {
		t.Fatalf("expected promote=true (cancelled blocker clears the dependency), got false, reason=%q", got.Reason)
	}
}

// --- Workspace scope (prerequisite): backlog promotion only ever covers ONE
// configured workspace (MESH_BACKLOG_PROMOTION_WORKSPACE_ID). Any other workspace
// (or an unconfigured empty scope) must be held, failing closed.

// Negative control: a project in a foreign workspace — otherwise a "born in backlog,
// no dependencies" card that the positive control above shows IS promotable when the
// workspace matches. Isolates the guard: everything else about the task is identical.
func TestBacklogPromotionAdvisory_ForeignWorkspace_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	foreignWS := uuid.New()
	if err := h.projectRepo.Create(context.Background(), &domain.Project{ID: projectID, WorkspaceID: foreignWS}); err != nil {
		t.Fatalf("seed foreign-workspace project: %v", err)
	}
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

	task := h.addTask(t, projectID, backlog.ID)

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected promote=false (project in foreign workspace %s), got true, reason=%q", foreignWS, got.Reason)
	}
	if got.Reason != "workspace outside backlog promotion scope" {
		t.Fatalf("unexpected reason: %q", got.Reason)
	}
}

// Fail-closed OSS default: when MESH_BACKLOG_PROMOTION_WORKSPACE_ID is unset,
// no workspace matches and promotion stays disabled.
func TestBacklogPromotionAdvisory_UnconfiguredWorkspace_FailsClosed(t *testing.T) {
	t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", "")
	h := newBacklogHarness()
	projectID := uuid.New()
	ws := uuid.New()
	if err := h.projectRepo.Create(context.Background(), &domain.Project{ID: projectID, WorkspaceID: ws}); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	task := h.addTask(t, projectID, backlog.ID)
	svc := NewBacklogPromotionAdvisoryService(h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo)

	decisions, err := svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected fail-closed hold when MESH_BACKLOG_PROMOTION_WORKSPACE_ID is unset, got promote")
	}
	if got.Reason != "workspace outside backlog promotion scope" {
		t.Fatalf("unexpected reason: %q", got.Reason)
	}
}

// Positive control: same shape, with the project explicitly seeded in the configured
// workspace.
func TestBacklogPromotionAdvisory_ConfiguredWorkspace_StillPromotable(t *testing.T) {
	t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", testBacklogScopeWorkspaceID.String())
	h := newBacklogHarness()
	h.svc = NewBacklogPromotionAdvisoryService(h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo)
	projectID := uuid.New()
	if err := h.projectRepo.Create(context.Background(), &domain.Project{ID: projectID, WorkspaceID: testBacklogScopeWorkspaceID}); err != nil {
		t.Fatalf("seed configured-workspace project: %v", err)
	}
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

	task := h.addTask(t, projectID, backlog.ID)

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if !got.Promote {
		t.Fatalf("expected promote=true (project explicitly in EVC workspace), got false, reason=%q", got.Reason)
	}
}

// Fail-closed control: the task's project cannot be resolved at all (deleted /
// unknown project id, no default-workspace fallback) — must hold, matching the
// fail-closed convention every other guard lookup in evaluate() follows.
func TestBacklogPromotionAdvisory_UnresolvableProject_FailsClosedNotPromotable(t *testing.T) {
	h := newBacklogHarness()
	h.projectRepo.WithDefaultWorkspace(uuid.Nil) // undo newBacklogHarness's fallback
	projectID := uuid.New()                      // never seeded in projectRepo
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

	task := h.addTask(t, projectID, backlog.ID)

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, task.ID)
	if got.Promote {
		t.Fatalf("expected promote=false (project lookup unresolvable, fail-closed), got true, reason=%q", got.Reason)
	}
}

// --- Umbrella with open children: sweep branch 1a-bis ---------------

func (h *backlogHarness) addChild(t *testing.T, parent *domain.Task, statusID uuid.UUID) *domain.Task {
	t.Helper()
	child := h.addTask(t, parent.ProjectID, statusID)
	child.ParentTaskID = &parent.ID
	return child
}

func TestBacklogPromotionAdvisory_UmbrellaWithOpenChild_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	done := h.addStatus(t, projectID, "Done", domain.StatusCategoryDone)
	todo := h.addStatus(t, projectID, "Todo", domain.StatusCategoryTodo)

	umbrella := h.addTask(t, projectID, backlog.ID)
	h.addChild(t, umbrella, done.ID)
	h.addChild(t, umbrella, todo.ID)

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	got := decisionFor(t, decisions, umbrella.ID)
	if got.Promote || got.Reason != "umbrella with open children" {
		t.Fatalf("expected promote=false reason=umbrella with open children, got promote=%v reason=%q", got.Promote, got.Reason)
	}
}

func TestBacklogPromotionAdvisory_UmbrellaWithAllChildrenClosed_Promotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	done := h.addStatus(t, projectID, "Done", domain.StatusCategoryDone)
	cancelled := h.addStatus(t, projectID, "Cancelled", domain.StatusCategoryCancelled)

	umbrella := h.addTask(t, projectID, backlog.ID)
	h.addChild(t, umbrella, done.ID)
	h.addChild(t, umbrella, cancelled.ID)

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	if got := decisionFor(t, decisions, umbrella.ID); !got.Promote {
		t.Fatalf("expected promote=true (every child closed), got false, reason=%q", got.Reason)
	}
}

// A child in ANOTHER project is judged by its own status, and a child whose status
// cannot be resolved counts as open (fail closed, like the sweep's missing signal).
func TestBacklogPromotionAdvisory_UmbrellaChildUnknownStatus_NotPromotable(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

	umbrella := h.addTask(t, projectID, backlog.ID)
	h.addChild(t, umbrella, uuid.New()) // status id never seeded

	decisions, err := h.svc.SweepAdvisory(context.Background())
	if err != nil {
		t.Fatalf("SweepAdvisory: %v", err)
	}
	if got := decisionFor(t, decisions, umbrella.ID); got.Promote {
		t.Fatalf("expected promote=false (child status unresolvable), got true, reason=%q", got.Reason)
	}
}

// An edge released by its own condition + evidence no longer holds a backlog
// card, even though its blocker is a monitor that is still in progress.
func TestBacklogPromotionAdvisory_EvidenceSatisfiedEdge_ClearsDep(t *testing.T) {
	h := newBacklogHarness()
	projectID := uuid.New()
	backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
	inProgress := h.addStatus(t, projectID, "In Progress", domain.StatusCategoryInProgress)

	monitor := h.addTask(t, projectID, inProgress.ID)
	released := h.addTask(t, projectID, backlog.ID)
	held := h.addTask(t, projectID, backlog.ID)
	h.addDependency(t, held.ID, monitor.ID)

	url, met := "https://mesh.example/e", time.Now()
	require.NoError(t, h.depRepo.Create(context.Background(), &domain.TaskDependency{
		ID: uuid.New(), TaskID: released.ID, DependsOnTaskID: monitor.ID, DependencyType: domain.DependencyTypeBlocks,
		Condition: domain.DependencyConditionAccessReady, EvidenceURL: &url, ConditionMetAt: &met, EvidenceStatus: domain.EvidenceTrusted, CreatedAt: time.Now(),
	}))

	decisions, err := h.svc.SweepAdvisory(context.Background())
	require.NoError(t, err)
	got := decisionFor(t, decisions, released.ID)
	assert.True(t, got.Promote, got.Reason)
	assert.Contains(t, got.Reason, "all dependencies cleared", "a card that had a blocks edge is not 'born in backlog'")
	assert.False(t, decisionFor(t, decisions, held.ID).Promote, "the plain edge on the same monitor still holds")
}

func TestBacklogPromotionAdvisory_EnvPassiveWaitLabelsAndInvalidScopeUUID(t *testing.T) {
	t.Run("custom passive-wait label holds via MESH_BACKLOG_PASSIVE_WAIT_LABELS", func(t *testing.T) {
		t.Setenv("MESH_BACKLOG_PASSIVE_WAIT_LABELS", "custom-park, , wait-x")
		t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", testBacklogScopeWorkspaceID.String())
		h := newBacklogHarness()
		h.svc = NewBacklogPromotionAdvisoryService(h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo)
		projectID := uuid.New()
		backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)

		parked := h.addTask(t, projectID, backlog.ID)
		parked.Labels = []string{"wait-x"}
		require.NoError(t, h.taskRepo.Update(context.Background(), parked))

		normal := h.addTask(t, projectID, backlog.ID)
		normal.Labels = []string{"other-label"}
		require.NoError(t, h.taskRepo.Update(context.Background(), normal))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		assert.False(t, decisionFor(t, decisions, parked.ID).Promote)
		assert.True(t, decisionFor(t, decisions, normal.ID).Promote)
	})

	t.Run("invalid MESH_BACKLOG_PROMOTION_WORKSPACE_ID fails closed", func(t *testing.T) {
		t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", "not-a-uuid")
		h := newBacklogHarness()
		h.svc = NewBacklogPromotionAdvisoryService(h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo)
		projectID := uuid.New()
		backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
		task := h.addTask(t, projectID, backlog.ID)

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		got := decisionFor(t, decisions, task.ID)
		assert.False(t, got.Promote)
		assert.Equal(t, "workspace outside backlog promotion scope", got.Reason)
	})
}
