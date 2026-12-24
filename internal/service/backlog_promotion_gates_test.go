package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
)

func TestBacklogPromotionAdvisory_ConfiguredBacklogPromotionPolicy(t *testing.T) {
	waitOperatorLabel := "park:wait-" + "pa" + "vel"

	newConfiguredHarness := func(cfg config.BacklogPromotionConfig) (*backlogHarness, uuid.UUID, uuid.UUID) {
		h := newBacklogHarness()
		h.svc = NewBacklogPromotionAdvisoryService(
			h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo,
			WithBacklogPromotionConfig(cfg),
		)
		projectID := uuid.New()
		backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
		h.addStatus(t, projectID, "Todo", domain.StatusCategoryTodo)
		return h, projectID, backlog.ID
	}

	t.Run("NoPromoteLabels holds even with expired due_date and case-insensitive match", func(t *testing.T) {
		past := time.Now().Add(-48 * time.Hour)
		h, projectID, backlogID := newConfiguredHarness(config.BacklogPromotionConfig{
			WorkspaceID:       testBacklogScopeWorkspaceID,
			PassiveWaitLabels: []string{"no-owner-triage", waitOperatorLabel},
			NoPromoteLabels:   []string{" " + waitOperatorLabel + " "},
		})

		heldMixedCase := h.addTask(t, projectID, backlogID)
		heldMixedCase.Labels = []string{"Park:Wait-" + "Pa" + "vel"}
		heldMixedCase.DueDate = &past
		require.NoError(t, h.taskRepo.Update(context.Background(), heldMixedCase))

		// Even when wake:date IS paired with an expired due_date, explicit wake:date overrides NoPromoteLabels.
		wokenExplicit := h.addTask(t, projectID, backlogID)
		wokenExplicit.Labels = []string{waitOperatorLabel, "wake:date"}
		wokenExplicit.DueDate = &past
		require.NoError(t, h.taskRepo.Update(context.Background(), wokenExplicit))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		dHeld := decisionFor(t, decisions, heldMixedCase.ID)
		assert.False(t, dHeld.Promote, "NoPromoteLabels must hold on expired due_date without wake:*")
		assert.Contains(t, dHeld.Reason, "passive-wait label")

		dWoken := decisionFor(t, decisions, wokenExplicit.ID)
		assert.True(t, dWoken.Promote, "explicit wake:date with expired due_date overrides NoPromoteLabels: %s", dWoken.Reason)
	})

	t.Run("NoPromoteLabels alone acts as passive wait and gates child tasks on parent", func(t *testing.T) {
		past := time.Now().Add(-48 * time.Hour)
		h, projectID, backlogID := newConfiguredHarness(config.BacklogPromotionConfig{
			WorkspaceID:     testBacklogScopeWorkspaceID,
			NoPromoteLabels: []string{waitOperatorLabel},
		})

		// Not listed in PassiveWaitLabels: still held by hasBacklogParkLabel & evaluateWake.
		parent := h.addTask(t, projectID, backlogID)
		parent.Labels = []string{waitOperatorLabel}
		parent.DueDate = &past
		require.NoError(t, h.taskRepo.Update(context.Background(), parent))

		child := h.addTask(t, projectID, backlogID)
		child.ParentTaskID = &parent.ID
		require.NoError(t, h.taskRepo.Update(context.Background(), child))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		assert.False(t, decisionFor(t, decisions, parent.ID).Promote)
		dChild := decisionFor(t, decisions, child.ID)
		assert.False(t, dChild.Promote)
		assert.Equal(t, "parent awaits human sign-off", dChild.Reason)
	})

	t.Run("PassiveWaitLabels matches case-insensitively and wakes on expired due_date unless in NoPromoteLabels", func(t *testing.T) {
		past := time.Now().Add(-24 * time.Hour)
		h, projectID, backlogID := newConfiguredHarness(config.BacklogPromotionConfig{
			WorkspaceID:       testBacklogScopeWorkspaceID,
			PassiveWaitLabels: []string{" Custom-Park "},
		})

		stillParked := h.addTask(t, projectID, backlogID)
		stillParked.Labels = []string{"CUSTOM-PARK"}
		require.NoError(t, h.taskRepo.Update(context.Background(), stillParked))

		dueExpired := h.addTask(t, projectID, backlogID)
		dueExpired.Labels = []string{"Custom-Park"}
		dueExpired.DueDate = &past
		require.NoError(t, h.taskRepo.Update(context.Background(), dueExpired))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		assert.False(t, decisionFor(t, decisions, stillParked.ID).Promote)
		assert.True(t, decisionFor(t, decisions, dueExpired.ID).Promote)
	})

	t.Run("HumanGateLabels and HumanGateAddressees respected via WithBacklogPromotionConfig", func(t *testing.T) {
		h, projectID, backlogID := newConfiguredHarness(config.BacklogPromotionConfig{
			WorkspaceID:         testBacklogScopeWorkspaceID,
			HumanGateLabels:     []string{"needs:lead"},
			HumanGateAddressees: []string{"@lead"},
		})

		byLabel := h.addTask(t, projectID, backlogID)
		byLabel.Labels = []string{"Needs-On-Lead"}
		require.NoError(t, h.taskRepo.Update(context.Background(), byLabel))

		byAsk := h.addTask(t, projectID, backlogID)
		byAsk.Description = "Blocking @lead: confirm rollout"
		require.NoError(t, h.taskRepo.Update(context.Background(), byAsk))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		assert.False(t, decisionFor(t, decisions, byLabel.ID).Promote)
		assert.False(t, decisionFor(t, decisions, byAsk.ID).Promote)
	})

	t.Run("empty OSS BacklogPromotionConfig promotes unconfigured custom wait label when due", func(t *testing.T) {
		past := time.Now().Add(-48 * time.Hour)
		// Stale env vars must not leak when WithBacklogPromotionConfig is explicitly supplied.
		t.Setenv("MESH_BACKLOG_NO_PROMOTE_LABELS", waitOperatorLabel)
		h := newBacklogHarness()
		h.svc = NewBacklogPromotionAdvisoryService(
			h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo,
			withBacklogPromotionWorkspaceID(testBacklogScopeWorkspaceID),
			WithBacklogPromotionConfig(config.BacklogPromotionConfig{}),
		)
		projectID := uuid.New()
		backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
		h.addStatus(t, projectID, "Todo", domain.StatusCategoryTodo)

		task := h.addTask(t, projectID, backlog.ID)
		task.Labels = []string{waitOperatorLabel}
		task.DueDate = &past
		require.NoError(t, h.taskRepo.Update(context.Background(), task))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		assert.True(t, decisionFor(t, decisions, task.ID).Promote)
	})

	t.Run("MESH_BACKLOG_NO_PROMOTE_LABELS env fallback is case-insensitive", func(t *testing.T) {
		past := time.Now().Add(-48 * time.Hour)
		t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", testBacklogScopeWorkspaceID.String())
		t.Setenv("MESH_BACKLOG_NO_PROMOTE_LABELS", " "+waitOperatorLabel+" ")
		h := newBacklogHarness()
		h.svc = NewBacklogPromotionAdvisoryService(h.taskRepo, h.statusRepo, h.depRepo, h.activityRepo, h.projectRepo)
		projectID := uuid.New()
		backlog := h.addStatus(t, projectID, "Backlog", domain.StatusCategoryBacklog)
		h.addStatus(t, projectID, "Todo", domain.StatusCategoryTodo)

		task := h.addTask(t, projectID, backlog.ID)
		task.Labels = []string{"PARK:WAIT-" + "PA" + "VEL"}
		task.DueDate = &past
		require.NoError(t, h.taskRepo.Update(context.Background(), task))

		decisions, err := h.svc.SweepAdvisory(context.Background())
		require.NoError(t, err)
		assert.False(t, decisionFor(t, decisions, task.ID).Promote)
	})
}
