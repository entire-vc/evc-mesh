package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestRuntimeHTTPBindingReservationLimit(t *testing.T) {
	const profileRef = "provider-b/gemini/api"
	const poolRef = "provider-b/gemini/budget"
	const accountRef = "provider-b/gemini"
	f := newRuntimeHTTP(t)
	common, commonGrant := seedRuntimeAgent(t, f.db, f.receiver)
	_, err := f.db.Exec("UPDATE agents SET max_concurrent_tasks=10 WHERE id IN ($1,$2)", f.worker, common)
	require.NoError(t, err)
	owner := map[string]string{"X-Test-User": f.ownerUser.String()}
	receiver := map[string]string{"X-Test-User": f.receiverUser.String()}
	reporter := map[string]string{"X-Test-Agent": f.reporter.String(), "X-Test-Agent-Workspace": f.owner.String()}
	workerHeaders := func(agent uuid.UUID) map[string]string {
		return map[string]string{"X-Test-Agent": agent.String(), "X-Test-Agent-Workspace": f.receiver.String()}
	}
	worker, control := workerHeaders(f.worker), workerHeaders(common)
	base := "/workspaces/" + f.owner.String() + "/runtime"
	query := "?resource_owner_workspace_id=" + f.owner.String()
	bindings := "/workspaces/" + f.receiver.String() + "/runtime/bindings/"
	limited, shared := bindings+"worker-b", bindings+"common"
	patchLimit := limited + "/reservation-limit" + query
	call := func(method, path, body string, headers map[string]string, want int) map[string]any {
		t.Helper()
		code, result, raw := f.do(method, path, body, headers)
		require.Equal(t, want, code, "%s %s: %s", method, path, raw)
		return result
	}
	encode := func(value any) string {
		t.Helper()
		raw, marshalErr := json.Marshal(value)
		require.NoError(t, marshalErr)
		return string(raw)
	}
	catalog, err := domain.ParseRuntimeCatalog(f.catalog)
	require.NoError(t, err)
	profile := catalog.Profiles["preferred"]
	profile.AccountRef, profile.ExecutionMode = accountRef, "api"
	profile.Model, profile.ModelDeveloper, profile.ModelFamily = "gemini-4-neon", "google", "google"
	physical := domain.RuntimePool{Provider: "provider-b", ResourceRef: poolRef, MaxConcurrency: 6, Aliases: []string{}}
	catalog.Pools[poolRef] = physical
	catalog.Accounts[accountRef] = domain.RuntimeAccount{
		Provider: "provider-b", CredentialRef: "cred:fleet-cred", QuotaPoolsByMode: map[string][]string{"api": {poolRef}},
	}
	catalog.Profiles[profileRef] = profile
	binding := catalog.Bindings["worker-b"]
	binding.PermittedProfiles = []string{profileRef}
	binding.Policy.PrimaryProfiles = []string{profileRef}
	binding.Policy.QuotaEdges = map[string][]string{}
	binding.Policy.PreferredAccounts = map[string]string{"provider-b": accountRef}
	binding.Policy.QA.Mode = "off"
	catalog.Bindings["worker-b"] = binding
	binding.Binding = domain.RuntimeIdentity{AgentID: common, WorkspaceID: f.receiver, GrantID: commonGrant}
	catalog.Bindings["common"] = binding
	call(http.MethodPut, base, `{"if_revision":0,"config":`+encode(catalog)+`}`, owner, http.StatusOK)
	catalog.Pools["duplicate-gemini"] = physical
	duplicate := call(http.MethodPut, base, `{"if_revision":1,"config":`+encode(catalog)+`}`, owner, http.StatusBadRequest)
	require.Contains(t, encode(duplicate), "resource_ref")
	delete(catalog.Pools, "duplicate-gemini")
	for _, path := range []string{limited, shared} {
		call(http.MethodPut, path+"/admission"+query, `{"if_revision":0,"enabled":true,"permitted_profiles":["provider-b/gemini/api"]}`, receiver, http.StatusOK)
	}
	desiredURL := base + "/controllers/runner-a/desired"
	desired := func() map[string]any {
		return call(http.MethodGet, desiredURL, "", reporter, http.StatusOK)["catalog"].(map[string]any)
	}
	before := desired()
	beforeLimited := call(http.MethodGet, limited+query, "", worker, http.StatusOK)
	beforeShared := call(http.MethodGet, shared+query, "", control, http.StatusOK)

	inert := `{"if_revision":1,"profile_ref":"provider-b/gemini/api","max_concurrency":1,"dry_run":true}`
	checked := call(http.MethodPut, patchLimit, inert, owner, http.StatusOK)
	require.Equal(t, beforeLimited["binding"], checked["binding"])
	require.Equal(t, beforeLimited["digest"], checked["digest"])
	require.EqualValues(t, 1, checked["revision"])
	require.Equal(t, before, desired())
	call(http.MethodPut, patchLimit, inert, worker, http.StatusForbidden)
	call(http.MethodPut, patchLimit, inert, receiver, http.StatusForbidden)
	call(http.MethodPut, patchLimit, `{"if_revision":1,"profile_ref":"reserve","max_concurrency":1}`, owner, http.StatusBadRequest)
	call(http.MethodPut, patchLimit, `{"if_revision":1,"profile_ref":"provider-b/gemini/api"}`, owner, http.StatusBadRequest)
	require.Equal(t, before, desired())

	report := func(view map[string]any, observation domain.RuntimePoolObservation) {
		t.Helper()
		call(http.MethodPost, base+"/controllers/runner-a/report", encode(domain.RuntimeReport{
			SchemaVersion: 2, Revision: int64(view["revision"].(float64)), Digest: view["digest"].(string),
			Status: "applied", Capabilities: f.capabilities, Pools: map[string]domain.RuntimePoolObservation{poolRef: observation},
		}), reporter, http.StatusOK)
	}
	available := domain.RuntimePoolObservation{State: "available", Verified: true, ObservedAt: time.Now().Add(-time.Second)}
	report(beforeLimited, available)
	ctx := context.Background()
	project := &domain.Project{ID: uuid.New(), WorkspaceID: f.receiver, Name: "Reservation limit", Slug: "rt-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, postgres.NewProjectRepo(f.db).Create(ctx, project))
	status := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Name: "Todo", Slug: "todo", Category: domain.StatusCategoryTodo, IsDefault: true, Color: "#000000"}
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(ctx, status))
	newAttempt := func(agent uuid.UUID) domain.RuntimeAcquireInput {
		t.Helper()
		task := &domain.Task{ID: uuid.New(), ProjectID: project.ID, StatusID: status.ID, Title: "Runtime capacity", AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityMedium, CreatedBy: uuid.New(), CreatedByType: domain.ActorTypeUser}
		require.NoError(t, postgres.NewTaskRepo(f.db).Create(ctx, task, nil))
		request := uuid.New()
		_, checkoutErr := f.db.Exec(`UPDATE tasks SET checked_out_by=$2,checkout_token=$3,checkout_expires=now()+interval '1 hour',checkout_generation=1,checkout_request_id=$4 WHERE id=$1`, task.ID, agent, uuid.New(), request)
		require.NoError(t, checkoutErr)
		return domain.RuntimeAcquireInput{TaskID: task.ID, CheckoutRequestID: &request, CheckoutGeneration: 1,
			IdempotencyKey: uuid.NewString(), WorkerRef: "worker-" + uuid.NewString(), ProfileID: profileRef, TTLSeconds: 240}
	}
	acquireBody := func(view map[string]any, attempt domain.RuntimeAcquireInput, pools []string) string {
		t.Helper()
		attempt.ExpectedCatalogRevision = int64(view["revision"].(float64))
		attempt.ExpectedCatalogDigest = view["digest"].(string)
		attempt.ExpectedAdmissionRevision = int64(view["admission"].(map[string]any)["revision"].(float64))
		attempt.ExpectedProfileRevision = domain.RuntimeProfileRevision(attempt.ExpectedCatalogRevision)
		attempt.ExpectedPoolSetDigest = domain.RuntimePoolSetDigest(pools)
		return encode(attempt)
	}
	acquire := func(path string, headers map[string]string, view map[string]any, attempt domain.RuntimeAcquireInput, pools []string, want int) map[string]any {
		t.Helper()
		return call(http.MethodPost, path+"/reservations"+query, acquireBody(view, attempt, pools), headers, want)
	}
	item := func(path string, reservation map[string]any) string {
		return path + "/reservations/" + reservation["reservation_id"].(string)
	}
	consume := func(path string, headers map[string]string, reservation map[string]any, generation, want int) map[string]any {
		t.Helper()
		body := fmt.Sprintf(`{"fence":%v,"checkout_generation":%d,"run_lease_seconds":600}`, reservation["fence"], generation)
		return call(http.MethodPost, item(path, reservation)+"/consume"+query, body, headers, want)
	}
	release := func(path string, headers map[string]string, reservation map[string]any, attempt domain.RuntimeAcquireInput) {
		t.Helper()
		body := fmt.Sprintf(`{"fence":%v,"checkout_request_id":%q,"checkout_generation":1,"stopped":true,"proof":{"kind":"no_child","evidence_ref":""}}`, reservation["fence"], attempt.CheckoutRequestID)
		got := call(http.MethodPost, item(path, reservation)+"/release"+query, body, headers, http.StatusOK)
		require.Equal(t, "released", got["state"])
	}
	physicalID := domain.RuntimeCanonicalPoolID(f.owner, physical)
	logicalID := "binding:" + f.owner.String() + ":worker-b:" + profileRef
	physicalOnly, bothPools := []string{physicalID}, []string{physicalID, logicalID}
	slices.Sort(bothPools)
	expectedPools := []any{bothPools[0], bothPools[1]}
	claims := func(pool string, want int) {
		t.Helper()
		var count int
		require.NoError(t, f.db.Get(&count, "SELECT count(*) FROM runtime_reservation_pool_claims WHERE pool_id=$1", pool))
		require.Equal(t, want, count, pool)
	}
	type acceptedAttempt struct {
		attempt domain.RuntimeAcquireInput
		receipt map[string]any
	}
	raceAcquires := func(path string, headers map[string]string, view map[string]any, agent uuid.UUID, pools []string, racers, winners int) []acceptedAttempt {
		t.Helper()
		type result struct {
			acceptedAttempt
			code int
			raw  string
		}
		start := make(chan struct{})
		results := make(chan result, racers)
		for i := 0; i < racers; i++ {
			attempt := newAttempt(agent)
			body := acquireBody(view, attempt, pools)
			go func() {
				<-start
				code, receipt, raw := f.do(http.MethodPost, path+"/reservations"+query, body, headers)
				results <- result{acceptedAttempt{attempt, receipt}, code, raw}
			}()
		}
		close(start)
		replies := make([]result, 0, racers)
		for i := 0; i < racers; i++ {
			replies = append(replies, <-results)
		}
		won := make([]acceptedAttempt, 0, winners)
		for _, reply := range replies {
			if reply.code == http.StatusCreated {
				won = append(won, reply.acceptedAttempt)
				continue
			}
			require.Equal(t, http.StatusConflict, reply.code, reply.raw)
			require.Equal(t, "pool_exhausted", reply.receipt["details"])
		}
		require.Len(t, won, winners)
		return won
	}

	// A live reservation with a pre-change receipt counts toward the new cap.
	oldAttempt := newAttempt(f.worker)
	old := acquire(limited, worker, beforeLimited, oldAttempt, physicalOnly, http.StatusCreated)
	require.Equal(t, "consumed", consume(limited, worker, old, 1, http.StatusOK)["state"])
	apply := `{"if_revision":1,"profile_ref":"provider-b/gemini/api","max_concurrency":1}`
	call(http.MethodPut, patchLimit, apply, owner, http.StatusOK)
	stale := call(http.MethodPut, patchLimit, apply, owner, http.StatusConflict)
	require.Equal(t, "stale_revision", stale["details"])

	current := call(http.MethodGet, limited+query, "", worker, http.StatusOK)
	sharedView := call(http.MethodGet, shared+query, "", control, http.StatusOK)
	require.EqualValues(t, 2, current["revision"])
	require.Equal(t, beforeLimited["admission"], current["admission"])
	require.Equal(t, beforeShared["admission"], sharedView["admission"])
	require.Equal(t, beforeShared["binding"], sharedView["binding"])
	nextDesired := desired()
	require.Equal(t, before["pools"], nextDesired["pools"])
	require.Equal(t, before["accounts"], nextDesired["accounts"])
	require.Equal(t, before["profiles"], nextDesired["profiles"])
	wantBinding := before["bindings"].(map[string]any)["worker-b"].(map[string]any)
	wantBinding["reservation_limits"] = map[string]any{profileRef: map[string]any{"max_concurrency": float64(1)}}
	require.Equal(t, before["bindings"], nextDesired["bindings"])
	delete(wantBinding, "reservation_limits")
	projected := func(view map[string]any) map[string]any {
		return view["policy_projection"].(map[string]any)["profiles"].([]any)[0].(map[string]any)
	}
	require.Equal(t, expectedPools, projected(current)["reservation_pools"])
	require.NotContains(t, projected(sharedView), "reservation_pools")
	require.Equal(t, "gemini-4-neon", projected(current)["model"])

	preview := func(path string, headers map[string]string) map[string]any {
		t.Helper()
		result := call(http.MethodPost, path+"/preview"+query, `{"purpose":"new_launch","required_capabilities":["code"]}`, headers, http.StatusOK)
		require.Equal(t, false, result["launch_authorized"])
		return result
	}
	comparePreview := func(observation domain.RuntimePoolObservation, reason string, selected bool) {
		t.Helper()
		report(current, observation)
		got := preview(limited, worker)
		require.Equal(t, got, preview(shared, control))
		require.Equal(t, reason, got["trace"].([]any)[0].(map[string]any)["reason"])
		if selected {
			require.Equal(t, profileRef, got["selected_profile_id"])
			require.Equal(t, accountRef, got["selected_account_ref"])
		} else {
			require.NotContains(t, got, "selected_profile_id")
		}
	}
	exhausted := available
	exhausted.State = "exhausted"
	comparePreview(exhausted, "quota_blocked", false)
	staleCredential := available
	staleCredential.State, staleCredential.Verified, staleCredential.ErrorKind = "unknown", false, domain.RuntimePoolErrorCredentialStale
	comparePreview(staleCredential, domain.RuntimePoolErrorCredentialStale, false)
	oldEvidence := available
	oldEvidence.ObservedAt = time.Now().Add(-2 * time.Minute)
	comparePreview(oldEvidence, "pool_evidence_unavailable", false)
	comparePreview(available, "available", true)

	firstAttempt := newAttempt(f.worker)
	wrongPools := acquire(limited, worker, current, firstAttempt, physicalOnly, http.StatusConflict)
	require.Equal(t, "stale_revision", wrongPools["details"])
	blocked := acquire(limited, worker, current, firstAttempt, bothPools, http.StatusConflict)
	require.Equal(t, "pool_exhausted", blocked["details"])
	claims(physicalID, 1)
	claims(logicalID, 0)
	release(limited, worker, old, oldAttempt)
	first := acquire(limited, worker, current, firstAttempt, bothPools, http.StatusCreated)
	require.Equal(t, expectedPools, first["pools"])
	require.Equal(t, domain.RuntimePoolSetDigest(bothPools), first["pool_set_digest"])
	invalid := consume(limited, worker, first, 2, http.StatusConflict)
	require.Equal(t, "fence_mismatch", invalid["details"])
	read := call(http.MethodGet, item(limited, first)+query, "", worker, http.StatusOK)
	require.Equal(t, "reserved", read["state"])
	require.Nil(t, read["consume_receipt"])
	claims(physicalID, 1)
	claims(logicalID, 1)
	consumed := consume(limited, worker, first, 1, http.StatusOK)
	require.Equal(t, "consumed", consumed["state"])
	require.NotEmpty(t, consumed["consume_receipt"])

	secondAttempt := newAttempt(f.worker)
	blocked = acquire(limited, worker, current, secondAttempt, bothPools, http.StatusConflict)
	require.Equal(t, "pool_exhausted", blocked["details"])
	claims(physicalID, 1)
	claims(logicalID, 1)
	commonWinners := raceAcquires(shared, control, sharedView, common, physicalOnly, 7, 5)
	for _, won := range commonWinners {
		require.Equal(t, []any{physicalID}, won.receipt["pools"])
	}
	claims(physicalID, 6)
	sixthAttempt := newAttempt(common)
	blocked = acquire(shared, control, sharedView, sixthAttempt, physicalOnly, http.StatusConflict)
	require.Equal(t, "pool_exhausted", blocked["details"])
	wrongRelease := fmt.Sprintf(`{"fence":%v,"checkout_request_id":%q,"checkout_generation":2,"stopped":true,"proof":{"kind":"no_child","evidence_ref":""}}`, first["fence"], firstAttempt.CheckoutRequestID)
	refusedRelease := call(http.MethodPost, item(limited, first)+"/release"+query, wrongRelease, worker, http.StatusConflict)
	require.Equal(t, "writer_mismatch", refusedRelease["details"])
	require.Equal(t, "consumed", call(http.MethodGet, item(limited, first)+query, "", worker, http.StatusOK)["state"])
	claims(physicalID, 6)
	claims(logicalID, 1)
	release(limited, worker, first, firstAttempt)
	release(limited, worker, first, firstAttempt)
	claims(physicalID, 5)
	claims(logicalID, 0)
	sixth := acquire(shared, control, sharedView, sixthAttempt, physicalOnly, http.StatusCreated)
	blocked = acquire(limited, worker, current, secondAttempt, bothPools, http.StatusConflict)
	require.Equal(t, "pool_exhausted", blocked["details"])
	claims(physicalID, 6)
	claims(logicalID, 0)
	release(shared, control, sixth, sixthAttempt)
	second := acquire(limited, worker, current, secondAttempt, bothPools, http.StatusCreated)
	release(limited, worker, second, secondAttempt)
	claims(physicalID, 5)
	claims(logicalID, 0)
	wonCommon := commonWinners[0]
	release(shared, control, wonCommon.receipt, wonCommon.attempt)
	claims(physicalID, 4)
	limitedWinners := raceAcquires(limited, worker, current, f.worker, bothPools, 3, 1)
	wonLimited := limitedWinners[0]
	require.Equal(t, expectedPools, wonLimited.receipt["pools"])
	claims(physicalID, 5)
	claims(logicalID, 1)
	release(limited, worker, wonLimited.receipt, wonLimited.attempt)
	claims(physicalID, 4)
	claims(logicalID, 0)

	back := `{"if_revision":2,"profile_ref":"provider-b/gemini/api","max_concurrency":0}`
	inertBack := call(http.MethodPut, patchLimit, `{"if_revision":2,"profile_ref":"provider-b/gemini/api","max_concurrency":0,"dry_run":true}`, owner, http.StatusOK)
	require.Equal(t, current["digest"], inertBack["digest"])
	require.Equal(t, current["binding"], inertBack["binding"])
	require.Equal(t, expectedPools, projected(inertBack)["reservation_pools"])
	require.Equal(t, nextDesired, desired())
	stale = call(http.MethodPut, patchLimit, `{"if_revision":1,"profile_ref":"provider-b/gemini/api","max_concurrency":0,"dry_run":true}`, owner, http.StatusConflict)
	require.Equal(t, "stale_revision", stale["details"])
	call(http.MethodPut, patchLimit, back, owner, http.StatusOK)
	require.Equal(t, before, desired())
	rolledBack := call(http.MethodGet, limited+query, "", worker, http.StatusOK)
	require.EqualValues(t, 3, rolledBack["revision"])
	require.Equal(t, beforeLimited["admission"], rolledBack["admission"])
	require.NotContains(t, projected(rolledBack), "reservation_pools")
	sharedAfter := call(http.MethodGet, shared+query, "", control, http.StatusOK)
	require.Equal(t, beforeShared["admission"], sharedAfter["admission"])
	require.Equal(t, "stale_revision", call(http.MethodPut, patchLimit, back, owner, http.StatusConflict)["details"])
	require.Equal(t, before, desired())
	report(rolledBack, available)
	rollbackAttempt := newAttempt(f.worker)
	reverted := acquire(limited, worker, rolledBack, rollbackAttempt, physicalOnly, http.StatusCreated)
	require.Equal(t, []any{physicalID}, reverted["pools"])
	release(limited, worker, reverted, rollbackAttempt)
}
