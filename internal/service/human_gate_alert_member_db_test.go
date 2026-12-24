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

// Replay receiver comments under the ask owner's key through the real comment
// service and PostgreSQL. Recovery of an alert is not withdrawal of that ask.
func TestHumanGateAlertMember_Postgres(t *testing.T) {
	const marker = "<!-- alert-member:b2584cbf20b1:resolved -->"
	for _, tc := range []struct {
		name, body                   string
		otherAuthor, human, released bool
	}{
		{name: "root_recovery_exact", body: marker + "\nCorrelated symptom recovered; root remains with its owner."},
		{name: "group_recovery_marker_only", body: marker},
		{name: "firing_marker", body: "<!-- alert-member:b2584cbf20b1:firing -->"},
		{name: "ordinary_resolved_context", body: "The dependency resolved yesterday.\n\nThe source reference is still pending; keeping the question open."},
		{name: "ordinary_resolved_still_blocked", body: "The symptom resolved; still blocked on the owner's source reference."},
		{name: "owner_explicit_withdrawal", body: "resolved", released: true},
		{name: "other_author_cannot_withdraw", body: "resolved", otherAuthor: true},
		{name: "human_answer", body: "Use the supplied source reference.", human: true, released: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, tasks, taskSvc, taskID, owner := newCheckoutM1Fixture(t)
			ctx := actorctx.WithActor(context.Background(), owner, domain.ActorTypeAgent)
			_, err := f.db.Exec(`UPDATE agents SET name='Operator',slug='operator' WHERE id=$1`, owner)
			require.NoError(t, err)
			comments := postgres.NewCommentRepo(f.db)
			svc := NewCommentService(comments, tasks, postgres.NewActivityLogRepo(f.db),
				WithCommentTaskService(taskSvc), WithCommentProjectRepo(postgres.NewProjectRepo(f.db)))
			ask := &domain.Comment{ID: uuid.New(), TaskID: taskID, AuthorID: owner, AuthorType: domain.ActorTypeAgent,
				Body:      "❓ Blocking @fixture-human\nPlease supply the snapshot source reference.",
				CreatedAt: time.Now().Add(-time.Minute), UpdatedAt: time.Now().Add(-time.Minute)}
			// Seed the existing ask without sending a question to a real person.
			require.NoError(t, comments.Create(ctx, ask))
			require.NoError(t, taskSvc.SetHumanGate(ctx, taskID, true))
			before, err := tasks.GetByID(ctx, taskID)
			require.NoError(t, err)
			require.True(t, before.HumanGate)
			ownership, err := svc.GetHumanGateOwner(ctx, taskID)
			require.NoError(t, err)
			require.Equal(t, &owner, ownership.OwnerAgentID)
			require.Equal(t, &ask.ID, ownership.MarkerCommentID)

			author, authorType := owner, domain.ActorTypeAgent
			if tc.otherAuthor || tc.human {
				author = uuid.New()
			}
			if tc.human {
				authorType = domain.ActorTypeUser
			}
			ctx = actorctx.WithActor(context.Background(), author, authorType)
			comment := &domain.Comment{TaskID: taskID, AuthorID: author, AuthorType: authorType, Body: tc.body}
			require.NoError(t, svc.Create(ctx, comment))
			stored, err := comments.GetByID(ctx, comment.ID)
			require.NoError(t, err)
			require.Equal(t, tc.body, stored.Body)
			require.Equal(t, author, stored.AuthorID)
			after, err := tasks.GetByID(ctx, taskID)
			require.NoError(t, err)
			require.Equal(t, !tc.released, after.HumanGate)
			var withdrawals int
			require.NoError(t, f.db.Get(&withdrawals, `SELECT count(*) FROM comments WHERE task_id=$1 AND system_code='gate_released_withdrawn'`, taskID))
			if tc.released && !tc.human {
				require.Equal(t, 1, withdrawals)
			} else {
				require.Zero(t, withdrawals)
			}
			if !tc.released {
				freshOwnership, err := svc.GetHumanGateOwner(ctx, taskID)
				require.NoError(t, err)
				require.Equal(t, ownership, freshOwnership, "ask and ownership must survive the comment")
				freshAsk, err := comments.GetByID(ctx, ask.ID)
				require.NoError(t, err)
				require.Equal(t, ask.Body, freshAsk.Body)
				require.Equal(t, owner, freshAsk.AuthorID)
			}
		})
	}
}
