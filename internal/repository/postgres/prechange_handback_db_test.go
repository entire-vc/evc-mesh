package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type prechangeDBFixture struct {
	*typedOutcomeFixture
	repo      *TurnCommandRepo
	workspace uuid.UUID
	evidence  domain.PrechangeHandbackEvidence
}

func newPrechangeDBFixture(t *testing.T, db *sqlx.DB) *prechangeDBFixture {
	t.Helper()
	const testPrechangeCommitURL = "https://git.example.com/ops/commit/"
	t.Setenv("MESH_PRECHANGE_COMMIT_BASE_URL", testPrechangeCommitURL)
	base := newTypedOutcomeFixtureWithDB(t, db)
	repo := NewTurnCommandRepo(base.db)
	project, workspace, err := repo.TaskScope(t.Context(), base.task)
	require.NoError(t, err)
	for _, agent := range []uuid.UUID{base.agent, base.agent2} {
		require.NoError(t, NewProjectMemberRepo(base.db).Create(t.Context(), &domain.ProjectMember{
			ID: uuid.New(), ProjectID: project, AgentID: &agent, Role: domain.RoleMember, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}))
	}
	f := &prechangeDBFixture{typedOutcomeFixture: base, repo: repo, workspace: workspace,
		evidence: domain.PrechangeHandbackEvidence{HeadSHA: strings.Repeat("a", 40), VCSLinkID: uuid.New(), VerdictCommentID: uuid.New()}}
	f.exec(t, `UPDATE tasks SET assignee_id=$2, assignee_type='agent', reviewer_id=$2, reviewer_type='agent',
		pre_review_assignee_id=$3, pre_review_assignee_type='agent' WHERE id=$1`, f.task, f.agent, f.agent2)
	f.exec(t, `INSERT INTO comments (id,task_id,author_id,author_type,body,created_at,updated_at)
		VALUES (gen_random_uuid(),$1,$2,'agent','Verify: HOLD',now()-interval '4 hours',now()-interval '4 hours')`, f.task, f.agent2)
	f.exec(t, `INSERT INTO comments (id,task_id,author_id,author_type,body,created_at,updated_at)
		VALUES ($1,$2,$3,'agent',$4,now()-interval '3 hours',now()-interval '3 hours')`,
		f.evidence.VerdictCommentID, f.task, f.agent, "Verify: SHIP @"+f.evidence.HeadSHA)
	f.exec(t, `INSERT INTO activity_log (id,workspace_id,entity_type,entity_id,action,actor_id,actor_type,changes,created_at) VALUES
		(gen_random_uuid(),$1,'task',$2,'task.assigned',$3,'agent',
		 jsonb_build_object('source','typed-outcome','outcome','handoff','assignee_id',$4::uuid),now()-interval '2 hours'),
		(gen_random_uuid(),$1,'task',$2,'task.assigned',$4,'agent',
		 jsonb_build_object('source','typed-outcome','outcome','handoff','assignee_id',$3::uuid),now()-interval '1 hour')`,
		workspace, f.task, f.agent, f.agent2)
	f.exec(t, `INSERT INTO vcs_links (id,task_id,provider,link_type,external_id,url,metadata)
		VALUES ($1,$2,'gitlab','commit',$3::text,$4,jsonb_build_object('ship_sha',$3::text,'ship_set',
		jsonb_build_object('by_id',$5::uuid,'by_type','agent','at','2026-11-15T12:00:00Z')))`,
		f.evidence.VCSLinkID, f.task, f.evidence.HeadSHA, testPrechangeCommitURL+f.evidence.HeadSHA, f.agent)
	return f
}

func (f *prechangeDBFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), sql, args...)
	require.NoError(t, err)
}

func (f *prechangeDBFixture) candidate(t *testing.T) domain.PrechangeHandbackRequest {
	t.Helper()
	c, receipt, err := f.repo.InspectPrechangeHandback(t.Context(), f.task, f.workspace, f.agent, nil)
	require.NoError(t, err)
	require.Nil(t, receipt)
	require.Equal(t, f.agent2, c.OwnerID)
	require.Equal(t, f.evidence, c.PrechangeHandbackEvidence)
	return c.PrechangeHandbackRequest
}

type prechangeDBState struct {
	Version    int64     `db:"version"`
	Status     uuid.UUID `db:"status_id"`
	Assignee   uuid.UUID `db:"assignee_id"`
	Outcomes   int       `db:"outcomes"`
	Comments   int       `db:"comments"`
	Activities int       `db:"activities"`
	Receipts   int       `db:"receipts"`
}

func (f *prechangeDBFixture) state(t *testing.T) prechangeDBState {
	t.Helper()
	var s prechangeDBState
	require.NoError(t, f.db.GetContext(t.Context(), &s, `SELECT version,status_id,assignee_id,
		(SELECT count(*) FROM turn_outcomes WHERE task_id=t.id) AS outcomes,
		(SELECT count(*) FROM comments WHERE task_id=t.id) AS comments,
		(SELECT count(*) FROM activity_log WHERE entity_type='task' AND entity_id=t.id) AS activities,
		(SELECT count(*) FROM prechange_handback_receipts WHERE task_id=t.id) AS receipts FROM tasks t WHERE id=$1`, f.task))
	return s
}

func TestPrechangeHandback_WaitsForCommittedEvidence_DB(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		byOwner bool
	}{
		{name: "reviewer HOLD", body: "Verify: HOLD"},
		{name: "reviewer DO-NOT-SHIP", body: "Verify: DO-NOT-SHIP"},
		{name: "owner HOLD", body: "Release blocked.\n\n**Verify: HOLD**", byOwner: true},
		{name: "owner DO-NOT-SHIP", body: "Verify: DO-NOT-SHIP", byOwner: true},
		{name: "VCS signature"},
		{name: "VCS HEAD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrechangeDBFixture(t, deliveryOutcomeTestDB(t))
			request := f.candidate(t)
			before := f.state(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			writer, err := f.db.BeginTxx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = writer.Rollback() }()
			var pid int
			require.NoError(t, writer.GetContext(ctx, &pid, `SELECT pg_backend_pid()`))
			switch tc.name {
			case "VCS signature":
				_, err = writer.ExecContext(ctx, `UPDATE vcs_links SET metadata=jsonb_set(metadata,'{ship_set,by_id}',to_jsonb($2::uuid)) WHERE id=$1`, f.evidence.VCSLinkID, f.agent2)
			case "VCS HEAD":
				_, err = writer.ExecContext(ctx, `UPDATE vcs_links SET metadata=jsonb_set(metadata,'{head_sha}',to_jsonb($2::text)) WHERE id=$1`, f.evidence.VCSLinkID, strings.Repeat("b", 40))
			default:
				author := f.agent
				if tc.byOwner {
					author = f.agent2
				}
				_, err = writer.ExecContext(ctx, `INSERT INTO comments (id,task_id,author_id,author_type,body)
					VALUES (gen_random_uuid(),$1,$2,'agent',$3)`, f.task, author, tc.body)
				before.Comments++
			}
			require.NoError(t, err)
			before.Version++
			result := make(chan error, 1)
			go func() {
				_, _, postErr := f.repo.CommitPrechangeHandback(ctx, f.task, f.workspace, f.agent, request)
				result <- postErr
			}()
			require.Eventually(t, func() bool {
				var blocked bool
				probeErr := f.db.GetContext(ctx, &blocked, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE $1=ANY(pg_blocking_pids(pid)) AND query LIKE '%FOR NO KEY UPDATE%')`, pid)
				return probeErr == nil && blocked
			}, 5*time.Second, 15*time.Millisecond, "POST must be waiting on the evidence writer's task lock")
			require.NoError(t, writer.Commit())
			var rejection *apierror.Error
			require.ErrorAs(t, <-result, &rejection)
			require.Equal(t, 409, rejection.Code)
			if tc.body != "" {
				require.Equal(t, "no active exact SHIP verdict from the reviewer", rejection.Message)
			}
			require.Equal(t, before, f.state(t))
			_, _, err = f.repo.InspectPrechangeHandback(ctx, f.task, f.workspace, f.agent, nil)
			require.ErrorAs(t, err, &rejection)
			require.Equal(t, 409, rejection.Code)
		})
	}
}

func TestPrechangeHandback_RollsBackAfterReceiptWriteFailure_DB(t *testing.T) {
	f := newPrechangeDBFixture(t, namedResultTestDB(t))
	request := f.candidate(t)
	before := f.state(t)
	f.exec(t, `ALTER TABLE prechange_handback_receipts ADD CONSTRAINT deny_test_receipt CHECK (false)`)
	r, created, err := f.repo.CommitPrechangeHandback(t.Context(), f.task, f.workspace, f.agent, request)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", string(pgErr.Code))
	require.Equal(t, "deny_test_receipt", pgErr.Constraint)
	require.Nil(t, r)
	require.False(t, created)
	require.Equal(t, before, f.state(t))
	require.Equal(t, request, f.candidate(t))

	f.exec(t, `ALTER TABLE prechange_handback_receipts DROP CONSTRAINT deny_test_receipt`)
	r, created, err = f.repo.CommitPrechangeHandback(t.Context(), f.task, f.workspace, f.agent, request)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, f.agent2, r.OwnerID)
	before.Version += 2
	before.Assignee = f.agent2
	before.Outcomes++
	before.Comments++
	before.Activities++
	before.Receipts++
	require.Equal(t, before, f.state(t))
	require.Equal(t, before.Version, r.TaskVersion)
	_, readback, err := f.repo.InspectPrechangeHandback(t.Context(), f.task, f.workspace, f.agent, &f.evidence)
	require.NoError(t, err)
	require.Equal(t, r, readback)
}
