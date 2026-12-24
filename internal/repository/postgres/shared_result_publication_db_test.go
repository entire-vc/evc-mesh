package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type sharedPublicationFixture struct {
	*observerFixture
	repo     *SharedResultRepo
	owner    uuid.UUID
	decision uuid.UUID
	request  domain.SharedResultStageRequest
}

func newSharedPublicationFixture(t *testing.T, db *sqlx.DB) *sharedPublicationFixture {
	t.Helper()
	f := &sharedPublicationFixture{observerFixture: newObserverFixture(t, db), repo: NewSharedResultRepo(db, true, true), decision: uuid.New()}
	a := &domain.Agent{ID: uuid.New(), WorkspaceID: f.g.WorkspaceID, Name: "synthetic disclosure owner", Slug: "owner-" + uuid.NewString(),
		AgentType: domain.AgentTypeClaudeCode, Status: domain.AgentStatusOffline,
		APIKeyHash: "synthetic", APIKeyPrefix: "synthetic", APIKeySHA256: uuid.NewString()}
	require.NoError(t, NewAgentRepo(db).Create(t.Context(), a))
	f.owner = a.ID
	_, err := db.Exec(`UPDATE tasks SET checkout_generation=7,checked_out_by=$2,checkout_expires=now()+interval '1 hour',
		checkout_token=gen_random_uuid(),checkout_acquired_at=now() WHERE id=$1`, f.task, f.agent)
	require.NoError(t, err)
	f.request = domain.SharedResultStageRequest{Version: 1, ResultName: "synthetic exact decision", ResultRevision: 1,
		HeadSHA: strings.Repeat("a", 40), PreviewRef: "https://preview.invalid/exact", Outcome: "approved",
		Scope:      domain.SharedResultScope{Version: 1, Purpose: "owner_result", AllowedFiles: []string{"decision.txt"}},
		Provenance: domain.SharedResultProvenance{Version: 1, Records: []domain.SharedResultProvenanceRecord{}},
		Files:      []domain.SharedResultStageFile{{SafeName: "decision.txt", MediaType: "text/plain", ContentBase64: []byte("exact synthetic bytes\x00\n")}}}
	return f
}

func (f *sharedPublicationFixture) provision(t *testing.T) {
	t.Helper()
	var source uuid.UUID
	require.NoError(t, f.db.Get(&source, `SELECT project_id FROM tasks WHERE id=$1`, f.other))
	_, err := f.db.Exec(`INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id) VALUES($1,$2,1,$3)`, source, f.owner, f.decision)
	require.NoError(t, err)
}

func (f *sharedPublicationFixture) stage(t *testing.T) *domain.SharedResultStaged {
	t.Helper()
	result, err := f.repo.Stage(t.Context(), f.agent2, f.g.WorkspaceID, f.other, uuid.New(), f.request)
	require.NoError(t, err)
	require.NoError(t, result.Validate())
	return result
}

func (f *sharedPublicationFixture) consent(s *domain.SharedResultStaged) domain.SharedResultConsentRequest {
	return domain.SharedResultConsentRequest{Version: 1, EnvelopeSHA256: s.EnvelopeSHA256, ScopeSHA256: s.ScopeSHA256,
		ReceiverID: f.agent, ReceiverTaskID: f.task, ExpectedReceiverGeneration: 7, OwnerDecisionID: f.decision}
}

func requireSharedDenied(t *testing.T, err error) {
	t.Helper()
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusNotFound, ae.Code)
	require.Equal(t, "Shared result not found", ae.Message)
}

func TestSharedResultPublicationExactPreviewConsentAndContentDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	ctx, ws, key := t.Context(), f.g.WorkspaceID, uuid.New()
	s, err := f.repo.Stage(ctx, f.agent2, ws, f.other, key, f.request)
	require.NoError(t, err)
	// An actual source writer with the same key gets the same immutable revision.
	again, err := f.repo.Stage(ctx, f.agent2, ws, f.other, key, f.request)
	require.NoError(t, err)
	require.Equal(t, s, again)
	_, err = f.repo.Stage(ctx, f.agent, ws, f.other, uuid.New(), f.request)
	requireSharedDenied(t, err)
	_, err = f.repo.Preview(ctx, f.owner, ws, s.ExportID)
	requireSharedDenied(t, err) // Owner name/membership alone never grants consent.
	f.provision(t)
	preview, err := f.repo.Preview(ctx, f.owner, ws, s.ExportID)
	require.NoError(t, err)
	require.NoError(t, preview.Validate())
	artifact := preview.Envelope.Manifest[0].ExportArtifactID
	content, err := f.repo.PreviewContent(ctx, f.owner, ws, s.ExportID, artifact)
	require.NoError(t, err)
	require.Equal(t, f.request.Files[0].ContentBase64, content.ContentBase64)
	_, err = f.repo.PreviewContent(ctx, f.owner, ws, s.ExportID, uuid.New())
	requireSharedDenied(t, err)
	_, err = f.repo.Preview(ctx, f.agent, ws, s.ExportID)
	requireSharedDenied(t, err)
	_, err = f.repo.Preview(ctx, f.owner, uuid.New(), s.ExportID)
	requireSharedDenied(t, err)
	// No source membership is added for either authority or actual receiver.
	var count int
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM project_members WHERE project_id=$1 AND agent_id IN ($2,$3)`, preview.Envelope.SourceProjectID, f.owner, f.agent))
	require.Zero(t, count)
	consent := f.consent(s)
	_, err = f.repo.Authorize(ctx, f.agent2, ws, s.ExportID, uuid.New(), consent)
	requireSharedDenied(t, err) // Actual publisher is not the disclosure owner.
	key = uuid.New()
	g, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, key, consent)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	require.Equal(t, "authorized", g.State)
	require.Equal(t, preview.Envelope, *g.Envelope)
	// Re-read server-assigned immutable consent and its actual issuer.
	var stored sharedResultGrantRow
	require.NoError(t, f.db.Get(&stored, `SELECT `+sharedResultGrantCols+` FROM shared_result_disclosures WHERE id=$1`, g.DisclosureID))
	require.Equal(t, f.owner, stored.IssuerID)
	require.Equal(t, f.decision, stored.DecisionID)
	require.Equal(t, g.OwnerConsentReceiptID, stored.ConsentID)
	againG, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, key, consent)
	require.NoError(t, err)
	require.Equal(t, g, againG)
	_, err = f.repo.Content(ctx, f.agent, ws, g.DisclosureID, artifact)
	requireSharedDenied(t, err) // No content before activation.
	mutation := domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: s.EnvelopeSHA256, ScopeSHA256: s.ScopeSHA256, ExpectedAuthorizationEpoch: 1}
	_, err = f.repo.Activate(ctx, f.owner, ws, g.DisclosureID, uuid.New(), mutation)
	requireSharedDenied(t, err)
	activationKey := uuid.New()
	active, err := f.repo.Activate(ctx, f.agent2, ws, g.DisclosureID, activationKey, mutation)
	require.NoError(t, err)
	require.Equal(t, "active", active.State)
	require.NoError(t, active.Validate())
	content, err = f.repo.Content(ctx, f.agent, ws, g.DisclosureID, artifact)
	require.NoError(t, err)
	require.NoError(t, content.Validate())
	require.Equal(t, f.request.Files[0].ContentBase64, content.ContentBase64)
	for _, actor := range []uuid.UUID{f.owner, f.agent2, uuid.New()} {
		_, err = f.repo.Content(ctx, actor, ws, g.DisclosureID, artifact)
		requireSharedDenied(t, err)
	}
	_, err = f.repo.Content(ctx, f.agent, ws, g.DisclosureID, uuid.New())
	requireSharedDenied(t, err)
	_, err = f.repo.Content(ctx, f.agent, ws, uuid.New(), artifact)
	requireSharedDenied(t, err)
	// Sibling exports, even with identical bytes, never share artifact authority.
	f.request.ResultRevision++
	sibling := f.stage(t)
	siblingPreview, err := f.repo.Preview(ctx, f.owner, ws, sibling.ExportID)
	require.NoError(t, err)
	_, err = f.repo.Content(ctx, f.agent, ws, g.DisclosureID, siblingPreview.Envelope.Manifest[0].ExportArtifactID)
	requireSharedDenied(t, err)
	var notifications [][]byte
	require.NoError(t, f.db.Select(&notifications, `SELECT message FROM task_event_outbox WHERE task_id=$1 AND action LIKE 'shared_result.%'`, f.task))
	require.Len(t, notifications, 1)
	var notification domain.EventBusMessage
	require.NoError(t, json.Unmarshal(notifications[0], &notification))
	require.JSONEq(t, `{"disclosure_id":"`+g.DisclosureID.String()+`"}`, string(notification.Payload))
	// Publisher cannot revoke; authority may revoke even with feature disabled.
	_, err = f.repo.Revoke(ctx, f.agent2, ws, g.DisclosureID, uuid.New(), mutation)
	requireSharedDenied(t, err)
	disabled := NewSharedResultRepo(f.db, false, false)
	revoked, err := disabled.Revoke(ctx, f.owner, ws, g.DisclosureID, uuid.New(), mutation)
	require.NoError(t, err)
	require.Equal(t, "revoked", revoked.State)
	require.Nil(t, revoked.Envelope)
	_, err = f.repo.Content(ctx, f.agent, ws, g.DisclosureID, artifact)
	requireSharedDenied(t, err)
	// Replaying a formerly successful mutation cannot expose the saved envelope.
	againG, err = f.repo.Authorize(ctx, f.owner, ws, s.ExportID, key, consent)
	require.NoError(t, err)
	require.Equal(t, revoked, againG)
	againG, err = f.repo.Activate(ctx, f.agent2, ws, g.DisclosureID, activationKey, mutation)
	require.NoError(t, err)
	require.Equal(t, revoked, againG)
	previewAgain, err := f.repo.Preview(ctx, f.owner, ws, s.ExportID)
	require.NoError(t, err)
	require.Equal(t, preview, previewAgain)
}

func TestSharedResultPublicationBindingGenerationAndDisableDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	ctx, ws := t.Context(), f.g.WorkspaceID
	s := f.stage(t)
	f.provision(t)
	req := f.consent(s)
	for name, mutate := range map[string]func(*domain.SharedResultConsentRequest){
		"envelope": func(r *domain.SharedResultConsentRequest) { r.EnvelopeSHA256 = strings.Repeat("b", 64) },
		"scope":    func(r *domain.SharedResultConsentRequest) { r.ScopeSHA256 = strings.Repeat("b", 64) },
		"receiver": func(r *domain.SharedResultConsentRequest) { r.ReceiverID = f.agent2 },
		"task":     func(r *domain.SharedResultConsentRequest) { r.ReceiverTaskID = uuid.New() },
		"self":     func(r *domain.SharedResultConsentRequest) { r.ReceiverTaskID, r.ReceiverID = f.other, f.agent2 },
		"decision": func(r *domain.SharedResultConsentRequest) { r.OwnerDecisionID = uuid.New() },
	} {
		t.Run(name, func(t *testing.T) {
			bad := req
			mutate(&bad)
			_, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), bad)
			requireSharedDenied(t, err)
		})
	}
	bad := req
	bad.ExpectedReceiverGeneration++
	_, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), bad)
	require.ErrorContains(t, err, "reconsent_required")
	for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}} {
		disabled := NewSharedResultRepo(f.db, flags[0], flags[1])
		_, err = disabled.Stage(ctx, f.agent2, ws, f.other, uuid.New(), f.request)
		requireSharedDenied(t, err)
		_, err = disabled.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
		requireSharedDenied(t, err)
		preview, previewErr := disabled.Preview(ctx, f.owner, ws, s.ExportID)
		require.NoError(t, previewErr)
		_, err = disabled.PreviewContent(ctx, f.owner, ws, s.ExportID, preview.Envelope.Manifest[0].ExportArtifactID)
		requireSharedDenied(t, err)
	}
	key := uuid.New()
	g, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, key, req)
	require.NoError(t, err) // Positive control: same real receiver, valid authority.
	mutation := domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: s.EnvelopeSHA256, ScopeSHA256: s.ScopeSHA256, ExpectedAuthorizationEpoch: 1}
	// A→other→A invalidates the pinned staging even though actor UUID matches.
	for _, agent := range []uuid.UUID{f.agent, f.agent2} {
		_, err = f.db.Exec(`UPDATE tasks SET assignee_id=$2 WHERE id=$1`, f.other, agent)
		require.NoError(t, err)
	}
	_, err = f.repo.Activate(ctx, f.agent2, ws, g.DisclosureID, uuid.New(), mutation)
	requireSharedDenied(t, err)
	_, err = f.db.Exec(`UPDATE project_result_disclosure_authorities SET revoked_at=now() WHERE actor_id=$1`, f.owner)
	require.NoError(t, err)
	var state string
	require.NoError(t, f.db.Get(&state, `SELECT state FROM shared_result_disclosures WHERE id=$1`, g.DisclosureID))
	require.Equal(t, "revoked", state)
	_, err = f.repo.Preview(ctx, f.owner, ws, s.ExportID)
	requireSharedDenied(t, err)
	_, err = f.repo.Authorize(ctx, f.owner, ws, s.ExportID, key, req)
	requireSharedDenied(t, err) // Cached success cannot outlive owner authority.
}

func TestSharedResultPublicationLimitsAndReplicaIdempotencyDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	ctx, ws, key := t.Context(), f.g.WorkspaceID, uuid.New()
	f.provision(t)
	f.request.Files = []domain.SharedResultStageFile{}
	f.request.Scope.AllowedFiles = []string{}
	for i := range domain.SharedResultMaxFiles {
		name := fmt.Sprintf("part-%d.bin", i)
		content := []byte(strings.Repeat(string(rune('a'+i)), domain.SharedResultMaxBytes/domain.SharedResultMaxFiles))
		f.request.Files = append(f.request.Files, domain.SharedResultStageFile{SafeName: name, MediaType: "application/octet-stream", ContentBase64: content})
		f.request.Scope.AllowedFiles = append(f.request.Scope.AllowedFiles, name)
	}
	const replicas = 4
	results := make([]*domain.SharedResultStaged, replicas)
	errs := make([]error, replicas)
	var workers sync.WaitGroup
	for index := range replicas {
		workers.Go(func() {
			replica := NewSharedResultRepo(f.db, true, true)
			results[index], errs[index] = replica.Stage(ctx, f.agent2, ws, f.other, key, f.request)
		})
	}
	workers.Wait()
	for index := range replicas {
		require.NoError(t, errs[index])
		require.Equal(t, results[0], results[index])
	}
	s := results[0]
	var count, size int
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_exports WHERE source_task_id=$1`, f.other))
	require.Equal(t, 1, count)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_export_files WHERE export_id=$1`, s.ExportID))
	require.Equal(t, domain.SharedResultMaxFiles, count)
	require.NoError(t, f.db.Get(&size, `SELECT sum(size_bytes) FROM shared_result_export_files WHERE export_id=$1`, s.ExportID))
	require.Equal(t, domain.SharedResultMaxBytes, size)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_idempotency WHERE idempotency_key=$1`, key))
	require.Equal(t, 1, count)
	preview, err := f.repo.Preview(ctx, f.owner, ws, s.ExportID)
	require.NoError(t, err)
	require.Len(t, preview.Envelope.Manifest, domain.SharedResultMaxFiles)
	for _, artifact := range preview.Envelope.Manifest {
		content, contentErr := f.repo.PreviewContent(ctx, f.owner, ws, s.ExportID, artifact.ExportArtifactID)
		require.NoError(t, contentErr)
		require.NoError(t, content.Validate())
		require.Equal(t, artifact.ContentSHA256, content.SHA256)
	}
	changed := f.request
	changed.ResultRevision++
	_, err = f.repo.Stage(ctx, f.agent2, ws, f.other, key, changed)
	require.ErrorContains(t, err, "Idempotency-Key was already used")
	_, err = f.repo.Stage(ctx, f.agent2, ws, f.other, uuid.New(), f.request)
	require.ErrorContains(t, err, "revision already exists")
	changed.Files = append([]domain.SharedResultStageFile{}, f.request.Files...)
	changed.Files[0].ContentBase64 = append(append([]byte{}, changed.Files[0].ContentBase64...), 'x')
	_, err = f.repo.Stage(ctx, f.agent2, ws, f.other, uuid.New(), changed)
	require.ErrorContains(t, err, "Invalid shared result export")
	changed.Files = append(append([]domain.SharedResultStageFile{}, f.request.Files...), domain.SharedResultStageFile{SafeName: "ninth", MediaType: "text/plain", ContentBase64: []byte{}})
	changed.Scope.AllowedFiles = append(append([]string{}, f.request.Scope.AllowedFiles...), "ninth")
	_, err = f.repo.Stage(ctx, f.agent2, ws, f.other, uuid.New(), changed)
	require.ErrorContains(t, err, "Invalid shared result export")
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_exports WHERE source_task_id=$1`, f.other))
	require.Equal(t, 1, count) // All failures leave no partial export or files.
}

func TestSharedResultPublicationExplicitReconsentAfterWithdrawalDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	ctx, ws := t.Context(), f.g.WorkspaceID
	f.provision(t)
	s := f.stage(t)
	req := f.consent(s)
	g1, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
	require.NoError(t, err)
	// An active generation cannot be silently replaced or auto-carried.
	_, err = f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
	require.ErrorContains(t, err, "reconsent_required")
	_, err = f.db.Exec(`UPDATE project_result_disclosure_authorities SET revoked_at=now() WHERE actor_id=$1`, f.owner)
	require.NoError(t, err)
	decision2 := uuid.New()
	_, err = f.db.Exec(`INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id) VALUES($1,$2,2,$3)`, g1.Envelope.SourceProjectID, f.owner, decision2)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE tasks SET checkout_generation=8 WHERE id=$1`, f.task)
	require.NoError(t, err)
	req.ExpectedReceiverGeneration, req.OwnerDecisionID = 8, decision2
	_, err = f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
	require.ErrorContains(t, err, "reconsent_required")
	wrong := uuid.New()
	req.SupersedesGrantID = &wrong
	_, err = f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
	require.ErrorContains(t, err, "reconsent_required")
	req.SupersedesGrantID = &g1.DisclosureID
	g2, err := f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
	require.NoError(t, err)
	require.NotEqual(t, g1.DisclosureID, g2.DisclosureID)
	require.NotEqual(t, g1.OwnerConsentReceiptID, g2.OwnerConsentReceiptID)
	require.EqualValues(t, 2, g2.AuthorityGeneration)
	require.EqualValues(t, 8, g2.ExpectedReceiverGeneration)
	require.Equal(t, g1.Envelope, g2.Envelope)
	var old sharedResultGrantRow
	require.NoError(t, f.db.Get(&old, `SELECT `+sharedResultGrantCols+` FROM shared_result_disclosures WHERE id=$1`, g1.DisclosureID))
	require.Equal(t, "revoked", old.State)
	require.EqualValues(t, 1, old.AuthorityGeneration)
	mutation := domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: s.EnvelopeSHA256, ScopeSHA256: s.ScopeSHA256, ExpectedAuthorizationEpoch: 1}
	_, err = f.repo.Activate(ctx, f.agent2, ws, g1.DisclosureID, uuid.New(), mutation)
	requireSharedDenied(t, err)
	active, err := f.repo.Activate(ctx, f.agent2, ws, g2.DisclosureID, uuid.New(), mutation)
	require.NoError(t, err)
	require.Equal(t, "active", active.State)
	// A stale ancestor cannot replace the current consent chain.
	_, err = f.repo.Authorize(ctx, f.owner, ws, s.ExportID, uuid.New(), req)
	require.ErrorContains(t, err, "reconsent_required")
}
