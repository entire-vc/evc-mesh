package postgres

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

type namedSealFixture struct {
	*typedOutcomeFixture
	w       *domain.TaskWait
	ws      uuid.UUID
	binding domain.NamedResultBinding
	claim   domain.NamedResultClaim
}

func newNamedSealFixture(t *testing.T) *namedSealFixture {
	t.Helper()
	f := newTypedOutcomeFixtureWithDB(t, namedResultTestDB(t))
	ctx := t.Context()
	_, err := f.db.ExecContext(ctx, `UPDATE tasks SET assignee_id=$2,assignee_type='agent',parent_task_id=$3 WHERE id=$1`, f.task, f.agent, f.other)
	require.NoError(t, err)
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET assignee_id=$2,assignee_type='agent' WHERE id=$1`, f.other, f.agent2)
	require.NoError(t, err)
	name, head, preview, session := "preview decision", strings.Repeat("a", 40), "https://preview.example/42", "receiver-session"
	w := &domain.TaskWait{TaskID: f.task, AgentID: f.agent, SessionID: &session, Kind: domain.TaskWaitResult,
		TargetTaskID: &f.other, ResultName: &name, ResultHeadSHA: &head, ResultPreviewRef: &preview, ResultPublisherID: &f.agent2}
	require.NoError(t, f.waits.Declare(ctx, w))
	var ws uuid.UUID
	require.NoError(t, f.db.GetContext(ctx, &ws, `SELECT workspace_id FROM agents WHERE id=$1`, f.agent))
	binding, ok := w.NamedResultBinding()
	require.True(t, ok)
	return &namedSealFixture{typedOutcomeFixture: f, w: w, ws: ws, binding: binding, claim: domain.NamedResultClaim{Version: 1, IntentID: uuid.New(), ReceiverSessionID: &session, Binding: binding}}
}

func (f *namedSealFixture) artifact(t *testing.T, outcome string) *domain.Artifact {
	t.Helper()
	metadata, err := json.Marshal(map[string]any{"mesh_named_result": map[string]any{
		"version": 1, "outcome": outcome, "head_sha": f.binding.ResultHeadSHA, "preview_ref": f.binding.ResultPreviewRef, "source_url": "https://decision.example/42"}})
	require.NoError(t, err)
	a := &domain.Artifact{ID: uuid.New(), TaskID: f.other, Name: f.binding.ResultName, ArtifactType: domain.ArtifactTypeData,
		MimeType: "text/plain", StorageKey: "test/" + uuid.NewString(), SizeBytes: 1, Metadata: metadata, UploadedBy: f.agent2, UploadedByType: domain.UploaderTypeAgent, CreatedAt: time.Now().UTC()}
	require.NoError(t, NewArtifactRepo(f.db).Create(t.Context(), a))
	return a
}

func (f *namedSealFixture) inspect(t *testing.T) *domain.NamedResultSnapshot {
	t.Helper()
	snapshot, err := f.waits.ResultSnapshot(t.Context(), f.w)
	require.NoError(t, err)
	f.claim.ExpectedRevision = snapshot.Revision
	return snapshot
}

func (f *namedSealFixture) seal(ctx context.Context, claim domain.NamedResultClaim, res domain.WaitResolution) (*domain.TaskWait, bool, error) {
	return f.waits.ClaimResult(ctx, f.task, f.w.ID, f.agent, f.ws, false, claim, res, "named result claimed")
}

func TestNamedResultSeal_WorkspaceController_DB(t *testing.T) {
	f := newNamedSealFixture(t)
	f.artifact(t, "approved")
	f.inspect(t)
	claim := func(ws uuid.UUID, connector bool) (*domain.TaskWait, bool, error) {
		return f.waits.ClaimResult(t.Context(), f.task, f.w.ID, f.agent2, ws, connector, f.claim, domain.WaitResolutionMet, "controller delivery")
	}
	_, _, err := claim(f.ws, false)
	require.ErrorContains(t, err, "workspace controller")
	grant := insertGrant(t, f.db, f.agent2, f.ws, "member", "seal-reporter", "synthetic-seal-reporter", nil)
	data, err := os.ReadFile("../../../docs/api/agent-runtime.example.json")
	require.NoError(t, err)
	catalog, err := domain.ParseRuntimeCatalog(data)
	require.NoError(t, err)
	controller := catalog.Controllers["runner-a"]
	controller.ReporterGrantID = grant
	catalog.Controllers["runner-a"] = controller
	data, err = json.Marshal(catalog)
	require.NoError(t, err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO integration_configs (id,workspace_id,provider,config,is_active) VALUES ($1,$2,'agent_runtime',$3,true)`, uuid.New(), f.ws, data)
	require.NoError(t, err)
	_, _, err = claim(uuid.New(), false)
	require.ErrorContains(t, err, "authenticated workspace agent")
	_, _, err = claim(f.ws, true)
	require.ErrorContains(t, err, "authenticated workspace agent")
	_, err = f.db.ExecContext(t.Context(), `UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, grant)
	require.NoError(t, err)
	_, _, err = claim(f.ws, false)
	require.ErrorContains(t, err, "workspace controller")
	stored, _, err := f.waits.GetForTask(t.Context(), f.task, f.w.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ResolvedAt)
	require.Nil(t, stored.ResultManifest)
	_, err = f.db.ExecContext(t.Context(), `UPDATE agent_workspace_grants SET revoked_at=NULL WHERE id=$1`, grant)
	require.NoError(t, err)
	stored, resolved, err := claim(f.ws, false)
	require.NoError(t, err)
	require.True(t, resolved)
	require.NotNil(t, stored.ResultManifest)
	require.Equal(t, f.agent2, *stored.ResolvedBy)
}

func TestNamedResultSeal_RevisionConflictAndDurableRetry_DB(t *testing.T) {
	f := newNamedSealFixture(t)
	approved := f.artifact(t, "approved")
	snapshot := f.inspect(t)
	require.Equal(t, "approved", snapshot.Outcome)
	require.Len(t, snapshot.Artifacts, 1)
	require.Equal(t, approved.ID, snapshot.Artifacts[0].ArtifactID)
	oldClaim := f.claim
	rejected := f.artifact(t, "rejected") // appeared after the consumer's last scan
	_, _, err := f.seal(t.Context(), oldClaim, domain.WaitResolutionMet)
	require.ErrorContains(t, err, "revision is stale")
	stored, _, err := f.waits.GetForTask(t.Context(), f.task, f.w.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ResolvedAt)
	require.Empty(t, stored.ResultManifest)
	snapshot = f.inspect(t)
	require.Equal(t, "conflict", snapshot.Outcome)
	require.Len(t, snapshot.Artifacts, 2)
	_, _, err = f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
	require.ErrorContains(t, err, "conflicting results require invalid")
	w, resolved, err := f.seal(t.Context(), f.claim, domain.WaitResolutionInvalid)
	require.NoError(t, err)
	require.True(t, resolved)
	var manifest domain.NamedResultManifest
	require.NoError(t, json.Unmarshal(*w.ResultManifest, &manifest))
	require.Equal(t, "conflict", manifest.Outcome)
	require.Equal(t, f.binding, manifest.Binding)
	require.Equal(t, f.claim.IntentID, manifest.IntentID)
	require.Equal(t, f.w.ID, manifest.WaitID)
	require.Equal(t, f.task, manifest.ReceiverTaskID)
	require.Equal(t, f.w.SessionID, manifest.ReceiverSessionID)
	require.ElementsMatch(t, []uuid.UUID{approved.ID, rejected.ID}, []uuid.UUID{manifest.Artifacts[0].ArtifactID, manifest.Artifacts[1].ArtifactID})
	// Lost response/restart: the exact proof survives later publications and
	// removal of the original source events; it is not reconstructed by GET.
	f.artifact(t, "approved")
	require.NoError(t, NewArtifactRepo(f.db).Delete(t.Context(), approved.ID))
	repeat, resolved, err := f.seal(t.Context(), f.claim, domain.WaitResolutionInvalid)
	require.NoError(t, err)
	require.False(t, resolved)
	require.JSONEq(t, string(*w.ResultManifest), string(*repeat.ResultManifest))
	otherIntent := f.claim
	otherIntent.IntentID = uuid.New()
	_, _, err = f.seal(t.Context(), otherIntent, domain.WaitResolutionInvalid)
	require.ErrorContains(t, err, "already sealed")
	var parent uuid.UUID
	require.NoError(t, f.db.Get(&parent, `SELECT parent_task_id FROM tasks WHERE id=$1`, f.task))
	require.Equal(t, f.other, parent)
	var edges int
	require.NoError(t, f.db.Get(&edges, `SELECT count(*) FROM task_dependencies WHERE task_id=$1`, f.task))
	require.Zero(t, edges)
	t.Log("last-scan stale revision refused; approved+rejected sealed as invalid with both proofs; retry returns immutable manifest, no blocks, parent retained")
}

func TestNamedResultSeal_ProofFencesAndUnrelatedMetadata_DB(t *testing.T) {
	f := newNamedSealFixture(t)
	a := f.artifact(t, "approved")
	before := f.inspect(t)
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(a.Metadata, &metadata))
	metadata["tr_public_url"] = "https://relay.example/file"
	raw, err := json.Marshal(metadata)
	require.NoError(t, err)
	require.NoError(t, NewArtifactRepo(f.db).UpdateMetadata(t.Context(), a.ID, raw))
	after := f.inspect(t)
	require.Equal(t, before, after, "TR enrichment changes neither digest nor revision")
	for name, modify := range map[string]func(*domain.NamedResultClaim){
		"binding":         func(c *domain.NamedResultClaim) { c.Binding.ResultPreviewRef = "https://other.example/" },
		"session":         func(c *domain.NamedResultClaim) { session := "wrong-session"; c.ReceiverSessionID = &session },
		"missing-session": func(c *domain.NamedResultClaim) { c.ReceiverSessionID = nil },
		"revision":        func(c *domain.NamedResultClaim) { c.ExpectedRevision = strings.Repeat("0", 64) },
		"version":         func(c *domain.NamedResultClaim) { c.Version = 2 },
		"intent":          func(c *domain.NamedResultClaim) { c.IntentID = uuid.Nil },
	} {
		t.Run(name, func(t *testing.T) {
			claim := f.claim
			modify(&claim)
			_, _, claimErr := f.seal(t.Context(), claim, domain.WaitResolutionMet)
			require.Error(t, claimErr)
			w, _, readErr := f.waits.GetForTask(t.Context(), f.task, f.w.ID)
			require.NoError(t, readErr)
			require.Nil(t, w.ResolvedAt)
		})
	}
	_, _, err = f.waits.ClaimResult(t.Context(), f.task, f.w.ID, f.agent2, f.ws, false, f.claim, domain.WaitResolutionMet, "wrong caller")
	require.ErrorContains(t, err, "only the wait agent")
	_, err = f.db.ExecContext(t.Context(), `UPDATE tasks SET assignee_id=$2 WHERE id=$1`, f.task, f.agent2)
	require.NoError(t, err)
	_, _, err = f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
	require.ErrorContains(t, err, "receiver assignment changed")
	_, err = f.db.ExecContext(t.Context(), `UPDATE tasks SET assignee_id=$2 WHERE id=$1`, f.task, f.agent)
	require.NoError(t, err)
	// Publisher reassignment does not alter an already frozen binding.
	_, err = f.db.ExecContext(t.Context(), `UPDATE tasks SET assignee_id=$2,assignee_type='agent' WHERE id=$1`, f.other, f.agent)
	require.NoError(t, err)
	w, resolved, err := f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
	require.NoError(t, err)
	require.True(t, resolved)
	for _, change := range []string{"result_manifest=NULL", "result_manifest=jsonb_set(result_manifest,'{outcome}','\"rejected\"')", "resolution='cancelled'", "session_id='replacement'", "result_name='rewritten'"} {
		_, err = f.db.ExecContext(t.Context(), `UPDATE task_waits SET `+change+` WHERE id=$1`, w.ID)
		require.ErrorContains(t, err, "immutable", change)
	}
	var stored json.RawMessage
	require.NoError(t, f.db.GetContext(t.Context(), &stored, `SELECT result_manifest FROM task_waits WHERE id=$1`, w.ID))
	require.JSONEq(t, string(*w.ResultManifest), string(stored))
	_, err = f.db.ExecContext(t.Context(), `DELETE FROM task_waits WHERE id=$1`, w.ID)
	require.ErrorContains(t, err, "immutable")
	t.Log("binding/session/actor/assignment/revision fences enforced; frozen publisher allowed; TR metadata preserves proof; manifest mutation refused")
}

func TestNamedResultSeal_PublicationLockCancelAndSupersede_DB(t *testing.T) {
	t.Run("publication-in-flight", func(t *testing.T) {
		f := newNamedSealFixture(t)
		f.artifact(t, "approved")
		f.inspect(t)
		tx, err := f.db.BeginTxx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		// This INSERT uses the actual migration trigger, not a test lock.
		_, err = tx.ExecContext(t.Context(), `INSERT INTO artifacts(id,task_id,name,artifact_type,storage_key,uploaded_by,uploaded_by_type,metadata)
			VALUES($1,$2,$3,'data','test/rejected',$4,'agent',jsonb_build_object('mesh_named_result',jsonb_build_object('version',1,'outcome','rejected','head_sha',$5::text,'preview_ref',$6::text,'source_url','https://decision.example/rejected')))`,
			uuid.New(), f.other, f.binding.ResultName, f.agent2, f.binding.ResultHeadSHA, f.binding.ResultPreviewRef)
		require.NoError(t, err)
		// Claim cannot pass an unpublished competing event. A bounded DB
		// statement timeout exercises the real shared serialization boundary.
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_, _, err = f.seal(ctx, f.claim, domain.WaitResolutionMet)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		cancel()
		require.Error(t, err, "claim must wait for the publication transaction")
		require.NoError(t, tx.Commit())
		_, _, err = f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
		require.ErrorContains(t, err, "revision is stale")
		require.Equal(t, "conflict", f.inspect(t).Outcome)
	})
	for _, terminal := range []string{"cancelled", "superseded", "source-deleted"} {
		t.Run(terminal, func(t *testing.T) {
			f := newNamedSealFixture(t)
			f.artifact(t, "approved")
			f.inspect(t)
			switch terminal {
			case "cancelled":
				_, resolved, err := f.waits.ResolveWithCause(t.Context(), f.task, f.w.ID, domain.WaitResolutionCancelled, "cancel before seal", f.agent)
				require.NoError(t, err)
				require.True(t, resolved)
			case "superseded":
				next := *f.w
				require.NoError(t, f.waits.Declare(t.Context(), &next))
			case "source-deleted":
				_, err := f.db.ExecContext(t.Context(), `UPDATE tasks SET deleted_at=now() WHERE id=$1`, f.other)
				require.NoError(t, err)
			}
			_, _, err := f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
			require.Error(t, err)
			stored, _, err := f.waits.GetForTask(t.Context(), f.task, f.w.ID)
			require.NoError(t, err)
			require.Empty(t, stored.ResultManifest, "terminal fence cannot acquire approval proof")
		})
	}
	t.Log("real artifact publication blocks claim; stale revision, cancellation, supersede and source deletion fail closed")
}

func TestNamedResultSeal_PendingAndOverflowFailClosed_DB(t *testing.T) {
	f := newNamedSealFixture(t)
	require.Equal(t, "pending", f.inspect(t).Outcome)
	_, _, err := f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
	require.ErrorContains(t, err, "no exact-bound event")
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO artifacts(id,task_id,name,artifact_type,storage_key,uploaded_by,uploaded_by_type,metadata)
		SELECT gen_random_uuid(),$1,$2,'data','test/'||i::text,$3,'agent',jsonb_build_object('mesh_named_result',jsonb_build_object('version',1,'outcome','approved','head_sha',$4::text,'preview_ref',$5::text,'source_url','https://decision.example/42'))
		FROM generate_series(1,$6) AS i`, f.other, f.binding.ResultName, f.agent2, f.binding.ResultHeadSHA, f.binding.ResultPreviewRef, maxNamedResultEvents+1)
	require.NoError(t, err)
	_, err = f.waits.ResultSnapshot(t.Context(), f.w)
	require.ErrorContains(t, err, "exceeds the authoritative read limit")
	_, _, err = f.seal(t.Context(), f.claim, domain.WaitResolutionMet)
	require.ErrorContains(t, err, "exceeds the authoritative read limit")
	stored, _, err := f.waits.GetForTask(t.Context(), f.task, f.w.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ResolvedAt)
	t.Log("pending and oversized event sets cannot resolve; no truncated approval")
}
