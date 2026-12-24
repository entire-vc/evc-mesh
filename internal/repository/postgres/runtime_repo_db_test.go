package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

type runtimeFixture struct {
	db                                          *sqlx.DB
	repo                                        *RuntimeRepo
	owner, receiver                             uuid.UUID
	ownerActor, receiverActor, reporter, worker RuntimeActor
	catalog                                     *domain.RuntimeCatalog
	input                                       RuntimeSave
	grant                                       uuid.UUID
}

func seedRuntime(t *testing.T) runtimeFixture {
	t.Helper()
	db := agentDigestTestDB(t)
	ctx := context.Background()
	owner, receiver := seedGrantWorkspace(t, db), seedGrantWorkspace(t, db)
	var ownerID, receiverID uuid.UUID
	require.NoError(t, db.GetContext(ctx, &ownerID, `SELECT owner_id FROM workspaces WHERE id=$1`, owner))
	require.NoError(t, db.GetContext(ctx, &receiverID, `SELECT owner_id FROM workspaces WHERE id=$1`, receiver))
	reporter, worker := seedGrantAgent(t, db, owner), seedGrantAgent(t, db, owner)
	reporterGrant := insertGrant(t, db, reporter.ID, owner, "member", "runtime-reporter", "synthetic-reporter-hash", nil)
	workerGrant := insertGrant(t, db, worker.ID, receiver, "member", "runtime-worker", "synthetic-worker-hash", nil)
	data, err := os.ReadFile("../../../docs/api/agent-runtime.example.json")
	require.NoError(t, err)
	catalog, err := domain.ParseRuntimeCatalog(data)
	require.NoError(t, err)
	c := catalog.Controllers["runner-a"]
	c.ReporterGrantID = reporterGrant
	catalog.Controllers["runner-a"] = c
	b := catalog.Bindings["worker-b"]
	b.Binding = domain.RuntimeIdentity{AgentID: worker.ID, WorkspaceID: receiver, GrantID: workerGrant}
	catalog.Bindings["worker-b"] = b
	data, err = json.Marshal(catalog)
	require.NoError(t, err)
	enabled := true
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM workspaces WHERE id IN ($1,$2)`, owner, receiver)
	})
	return runtimeFixture{db: db, repo: NewRuntimeRepo(db), owner: owner, receiver: receiver, ownerActor: RuntimeActor{UserID: ownerID}, receiverActor: RuntimeActor{UserID: receiverID}, reporter: RuntimeActor{AgentID: reporter.ID, AuthWorkspaceID: owner}, worker: RuntimeActor{AgentID: worker.ID, AuthWorkspaceID: receiver}, catalog: catalog, input: RuntimeSave{Enabled: &enabled, Config: data}, grant: workerGrant}
}

// runnerSwitch turns the Runner on or off the way the extension endpoint does:
// IntegrationRepo.SetActive with the acting owner in the context.
func (f runtimeFixture) runnerSwitch(t *testing.T, on bool) {
	t.Helper()
	ctx := context.Background()
	connection, err := runtimeConnection(ctx, f.db, f.owner, false)
	require.NoError(t, err)
	require.NotNil(t, connection)
	require.NoError(t, NewIntegrationRepo(f.db).SetActive(WithRuntimeAuthor(ctx, f.ownerActor.UserID), connection.ID, on))
}

func TestRuntimeRepoCASAndApply(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	before, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.Equal(t, "direct", before.Mode)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, saveErr := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
			if saveErr == nil {
				wins.Add(1)
			} else {
				require.Contains(t, saveErr.Error(), "revision changed")
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, wins.Load(), "exactly one concurrent first save wins CAS")
	snapshot, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.EqualValues(t, 1, snapshot.Revision)
	inventoryJSON, marshalErr := json.Marshal(snapshot)
	require.NoError(t, marshalErr)
	require.NotContains(t, string(inventoryJSON), "cred:", "inventory exposes no credential references")
	report := domain.RuntimeReport{SchemaVersion: 2, Revision: 1, Digest: snapshot.Digest, Status: "applied", Capabilities: f.catalog.Controllers["runner-a"].Capabilities, Pools: map[string]domain.RuntimePoolObservation{}}
	wrong := report
	wrong.Digest = "incorrect"
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, wrong), "current revision and digest")
	wrong.Revision = 2
	require.Error(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, wrong))
	wrong = report
	wrong.Capabilities = []string{}
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, wrong), "capabilities")
	require.NoError(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report))
	snapshot, err = f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.True(t, snapshot.Controllers[0].Current)
	f.input.IfRevision = 1
	saved, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	savedJSON, marshalErr := json.Marshal(saved)
	require.NoError(t, marshalErr)
	require.NotContains(t, string(savedJSON), "cred:", "save response exposes no credential references")
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report), "current revision and digest")
	snapshot, err = f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.False(t, snapshot.Controllers[0].Current)
	report.Revision = 2
	report.EmergencyPaused = true
	require.NoError(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report))
	snapshot, err = f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.True(t, snapshot.Controllers[0].Report.EmergencyPaused)
	require.False(t, snapshot.Controllers[0].Current)
}

func TestRuntimeRepoExactGrantReceiverAdmissionAndDrain(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Save(ctx, f.owner, f.receiverActor, f.input)
	require.ErrorContains(t, err, "owner or admin")
	// An agent key is refused for want of its operator's runtime_manager grant.
	_, err = f.repo.Save(ctx, f.owner, f.worker, f.input)
	require.ErrorContains(t, err, "Can manage My Runner is off")
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	view, err := f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	require.False(t, view.Enabled)
	require.Empty(t, view.Profiles)
	enabled := true
	input := RuntimeAdmissionInput{Enabled: &enabled, PermittedProfiles: []string{"preferred", "reserve"}}
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.ownerActor, input)
	require.ErrorContains(t, err, "owner or admin", "owner cannot consent for receiver")
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, input)
	require.NoError(t, err)
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, input)
	require.ErrorContains(t, err, "revision changed")
	view, err = f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	require.True(t, view.Enabled)
	require.Len(t, view.Profiles, 2)
	homeKey := f.worker
	homeKey.AuthWorkspaceID = f.owner
	_, err = f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", homeKey)
	require.ErrorContains(t, err, "bound workspace agent key")
	_, err = f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.reporter)
	require.Error(t, err)
	_, err = f.db.ExecContext(ctx, `UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, f.grant)
	require.NoError(t, err)
	_, err = f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.ErrorContains(t, err, "active exact workspace grant")
	_, err = f.db.ExecContext(ctx, `UPDATE agent_workspace_grants SET revoked_at=NULL,api_key_hash='synthetic-rotated-hash' WHERE id=$1`, f.grant)
	require.NoError(t, err)
	view, err = f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	require.False(t, view.Enabled, "reinvited same grant ID must not inherit admission")
	input.IfRevision = 1
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, input)
	require.NoError(t, err)
	f.runnerSwitch(t, false)
	view, err = f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	require.False(t, view.Enabled)
	require.True(t, view.DrainRequested)
	snapshot, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.Equal(t, "managed", snapshot.Mode)
	require.True(t, snapshot.DrainRequested)
	jsonData, err := json.Marshal(view)
	require.NoError(t, err)
	require.NotContains(t, string(jsonData), "synthetic-")
	require.NotContains(t, string(jsonData), "fingerprint")
	require.NotContains(t, string(jsonData), "credential_ref")
}

func TestRuntimeRepoReporterIsolationAndPoolAliases(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	snapshot, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	observation := domain.RuntimePoolObservation{State: "available", ObservedAt: time.Now().Add(-time.Second), Verified: true}
	report := domain.RuntimeReport{SchemaVersion: 2, Revision: 1, Digest: snapshot.Digest, Status: "applied", Capabilities: f.catalog.Controllers["runner-a"].Capabilities, Pools: map[string]domain.RuntimePoolObservation{"another-credential-view": observation}}
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "runner-a", f.ownerActor, report), "exact owner-workspace")
	connector := f.reporter
	connector.Connector = true
	require.Error(t, f.repo.Report(ctx, f.owner, "runner-a", connector, report))
	otherWS := f.reporter
	otherWS.AuthWorkspaceID = f.receiver
	require.Error(t, f.repo.Report(ctx, f.owner, "runner-a", otherWS, report))
	report.Pools["shared-window"] = observation
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report), "duplicate canonical pool")
	delete(report.Pools, "shared-window")
	require.NoError(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report))
	snapshot, err = f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.Contains(t, snapshot.Controllers[0].Report.Pools, "shared-window")
	require.NotContains(t, snapshot.Controllers[0].Report.Pools, "another-credential-view")
}

func TestRuntimeRepoPreviewIsAdvisoryAndBoundToExactGrant(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	request := domain.RuntimePreviewInput{Purpose: "new_launch", RequiredCapabilities: []string{}}

	before, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
	require.NoError(t, err)
	require.False(t, before.LaunchAuthorized)
	require.Empty(t, before.SelectedProfileID, "a binding the receiver has not admitted selects nothing")

	enabled := true
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{Enabled: &enabled, PermittedProfiles: []string{"preferred", "reserve"}})
	require.NoError(t, err)
	after, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
	require.NoError(t, err)
	require.False(t, after.LaunchAuthorized, "preview is explanation only, never launch authority")
	require.NotEmpty(t, after.Trace)

	homeKey := f.worker
	homeKey.AuthWorkspaceID = f.owner
	_, err = f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", homeKey, request)
	require.ErrorContains(t, err, "bound workspace agent key", "no fallback to the home key")
	_, err = f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.reporter, request)
	require.Error(t, err, "another agent's key cannot explain someone else's binding")
	_, err = f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, domain.RuntimePreviewInput{Purpose: "new_launch", RequiredCapabilities: []string{"bad capability!"}})
	require.Error(t, err)
}

func TestRuntimeRepoProvenanceAttestationDrivesExactSHAPreview(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	enabled := true
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{Enabled: &enabled, PermittedProfiles: []string{"preferred", "reserve"}})
	require.NoError(t, err)
	artifact := uuid.New()
	request := domain.RuntimePreviewInput{Purpose: "new_launch", RequiredCapabilities: []string{}, ArtifactID: artifact, ArtifactRevision: "sha-1"}

	unknown, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
	require.NoError(t, err)
	require.Equal(t, "exact_sha_provenance_unavailable", unknown.Reason)

	report := domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: artifact, ArtifactRevision: "sha-1", Complete: true, Authors: []domain.RuntimeAuthor{{AgentID: uuid.New(), ModelDeveloper: "developer-a", ModelFamily: "family-a"}}}
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", f.worker, report), "a receiving worker cannot attest")
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", f.receiverActor, report), "a user cannot attest")
	bad := report
	bad.Authors = nil
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, bad), "attestation without authors is not provenance")
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, report))
	known, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
	require.NoError(t, err)
	require.NotEqual(t, "exact_sha_provenance_unavailable", known.Reason)
	require.False(t, known.LaunchAuthorized)

	// A later attestation can add an author but never drop the first one.
	second := report
	second.Authors = []domain.RuntimeAuthor{{AgentID: uuid.New(), ModelDeveloper: "developer-b", ModelFamily: "family-b"}}
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, second))
	var stored int
	require.NoError(t, f.db.GetContext(ctx, &stored, `SELECT jsonb_array_length(authors) FROM runtime_artifact_provenance WHERE artifact_id=$1`, artifact))
	require.Equal(t, 2, stored)

	// Rotating the reporter grant voids the attestation back to unknown.
	_, err = f.db.ExecContext(ctx, `UPDATE agent_workspace_grants SET api_key_hash='synthetic-rotated-reporter' WHERE agent_id=$1 AND workspace_id=$2`, f.reporter.AgentID, f.owner)
	require.NoError(t, err)
	voided, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
	require.NoError(t, err)
	require.Equal(t, "exact_sha_provenance_unavailable", voided.Reason)
}

func TestRuntimeRepoRefusesInvalidRequests(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	attestation := domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: uuid.New(), ArtifactRevision: "r1", Complete: true, Authors: []domain.RuntimeAuthor{{AgentID: uuid.New(), ModelDeveloper: "developer-a", ModelFamily: "family-a"}}}

	// Nothing saved yet: controller writes and reads find no runtime connection.
	require.ErrorContains(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation), "Runtime connection")
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, domain.RuntimeReport{SchemaVersion: 2, Revision: 1, Status: "applied"}), "Runtime connection")

	// Save refuses malformed input without creating a revision.
	enabled := true
	bad := []RuntimeSave{
		{IfRevision: -1, Enabled: &enabled, Config: f.input.Config},
		{IfRevision: 0, Enabled: &enabled, Config: nil},
		{IfRevision: 0, Enabled: &enabled, Config: json.RawMessage(`{"schema_version":2}`)},
	}
	for _, input := range bad {
		_, err := f.repo.Save(ctx, f.owner, f.ownerActor, input)
		require.Error(t, err)
	}
	_, err := f.repo.Save(ctx, f.owner, RuntimeActor{UserID: f.ownerActor.UserID, Connector: true}, f.input)
	require.Error(t, err, "an OAuth connector cannot administer the catalog")

	// A reporter grant from the receiving workspace is not owner-workspace authority.
	foreign := *f.catalog
	foreign.Controllers = map[string]domain.RuntimeController{}
	for ref, c := range f.catalog.Controllers {
		c.ReporterGrantID = f.grant
		foreign.Controllers[ref] = c
	}
	data, err := json.Marshal(foreign)
	require.NoError(t, err)
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, RuntimeSave{Enabled: &enabled, Config: data})
	require.ErrorContains(t, err, "resource owner workspace")

	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	snapshot, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	_, err = f.repo.Inventory(ctx, f.owner, f.receiverActor)
	require.Error(t, err, "inventory is for the resource owner's admins")

	good := domain.RuntimeReport{SchemaVersion: 2, Revision: 1, Digest: snapshot.Digest, Status: "applied", Capabilities: f.catalog.Controllers["runner-a"].Capabilities, Pools: map[string]domain.RuntimePoolObservation{}}
	mutate := func(change func(*domain.RuntimeReport)) domain.RuntimeReport {
		r := good
		r.Pools = map[string]domain.RuntimePoolObservation{}
		change(&r)
		return r
	}
	observed := time.Now().Add(-time.Minute)
	reports := map[string]domain.RuntimeReport{
		"schema":  mutate(func(r *domain.RuntimeReport) { r.SchemaVersion = 1 }),
		"status":  mutate(func(r *domain.RuntimeReport) { r.Status = "mystery" }),
		"version": mutate(func(r *domain.RuntimeReport) { r.Version = "0.1.3 with spaces" }),
		"unrelated pool": mutate(func(r *domain.RuntimeReport) {
			r.Pools["not-in-catalog"] = domain.RuntimePoolObservation{State: "available", ObservedAt: observed}
		}),
		"future pool": mutate(func(r *domain.RuntimeReport) {
			for name := range f.catalog.Pools {
				r.Pools[name] = domain.RuntimePoolObservation{State: "available", ObservedAt: time.Now().Add(time.Hour)}
				break
			}
		}),
		"unrelated profile": mutate(func(r *domain.RuntimeReport) {
			r.Profiles = map[string]domain.RuntimeModelObservation{"not-a-profile": {Model: "m", ModelDeveloper: "d", ModelFamily: "f", ObservedAt: observed}}
		}),
	}
	for name, report := range reports {
		require.Error(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report), name)
	}
	require.ErrorContains(t, f.repo.Report(ctx, f.owner, "no-such-controller", f.reporter, good), "Runtime controller")
	require.Error(t, f.repo.Report(ctx, f.owner, "runner-a", RuntimeActor{AgentID: f.reporter.AgentID, AuthWorkspaceID: f.owner, Connector: true}, good))
	require.Error(t, f.repo.Attest(ctx, f.owner, "no-such-controller", f.reporter, attestation))
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", RuntimeActor{AgentID: f.reporter.AgentID, AuthWorkspaceID: f.owner, Connector: true}, attestation))

	// Admission and binding reads for refs the catalog does not know.
	input := RuntimeAdmissionInput{Enabled: &enabled, PermittedProfiles: []string{"preferred"}}
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "no-such-binding", f.receiverActor, input)
	require.ErrorContains(t, err, "Runtime binding")
	_, err = f.repo.Binding(ctx, f.owner, f.receiver, "no-such-binding", f.worker)
	require.ErrorContains(t, err, "Runtime binding")
	input.PermittedProfiles = []string{"not-a-profile"}
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, input)
	require.Error(t, err, "cannot admit a profile outside the binding's policy")
}

func TestIntegrationRepoRefusesAgentRuntimeBypass(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	integrations := NewIntegrationRepo(f.db)
	connection, err := integrations.GetByProvider(ctx, f.owner, domain.IntegrationProviderAgentRuntime)
	require.NoError(t, err)
	require.NotNil(t, connection)
	off := false
	require.ErrorContains(t, integrations.Upsert(ctx, &domain.IntegrationConfig{ID: uuid.New(), WorkspaceID: f.owner, Provider: domain.IntegrationProviderAgentRuntime, Config: json.RawMessage(`{}`), IsActive: true}), "versioned runtime API")
	_, err = integrations.Update(ctx, connection.ID, domain.UpdateIntegrationInput{IsActive: &off})
	require.ErrorContains(t, err, "versioned runtime API")
	require.ErrorContains(t, integrations.Delete(ctx, connection.ID), "versioned runtime API")
	// The extension switch flips the active flag and records it as a catalog
	// revision with the same config; it needs the acting user for that.
	require.True(t, connection.IsActive)
	require.ErrorContains(t, integrations.SetActive(ctx, connection.ID, false), "signed-in user")
	unchanged, err := integrations.GetByID(ctx, connection.ID)
	require.NoError(t, err)
	require.True(t, unchanged.IsActive, "a refused switch changes nothing")
	authored := WithRuntimeAuthor(ctx, f.ownerActor.UserID)
	require.NoError(t, integrations.SetActive(authored, connection.ID, false))
	flipped, err := integrations.GetByID(ctx, connection.ID)
	require.NoError(t, err)
	require.False(t, flipped.IsActive)
	require.JSONEq(t, string(connection.Config), string(flipped.Config))
	require.NoError(t, integrations.SetActive(authored, connection.ID, true))
	still, err := integrations.GetByID(ctx, connection.ID)
	require.NoError(t, err)
	require.True(t, still.IsActive)
}

// The switch is what controllers see: it appends a revision with the same
// digest and the new enabled; switching to the current state appends nothing.
// A catalog save carries the current state and never changes it.
func TestRuntimeRepoSwitchAppendsRevision(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	first, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	require.True(t, first.Enabled, "the connection the first save creates starts on")

	// PUT enabled:false on an enabled Runner is ignored.
	off := false
	f.input.IfRevision, f.input.Enabled = 1, &off
	saved, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	require.True(t, saved.Enabled)
	require.False(t, saved.DrainRequested)
	inventory, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.True(t, inventory.Enabled)
	desired, err := f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.NoError(t, err)
	require.EqualValues(t, 2, desired.Revision)
	require.True(t, desired.Enabled)
	require.False(t, desired.DrainRequested)

	f.runnerSwitch(t, false)
	drained, err := f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.NoError(t, err)
	require.EqualValues(t, 3, drained.Revision)
	require.Equal(t, desired.Digest, drained.Digest)
	require.False(t, drained.Enabled)
	require.True(t, drained.DrainRequested)
	history, err := f.repo.Revisions(ctx, f.owner, f.ownerActor, 10)
	require.NoError(t, err)
	require.Len(t, history.Revisions, 3)
	require.Equal(t, f.ownerActor.UserID, history.Revisions[0].AuthorID)
	require.False(t, history.Revisions[0].Enabled)

	f.runnerSwitch(t, false)
	history, err = f.repo.Revisions(ctx, f.owner, f.ownerActor, 10)
	require.NoError(t, err)
	require.Len(t, history.Revisions, 3, "switching to the current state appends nothing")

	// A save while off stays off, whatever enabled says.
	on := true
	f.input.IfRevision, f.input.Enabled = 3, &on
	saved, err = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	require.False(t, saved.Enabled)
	require.True(t, saved.DrainRequested)
}

// Restore saves a stored revision's catalog as the next revision, through the
// same CAS as Save.
func TestRuntimeRepoRestore(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	first, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	edited := *f.catalog
	edited.Controllers = maps.Clone(f.catalog.Controllers)
	c := edited.Controllers["runner-a"]
	c.Host = "moved-host"
	edited.Controllers["runner-a"] = c
	data, err := json.Marshal(edited)
	require.NoError(t, err)
	second, err := f.repo.Save(ctx, f.owner, f.ownerActor, RuntimeSave{IfRevision: 1, Config: data})
	require.NoError(t, err)
	require.NotEqual(t, first.Digest, second.Digest)

	_, err = f.repo.Restore(ctx, f.owner, f.ownerActor, RuntimeRestore{IfRevision: 1, Revision: 1})
	require.ErrorContains(t, err, "revision changed", "stale if_revision")
	_, err = f.repo.Restore(ctx, f.owner, f.ownerActor, RuntimeRestore{IfRevision: 2, Revision: 7})
	require.ErrorContains(t, err, "Runtime revision")
	_, err = f.repo.Restore(ctx, f.owner, f.receiverActor, RuntimeRestore{IfRevision: 2, Revision: 1})
	require.Error(t, err, "restore is for the resource owner's admins")

	restored, err := f.repo.Restore(ctx, f.owner, f.ownerActor, RuntimeRestore{IfRevision: 2, Revision: 1})
	require.NoError(t, err)
	require.EqualValues(t, 3, restored.Revision)
	require.Equal(t, first.Digest, restored.Digest)
	desired, err := f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.NoError(t, err)
	require.Equal(t, first.Digest, desired.Digest)
	require.Equal(t, "cred:prepared-preferred", desired.Catalog.Accounts["preferred"].CredentialRef)
}

func TestRuntimeRepoDesiredIsExactReporterOnly(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.ErrorContains(t, err, "Runtime controller", "no connection yet")
	snapshot, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)

	view, err := f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.NoError(t, err)
	require.Equal(t, snapshot.Digest, view.Digest)
	require.EqualValues(t, 1, view.Revision)
	require.True(t, view.Enabled)
	require.False(t, view.DrainRequested)
	require.Equal(t, "cred:prepared-preferred", view.Catalog.Accounts["preferred"].CredentialRef)
	require.Len(t, view.Catalog.Profiles, 2)
	require.Contains(t, view.Catalog.Pools, "shared-window")

	_, err = f.repo.Desired(ctx, f.owner, "runner-a", f.ownerActor)
	require.ErrorContains(t, err, "exact owner-workspace", "a user is refused")
	connector := f.reporter
	connector.Connector = true
	_, err = f.repo.Desired(ctx, f.owner, "runner-a", connector)
	require.Error(t, err)
	otherWS := f.reporter
	otherWS.AuthWorkspaceID = f.receiver
	_, err = f.repo.Desired(ctx, f.owner, "runner-a", otherWS)
	require.Error(t, err)
	_, err = f.repo.Desired(ctx, f.owner, "runner-a", RuntimeActor{AgentID: f.worker.AgentID, AuthWorkspaceID: f.owner})
	require.ErrorContains(t, err, "exact workspace grant", "another key is refused")
	_, err = f.repo.Desired(ctx, f.owner, "unknown", f.reporter)
	require.ErrorContains(t, err, "Runtime controller")

	f.runnerSwitch(t, false)
	view, err = f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.NoError(t, err)
	require.EqualValues(t, 2, view.Revision)
	require.True(t, view.DrainRequested)
}

// The rename agent_runtime -> runner is a later migration; until it runs, and
// after it, the catalog must be found under either provider name, and a save
// must not create a second connection row next to a renamed one.
func TestRuntimeRepoFindsConnectionUnderRunnerName(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)

	_, err = f.db.ExecContext(ctx, `UPDATE integration_configs SET provider='runner' WHERE workspace_id=$1 AND provider='agent_runtime'`, f.owner)
	require.NoError(t, err)

	again := f.input
	again.IfRevision = 1
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, again)
	require.NoError(t, err, "the renamed row must be the one the compare-and-swap runs against")

	var rows int
	require.NoError(t, f.db.GetContext(ctx, &rows, `SELECT count(*) FROM integration_configs WHERE workspace_id=$1 AND provider IN ('runner','agent_runtime')`, f.owner))
	require.Equal(t, 1, rows)

	integrations := NewIntegrationRepo(f.db)
	connection, err := integrations.GetByProvider(ctx, f.owner, domain.IntegrationProviderRunner)
	require.NoError(t, err)
	require.NotNil(t, connection)
	require.ErrorContains(t, integrations.Delete(ctx, connection.ID), "versioned runtime API")
}

// The unique index is per provider name, so creators under the two names must
// be serialized by the shared advisory lock. A held lock makes that observable
// without relying on a lucky interleaving: both writers wait for it, and once it
// is released exactly one connection row exists.
func TestRunnerConnectionCreatorsWaitForSharedLock(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	integrations := NewIntegrationRepo(f.db)

	holder, err := f.db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	require.NoError(t, lockRunnerConnection(ctx, holder, f.owner))

	done := make(chan string, 2)
	go func() {
		_, _ = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
		done <- "save"
	}()
	go func() {
		now := time.Now()
		_, _ = integrations.InsertIfAbsent(ctx, &domain.IntegrationConfig{ID: uuid.New(), WorkspaceID: f.owner, Provider: domain.IntegrationProviderRunner, Config: []byte(`{}`), IsActive: true, CreatedAt: now, UpdatedAt: now})
		done <- "insert"
	}()

	select {
	case who := <-done:
		t.Fatalf("%s finished while the Runner connection lock was held", who)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, holder.Commit())
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("writer did not resume after the lock was released")
		}
	}

	var rows int
	require.NoError(t, f.db.GetContext(ctx, &rows, `SELECT count(*) FROM integration_configs WHERE workspace_id=$1 AND provider IN ('runner','agent_runtime')`, f.owner))
	require.Equal(t, 1, rows, "one Runner connection per workspace whichever name created it")
}

// The editor sends back the redacted Inventory catalog: accounts keep their
// stored credential_ref, a brand-new account without one is refused, and
// every save shows up in Revisions with its author.
func TestRuntimeRepoSaveKeepsRedactedCredentialRefsAndListsRevisions(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	empty, err := f.repo.Revisions(ctx, f.owner, f.ownerActor, 50)
	require.NoError(t, err)
	require.False(t, empty.Managed, "no connection yet")
	require.Empty(t, empty.Revisions)
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	snapshot, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)

	edited := *snapshot.Catalog
	edited.Pools = maps.Clone(snapshot.Catalog.Pools)
	var poolRef string
	for ref := range edited.Pools {
		poolRef = ref
		break
	}
	pool := edited.Pools[poolRef]
	pool.MaxConcurrency++
	edited.Pools[poolRef] = pool
	data, err := json.Marshal(edited)
	require.NoError(t, err)
	enabled := true
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, RuntimeSave{IfRevision: snapshot.Revision, Enabled: &enabled, Config: data})
	require.NoError(t, err, "a redacted catalog is accepted")

	var stored []byte
	require.NoError(t, f.db.GetContext(ctx, &stored, `SELECT r.config FROM runtime_catalog_revisions r JOIN integration_configs i ON i.id=r.integration_id WHERE i.workspace_id=$1 ORDER BY r.revision DESC LIMIT 1`, f.owner))
	saved, err := domain.ParseRuntimeCatalog(stored)
	require.NoError(t, err)
	for ref, account := range f.catalog.Accounts {
		require.Equal(t, account.CredentialRef, saved.Accounts[ref].CredentialRef, "account %s keeps its credential_ref", ref)
	}
	require.Equal(t, pool.MaxConcurrency, saved.Pools[poolRef].MaxConcurrency)

	edited.Accounts = maps.Clone(snapshot.Catalog.Accounts)
	edited.Accounts["brand-new"] = domain.RuntimeAccount{Provider: "provider-a", QuotaPoolsByMode: map[string][]string{"api": {poolRef}}}
	data, err = json.Marshal(edited)
	require.NoError(t, err)
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, RuntimeSave{IfRevision: snapshot.Revision + 1, Enabled: &enabled, Config: data})
	require.ErrorContains(t, err, "invalid runtime catalog", "a new account has no stored reference to inherit")

	listed, err := f.repo.Revisions(ctx, f.owner, f.ownerActor, 50)
	require.NoError(t, err)
	require.True(t, listed.Managed)
	revisions := listed.Revisions
	require.Len(t, revisions, 2)
	require.EqualValues(t, 2, revisions[0].Revision, "newest first")
	require.Equal(t, f.ownerActor.UserID, revisions[0].AuthorID)
	require.NotEmpty(t, revisions[0].AuthorName)
	limited, err := f.repo.Revisions(ctx, f.owner, f.ownerActor, 1)
	require.NoError(t, err)
	require.Len(t, limited.Revisions, 1)
	_, err = f.repo.Revisions(ctx, f.owner, f.receiverActor, 50)
	require.Error(t, err, "another workspace's admin cannot read the history")
}

// A controller's version is the Installed version of the runner extension, not
// the catalog entry's: Update moves Installed, and every read of the catalog
// follows it without a new revision. Without the extension the entry stands.
func TestRuntimeRepoControllerVersionFollowsInstalledRunner(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	clearInstalledRunner(t, f.db)
	saved, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	require.Equal(t, "v2", saved.Catalog.Controllers["runner-a"].Version, "no extension: the catalog entry stands")

	_, err = f.db.ExecContext(ctx, `INSERT INTO installed_extensions (extension_id,version,manifest,source,trust_level)
		VALUES ($1,'0.1.2','{}','catalog','verified')`, domain.RunnerExtensionID)
	require.NoError(t, err)
	// Update 0.1.2 -> 0.1.8 through Updates touches only the installed row.
	_, err = f.db.ExecContext(ctx, `UPDATE installed_extensions SET version='0.1.8', previous_version='0.1.2' WHERE extension_id=$1`, domain.RunnerExtensionID)
	require.NoError(t, err)

	inventory, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.Equal(t, "0.1.8", inventory.Catalog.Controllers["runner-a"].Version)
	require.Equal(t, saved.Revision, inventory.Revision, "no new revision is written for an update")
	desired, err := f.repo.Desired(ctx, f.owner, "runner-a", f.reporter)
	require.NoError(t, err)
	require.Equal(t, "0.1.8", desired.Controller.Version)
	resaved, err := f.repo.Save(ctx, f.owner, f.ownerActor, RuntimeSave{Enabled: f.input.Enabled, Config: f.input.Config, IfRevision: saved.Revision})
	require.NoError(t, err)
	require.Equal(t, "0.1.8", resaved.Catalog.Controllers["runner-a"].Version)
}

// clearInstalledRunner removes the instance-wide runner extension row for the
// test and puts back whatever row was there before, so a DB that had the
// extension installed keeps it.
func clearInstalledRunner(t *testing.T, db *sqlx.DB) {
	t.Helper()
	ctx := context.Background()
	var saved []byte
	err := db.GetContext(ctx, &saved, `SELECT row_to_json(ie)::text FROM installed_extensions ie WHERE extension_id=$1`, domain.RunnerExtensionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, `DELETE FROM installed_extensions WHERE extension_id=$1`, domain.RunnerExtensionID)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = db.ExecContext(ctx, `DELETE FROM installed_extensions WHERE extension_id=$1`, domain.RunnerExtensionID)
		if saved != nil {
			_, err := db.ExecContext(ctx, `INSERT INTO installed_extensions SELECT * FROM json_populate_record(NULL::installed_extensions, $1::json)`, string(saved))
			if err != nil {
				t.Errorf("restore installed %s: %v", domain.RunnerExtensionID, err)
			}
		}
	})
}

// A Runner switched on before any save holds `{}` and no revision. The forms must open
// on it (an empty valid catalog), the first save at if_revision 0 must go through and
// start the history, and an existing catalog must never be replaced by the empty one.
func TestRuntimeRepoFirstEnableOpensEmptyCatalogAndKeepsCAS(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.db.ExecContext(ctx, `INSERT INTO integration_configs(id,workspace_id,provider,config,is_active) VALUES ($1,$2,'runner','{}'::jsonb,true)`, uuid.New(), f.owner)
	require.NoError(t, err)

	snap, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err, "a first-enabled Runner must read as an empty catalog, not fail")
	require.Equal(t, "managed", snap.Mode)
	require.True(t, snap.Enabled)
	require.EqualValues(t, 0, snap.Revision)
	require.Empty(t, snap.Catalog.Accounts)

	first, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err, "the first save runs against revision 0")
	require.EqualValues(t, 1, first.Revision)
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.Error(t, err, "a stale if_revision must still conflict")

	again, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	require.EqualValues(t, 1, again.Revision)
	require.NotEmpty(t, again.Catalog.Accounts, "the saved catalog is what is read, never the empty one")

	_, err = f.db.ExecContext(ctx, `UPDATE integration_configs SET config='{"bogus":1}'::jsonb WHERE workspace_id=$1`, f.owner)
	require.NoError(t, err)
	_, err = f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.Error(t, err, "a corrupted catalog still fails loudly")
}

// `{}` after a save is corruption, not a first enable: it must not be read as an empty
// catalog (which the UI could then save over the history).
func TestRuntimeRepoEmptyConfigAfterSaveStaysCorrupted(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.db.ExecContext(ctx, `INSERT INTO integration_configs(id,workspace_id,provider,config,is_active) VALUES ($1,$2,'runner','{}'::jsonb,true)`, uuid.New(), f.owner)
	require.NoError(t, err)
	_, err = f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)

	_, err = f.db.ExecContext(ctx, `UPDATE integration_configs SET config='{}'::jsonb WHERE workspace_id=$1`, f.owner)
	require.NoError(t, err)
	_, err = f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.Error(t, err, "revision>0 with config={} must stay a detectable corruption")
}

// An external author's class survives Attest → Preview in Postgres: unmodeled
// under qa.mode=prefer is a compromise, a later receipt makes the pick
// independent, and a repeated unmodeled attestation cannot erase that model.
func TestRuntimeRepoExternalAuthorClassRoundtrip(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	b := f.catalog.Bindings["worker-b"]
	b.Policy.QA.Mode = "prefer"
	f.catalog.Bindings["worker-b"] = b
	data, err := json.Marshal(f.catalog)
	require.NoError(t, err)
	f.input.Config = data
	snapshot, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	enabled := true
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{Enabled: &enabled, PermittedProfiles: []string{"preferred", "reserve"}})
	require.NoError(t, err)
	observed := time.Now().Add(-time.Second)
	pools := map[string]domain.RuntimePoolObservation{}
	for ref := range f.catalog.Pools {
		pools[ref] = domain.RuntimePoolObservation{State: "available", Verified: true, ObservedAt: observed}
	}
	require.NoError(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, domain.RuntimeReport{SchemaVersion: 2, Revision: snapshot.Revision, Digest: snapshot.Digest, Status: "applied", Capabilities: f.catalog.Controllers["runner-a"].Capabilities, Pools: pools,
		Profiles: map[string]domain.RuntimeModelObservation{
			"preferred": {Model: "model-a", ModelDeveloper: "developer-a", ModelFamily: "family-a", ObservedAt: observed},
			"reserve":   {Model: "model-b", ModelDeveloper: "developer-b", ModelFamily: "family-b", ObservedAt: observed},
		}}))

	for _, class := range []string{domain.RuntimeAuthorClassOffHost, domain.RuntimeAuthorClassHuman} {
		t.Run(class, func(t *testing.T) {
			artifact := uuid.New()
			request := domain.RuntimePreviewInput{Purpose: "new_launch", RequiredCapabilities: []string{}, ArtifactID: artifact, ArtifactRevision: "sha-1"}
			author := uuid.New()
			unmodeled := domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: artifact, ArtifactRevision: "sha-1", Complete: true, Authors: []domain.RuntimeAuthor{{AgentID: author, AuthorClass: class}}}
			stored := func() []domain.RuntimeAuthor {
				var raw []byte
				require.NoError(t, f.db.GetContext(ctx, &raw, `SELECT authors FROM runtime_artifact_provenance WHERE artifact_id=$1`, artifact))
				var authors []domain.RuntimeAuthor
				require.NoError(t, json.Unmarshal(raw, &authors))
				return authors
			}

			require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, unmodeled))
			require.Equal(t, []domain.RuntimeAuthor{{AgentID: author, AuthorClass: class}}, stored())
			compromise, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
			require.NoError(t, err)
			require.NotEmpty(t, compromise.SelectedProfileID)
			require.Equal(t, "profile_available", compromise.Reason)
			require.Equal(t, "prefer", compromise.QAMode)
			require.True(t, compromise.QACompromise)

			receipt := unmodeled
			receipt.Authors = []domain.RuntimeAuthor{{AgentID: author, AuthorClass: class, ModelDeveloper: "developer-a", ModelFamily: "family-a"}}
			require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, receipt))
			require.Equal(t, receipt.Authors, stored(), "the receipt replaces the unknown model")
			independent, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
			require.NoError(t, err)
			require.Equal(t, "reserve", independent.SelectedProfileID)
			require.Equal(t, "independent_reviewer_available", independent.Reason)
			require.False(t, independent.QACompromise)

			require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, unmodeled))
			require.Equal(t, receipt.Authors, stored(), "a repeated unmodeled attestation keeps the known model")
			again, err := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, request)
			require.NoError(t, err)
			require.Equal(t, "independent_reviewer_available", again.Reason)
			require.False(t, again.QACompromise)
		})
	}
}

func TestRuntimeRepoAttestValidatesAuthorClass(t *testing.T) {
	f := seedRuntime(t)
	ctx := context.Background()
	_, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)
	attest := func(author domain.RuntimeAuthor) error {
		return f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: uuid.New(), ArtifactRevision: "sha-1", Complete: true, Authors: []domain.RuntimeAuthor{author}})
	}
	for _, class := range []string{domain.RuntimeAuthorClassOffHost, domain.RuntimeAuthorClassHuman} {
		require.NoError(t, attest(domain.RuntimeAuthor{AgentID: uuid.New(), AuthorClass: class}), class+" without model")
		require.NoError(t, attest(domain.RuntimeAuthor{AgentID: uuid.New(), AuthorClass: class, ModelDeveloper: "developer-a", ModelFamily: "family-a"}), class+" with model")
		require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: uuid.New(), AuthorClass: class, ModelDeveloper: "developer-a"}), "invalid provenance attestation", "half a model")
		require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: uuid.New(), AuthorClass: class, ModelFamily: "family-a"}), "invalid provenance attestation", "half a model")
		require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: uuid.New(), AuthorClass: class, ModelDeveloper: "bad ref!", ModelFamily: "family-a"}), "invalid provenance attestation")
		require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: uuid.Nil, AuthorClass: class}), "invalid provenance attestation")
		// The worker is bound to a controller: it is a controller lane.
		require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: f.worker.AgentID, AuthorClass: class}), "invalid provenance attestation", "bound lane spoofing "+class)
		require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: f.worker.AgentID, AuthorClass: class, ModelDeveloper: "developer-a", ModelFamily: "family-a"}), "invalid provenance attestation", "bound lane spoofing "+class)
	}
	require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: uuid.New(), AuthorClass: "robot", ModelDeveloper: "developer-a", ModelFamily: "family-a"}), "invalid provenance attestation")
	require.ErrorContains(t, attest(domain.RuntimeAuthor{AgentID: uuid.New()}), "invalid provenance attestation", "a controller lane names its model")
	require.NoError(t, attest(domain.RuntimeAuthor{AgentID: f.worker.AgentID, ModelDeveloper: "developer-a", ModelFamily: "family-a"}), "the bound lane attests as itself")
	// The bound-agent check never answers an ungranted caller.
	err = f.repo.Attest(ctx, f.owner, "runner-a", f.worker, domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: uuid.New(), ArtifactRevision: "sha-1", Complete: true, Authors: []domain.RuntimeAuthor{{AgentID: f.worker.AgentID, AuthorClass: domain.RuntimeAuthorClassOffHost}}})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "invalid provenance attestation")
}
