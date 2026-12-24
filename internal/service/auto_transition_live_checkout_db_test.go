package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// A parent whose owner is still in a turn holds a live checkout. Closing its
// last subtask must not hand it on through all_subtasks_done: that move also
// released the checkout in the middle of the turn, so the turn's own wait_for /
// finish_task was refused (409 checkout_precondition_failed, seen live on
// #398e7545) and an unfinished parent went to acceptance as ready.
//
// A lease that has already expired protects nobody: the rule still moves the
// parent and drops the stale lock, as before.
func TestAutoTransitionAllSubtasksDone_LiveParentCheckout(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lease: none, live or expired.
		lease string
		// umbrella: the parent sits in review with kind:umbrella, the
		// review -> done path of the same rule.
		umbrella bool
		wantHold bool
	}{
		{name: "live_checkout_holds_in_progress", lease: "live", wantHold: true},
		{name: "live_checkout_holds_umbrella_in_review", lease: "live", umbrella: true, wantHold: true},
		{name: "no_checkout_moves_to_review", lease: "none"},
		{name: "expired_checkout_moves_to_review", lease: "expired"},
		{name: "umbrella_without_checkout_moves_to_done", lease: "none", umbrella: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Lease liveness is judged by the service clock against the lease
			// the database wrote: mock tests in this package freeze timeNow and
			// leave it frozen, which would make an expired lease look live.
			oldClock := timeNow
			timeNow = time.Now
			t.Cleanup(func() { timeNow = oldClock })
			f := newRecurringActorTypeFixture(t)
			ctx := actorctx.WithActor(context.Background(), uuid.Nil, domain.ActorTypeSystem)
			tasks := postgres.NewTaskRepo(f.db)
			statuses := postgres.NewTaskStatusRepo(f.db)
			deps := postgres.NewTaskDependencyRepo(f.db)
			rules := postgres.NewAutoTransitionRuleRepo(f.db)
			svc := NewTaskService(tasks, statuses, deps, postgres.NewActivityLogRepo(f.db), WithProjectRepo(postgres.NewProjectRepo(f.db)))
			auto := NewAutoTransitionService(tasks, statuses, deps, svc, rules, nil)
			svc.(TaskServiceAutoTransitionConfigurable).SetAutoTransitionService(auto)
			t.Cleanup(func() {
				_, _ = f.db.ExecContext(context.Background(), "DELETE FROM activity_log WHERE workspace_id=$1", f.workspaceID)
				_, _ = f.db.ExecContext(context.Background(), "DELETE FROM agents WHERE workspace_id=$1", f.workspaceID)
			})

			createStatus := func(category domain.StatusCategory) *domain.TaskStatus {
				st := &domain.TaskStatus{ID: uuid.New(), ProjectID: f.projectID, Name: string(category), Slug: string(category), Category: category, Color: "#ffffff", Position: 1}
				require.NoError(t, statuses.Create(ctx, st))
				return st
			}
			inProgress := createStatus(domain.StatusCategoryInProgress)
			review := createStatus(domain.StatusCategoryReview)
			done := createStatus(domain.StatusCategoryDone)
			require.NoError(t, rules.Create(ctx, &domain.AutoTransitionRule{ID: uuid.New(), ProjectID: f.projectID, Trigger: domain.TriggerAllSubtasksDone, TargetStatusID: review.ID, IsEnabled: true}))

			owner := uuid.New()
			_, err := f.db.Exec(`INSERT INTO agents(id,workspace_id,name,slug,api_key_hash,api_key_prefix) VALUES($1,$2,'parent owner',$3,'fixture-hash','test')`, owner, f.workspaceID, owner.String())
			require.NoError(t, err)

			parentStatus, wantMoved := inProgress, review
			var labels []string
			if tc.umbrella {
				parentStatus, wantMoved, labels = review, done, []string{"kind:umbrella"}
			}
			parent := &domain.Task{ID: uuid.New(), ProjectID: f.projectID, StatusID: parentStatus.ID, Title: "parent in a turn", Labels: labels, AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityHigh, CreatedByType: domain.ActorTypeSystem}
			require.NoError(t, svc.Create(ctx, parent))
			// The fixture has no agent directory: the owner is assigned in SQL.
			_, err = f.db.Exec(`UPDATE tasks SET assignee_id=$1, assignee_type='agent' WHERE id=$2`, owner, parent.ID)
			require.NoError(t, err)
			child := &domain.Task{ID: uuid.New(), ProjectID: f.projectID, StatusID: inProgress.ID, ParentTaskID: &parent.ID, Title: "last subtask", AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityHigh, CreatedByType: domain.ActorTypeSystem}
			require.NoError(t, svc.Create(ctx, child))

			// The lease is taken on the ordinary checkout path, as the runner does.
			var lease *domain.CheckoutLease
			if tc.lease != "none" {
				expires := time.Now().Add(30 * time.Minute)
				if tc.lease == "expired" {
					expires = time.Now().Add(-time.Minute)
				}
				session := uuid.New()
				lease, err = tasks.AcquireCheckout(ctx, parent.ID, owner, uuid.New(), expires, domain.CheckoutScope{SessionID: &session})
				require.NoError(t, err)
				require.NotNil(t, lease.Holder)
			}
			before, err := tasks.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			require.Equal(t, tc.lease == "live", hasLiveCheckout(before), "fixture lease liveness")

			// The ordinary path: the last subtask is moved to done through the service.
			require.NoError(t, svc.MoveTask(ctx, child.ID, MoveTaskInput{StatusID: &done.ID}))

			fresh, err := tasks.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			var moves, released int
			require.NoError(t, f.db.Get(&moves, `SELECT count(*) FROM activity_log WHERE entity_id=$1 AND action='task.moved' AND changes->>'reason'='all_subtasks_done'`, parent.ID))
			require.NoError(t, f.db.Get(&released, `SELECT count(*) FROM activity_log WHERE entity_id=$1 AND action='task.checkout_released_auto'`, parent.ID))

			if !tc.wantHold {
				require.Equal(t, wantMoved.ID, fresh.StatusID, "parent without a live checkout still follows the rule")
				require.Equal(t, 1, moves)
				if tc.lease == "expired" {
					require.Nil(t, fresh.CheckedOutBy, "the stale lock is dropped with the move")
					require.Equal(t, 1, released)
				}
				return
			}

			require.Equal(t, parentStatus.ID, fresh.StatusID, "parent under a live checkout keeps its status")
			require.Zero(t, moves, "no all_subtasks_done move under a live checkout")
			require.Zero(t, released, "the live checkout is not released by the rule")
			// The lease is exactly the one the turn holds.
			require.NotNil(t, fresh.CheckedOutBy)
			require.Equal(t, *lease.Holder, *fresh.CheckedOutBy)
			require.NotNil(t, fresh.CheckoutToken)
			require.Equal(t, *lease.Token, *fresh.CheckoutToken)
			require.Equal(t, lease.Generation, fresh.CheckoutGeneration)
			require.NotNil(t, fresh.CheckoutExpires)
			require.True(t, lease.ExpiresAt.Equal(*fresh.CheckoutExpires))
			require.NotNil(t, fresh.CheckoutSessionID)
			require.Equal(t, *lease.SessionID, *fresh.CheckoutSessionID)
			// The turn can still end on its own lease: the lock was not lost.
			releasedLease, err := tasks.CompareReleaseCheckout(ctx, parent.ID, domain.CheckoutExpectation{Token: lease.Token, Holder: lease.Holder, SessionID: lease.SessionID, Generation: lease.Generation})
			require.NoError(t, err)
			require.NotNil(t, releasedLease, "the holder's own release still matches its lease")
		})
	}
}
