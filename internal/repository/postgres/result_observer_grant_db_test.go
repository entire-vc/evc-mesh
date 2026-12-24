package postgres

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

type observerFixture struct {
	*typedOutcomeFixture
	grants *ResultObserverGrantRepo
	g      domain.ResultObserverGrant
}

func observerProject(t *testing.T, db *sqlx.DB, ws uuid.UUID) (projectID, statusID uuid.UUID) {
	t.Helper()
	p := &domain.Project{ID: uuid.New(), WorkspaceID: ws, Name: "receiver", Slug: "observer-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, NewProjectRepo(db).Create(t.Context(), p))
	s := &domain.TaskStatus{ID: uuid.New(), ProjectID: p.ID, Name: "Open", Slug: "open", Color: "#000000", Category: domain.StatusCategoryInProgress, IsDefault: true}
	require.NoError(t, NewTaskStatusRepo(db).Create(t.Context(), s))
	return p.ID, s.ID
}

func newObserverFixture(t *testing.T, db *sqlx.DB) *observerFixture {
	t.Helper()
	f := &observerFixture{typedOutcomeFixture: newTypedOutcomeFixtureWithDB(t, db), grants: NewResultObserverGrantRepo(db)}
	require.NoError(t, db.Get(&f.g.WorkspaceID, `SELECT workspace_id FROM agents WHERE id=$1`, f.agent))
	receiver, status := observerProject(t, db, f.g.WorkspaceID)
	_, err := db.Exec(`UPDATE tasks SET project_id=$2,status_id=$3,assignee_id=$4,assignee_type='agent' WHERE id=$1`, f.task, receiver, status, f.agent)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE tasks SET assignee_id=$2,assignee_type='agent' WHERE id=$1`, f.other, f.agent2)
	require.NoError(t, err)
	var source uuid.UUID
	require.NoError(t, db.Get(&source, `SELECT project_id FROM tasks WHERE id=$1`, f.other))
	for _, pair := range [][2]uuid.UUID{{source, f.agent2}, {receiver, f.agent}} {
		m := &domain.ProjectMember{ID: uuid.New(), ProjectID: pair[0], AgentID: &pair[1], Role: domain.RoleMember, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		require.NoError(t, NewProjectMemberRepo(db).Create(t.Context(), m))
	}
	f.g.NamedResultBinding = domain.NamedResultBinding{TargetTaskID: f.other, ResultPublisherID: f.agent2, ResultName: "exact decision", ResultHeadSHA: strings.Repeat("a", 40), ResultPreviewRef: "https://preview.example/observer"}
	f.g.ReceiverTaskID, f.g.ConsumerAgentID = f.task, f.agent
	for _, agent := range []uuid.UUID{f.agent, f.agent2} {
		require.NoError(t, NewAgentWorkspaceGrantRepo(db).Create(t.Context(), &domain.AgentWorkspaceGrant{
			ID: uuid.New(), AgentID: agent, WorkspaceID: f.g.WorkspaceID, Role: domain.RoleMember,
			APIKeyPrefix: uuid.NewString()[:8], APIKeyHash: "observer-fixture", APIKeySHA256: uuid.NewString(), CreatedAt: time.Now(),
		}))
	}
	return f
}

func (f *observerFixture) create(t *testing.T) *domain.ResultObserverGrant {
	t.Helper()
	g, err := f.grants.Create(t.Context(), f.agent2, f.g.WorkspaceID, f.g)
	require.NoError(t, err)
	return g
}

func (f *observerFixture) wait() *domain.TaskWait {
	b := f.g.NamedResultBinding
	return &domain.TaskWait{TaskID: f.task, AgentID: f.agent, Kind: domain.TaskWaitResult, TargetTaskID: &b.TargetTaskID,
		ResultName: &b.ResultName, ResultHeadSHA: &b.ResultHeadSHA, ResultPreviewRef: &b.ResultPreviewRef, ResultPublisherID: &b.ResultPublisherID}
}

func (f *observerFixture) register(t *testing.T, w *domain.TaskWait) error {
	t.Helper()
	_, err := f.db.Exec(`UPDATE tasks SET checked_out_by=$2,checkout_expires=now()+interval '1 hour',checkout_token=gen_random_uuid(),checkout_acquired_at=now() WHERE id=$1`, f.task, f.agent)
	require.NoError(t, err)
	_, err = NewTurnCommandRepo(f.db).CommitTurn(t.Context(), &domain.TurnCommand{TaskID: f.task, AgentID: f.agent, Kind: domain.TurnOutcomeWait,
		Wait: w, DenySameWorkspaceTarget: true, CommentBody: "Exact named-result observer"})
	return err
}

func (f *observerFixture) count(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.Get(&n, `SELECT (SELECT count(*) FROM task_waits WHERE task_id=$1)+(SELECT count(*) FROM turn_outcomes WHERE task_id=$1)+(SELECT count(*) FROM comments WHERE task_id=$1)`, f.task))
	return n
}

func (f *observerFixture) publish(t *testing.T) {
	t.Helper()
	meta, err := json.Marshal(map[string]any{"mesh_named_result": map[string]any{"version": 1, "outcome": "approved", "head_sha": f.g.ResultHeadSHA, "preview_ref": f.g.ResultPreviewRef, "source_url": "https://decision.example/exact"}})
	require.NoError(t, err)
	a := &domain.Artifact{ID: uuid.New(), TaskID: f.other, Name: f.g.ResultName, ArtifactType: domain.ArtifactTypeData, MimeType: "text/plain", StorageKey: "test/" + uuid.NewString(), SizeBytes: 1, Metadata: meta, UploadedBy: f.agent2, UploadedByType: domain.UploaderTypeAgent, CreatedAt: time.Now().UTC()}
	require.NoError(t, NewArtifactRepo(f.db).Create(t.Context(), a))
}

func (f *observerFixture) consumerContext(t *testing.T) context.Context {
	t.Helper()
	return actorctx.WithActor(t.Context(), f.agent, domain.ActorTypeAgent)
}

func (f *observerFixture) claim(w *domain.TaskWait, revision string) domain.NamedResultClaim {
	return domain.NamedResultClaim{Version: 1, IntentID: uuid.New(), ReceiverSessionID: w.SessionID, Binding: f.g.NamedResultBinding, ExpectedRevision: revision}
}

func TestResultObserverGrant_Lifecycle_DB(t *testing.T) {
	f := newObserverFixture(t, namedResultTestDB(t))
	before := f.count(t)
	require.Error(t, f.register(t, f.wait()), "red: source-read denial must not create a wait without an exact grant")
	require.Equal(t, before, f.count(t))
	g := f.create(t)
	again := f.create(t)
	require.Equal(t, g.ID, again.ID)
	got, err := NewResultObserverGrantRepo(f.db).Get(t.Context(), f.agent, f.g.WorkspaceID, f.task, g.ID, false)
	require.NoError(t, err)
	require.Equal(t, g.NamedResultBinding, got.NamedResultBinding)
	receipt, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(receipt), "project_id")
	require.NotContains(t, string(receipt), "description")
	w := f.wait()
	require.NoError(t, f.register(t, w))
	require.Equal(t, &g.ID, w.ResultObserverGrantID)
	stored, _, err := NewTaskWaitRepo(f.db).GetForTask(t.Context(), f.task, w.ID)
	require.NoError(t, err)
	require.Equal(t, w.ResultObserverGrantID, stored.ResultObserverGrantID)
	wire, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NotContains(t, string(wire), "result_observer_grant_id", "existing consumer rejects unknown result_* binding fields")
	snapshot, err := f.waits.ResultSnapshot(f.consumerContext(t), stored)
	require.NoError(t, err)
	require.Equal(t, "pending", snapshot.Outcome)
	f.publish(t)
	snapshot, err = f.waits.ResultSnapshot(f.consumerContext(t), stored)
	require.NoError(t, err)
	require.Equal(t, "approved", snapshot.Outcome)
	require.Len(t, snapshot.Artifacts, 1)
	claim := f.claim(w, snapshot.Revision)
	sealed, changed, err := f.waits.ClaimResult(t.Context(), f.task, w.ID, f.agent, f.g.WorkspaceID, false, claim, domain.WaitResolutionMet, "exact delivery")
	require.NoError(t, err)
	require.True(t, changed)
	require.NotNil(t, sealed.ResultManifest)
	g, err = f.grants.Get(t.Context(), f.agent2, f.g.WorkspaceID, f.other, g.ID, true)
	require.NoError(t, err)
	require.NotNil(t, g.RevokedAt)
	second, err := f.grants.Get(t.Context(), f.agent2, f.g.WorkspaceID, f.other, g.ID, true)
	require.NoError(t, err)
	require.Equal(t, g.RevokedAt, second.RevokedAt)
	retry, changed, err := NewTaskWaitRepo(f.db).ClaimResult(t.Context(), f.task, w.ID, f.agent, f.g.WorkspaceID, false, claim, domain.WaitResolutionMet, "exact delivery")
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(*sealed.ResultManifest), string(*retry.ResultManifest))
	claim.IntentID = uuid.New()
	_, _, err = f.waits.ClaimResult(t.Context(), f.task, w.ID, f.agent, f.g.WorkspaceID, false, claim, domain.WaitResolutionMet, "new delivery")
	require.Error(t, err)
	_, err = f.grants.Create(t.Context(), f.agent2, f.g.WorkspaceID, f.g)
	require.Error(t, err, "a repeated create cannot resurrect a revoked binding")
	before = f.count(t)
	require.Error(t, f.register(t, f.wait()))
	require.Equal(t, before, f.count(t))
	t.Log("red no grant: no writes; green exact grant/wait/publish/snapshot/seal; durable receipt and retry; revoke is permanent; fresh delivery refused")
}

func TestResultObserverGrant_ExactBindings_DB(t *testing.T) {
	db := namedResultTestDB(t)
	for _, field := range []string{"source", "receiver", "consumer", "name", "head", "preview", "publisher"} {
		t.Run(field, func(t *testing.T) {
			f := newObserverFixture(t, db)
			f.create(t)
			w := f.wait()
			// Use existing, live tasks with valid native assignees and project
			// membership. A missing task or a self-wait would not exercise the
			// grant's exact task binding.
			alternate := func(original, agent uuid.UUID) uuid.UUID {
				var task domain.Task
				require.NoError(t, db.Get(&task, `SELECT project_id,status_id FROM tasks WHERE id=$1`, original))
				task.ID, task.Title = uuid.New(), "another valid observer task"
				task.AssigneeType, task.AssigneeID = domain.AssigneeTypeAgent, &agent
				task.Priority, task.CreatedByType = domain.PriorityMedium, domain.ActorTypeAgent
				task.CreatedBy = agent
				require.NoError(t, NewTaskRepo(db).Create(t.Context(), &task, nil))
				return task.ID
			}
			switch field {
			case "source":
				id := alternate(f.other, f.agent2)
				w.TargetTaskID = &id
			case "receiver":
				f.task = alternate(f.task, f.agent)
				w.TaskID = f.task
			case "consumer":
				f.agent = f.agent2
				w.AgentID = f.agent2
			case "name":
				name := "another result"
				w.ResultName = &name
			case "head":
				head := strings.Repeat("b", 40)
				w.ResultHeadSHA = &head
			case "preview":
				preview := "https://preview.example/other"
				w.ResultPreviewRef = &preview
			case "publisher":
				w.ResultPublisherID = &f.agent
			}
			before := f.count(t)
			require.Error(t, f.register(t, w))
			require.Equal(t, before, f.count(t))
		})
	}
}

func TestResultObserverGrant_RevokeUnsealed_DB(t *testing.T) {
	f := newObserverFixture(t, namedResultTestDB(t))
	g := f.create(t)
	w := f.wait()
	require.NoError(t, f.register(t, w))
	f.publish(t)
	snapshot, err := f.waits.ResultSnapshot(f.consumerContext(t), w)
	require.NoError(t, err)
	_, err = f.grants.Get(t.Context(), f.agent2, f.g.WorkspaceID, f.other, g.ID, true)
	require.NoError(t, err)
	claim := f.claim(w, snapshot.Revision)
	_, changed, err := f.waits.ClaimResult(t.Context(), f.task, w.ID, f.agent, f.g.WorkspaceID, false, claim, domain.WaitResolutionMet, "late delivery")
	require.Error(t, err)
	require.False(t, changed)
	stored, _, err := f.waits.GetForTask(t.Context(), f.task, w.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ResultManifest)
	require.Equal(t, domain.WaitResolutionCancelled, *stored.Resolution)
	snapshot, err = f.waits.ResultSnapshot(f.consumerContext(t), w)
	require.NoError(t, err)
	require.Nil(t, snapshot)
	// An ended wait is never rescanned after operational rollback.
	var runtime *json.RawMessage
	require.NoError(t, f.db.Get(&runtime, `SELECT runtime_state FROM tasks WHERE id=$1`, f.task))
	require.Nil(t, runtime)
}

func (f *observerFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

func TestResultObserverGrant_AuthorityDrift_DB(t *testing.T) {
	db := namedResultTestDB(t)
	for _, who := range []string{"source", "receiver"} {
		for _, change := range []string{"assignment", "task-project", "project-workspace", "task-delete", "project-delete", "workspace-delete", "agent-delete", "agent-expiry", "project-membership", "workspace-revoke", "workspace-viewer", "reader", "oauth"} {
			t.Run(who+"/"+change, func(t *testing.T) {
				f := newObserverFixture(t, db)
				g := f.create(t)
				w := f.wait()
				require.NoError(t, f.register(t, w))
				f.publish(t)
				snapshot, err := f.waits.ResultSnapshot(f.consumerContext(t), w)
				require.NoError(t, err)
				require.Equal(t, "approved", snapshot.Outcome, "positive control before authority drift")
				claim := f.claim(w, snapshot.Revision)
				task, agent := f.other, f.agent2
				if who == "receiver" {
					task, agent = f.task, f.agent
				}
				var project uuid.UUID
				require.NoError(t, db.Get(&project, `SELECT project_id FROM tasks WHERE id=$1`, task))
				switch change {
				case "assignment":
					f.exec(t, `UPDATE tasks SET assignee_id=NULL,assignee_type='unassigned' WHERE id=$1`, task)
				case "task-project":
					p, s := observerProject(t, db, f.g.WorkspaceID)
					f.exec(t, `UPDATE tasks SET project_id=$2,status_id=$3 WHERE id=$1`, task, p, s)
				case "project-workspace":
					other := newTypedOutcomeFixtureWithDB(t, db)
					// The schema requires memberships to be removed before moving a project.
					f.exec(t, `DELETE FROM project_members WHERE project_id=$1`, project)
					f.exec(t, `UPDATE projects SET workspace_id=(SELECT workspace_id FROM agents WHERE id=$2) WHERE id=$1`, project, other.agent)
				case "task-delete":
					f.exec(t, `UPDATE tasks SET deleted_at=now() WHERE id=$1`, task)
				case "project-delete":
					f.exec(t, `UPDATE projects SET deleted_at=now() WHERE id=$1`, project)
				case "workspace-delete":
					f.exec(t, `UPDATE workspaces SET deleted_at=now() WHERE id=$1`, f.g.WorkspaceID)
				case "agent-delete":
					f.exec(t, `UPDATE agents SET deleted_at=now() WHERE id=$1`, agent)
				case "agent-expiry":
					f.exec(t, `UPDATE agents SET expires_at=now()-interval '1 minute' WHERE id=$1`, agent)
				case "project-membership":
					f.exec(t, `DELETE FROM project_members WHERE agent_id=$1 AND project_id=$2`, agent, project)
				case "workspace-revoke":
					f.exec(t, `UPDATE agent_workspace_grants SET revoked_at=now() WHERE agent_id=$1 AND workspace_id=$2`, agent, f.g.WorkspaceID)
				case "workspace-viewer":
					f.exec(t, `UPDATE agent_workspace_grants SET role='viewer' WHERE agent_id=$1 AND workspace_id=$2`, agent, f.g.WorkspaceID)
				case "reader":
					f.exec(t, `UPDATE agents SET reader_project_id=$2 WHERE id=$1`, agent, project)
				case "oauth":
					u, client := uuid.New(), uuid.NewString()
					f.exec(t, `INSERT INTO users(id,email,username,password_hash,display_name) VALUES($1,$2,$3,'x','observer OAuth fixture')`, u, client+"@example.test", "obs"+strings.ReplaceAll(client[:20], "-", ""))
					f.exec(t, `INSERT INTO oauth_clients(client_id,registration_type,redirect_uris) VALUES($1,'dcr',ARRAY['https://client.example/callback'])`, client)
					f.exec(t, `INSERT INTO oauth_grants(user_id,client_id,workspace_id,agent_id) VALUES($1,$2,$3,$4)`, u, client, f.g.WorkspaceID, agent)
				}
				before := f.count(t)
				_, err = f.grants.Create(t.Context(), f.agent2, f.g.WorkspaceID, f.g)
				require.Error(t, err, "create must not reissue an invalid authority")
				_, err = f.grants.Get(t.Context(), f.agent, f.g.WorkspaceID, f.task, g.ID, false)
				require.Error(t, err, "receiver receipt must not leak after authority drift")
				require.Error(t, f.register(t, f.wait()))
				got, snapshotErr := f.waits.ResultSnapshot(f.consumerContext(t), w)
				require.True(t, snapshotErr != nil || got == nil, "snapshot must fail closed")
				_, changed, err := f.waits.ClaimResult(t.Context(), f.task, w.ID, f.agent, f.g.WorkspaceID, false, claim, domain.WaitResolutionMet, "after drift")
				require.Error(t, err)
				require.False(t, changed)
				require.Equal(t, before, f.count(t), "rejected operations leave no outcome, wait or comment")
				var manifest *json.RawMessage
				require.NoError(t, db.Get(&manifest, `SELECT result_manifest FROM task_waits WHERE id=$1`, w.ID))
				require.Nil(t, manifest)
			})
		}
	}
}

func TestResultObserverGrant_IssuerAndScope_DB(t *testing.T) {
	f := newObserverFixture(t, namedResultTestDB(t))
	g := f.create(t)
	_, err := f.grants.Create(t.Context(), f.agent, f.g.WorkspaceID, f.g)
	require.Error(t, err, "consumer cannot issue the publisher's grant")
	_, err = f.grants.Create(t.Context(), f.agent2, uuid.New(), f.g)
	require.Error(t, err, "issuer cannot select another workspace")
	for _, access := range []struct {
		actor, workspace, task uuid.UUID
		revoke                 bool
	}{
		{f.agent, f.g.WorkspaceID, f.other, false},
		{f.agent2, f.g.WorkspaceID, f.task, false},
		{uuid.New(), f.g.WorkspaceID, f.task, false},
		{f.agent, uuid.New(), f.task, false},
		{f.agent, f.g.WorkspaceID, f.task, true},
	} {
		_, err = f.grants.Get(t.Context(), access.actor, access.workspace, access.task, g.ID, access.revoke)
		require.Error(t, err)
	}
	stored, err := f.grants.Get(t.Context(), f.agent2, f.g.WorkspaceID, f.other, g.ID, false)
	require.NoError(t, err)
	require.Nil(t, stored.RevokedAt)
	w := f.wait()
	require.NoError(t, f.register(t, w))
	ctx := actorctx.WithActor(t.Context(), f.agent2, domain.ActorTypeAgent)
	snapshot, err := f.waits.ResultSnapshot(ctx, w)
	require.Error(t, err)
	require.Nil(t, snapshot)
}

func TestResultObserverGrant_RevokeSealRace_DB(t *testing.T) {
	db := namedResultTestDB(t)
	for _, first := range []string{"revoke", "seal"} {
		t.Run(first+"-first", func(t *testing.T) {
			f := newObserverFixture(t, db)
			g := f.create(t)
			w := f.wait()
			require.NoError(t, f.register(t, w))
			f.publish(t)
			snapshot, err := f.waits.ResultSnapshot(f.consumerContext(t), w)
			require.NoError(t, err)
			claim := f.claim(w, snapshot.Revision)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			barrier, err := db.BeginTxx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = barrier.Rollback() }()
			_, err = barrier.ExecContext(ctx, `SELECT id FROM result_observer_grants WHERE id=$1 FOR UPDATE`, g.ID)
			require.NoError(t, err)
			sealResult, revokeResult := make(chan error, 1), make(chan error, 1)
			seal := func() {
				_, _, claimErr := f.waits.ClaimResult(ctx, f.task, w.ID, f.agent, f.g.WorkspaceID, false, claim, domain.WaitResolutionMet, "racing seal")
				sealResult <- claimErr
			}
			revoke := func() {
				_, revokeErr := f.grants.Get(ctx, f.agent2, f.g.WorkspaceID, f.other, g.ID, true)
				revokeResult <- revokeErr
			}
			waitBlocked := func(n int) {
				t.Helper()
				require.Eventually(t, func() bool {
					var count int
					queryErr := db.GetContext(ctx, &count, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`)
					return queryErr == nil && count >= n
				}, 5*time.Second, 10*time.Millisecond, "transactions must overlap under real DB locks")
			}
			if first == "seal" {
				go seal()
				waitBlocked(1)
				go revoke()
			} else {
				go revoke()
				waitBlocked(1)
				go seal()
			}
			waitBlocked(2)
			require.NoError(t, barrier.Commit())
			require.NoError(t, <-revokeResult)
			sealErr := <-sealResult
			stored, _, err := f.waits.GetForTask(t.Context(), f.task, w.ID)
			require.NoError(t, err)
			if first == "seal" {
				require.NoError(t, sealErr)
				require.NotNil(t, stored.ResultManifest)
				require.Equal(t, domain.WaitResolutionMet, *stored.Resolution)
			} else {
				require.Error(t, sealErr)
				require.Nil(t, stored.ResultManifest)
				require.Equal(t, domain.WaitResolutionCancelled, *stored.Resolution)
			}
		})
	}
}

func TestResultObserverGrant_LegacyViewerInsert_DB(t *testing.T) {
	db := namedResultTestDB(t)
	f := newObserverFixture(t, db)
	_, err := db.Exec(`DELETE FROM agent_workspace_grants WHERE agent_id=$1 AND workspace_id=$2`, f.agent, f.g.WorkspaceID)
	require.NoError(t, err)
	g := f.create(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	barrier, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = barrier.Rollback() }()
	require.NoError(t, lockObserverMemberships(ctx, barrier, f.g.WorkspaceID, f.agent))
	inserted := make(chan error, 1)
	go func() {
		inserted <- NewAgentWorkspaceGrantRepo(db).Create(ctx, &domain.AgentWorkspaceGrant{
			ID: uuid.New(), AgentID: f.agent, WorkspaceID: f.g.WorkspaceID, Role: domain.RoleViewer,
			APIKeyPrefix: uuid.NewString()[:8], APIKeyHash: "observer-fixture", APIKeySHA256: uuid.NewString(), CreatedAt: time.Now(),
		})
	}()
	require.Eventually(t, func() bool {
		var count int
		queryErr := db.GetContext(ctx, &count, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`)
		return queryErr == nil && count > 0
	}, 5*time.Second, 10*time.Millisecond, "viewer insertion must serialize with observers using legacy home access")
	// Recheck in the transaction already holding the reader gate. Starting a
	// second reader behind the queued exclusive lock would correctly wait.
	rows, authorityErr := lockObserverTasks(ctx, barrier, f.other, f.task)
	require.NoError(t, authorityErr)
	require.NoError(t, observerAuthority(ctx, barrier, g, rows, true))
	require.NoError(t, barrier.Commit())
	require.NoError(t, <-inserted)
	_, err = f.grants.Get(ctx, f.agent, f.g.WorkspaceID, f.task, g.ID, false)
	require.Error(t, err)
	w := f.wait()
	require.Error(t, f.register(t, w))
	var count int
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM task_waits WHERE id=$1`, w.ID))
	require.Zero(t, count)
}

func TestResultObserverGrant_MigrationAndImmutability_DB(t *testing.T) {
	db := namedResultTestDB(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, db.DB, os.DirFS("../../../migrations"))
	require.NoError(t, err)
	// Exercise the observer migration even when newer additive migrations exist.
	const beforeObserverGrants = 20261204100
	_, err = provider.DownTo(t.Context(), beforeObserverGrants)
	require.NoError(t, err)
	_, err = provider.Up(t.Context())
	require.NoError(t, err)
	f := newObserverFixture(t, db)
	g := f.create(t)
	w := f.wait()
	require.NoError(t, f.register(t, w))
	_, err = provider.DownTo(t.Context(), beforeObserverGrants)
	require.ErrorContains(t, err, "retain additive schema")
	for _, q := range []string{
		`DELETE FROM result_observer_grants WHERE id=$1`,
		`UPDATE result_observer_grants SET result_name='other' WHERE id=$1`,
	} {
		_, err = db.Exec(q, g.ID)
		require.Error(t, err)
	}
	_, err = db.Exec(`UPDATE task_waits SET result_observer_grant_id=NULL WHERE id=$1`, w.ID)
	require.Error(t, err)
	_, err = f.grants.Get(t.Context(), f.agent2, f.g.WorkspaceID, f.other, g.ID, true)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE result_observer_grants SET revoked_at=NULL WHERE id=$1`, g.ID)
	require.Error(t, err)
	got, err := f.grants.Get(t.Context(), f.agent2, f.g.WorkspaceID, f.other, g.ID, false)
	require.NoError(t, err)
	require.NotNil(t, got.RevokedAt)
	t.Log("schema empty Down/Up succeeds; receipts block destructive downgrade; binding, revoke and wait grant pointer remain immutable")
}
