package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestRuleAssignmentGuard_DB(t *testing.T) {
	for _, scenario := range []string{"late edge", "expired in queue", "CAS", "released", "legacy", "clear", "blocked",
		"late wait", "late gate", "late checkout", "legacy wait", "review wait", "review wait with ref", "review wait with until", "marker outside review"} {
		t.Run(scenario, func(t *testing.T) {
			x := newTypedCommandFixture(t)
			db := x.f.db
			ctx, cancel := context.WithTimeout(systemActor, 15*time.Second)
			defer cancel()
			if strings.HasPrefix(scenario, "review wait") {
				_, err := db.ExecContext(ctx, `UPDATE tasks SET status_id=(SELECT id FROM task_statuses
					WHERE project_id=$2 AND slug='review') WHERE id=$1`, x.task, x.f.projectID)
				require.NoError(t, err)
			}
			before, err := x.repo.GetByID(ctx, x.task)
			require.NoError(t, err)
			var deadline time.Time
			require.NoError(t, db.Get(&deadline, `SELECT clock_timestamp() + interval '1 minute'`))
			input := AssignTaskInput{
				Source: domain.AssignmentSourceRule, AssigneeID: &x.asked, AssigneeType: domain.AssigneeTypeAgent,
				ExpectedVersion: &before.Version, ExpectedUpdatedAt: &before.UpdatedAt, AssignmentDeadline: &deadline,
			}
			deps := postgres.NewTaskDependencyRepo(db)
			holds, err := deps.ListBlockingByTasks(ctx, []uuid.UUID{x.task})
			require.NoError(t, err)
			require.Empty(t, holds)
			addEdge := func(ctx context.Context, _ *domain.Task) error {
				blocker := &domain.Task{ID: uuid.New(), ProjectID: x.f.projectID, StatusID: x.f.statusID,
					Title: "prerequisite", AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityMedium, CreatedByType: domain.ActorTypeSystem}
				if createErr := x.svc.Create(ctx, blocker); createErr != nil {
					return createErr
				}
				if scenario == "released" {
					if _, shipErr := db.ExecContext(ctx, `UPDATE tasks SET is_shipped=true WHERE id=$1`, blocker.ID); shipErr != nil {
						return shipErr
					}
				}
				edge := &domain.TaskDependency{ID: uuid.New(), TaskID: x.task, DependsOnTaskID: blocker.ID,
					DependencyType: domain.DependencyTypeBlocks, Condition: domain.DependencyConditionShipped, CreatedAt: time.Now()}
				if scenario != "late edge" {
					return deps.Create(ctx, edge)
				}
				// The production snapshot trigger normally advances the version.
				// Isolate the graph guard by simulating an edge without that bump.
				tx, txErr := db.BeginTxx(ctx, nil)
				if txErr != nil {
					return txErr
				}
				defer func() { _ = tx.Rollback() }()
				if _, txErr = tx.ExecContext(ctx, `SELECT completion_graph_lock($1)`, x.f.workspaceID); txErr != nil {
					return txErr
				}
				if _, txErr = tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); txErr != nil {
					return txErr
				}
				if _, txErr = tx.ExecContext(ctx, `INSERT INTO task_dependencies (id,task_id,depends_on_task_id,dependency_type,condition,created_at)
					VALUES ($1,$2,$3,$4,$5,$6)`, edge.ID, edge.TaskID, edge.DependsOnTaskID, edge.DependencyType, edge.Condition, edge.CreatedAt); txErr != nil {
					return txErr
				}
				return tx.Commit()
			}
			var want error
			racing := &moveInterleavingRepo{TaskRepo: x.repo}
			switch scenario {
			case "late wait", "legacy wait", "review wait", "review wait with ref", "review wait with until", "marker outside review":
				ref := "wait:" + uuid.NewString()
				reason := "Ожидает назначения независимого ревьюера"
				state := &domain.RuntimeState{Kind: domain.RuntimeKindWaiting, Ref: &ref}
				if strings.HasPrefix(scenario, "review wait") || scenario == "marker outside review" {
					state.Reason = &reason
					if scenario != "review wait with ref" {
						state.Ref = nil
					}
					if scenario == "review wait with until" {
						state.Until = &deadline
					}
				}
				if scenario == "legacy wait" {
					input.AssignmentDeadline = nil
				} else if scenario != "review wait" {
					want = domain.ErrAssignmentBlocked
				}
				racing.beforeWrite = func(ctx context.Context, _ *domain.Task) error {
					stored, stateErr := x.svc.SetRuntimeState(ctx, x.task, state)
					require.NoError(t, stateErr)
					require.Equal(t, domain.RuntimeKindWaiting, stored.Kind)
					require.Equal(t, state.Ref, stored.Ref)
					fresh, readErr := x.repo.GetByID(ctx, x.task)
					require.NoError(t, readErr)
					require.Equal(t, before.Version, fresh.Version)
					require.Equal(t, before.UpdatedAt, fresh.UpdatedAt)
					return nil
				}
			case "late gate", "late checkout":
				want = &domain.TaskConflict{}
				racing.beforeWrite = func(ctx context.Context, _ *domain.Task) error {
					if scenario == "late gate" {
						return x.repo.SetHumanGate(ctx, x.task, true)
					}
					return x.repo.AtomicCheckout(ctx, x.task, x.owner, uuid.New(), deadline)
				}
			case "late edge":
				racing.beforeWrite = addEdge
				want = domain.ErrAssignmentBlocked
			case "expired in queue":
				tx, txErr := db.BeginTxx(ctx, nil)
				require.NoError(t, txErr)
				defer func() { _ = tx.Rollback() }()
				var pid int
				require.NoError(t, tx.Get(&pid, `SELECT pg_backend_pid()`))
				_, err = tx.Exec(`SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, x.task)
				require.NoError(t, err)
				require.NoError(t, tx.Get(&deadline, `SELECT clock_timestamp() + interval '2 seconds'`))
				result := make(chan error, 1)
				go func() { result <- x.assigner(racing, true).AssignTask(ctx, x.task, input) }()
				require.Eventually(t, func() bool {
					var queued bool
					return db.Get(&queued, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)) AND clock_timestamp() < $2)`, pid, deadline) == nil && queued
				}, 2*time.Second, 20*time.Millisecond)
				_, err = tx.Exec(`SELECT pg_sleep_until($1)`, deadline)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
				require.ErrorIs(t, <-result, domain.ErrAssignmentExpired)
				want = domain.ErrAssignmentExpired
			case "CAS":
				racing.beforeWrite = func(ctx context.Context, _ *domain.Task) error {
					_, editErr := db.ExecContext(ctx, `UPDATE tasks SET title='concurrent edit' WHERE id=$1`, x.task)
					return editErr
				}
				want = &domain.TaskConflict{}
			case "legacy", "released", "blocked":
				require.NoError(t, addEdge(ctx, before))
				before, err = x.repo.GetByID(ctx, x.task)
				require.NoError(t, err)
				input.ExpectedVersion, input.ExpectedUpdatedAt = &before.Version, &before.UpdatedAt
				if scenario == "legacy" {
					input.AssignmentDeadline = nil
				}
				if scenario == "blocked" {
					want = domain.ErrAssignmentBlocked
				}
			}
			if scenario != "expired in queue" {
				err = x.assigner(racing, true).AssignTask(ctx, x.task, input)
				if _, cas := want.(*domain.TaskConflict); cas {
					var conflict *domain.TaskConflict
					require.ErrorAs(t, err, &conflict)
				} else {
					require.ErrorIs(t, err, want)
				}
			}
			after, err := x.repo.GetByID(ctx, x.task)
			require.NoError(t, err)
			var effects struct {
				Activity int
				Events   int
				Members  int
			}
			require.NoError(t, db.Get(&effects, `SELECT
				(SELECT count(*) FROM activity_log WHERE entity_id=$1 AND action='task.assigned') AS activity,
				(SELECT count(*) FROM task_event_outbox WHERE task_id=$1) AS events,
				(SELECT count(*) FROM project_members WHERE project_id=$2 AND agent_id=$3) AS members`, x.task, x.f.projectID, x.asked))
			if want != nil {
				require.Nil(t, after.AssigneeID)
				require.Zero(t, effects)
				if _, cas := want.(*domain.TaskConflict); cas {
					require.Greater(t, after.Version, before.Version)
					if scenario != "CAS" {
						require.NotEqual(t, before.UpdatedAt, after.UpdatedAt)
					}
				}
				switch scenario {
				case "CAS":
					require.Equal(t, "concurrent edit", after.Title)
				case "late gate":
					require.True(t, after.HumanGate)
				case "late checkout":
					require.Equal(t, &x.owner, after.CheckedOutBy)
				default:
					require.Equal(t, before.Version, after.Version)
					require.Equal(t, before.UpdatedAt, after.UpdatedAt)
				}
				if want == domain.ErrAssignmentBlocked && after.RuntimeState != nil {
					require.Equal(t, domain.RuntimeKindWaiting, after.RuntimeState.Kind)
					require.Equal(t, before.AssignedBy, after.AssignedBy)
				}
				if scenario == "late edge" {
					holds, err = deps.ListBlockingByTasks(ctx, []uuid.UUID{x.task})
					require.NoError(t, err)
					require.Len(t, holds[x.task], 1)
				}
				return
			}
			require.Equal(t, &x.asked, after.AssigneeID)
			require.Equal(t, domain.AssignmentSourceRule, after.AssignedBy)
			require.Equal(t, before.Version+1, after.Version)
			require.Equal(t, 1, effects.Activity)
			require.Equal(t, 1, effects.Events)
			require.Equal(t, 1, effects.Members)
			if scenario == "clear" {
				input.ExpectedVersion, input.ExpectedUpdatedAt = &after.Version, &after.UpdatedAt
				require.NoError(t, x.assigner(racing, true).AssignTask(ctx, x.task, input))
				deadline = deadline.Add(-time.Hour)
				require.ErrorIs(t, x.assigner(racing, true).AssignTask(ctx, x.task, input), domain.ErrAssignmentExpired)
				retry, err := x.repo.GetByID(ctx, x.task)
				require.NoError(t, err)
				require.Equal(t, after.Version, retry.Version)
				require.Equal(t, after.UpdatedAt, retry.UpdatedAt)
				ref := "wait:" + uuid.NewString()
				_, err = x.svc.SetRuntimeState(ctx, x.task, &domain.RuntimeState{Kind: domain.RuntimeKindWaiting, Ref: &ref})
				require.NoError(t, err)
				require.ErrorIs(t, x.assigner(racing, true).AssignTask(ctx, x.task, input), domain.ErrAssignmentBlocked)
			}
		})
	}
}

func TestRuleAssignmentGuard_RejectsInvalidSource(t *testing.T) {
	env := newAssignedByEnv(t)
	task := env.createTask(t, "", nil)
	deadline := time.Now().UTC().Truncate(time.Microsecond)
	for _, source := range []domain.AssignmentSource{"", domain.AssignmentSourceHuman, domain.AssignmentSourceSystem} {
		err := env.svc.AssignTask(systemActor, task.ID, AssignTaskInput{Source: source, AssigneeID: &task.ID, AssignmentDeadline: &deadline})
		var bad *apierror.Error
		require.ErrorAs(t, err, &bad)
		require.Equal(t, 400, bad.Code)
	}
	err := env.svc.AssignTask(systemActor, task.ID, AssignTaskInput{Source: domain.AssignmentSourceRule, AssignmentDeadline: &deadline})
	var bad *apierror.Error
	require.ErrorAs(t, err, &bad)
	require.Equal(t, 400, bad.Code)
}
