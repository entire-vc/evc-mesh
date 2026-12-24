package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestRuntimeOpsPrechangeReservationHTTP(t *testing.T) {
	f := newRuntimeHTTP(t)
	ctx := t.Context()
	post, get := http.MethodPost, http.MethodGet
	admin := map[string]string{"X-Test-User": f.ownerUser.String()}
	receiver := map[string]string{"X-Test-User": f.receiverUser.String()}
	reporter := map[string]string{"X-Test-Agent": f.reporter.String(), "X-Test-Agent-Workspace": f.owner.String()}
	assignee, assigneeGrant := seedRuntimeAgent(t, f.db, f.receiver)
	reviewer, reviewerGrant, reviewerAPIKey := registerRuntimeTestAgent(t, f, "Native SHIP reviewer")
	agentHeaders := func(id uuid.UUID) map[string]string {
		return map[string]string{"X-Test-Agent": id.String(), "X-Test-Agent-Workspace": f.receiver.String()}
	}
	ownerKey, reviewerKey := agentHeaders(assignee), agentHeaders(reviewer)
	query := "?resource_owner_workspace_id=" + f.owner.String()
	bindings := "/workspaces/" + f.receiver.String() + "/runtime/bindings/"
	ownerBinding, reviewBinding := bindings+"source-owner", bindings+"worker-b"
	assignments, reservations := reviewBinding+"/ops-prechange-assignments", reviewBinding+"/reservations"
	call := func(method, path string, input any, who map[string]string, status int, reason string, output any) {
		t.Helper()
		body, err := json.Marshal(input)
		require.NoError(t, err)
		code, _, raw := f.do(method, path, string(body), who)
		require.Equal(t, status, code, raw)
		if reason != "" {
			require.Contains(t, raw, reason)
		}
		if output != nil {
			require.NoError(t, json.Unmarshal([]byte(raw), output), raw)
		}
	}

	catalog, err := domain.ParseRuntimeCatalog(f.catalog)
	require.NoError(t, err)
	for name, pool := range catalog.Pools {
		pool.MaxConcurrency = 50
		catalog.Pools[name] = pool
	}
	binding := catalog.Bindings["worker-b"]
	binding.Binding = domain.RuntimeIdentity{AgentID: reviewer, WorkspaceID: f.receiver, GrantID: reviewerGrant}
	catalog.Bindings["worker-b"] = binding
	binding.Binding = domain.RuntimeIdentity{AgentID: assignee, WorkspaceID: f.receiver, GrantID: assigneeGrant}
	catalog.Bindings["source-owner"] = binding
	call(http.MethodPut, "/workspaces/"+f.owner.String()+"/runtime", map[string]any{
		"if_revision": 0, "enabled": true, "config": catalog,
	}, admin, http.StatusOK, "", nil)
	for _, path := range []string{ownerBinding, reviewBinding} {
		call(http.MethodPut, path+"/admission"+query, map[string]any{
			"if_revision": 0, "enabled": true, "permitted_profiles": []string{"preferred", "reserve"},
		}, receiver, http.StatusOK, "", nil)
	}
	var view repository.RuntimeBindingView
	call(get, reviewBinding+query, nil, reviewerKey, http.StatusOK, "", &view)
	require.True(t, view.OpsPrechangeReservationV1)
	call(post, "/workspaces/"+f.owner.String()+"/runtime/controllers/runner-a/report", domain.RuntimeReport{
		SchemaVersion: 2, Revision: view.Revision, Digest: view.Digest, Status: "applied",
		Capabilities: f.capabilities, Pools: map[string]domain.RuntimePoolObservation{},
	}, reporter, http.StatusOK, "", nil)
	_, err = f.db.Exec(`UPDATE agents SET max_concurrent_tasks=2 WHERE id IN ($1,$2)`, assignee, reviewer)
	require.NoError(t, err)

	project := &domain.Project{ID: uuid.New(), WorkspaceID: f.receiver, Name: "Ops prechange", Slug: "rt-ops-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, postgres.NewProjectRepo(f.db).Create(ctx, project))
	status := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Name: "In progress", Slug: "in-progress", Category: domain.StatusCategoryInProgress, IsDefault: true, Color: "#000000"}
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(ctx, status))
	task := &domain.Task{
		ID: uuid.New(), ProjectID: project.ID, StatusID: status.ID, Title: "Independent runtime review",
		AssigneeID: &assignee, AssigneeType: domain.AssigneeTypeAgent, Priority: domain.PriorityMedium,
		Labels: []string{"kind:ops"}, CreatedBy: assignee, CreatedByType: domain.ActorTypeAgent,
	}
	taskRepo := postgres.NewTaskRepo(f.db)
	require.NoError(t, taskRepo.Create(ctx, task, nil))
	ownerRequest := uuid.New()
	const ownerGeneration = 17
	_, err = f.db.Exec(`UPDATE tasks SET human_gate=true,checked_out_by=$2,checkout_expires=now()+interval '1 hour',
 checkout_generation=$3,checkout_request_id=$4,checkout_session_id=$5,checkout_token=$6,checkout_acquired_at=now() WHERE id=$1`,
		task.ID, assignee, ownerGeneration, ownerRequest, uuid.New(), uuid.New())
	require.NoError(t, err)
	before, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, before.HumanGate)

	assignment := domain.RuntimeOpsPrechangeInput{TaskID: task.ID, ReviewerID: reviewer, ProfileID: "preferred", RequestID: uuid.New()}
	otherAgent, _ := seedRuntimeAgent(t, f.db, f.receiver)
	call(post, assignments+query, assignment, agentHeaders(otherAgent), http.StatusForbidden, "ops_prechange_source_owner_required", nil)
	self := assignment
	self.ReviewerID = assignee
	call(post, assignments+query, self, ownerKey, http.StatusForbidden, "ops_prechange_requires_independent_reviewer", nil)
	call(post, assignments+query, assignment, receiver, http.StatusForbidden, "", nil)
	checkout := assignment
	checkout.RequestID = ownerRequest
	call(post, assignments+query, checkout, ownerKey, http.StatusConflict, "ops_prechange_source_unavailable", nil)
	var authorized, replayed domain.RuntimeOpsPrechangeAssignment
	call(post, assignments+query, assignment, ownerKey, http.StatusOK, "", &authorized)
	call(post, assignments+query, assignment, ownerKey, http.StatusOK, "", &replayed)
	require.Equal(t, authorized, replayed)
	require.Equal(t, assignee, authorized.OwnerID)
	require.Equal(t, assignment.TaskID, authorized.TaskID)
	require.Equal(t, assignment.ReviewerID, authorized.ReviewerID)
	require.Equal(t, assignment.ProfileID, authorized.ProfileID)
	require.Equal(t, assignment.RequestID, authorized.RequestID)
	require.Positive(t, authorized.Generation)

	poolDigest := func(profile string) string {
		t.Helper()
		pools, ok := catalog.RuntimeProfilePools(f.owner, profile)
		require.True(t, ok)
		return domain.RuntimePoolSetDigest(pools)
	}
	acquire := domain.RuntimeAcquireInput{
		IdempotencyKey: "ops-review", ProfileID: assignment.ProfileID, TaskID: task.ID,
		CheckoutRequestID: &authorized.RequestID, CheckoutGeneration: authorized.Generation, OpsPrechange: true,
		WorkerRef: "review", ExpectedCatalogRevision: view.Revision, ExpectedCatalogDigest: view.Digest,
		ExpectedAdmissionRevision: view.Admission.Revision, ExpectedProfileRevision: domain.RuntimeProfileRevision(view.Revision),
		ExpectedPoolSetDigest: poolDigest(assignment.ProfileID), TTLSeconds: 60,
	}
	ownerAcquire := acquire
	ownerAcquire.OpsPrechange, ownerAcquire.CheckoutRequestID, ownerAcquire.CheckoutGeneration = false, &ownerRequest, ownerGeneration
	ownerAcquire.WorkerRef, ownerAcquire.IdempotencyKey = "owner", "owner"
	var writer domain.RuntimeReservation
	call(post, ownerBinding+"/reservations"+query, ownerAcquire, ownerKey, http.StatusCreated, "", &writer)

	badRequest := uuid.New()
	for _, test := range []struct {
		name   string
		change func(*domain.RuntimeAcquireInput)
	}{
		{"owner checkout", func(in *domain.RuntimeAcquireInput) {
			in.CheckoutRequestID, in.CheckoutGeneration = &ownerRequest, ownerGeneration
		}},
		{"generation", func(in *domain.RuntimeAcquireInput) { in.CheckoutGeneration++ }},
		{"request", func(in *domain.RuntimeAcquireInput) { in.CheckoutRequestID = &badRequest }},
		{"profile", func(in *domain.RuntimeAcquireInput) {
			in.ProfileID, in.ExpectedPoolSetDigest = "reserve", poolDigest("reserve")
		}},
	} {
		t.Log(test.name)
		refused := acquire
		test.change(&refused)
		call(post, reservations+query, refused, reviewerKey, http.StatusForbidden, "ops_prechange_assignment_mismatch", nil)
	}
	call(post, reservations+query, ownerAcquire, reviewerKey, http.StatusConflict, "writer_lease_mismatch", nil)
	call(post, ownerBinding+"/reservations"+query, acquire, ownerKey, http.StatusForbidden, "ops_prechange_assignment_mismatch", nil)

	var reserved domain.RuntimeReservation
	call(post, reservations+query, acquire, reviewerKey, http.StatusCreated, "", &reserved)
	require.Equal(t, domain.RuntimeReservationReserved, reserved.State)
	require.Equal(t, task.ID, reserved.TaskID)
	require.Equal(t, &assignee, reserved.OpsPrechangeOwnerID)
	require.Equal(t, reviewer, reserved.AgentID)
	require.Equal(t, assignment.ProfileID, reserved.ProfileID)
	require.Equal(t, acquire.CheckoutRequestID, reserved.CheckoutRequestID)
	require.Equal(t, acquire.CheckoutGeneration, reserved.CheckoutGeneration)
	route := reservations + "/" + reserved.ReservationID.String()
	readReservation := func(path string, key map[string]string, expected domain.RuntimeReservation) {
		t.Helper()
		var got domain.RuntimeReservation
		call(get, path+query, nil, key, http.StatusOK, "", &got)
		require.Equal(t, expected, got)
	}
	readReservation(route, reviewerKey, reserved)
	ownerRoute := ownerBinding + "/reservations/" + writer.ReservationID.String()
	readReservation(ownerRoute, ownerKey, writer)

	consume := domain.RuntimeConsumeInput{
		Fence: reserved.Fence, CheckoutRequestID: acquire.CheckoutRequestID, CheckoutGeneration: acquire.CheckoutGeneration,
		RunLeaseSeconds: 60,
	}
	wrongConsume := consume
	wrongConsume.CheckoutRequestID = &badRequest
	call(post, route+"/consume"+query, wrongConsume, reviewerKey, http.StatusConflict, "fence_mismatch", nil)
	wrongConsume.CheckoutRequestID = nil
	call(post, route+"/consume"+query, wrongConsume, reviewerKey, http.StatusConflict, "fence_mismatch", nil)
	call(post, route+"/consume"+query, consume, ownerKey, http.StatusForbidden, "", nil)
	var consumed domain.RuntimeReservation
	call(post, route+"/consume"+query, consume, reviewerKey, http.StatusOK, "", &consumed)
	require.Equal(t, domain.RuntimeReservationConsumed, consumed.State)
	require.NotNil(t, consumed.ConsumeReceipt)
	require.NotEqual(t, uuid.Nil, consumed.ConsumeReceipt.ReceiptID)
	readReservation(route, reviewerKey, consumed)

	renew := domain.RuntimeRenewInput{
		Fence: reserved.Fence, CheckoutRequestID: acquire.CheckoutRequestID, CheckoutGeneration: acquire.CheckoutGeneration,
		RunLeaseSeconds: 120,
	}
	wrongRenew := renew
	wrongRenew.CheckoutGeneration++
	call(post, route+"/renew"+query, wrongRenew, reviewerKey, http.StatusConflict, "writer_mismatch", nil)
	var renewed domain.RuntimeReservation
	call(post, route+"/renew"+query, renew, reviewerKey, http.StatusOK, "", &renewed)
	require.Equal(t, consumed.ConsumeReceipt.ReceiptID, renewed.ConsumeReceipt.ReceiptID)
	require.True(t, renewed.ExpiresAt.After(consumed.ExpiresAt))
	readReservation(route, reviewerKey, renewed)

	// A lapse fences execution even while its slots remain occupied.
	_, err = f.db.Exec(`UPDATE runtime_reservations SET expires_at=now()-interval '1 minute' WHERE id=$1`, reserved.ReservationID)
	require.NoError(t, err)
	call(post, route+"/consume"+query, consume, reviewerKey, http.StatusGone, "ops_prechange_run_lease_expired", nil)
	call(post, route+"/renew"+query, renew, reviewerKey, http.StatusGone, "ops_prechange_run_lease_expired", nil)
	var claims int
	require.NoError(t, f.db.Get(&claims, `SELECT count(*) FROM runtime_reservation_pool_claims WHERE reservation_id=$1`, reserved.ReservationID))
	require.Positive(t, claims)
	release := domain.RuntimeReleaseInput{
		Fence: reserved.Fence, CheckoutRequestID: acquire.CheckoutRequestID, CheckoutGeneration: acquire.CheckoutGeneration,
		Stopped: true, Proof: domain.RuntimeReleaseProof{Kind: domain.RuntimeProofNoChild},
	}
	completion := newOpsPrechangeCompletionTest(t, f, route, query, ownerKey, reserved, admin, reviewerAPIKey)
	completion.checkUnreleased()
	wrongRelease := release
	wrongRelease.CheckoutRequestID = &ownerRequest
	call(post, route+"/release"+query, wrongRelease, reviewerKey, http.StatusConflict, "writer_mismatch", nil)
	call(post, route+"/release"+query, release, ownerKey, http.StatusNotFound, "", nil)
	var released domain.RuntimeReservation
	call(post, route+"/release"+query, release, reviewerKey, http.StatusOK, "", &released)
	require.Equal(t, domain.RuntimeReservationReleased, released.State)
	require.NotNil(t, released.ReleaseReceipt)
	readReservation(route, reviewerKey, released)
	require.NoError(t, f.db.Get(&claims, `SELECT count(*) FROM runtime_reservation_pool_claims WHERE reservation_id=$1`, reserved.ReservationID))
	require.Zero(t, claims)
	call(post, route+"/consume"+query, consume, reviewerKey, http.StatusGone, "reservation_released", nil)
	var acquireReplay domain.RuntimeReservation
	call(post, reservations+query, acquire, reviewerKey, http.StatusOK, "", &acquireReplay)
	require.Equal(t, released, acquireReplay)
	acquire.IdempotencyKey = "reuse"
	call(post, reservations+query, acquire, reviewerKey, http.StatusConflict, "ops_prechange_assignment_used", nil)

	after, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	// Legacy checkout activity is projected with a fresh observation time on each read.
	before.RuntimeState, after.RuntimeState = nil, nil
	require.Equal(t, before, after, "review does not change the source owner, stage, gate or checkout")
	readReservation(ownerRoute, ownerKey, writer)

	ownerRelease := domain.RuntimeReleaseInput{
		Fence: writer.Fence, CheckoutRequestID: &ownerRequest, CheckoutGeneration: ownerGeneration,
		Stopped: true, Proof: domain.RuntimeReleaseProof{Kind: domain.RuntimeProofNoChild},
	}
	call(post, ownerRoute+"/release"+query, ownerRelease, ownerKey, http.StatusOK, "", nil)
	_, err = f.db.Exec(`UPDATE tasks SET checked_out_by=NULL,checkout_expires=NULL WHERE id=$1`, task.ID)
	require.NoError(t, err)

	assignment.RequestID = uuid.New()
	call(post, assignments+query, assignment, ownerKey, http.StatusOK, "", &authorized)
	acquire.CheckoutRequestID, acquire.CheckoutGeneration = &authorized.RequestID, authorized.Generation
	acquire.IdempotencyKey = "second-review"
	_, err = f.db.Exec(`UPDATE tasks SET human_gate=false WHERE id=$1`, task.ID)
	require.NoError(t, err)
	call(post, reservations+query, acquire, reviewerKey, http.StatusConflict, "ops_prechange_source_changed", nil)
	_, err = f.db.Exec(`UPDATE tasks SET human_gate=true WHERE id=$1`, task.ID)
	require.NoError(t, err)
	call(post, reservations+query, acquire, reviewerKey, http.StatusCreated, "", &reserved)
	capacity, err := postgres.NewRuntimeRepo(f.db).Capacity(ctx, f.receiver,
		repository.RuntimeActor{AgentID: assignee, AuthWorkspaceID: f.receiver}, &assignee)
	require.NoError(t, err)
	require.Len(t, capacity.Agents, 1)
	require.Equal(t, 1, capacity.Agents[0].Tasks.WaitingBy.HumanGate, "the reviewer does not remove work from the source owner's queue")
	consume.Fence, consume.CheckoutRequestID, consume.CheckoutGeneration = reserved.Fence, reserved.CheckoutRequestID, reserved.CheckoutGeneration
	route = reservations + "/" + reserved.ReservationID.String()
	_, err = f.db.Exec(`UPDATE runtime_reservations SET expires_at=now()-interval '1 minute' WHERE id=$1`, reserved.ReservationID)
	require.NoError(t, err)
	call(post, route+"/consume"+query, consume, reviewerKey, http.StatusGone, "reservation_expired", nil)
	var readbackExpired domain.RuntimeReservation
	call(get, route+query, nil, reviewerKey, http.StatusOK, "", &readbackExpired)
	require.Equal(t, domain.RuntimeReservationExpired, readbackExpired.State)

	completion.checkReleased(released)
}
