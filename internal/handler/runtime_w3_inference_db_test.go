package handler

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestRuntimeW3InferenceReservationHTTP(t *testing.T) {
	f := newRuntimeHTTP(t)
	ctx := t.Context()
	writer, writerGrant := seedRuntimeAgent(t, f.db, f.receiver)
	agentHeaders := func(agent, grant, workspace uuid.UUID) map[string]string {
		return map[string]string{
			"X-Test-Agent": agent.String(), "X-Test-Agent-Grant": grant.String(),
			"X-Test-Agent-Workspace": workspace.String(),
		}
	}
	writerKey := agentHeaders(writer, writerGrant, f.receiver)
	admin := map[string]string{"X-Test-User": f.ownerUser.String()}
	receiver := map[string]string{"X-Test-User": f.receiverUser.String()}
	post, get := http.MethodPost, http.MethodGet
	call := func(method, path string, input any, who map[string]string, status int, reason string, output any) {
		t.Helper()
		body, marshalErr := json.Marshal(input)
		require.NoError(t, marshalErr)
		code, payload, raw := f.do(method, path, string(body), who)
		require.Equal(t, status, code, raw)
		if reason != "" {
			require.Equal(t, reason, payload["details"], raw)
		}
		if output != nil {
			require.NoError(t, json.Unmarshal([]byte(raw), output), raw)
		}
	}

	project := &domain.Project{ID: uuid.New(), WorkspaceID: f.receiver, Name: "W3 eval", Slug: "rt-w3-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, postgres.NewProjectRepo(f.db).Create(ctx, project))
	status := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Name: "In progress", Slug: "in-progress", Category: domain.StatusCategoryInProgress, IsDefault: true, Color: "#000000"}
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(ctx, status))
	tasks := postgres.NewTaskRepo(f.db)
	const generation = 17
	newCheckout := func() (taskID, token, request uuid.UUID) {
		t.Helper()
		task := &domain.Task{ID: uuid.New(), ProjectID: project.ID, StatusID: status.ID, Title: "Eval",
			AssigneeID: &writer, AssigneeType: domain.AssigneeTypeAgent, Priority: domain.PriorityMedium,
			CreatedBy: writer, CreatedByType: domain.ActorTypeAgent}
		require.NoError(t, tasks.Create(ctx, task, nil))
		token, request = uuid.New(), uuid.New()
		_, err := f.db.ExecContext(ctx, `UPDATE tasks SET checked_out_by=$2,checkout_token=$3,checkout_request_id=$4,
 checkout_generation=$5,checkout_expires=now()+interval '10 minutes' WHERE id=$1`, task.ID, writer, token, request, generation)
		require.NoError(t, err)
		return task.ID, token, request
	}
	task, token, request := newCheckout()
	otherTask, _, otherRequest := newCheckout()
	thirdTask, _, thirdRequest := newCheckout()

	catalog, err := domain.ParseRuntimeCatalog(f.catalog)
	require.NoError(t, err)
	for name, pool := range catalog.Pools {
		pool.MaxConcurrency = 3
		catalog.Pools[name] = pool
	}
	workerBinding := catalog.Bindings["worker-b"]
	workerBinding.PermittedProfiles = []string{"preferred"}
	workerBinding.Policy.QuotaEdges = map[string][]string{}
	workerBinding.Policy.PrimaryProfiles = []string{"preferred"}
	workerBinding.Policy.PreferredAccounts = map[string]string{"provider-a": "preferred"}
	workerBinding.Policy.APIReserveProviders = []string{}
	workerBinding.ReservationLimits = map[string]domain.RuntimeReservationLimit{"preferred": {MaxConcurrency: 1}}
	workerBinding.W3Inference = &domain.RuntimeW3InferenceBinding{TaskID: task, WriterAgentID: writer}
	workerKey := agentHeaders(f.worker, workerBinding.Binding.GrantID, f.receiver)
	otherGrantKey := agentHeaders(f.worker, uuid.New(), f.receiver)
	writerBinding := catalog.Bindings["worker-b"]
	writerBinding.Binding = domain.RuntimeIdentity{AgentID: writer, WorkspaceID: f.receiver, GrantID: writerGrant}
	catalog.Bindings["worker-b"], catalog.Bindings["writer"] = workerBinding, writerBinding
	call(http.MethodPut, "/workspaces/"+f.owner.String()+"/runtime", map[string]any{
		"if_revision": 0, "enabled": true, "config": catalog,
	}, admin, http.StatusOK, "", nil)
	query := "?resource_owner_workspace_id=" + f.owner.String()
	base := "/workspaces/" + f.receiver.String() + "/runtime/bindings/"
	for _, binding := range []string{"worker-b", "writer"} {
		call(http.MethodPut, base+binding+"/admission"+query, map[string]any{
			"if_revision": 0, "enabled": true, "permitted_profiles": []string{"preferred"},
		}, receiver, http.StatusOK, "", nil)
	}
	var view repository.RuntimeBindingView
	call(get, base+"worker-b"+query, nil, workerKey, http.StatusOK, "", &view)
	require.True(t, view.W3InferenceReservationV1)
	require.True(t, view.W3ReadOnlyCapacityV1)
	require.True(t, view.W3ProviderTerminalReleaseV1)
	require.Equal(t, workerBinding.W3Inference, view.Binding.W3Inference)
	call(get, base+"worker-b"+query, nil, otherGrantKey, http.StatusForbidden, "w3_inference_grant_required", nil)
	var writerView repository.RuntimeBindingView
	call(get, base+"writer"+query, nil, writerKey, http.StatusOK, "", &writerView)
	require.False(t, writerView.W3ProviderTerminalReleaseV1)
	reporterKey := agentHeaders(f.reporter, catalog.Controllers["runner-a"].ReporterGrantID, f.owner)
	call(post, "/workspaces/"+f.owner.String()+"/runtime/controllers/runner-a/report", domain.RuntimeReport{
		SchemaVersion: 2, Revision: view.Revision, Digest: view.Digest, Status: "applied",
		Capabilities: f.capabilities, Pools: map[string]domain.RuntimePoolObservation{},
	}, reporterKey, http.StatusOK, "", nil)
	_, err = f.db.ExecContext(ctx, `UPDATE agents SET max_concurrent_tasks=4 WHERE id IN ($1,$2)`, writer, f.worker)
	require.NoError(t, err)
	pools, ok := catalog.RuntimeReservationPools(f.owner, "writer", "preferred")
	require.True(t, ok)
	childPools, ok := catalog.RuntimeReservationPools(f.owner, "worker-b", "preferred")
	require.True(t, ok)
	workerPath, writerPath := base+"worker-b/reservations", base+"writer/reservations"
	writerInput := domain.RuntimeAcquireInput{
		IdempotencyKey: "writer", ProfileID: "preferred", TaskID: task, CheckoutGeneration: generation,
		CheckoutRequestID: &request, WorkerRef: "writer", ExpectedCatalogRevision: view.Revision,
		ExpectedCatalogDigest: view.Digest, ExpectedAdmissionRevision: view.Admission.Revision,
		ExpectedProfileRevision: domain.RuntimeProfileRevision(view.Revision), ExpectedPoolSetDigest: domain.RuntimePoolSetDigest(pools),
		TTLSeconds: 120,
	}
	var primary domain.RuntimeReservation
	call(post, writerPath+query, writerInput, writerKey, http.StatusCreated, "", &primary)
	primaryPath := writerPath + "/" + primary.ReservationID.String()
	consume := func(row domain.RuntimeReservation) domain.RuntimeConsumeInput {
		return domain.RuntimeConsumeInput{Fence: row.Fence, CheckoutRequestID: row.CheckoutRequestID,
			CheckoutGeneration: row.CheckoutGeneration, RunLeaseSeconds: 120}
	}
	childInput := writerInput
	childInput.IdempotencyKey, childInput.WorkerRef = "inference-attempt", "inference-worker"
	childInput.W3WriterReservationID = &primary.ReservationID
	childInput.ExpectedPoolSetDigest = domain.RuntimePoolSetDigest(childPools)
	checkInput := domain.RuntimeW3CapacityInput{
		TaskID: task, ProfileID: childInput.ProfileID, WorkerRef: childInput.WorkerRef,
		CheckoutGeneration: generation, CheckoutRequestID: request, W3WriterReservationID: primary.ReservationID,
		ExpectedCatalogRevision: childInput.ExpectedCatalogRevision, ExpectedCatalogDigest: childInput.ExpectedCatalogDigest,
		ExpectedAdmissionRevision: childInput.ExpectedAdmissionRevision, ExpectedProfileRevision: childInput.ExpectedProfileRevision,
		ExpectedPoolSetDigest: childInput.ExpectedPoolSetDigest,
	}
	reservationSnapshot := func(exclude uuid.UUID) string {
		t.Helper()
		var value string
		require.NoError(t, f.db.GetContext(ctx, &value, `SELECT COALESCE(jsonb_agg(
 jsonb_build_array(to_jsonb(r), COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.pool_id)
 FROM runtime_reservation_pool_claims c WHERE c.reservation_id=r.id), '[]'::jsonb)) ORDER BY r.id), '[]'::jsonb)::text
 FROM runtime_reservations r WHERE r.workspace_id=$1 AND r.id<>$2`, f.receiver, exclude))
		return value
	}
	check := func(path string, input any, who map[string]string, status int, reason string) {
		t.Helper()
		before := reservationSnapshot(uuid.Nil)
		var started time.Time
		require.NoError(t, f.db.GetContext(ctx, &started, `SELECT clock_timestamp()`))
		body, marshalErr := json.Marshal(input)
		require.NoError(t, marshalErr)
		code, payload, raw := f.do(post, path+"/check-capacity"+query, string(body), who)
		require.Equal(t, status, code, raw)
		require.NotContains(t, payload, "context", raw)
		if reason != "" {
			require.Equal(t, reason, payload["details"], raw)
		}
		if status == http.StatusOK {
			var observed domain.RuntimeW3CapacityObservation
			require.NoError(t, json.Unmarshal([]byte(raw), &observed))
			require.Len(t, payload, 2)
			require.True(t, observed.Available)
			var finished time.Time
			require.NoError(t, f.db.GetContext(ctx, &finished, `SELECT clock_timestamp()`))
			require.False(t, observed.CheckedAt.Before(started))
			require.False(t, observed.CheckedAt.After(finished))
		}
		require.Equal(t, before, reservationSnapshot(uuid.Nil), "capacity check changed reservations or pool claims")
	}
	release := func(row domain.RuntimeReservation) domain.RuntimeReleaseInput {
		return domain.RuntimeReleaseInput{Fence: row.Fence, CheckoutRequestID: row.CheckoutRequestID,
			CheckoutGeneration: row.CheckoutGeneration, Stopped: true,
			Proof: domain.RuntimeReleaseProof{Kind: domain.RuntimeProofNoChild}}
	}
	terminalRelease := func(row domain.RuntimeReservation, confirmation string) domain.RuntimeReleaseInput {
		proof := &domain.RuntimeProviderTerminalProof{
			ProfileID: row.ProfileID, ConsumeReceiptID: uuid.New(), ProviderRequestID: "req-synthetic-001",
			Confirmation: confirmation,
		}
		if row.ConsumeReceipt != nil {
			proof.ConsumeReceiptID = row.ConsumeReceipt.ReceiptID
		}
		input := release(row)
		input.Proof = domain.RuntimeReleaseProof{
			Kind: domain.RuntimeProofProviderTerminal, EvidenceRef: "w3-evidence:synthetic", ProviderTerminal: proof,
		}
		return input
	}
	proveRelease := func(path string, row domain.RuntimeReservation, input domain.RuntimeReleaseInput) {
		t.Helper()
		others := reservationSnapshot(row.ReservationID)
		// Discard the first response and compare the replay to the stored receipt.
		call(post, path+"/release"+query, input, workerKey, http.StatusOK, "", nil)
		var releaseID uuid.UUID
		require.NoError(t, f.db.GetContext(ctx, &releaseID, `SELECT release_id FROM runtime_reservations WHERE id=$1`, row.ReservationID))
		var storedProviderID string
		require.NoError(t, f.db.GetContext(ctx, &storedProviderID, `SELECT release_provider_terminal_proof
 ->'provider_terminal'->>'provider_request_id' FROM runtime_reservations WHERE id=$1`, row.ReservationID))
		require.Equal(t, input.Proof.ProviderTerminal.ProviderRequestID, storedProviderID)
		var released, readback domain.RuntimeReservation
		call(post, path+"/release"+query, input, workerKey, http.StatusOK, "", &released)
		call(get, path+query, nil, workerKey, http.StatusOK, "", &readback)
		require.Equal(t, readback, released)
		require.Equal(t, domain.RuntimeReservationReleased, released.State)
		require.Equal(t, row.ReservationID, released.ReservationID)
		require.Equal(t, row.ConsumeReceipt.ReceiptID, released.ConsumeReceipt.ReceiptID)
		require.NotNil(t, released.ReleaseReceipt)
		require.Equal(t, releaseID, released.ReleaseReceipt.ReleaseID)
		require.Equal(t, domain.RuntimeProofProviderTerminal, released.ReleaseReceipt.ProofKind)
		var claims int
		require.NoError(t, f.db.GetContext(ctx, &claims, `SELECT count(*) FROM runtime_reservation_pool_claims WHERE reservation_id=$1`, row.ReservationID))
		require.Zero(t, claims)
		require.Equal(t, others, reservationSnapshot(row.ReservationID), "release changed a different reservation or its claims")
		changedProof := *input.Proof.ProviderTerminal
		changedProof.ProviderRequestID = "req-synthetic-replay-mismatch"
		input.Proof.ProviderTerminal = &changedProof
		beforeMismatch := reservationSnapshot(uuid.Nil)
		call(post, path+"/release"+query, input, workerKey, http.StatusConflict, "release_unproven", nil)
		require.Equal(t, beforeMismatch, reservationSnapshot(uuid.Nil))
	}
	check(workerPath, checkInput, workerKey, http.StatusConflict, "w3_inference_writer_unavailable")

	call(post, workerPath+query, childInput, workerKey, http.StatusConflict, "w3_inference_writer_unavailable", nil)
	call(post, primaryPath+"/consume"+query, consume(primary), writerKey, http.StatusOK, "", &primary)
	require.Equal(t, domain.RuntimeReservationConsumed, primary.State)

	ordinary := writerInput
	ordinary.IdempotencyKey, ordinary.WorkerRef = "ordinary-second", "ordinary-second"
	for range 2 {
		call(post, writerPath+query, ordinary, writerKey, http.StatusConflict, "task_writer_active", nil)
	}
	call(post, workerPath+query, childInput, otherGrantKey, http.StatusForbidden, "w3_inference_grant_required", nil)
	call(post, workerPath+query, childInput, receiver, http.StatusForbidden, "", nil)
	call(post, writerPath+query, childInput, writerKey, http.StatusForbidden, "w3_inference_binding_required", nil)
	for _, tc := range []struct {
		name   string
		change func(*domain.RuntimeAcquireInput)
		status int
		reason string
	}{
		{"missing parent", func(in *domain.RuntimeAcquireInput) { in.W3WriterReservationID = nil }, http.StatusForbidden, "w3_inference_binding_required"},
		{"different task and checkout", func(in *domain.RuntimeAcquireInput) {
			in.TaskID, in.CheckoutRequestID = otherTask, &otherRequest
		}, http.StatusForbidden, "w3_inference_task_mismatch"},
		{"foreign request", func(in *domain.RuntimeAcquireInput) { in.CheckoutRequestID = &otherRequest }, http.StatusConflict, "writer_lease_mismatch"},
		{"stale generation", func(in *domain.RuntimeAcquireInput) { in.CheckoutGeneration-- }, http.StatusConflict, "writer_lease_mismatch"},
		{"wrong writer reservation", func(in *domain.RuntimeAcquireInput) {
			unknown := uuid.New()
			in.W3WriterReservationID = &unknown
		}, http.StatusConflict, "w3_inference_writer_unavailable"},
		{"profile outside binding", func(in *domain.RuntimeAcquireInput) { in.ProfileID = "reserve" }, http.StatusForbidden, "profile_not_admitted"},
	} {
		t.Log(tc.name)
		bad := childInput
		tc.change(&bad)
		call(post, workerPath+query, bad, workerKey, tc.status, tc.reason, nil)
	}

	check(workerPath, checkInput, otherGrantKey, http.StatusForbidden, "w3_inference_grant_required")
	check(workerPath, checkInput, receiver, http.StatusForbidden, "")
	check(writerPath, checkInput, writerKey, http.StatusForbidden, "w3_inference_binding_required")
	check(workerPath, childInput, workerKey, http.StatusBadRequest, "")
	stale := checkInput
	stale.ExpectedPoolSetDigest = "stale"
	check(workerPath, stale, workerKey, http.StatusConflict, "stale_revision")
	stale = checkInput
	stale.TaskID = otherTask
	check(workerPath, stale, workerKey, http.StatusForbidden, "w3_inference_task_mismatch")
	check(workerPath, checkInput, workerKey, http.StatusOK, "")

	otherWriter := ordinary
	otherWriter.TaskID, otherWriter.CheckoutRequestID = otherTask, &otherRequest
	var other domain.RuntimeReservation
	call(post, writerPath+query, otherWriter, writerKey, http.StatusCreated, "", &other)
	thirdWriter := ordinary
	thirdWriter.TaskID, thirdWriter.CheckoutRequestID = thirdTask, &thirdRequest
	thirdWriter.IdempotencyKey, thirdWriter.WorkerRef = "third-writer", "third-writer"
	var third domain.RuntimeReservation
	call(post, writerPath+query, thirdWriter, writerKey, http.StatusCreated, "", &third)
	thirdPath := writerPath + "/" + third.ReservationID.String()
	call(post, thirdPath+"/consume"+query, consume(third), writerKey, http.StatusOK, "", &third)
	_, err = f.db.ExecContext(ctx, `UPDATE runtime_reservations SET expires_at=now()-interval '1 second' WHERE id=$1`, third.ReservationID)
	require.NoError(t, err)
	// Three writer claims fill the shared pool, even though the W3 grant has no child.
	check(workerPath, checkInput, workerKey, http.StatusConflict, "pool_exhausted")
	call(post, workerPath+query, childInput, workerKey, http.StatusConflict, "pool_exhausted", nil)
	busy := checkInput
	busy.WorkerRef = otherWriter.WorkerRef
	check(workerPath, busy, workerKey, http.StatusConflict, "worker_active")
	_, err = f.db.ExecContext(ctx, `UPDATE runtime_reservations SET expires_at=now()-interval '1 second' WHERE id=$1`, other.ReservationID)
	require.NoError(t, err)
	// An expired reserved row and its stored claims are ignored without a sweep.
	check(workerPath, busy, workerKey, http.StatusOK, "")
	call(post, thirdPath+"/release"+query, release(third), writerKey, http.StatusOK, "", nil)

	var reserved, replayed, consumed, readback domain.RuntimeReservation
	call(post, workerPath+query, childInput, workerKey, http.StatusCreated, "", &reserved)
	childPath := workerPath + "/" + reserved.ReservationID.String()
	require.Equal(t, domain.RuntimeReservationReserved, reserved.State)
	require.Equal(t, &primary.ReservationID, reserved.W3WriterReservationID)
	require.ElementsMatch(t, childPools, reserved.Pools)
	require.NotEqual(t, primary.Fence, reserved.Fence)
	call(post, workerPath+query, childInput, workerKey, http.StatusOK, "", &replayed)
	require.Equal(t, reserved, replayed)
	changed := childInput
	changed.WorkerRef = "different-worker"
	call(post, workerPath+query, changed, workerKey, http.StatusConflict, "idempotency_scope_mismatch", nil)
	changed.IdempotencyKey = "second-attempt"
	call(post, workerPath+query, changed, workerKey, http.StatusConflict, "pool_exhausted", nil)
	bindingBusy := checkInput
	bindingBusy.WorkerRef = changed.WorkerRef
	check(workerPath, bindingBusy, workerKey, http.StatusConflict, "pool_exhausted")
	// The physical pool still has room for an ordinary reservation.
	otherWriter.IdempotencyKey = "other-writer-spare-physical-slot"
	call(post, writerPath+query, otherWriter, writerKey, http.StatusCreated, "", &other)
	call(post, writerPath+"/"+other.ReservationID.String()+"/release"+query, release(other), writerKey, http.StatusOK, "", nil)
	_, err = f.db.ExecContext(ctx, `UPDATE agents SET max_concurrent_tasks=1 WHERE id=$1`, f.worker)
	require.NoError(t, err)
	check(workerPath, bindingBusy, workerKey, http.StatusConflict, "identity_cap_reached")
	_, err = f.db.ExecContext(ctx, `UPDATE agents SET max_concurrent_tasks=4 WHERE id=$1`, f.worker)
	require.NoError(t, err)
	var active struct{ Items []domain.RuntimeReservation }
	call(get, workerPath+query+"&task_id="+task.String(), nil, workerKey, http.StatusOK, "", &active)
	require.Equal(t, []domain.RuntimeReservation{reserved}, active.Items)

	wrong := consume(reserved)
	wrong.CheckoutRequestID = nil
	call(post, childPath+"/consume"+query, wrong, workerKey, http.StatusConflict, "fence_mismatch", nil)
	beforeReservedProof := reservationSnapshot(uuid.Nil)
	call(post, childPath+"/release"+query, terminalRelease(reserved, domain.RuntimeTerminalHTTPResponse), workerKey, http.StatusConflict, "release_unproven", nil)
	require.Equal(t, beforeReservedProof, reservationSnapshot(uuid.Nil))
	call(post, childPath+"/consume"+query, consume(reserved), workerKey, http.StatusOK, "", &consumed)
	require.Equal(t, domain.RuntimeReservationConsumed, consumed.State)
	require.NotNil(t, consumed.ConsumeReceipt)
	call(post, childPath+"/consume"+query, consume(reserved), workerKey, http.StatusOK, "", &replayed)
	require.Equal(t, consumed, replayed)
	call(get, childPath+query, nil, workerKey, http.StatusOK, "", &readback)
	require.Equal(t, consumed, readback)
	call(get, childPath+query, nil, otherGrantKey, http.StatusNotFound, "", nil)
	call(post, primaryPath+"/release"+query, release(primary), workerKey, http.StatusNotFound, "", nil)
	legacyTerminal := release(consumed)
	legacyTerminal.Proof = domain.RuntimeReleaseProof{Kind: domain.RuntimeProofProviderTerminal, EvidenceRef: "w3-evidence:synthetic"}
	beforeLegacyTerminal := reservationSnapshot(uuid.Nil)
	call(post, childPath+"/release"+query, legacyTerminal, workerKey, http.StatusConflict, "release_unproven", nil)
	require.Equal(t, beforeLegacyTerminal, reservationSnapshot(uuid.Nil))
	t.Log("legacy provider_response_terminal envelope: 409 release_unproven, claims unchanged")
	terminal := terminalRelease(consumed, domain.RuntimeTerminalHTTPResponse)
	call(post, childPath+"/release"+query, terminal, otherGrantKey, http.StatusNotFound, "", nil)
	call(post, childPath+"/release"+query, terminal, receiver, http.StatusForbidden, "", nil)
	call(post, primaryPath+"/release"+query, terminalRelease(primary, domain.RuntimeTerminalHTTPResponse), writerKey, http.StatusConflict, "release_unproven", nil)
	for _, tc := range []struct {
		name   string
		change func(*domain.RuntimeReleaseInput)
		reason string
	}{
		{"wrong fence", func(in *domain.RuntimeReleaseInput) { in.Fence++ }, "writer_mismatch"},
		{"wrong request", func(in *domain.RuntimeReleaseInput) { in.CheckoutRequestID = &otherRequest }, "writer_mismatch"},
		{"wrong generation", func(in *domain.RuntimeReleaseInput) { in.CheckoutGeneration++ }, "writer_mismatch"},
		{"wrong profile", func(in *domain.RuntimeReleaseInput) { in.Proof.ProviderTerminal.ProfileID = "reserve" }, "release_unproven"},
		{"foreign consume receipt", func(in *domain.RuntimeReleaseInput) {
			in.Proof.ProviderTerminal.ConsumeReceiptID = primary.ConsumeReceipt.ReceiptID
		}, "release_unproven"},
		{"missing saved evidence", func(in *domain.RuntimeReleaseInput) { in.Proof.EvidenceRef = "" }, "release_unproven"},
		{"missing provider request ID", func(in *domain.RuntimeReleaseInput) { in.Proof.ProviderTerminal.ProviderRequestID = "" }, "release_unproven"},
		{"nonterminal confirmation", func(in *domain.RuntimeReleaseInput) { in.Proof.ProviderTerminal.Confirmation = "http_headers" }, "release_unproven"},
		{"stopped false", func(in *domain.RuntimeReleaseInput) { in.Stopped = false }, "release_unproven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := terminalRelease(consumed, domain.RuntimeTerminalHTTPResponse)
			tc.change(&input)
			call(post, childPath+"/release"+query, input, workerKey, http.StatusConflict, tc.reason, nil)
			require.Equal(t, beforeLegacyTerminal, reservationSnapshot(uuid.Nil))
		})
	}
	check(workerPath, bindingBusy, workerKey, http.StatusConflict, "pool_exhausted")
	_, err = f.db.ExecContext(ctx, `UPDATE runtime_reservations SET expires_at=now()-interval '1 second' WHERE id=$1`, consumed.ReservationID)
	require.NoError(t, err)
	call(get, childPath+query, nil, workerKey, http.StatusOK, "", &readback)
	require.Equal(t, domain.RuntimeReservationReconcile, readback.State)
	check(workerPath, bindingBusy, workerKey, http.StatusConflict, "pool_exhausted")
	proveRelease(childPath, consumed, terminal)
	t.Log("read-only capacity: consumed and reconcile occupied; terminal release reopens capacity and replays its saved receipt")
	var writerReadback domain.RuntimeReservation
	call(get, primaryPath+query, nil, writerKey, http.StatusOK, "", &writerReadback)
	require.Equal(t, primary, writerReadback)
	check(workerPath, checkInput, workerKey, http.StatusOK, "")

	changed.IdempotencyKey = "pending-before-checkout-loss"
	var pending domain.RuntimeReservation
	call(post, workerPath+query, changed, workerKey, http.StatusCreated, "", &pending)
	pendingPath := workerPath + "/" + pending.ReservationID.String()
	call(post, pendingPath+"/consume"+query, consume(pending), workerKey, http.StatusOK, "", &pending)
	renew := domain.RuntimeRenewInput{Fence: pending.Fence, CheckoutRequestID: pending.CheckoutRequestID,
		CheckoutGeneration: pending.CheckoutGeneration, RunLeaseSeconds: 180}
	call(post, pendingPath+"/renew"+query, renew, workerKey, http.StatusOK, "", &pending)
	call(get, pendingPath+query, nil, workerKey, http.StatusOK, "", &readback)
	require.Equal(t, pending, readback)
	require.NoError(t, tasks.ReleaseCheckout(ctx, task, token))
	newRequest := uuid.New()
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET checked_out_by=$2,checkout_token=$3,checkout_request_id=$4,
 checkout_generation=$5,checkout_expires=now()+interval '10 minutes' WHERE id=$1`, task, writer, uuid.New(), newRequest, generation+1)
	require.NoError(t, err)
	check(workerPath, checkInput, workerKey, http.StatusConflict, "writer_lease_mismatch")
	replaced := checkInput
	replaced.CheckoutGeneration, replaced.CheckoutRequestID = generation+1, newRequest
	check(workerPath, replaced, workerKey, http.StatusConflict, "w3_inference_writer_unavailable")

	call(post, pendingPath+"/consume"+query, consume(pending), workerKey, http.StatusConflict, "writer_lease_mismatch", nil)
	call(post, pendingPath+"/renew"+query, renew, workerKey, http.StatusConflict, "writer_lease_mismatch", nil)
	changed.IdempotencyKey = "after-checkout-loss"
	call(post, workerPath+query, changed, workerKey, http.StatusConflict, "writer_lease_mismatch", nil)
	input := terminalRelease(pending, domain.RuntimeTerminalProviderEvent)
	wrongPins := input
	wrongPins.CheckoutGeneration, wrongPins.CheckoutRequestID = generation+1, &newRequest
	beforeWrongPins := reservationSnapshot(uuid.Nil)
	call(post, pendingPath+"/release"+query, wrongPins, workerKey, http.StatusConflict, "writer_mismatch", nil)
	require.Equal(t, beforeWrongPins, reservationSnapshot(uuid.Nil))
	proveRelease(pendingPath, pending, input)
	t.Log("replaced checkout: acquire, consume and renew refused; terminal release accepted only the child's original fence and checkout pins")
	call(get, primaryPath+query, nil, writerKey, http.StatusOK, "", &writerReadback)
	require.Equal(t, primary, writerReadback)
}
