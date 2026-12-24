package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/netutil"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func TestRuntimeGoogleStageReceiptHTTP(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	f := newRuntimeHTTP(t)
	ctx := t.Context()
	repo := postgres.NewRuntimeRepo(f.db)
	owner := postgres.RuntimeActor{UserID: f.ownerUser}
	receiver := postgres.RuntimeActor{UserID: f.receiverUser}
	projects := postgres.NewProjectRepo(f.db)
	agents := service.NewAgentService(postgres.NewAgentRepo(f.db), postgres.NewActivityLogRepo(f.db),
		postgres.NewWorkspaceRepo(f.db), postgres.NewUserRepo(f.db))
	agents.(service.AgentServiceConfigurable).SetAgentWorkspaceGrantRepo(postgres.NewAgentWorkspaceGrantRepo(f.db))
	register := func(ws uuid.UUID, name string) (uuid.UUID, uuid.UUID, string) {
		t.Helper()
		registration, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: ws, Name: name, AgentType: domain.AgentTypeClaudeCode})
		require.NoError(t, err)
		var grant uuid.UUID
		require.NoError(t, f.db.Get(&grant, `SELECT id FROM agent_workspace_grants WHERE workspace_id=$1 AND agent_id=$2`, ws, registration.Agent.ID))
		return registration.Agent.ID, grant, registration.APIKey
	}
	worker, workerGrant, workerKey := register(f.receiver, "Stage worker")
	peer, _, peerKey := register(f.receiver, "Stage peer")
	_, nativeGrant, nativeKey := register(f.owner, "Stage native observer")
	_, spendGrant, spendKey := register(f.owner, "Stage spend policy")
	repo.WithGoogleStageReporters(nativeGrant.String(), spendGrant.String())

	const lane = "worker-b"
	profileRef := domain.RuntimeGeminiAPIProfile
	accountRef := domain.RuntimeGeminiAPIAccount
	catalog, err := domain.ParseRuntimeCatalog(f.catalog)
	require.NoError(t, err)
	profile := catalog.Profiles["preferred"]
	profile.AccountRef, profile.ExecutionMode = accountRef, "api"
	profile.Model, profile.ModelDeveloper, profile.ModelFamily = "gemini-4-neon", "google", "gemini"
	catalog.Profiles[profileRef] = profile
	poolRefs := []string{"google/gemini/day", "google/gemini/minute"}
	for _, ref := range poolRefs {
		catalog.Pools[ref] = domain.RuntimePool{Provider: "google", ResourceRef: ref, MaxConcurrency: 2, Aliases: []string{}}
	}
	catalog.Accounts[accountRef] = domain.RuntimeAccount{
		Provider: "google", CredentialRef: "cred:fixture-gemini", QuotaPoolsByMode: map[string][]string{"api": poolRefs},
	}
	binding := catalog.Bindings[lane]
	binding.Binding = domain.RuntimeIdentity{AgentID: worker, WorkspaceID: f.receiver, GrantID: workerGrant}
	binding.PermittedProfiles = append(binding.PermittedProfiles, profileRef)
	binding.Policy.QA.Mode = "prefer"
	binding.ReservationLimits = map[string]domain.RuntimeReservationLimit{profileRef: {MaxConcurrency: 1}}
	catalog.Bindings[lane] = binding
	cfg, err := json.Marshal(catalog)
	require.NoError(t, err)
	snapshot, err := repo.Save(ctx, f.owner, owner, postgres.RuntimeSave{Config: cfg})
	require.NoError(t, err)
	f.runnerSwitch(true)
	enabled := true
	_, err = repo.Admit(ctx, f.owner, f.receiver, lane, receiver, postgres.RuntimeAdmissionInput{
		Enabled: &enabled, PermittedProfiles: []string{"preferred"},
	})
	require.NoError(t, err)

	p := &domain.Project{ID: uuid.New(), WorkspaceID: f.receiver, Name: "Gemini Stage", Slug: "stage-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, projects.Create(ctx, p))
	memberRepo := postgres.NewProjectMemberRepo(f.db)
	for _, id := range []uuid.UUID{worker, peer} {
		require.NoError(t, memberRepo.Create(ctx, &domain.ProjectMember{ID: uuid.New(), ProjectID: p.ID, AgentID: &id, Role: domain.RoleMember}))
	}
	review := &domain.TaskStatus{ID: uuid.New(), ProjectID: p.ID, Name: "Review", Slug: "review", Color: "#112233", Category: domain.StatusCategoryReview, IsDefault: true}
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(ctx, review))
	createTask := func(agent uuid.UUID) uuid.UUID {
		t.Helper()
		task := &domain.Task{ID: uuid.New(), ProjectID: p.ID, StatusID: review.ID, Title: "Stage receipt review",
			AssigneeID: &agent, AssigneeType: domain.AssigneeTypeAgent, Priority: domain.PriorityMedium,
			CreatedBy: f.receiverUser, CreatedByType: domain.ActorTypeUser}
		require.NoError(t, postgres.NewTaskRepo(f.db).Create(ctx, task, nil))
		return task.ID
	}
	task := createTask(worker)
	foreign := createTask(peer)
	admissionInput := postgres.RuntimeTaskAdmissionInput{
		IfCatalogRevision: snapshot.Revision, AgentID: worker, TaskID: task, ProfileID: profileRef, Model: profile.Model, Enabled: &enabled,
	}
	admission, err := repo.SetTaskAdmission(ctx, f.owner, f.receiver, lane, receiver, admissionInput)
	require.NoError(t, err)
	pools, ok := catalog.RuntimeProfilePools(f.owner, profileRef)
	require.True(t, ok)
	require.Len(t, pools, 2)
	require.NotEqual(t, admission.PoolSetDigest, domain.RuntimePoolSetDigest(pools), "the fence includes the binding limit pool")

	sha := strings.Repeat("a", 40)
	var head atomic.Value
	head.Store(sha)
	var forgeRequests atomic.Int64
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forgeRequests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("unexpected GitLab write: %s %s", r.Method, r.URL.Path)
			http.Error(w, "read-only fixture", http.StatusMethodNotAllowed)
			return
		}
		var payload any
		switch r.URL.Path {
		case "/api/v4/projects/team/mesh/merge_requests/12":
			currentHead := head.Load().(string)
			if currentHead == "" {
				http.Error(w, "GitLab unavailable", http.StatusServiceUnavailable)
				return
			}
			payload = map[string]any{"project_id": 41, "source_project_id": 41, "iid": 12, "sha": currentHead, "state": "opened", "draft": false,
				"web_url": "http://" + r.Host + "/team/mesh/-/merge_requests/12", "author": map[string]int{"id": 51}, "reviewers": []map[string]int{{"id": 52}}}
		case "/api/v4/projects/41":
			payload = map[string]any{"id": 41, "path_with_namespace": "team/mesh", "repository_access_level": "private"}
		case "/api/v4/projects/41/members/all/52":
			payload = map[string]any{"id": 52, "state": "active", "access_level": 20, "expires_at": nil}
		default:
			t.Errorf("unexpected GitLab request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(forge.Close)
	client := gitlab.NewClient(forge.URL, "runtime-fixture")
	repo.WithRuntimeReviewGitLab(func(_ context.Context, ws uuid.UUID) (postgres.RuntimeReviewGitLab, bool) {
		return client, ws == f.receiver
	})
	mr := forge.URL + "/team/mesh/-/merge_requests/12"
	_, err = f.db.Exec(`INSERT INTO vcs_links(task_id,provider,link_type,external_id,url) VALUES ($1,'gitlab','pr','12',$2)`, task, mr)
	require.NoError(t, err)
	access, err := json.Marshal([]domain.RepositoryRef{{Provider: "gitlab", Host: strings.TrimPrefix(forge.URL, "http://"), ProjectPath: "team/mesh"}})
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE agents SET repository_access=$2,repository_access_revision=1 WHERE id=$1`, worker, access)
	require.NoError(t, err)
	provenance := domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: task, ArtifactRevision: sha, Complete: true,
		Authors:        []domain.RuntimeAuthor{{AgentID: peer, ModelDeveloper: "other", ModelFamily: "other"}},
		OrdinaryReview: &domain.RuntimeNativeReviewer{AgentID: worker, GitLabUserID: 52, MergeRequestURL: mr}}
	require.NoError(t, repo.Attest(ctx, f.owner, "runner-a", postgres.RuntimeActor{AgentID: f.reporter, AuthWorkspaceID: f.owner}, provenance))

	e := echo.New()
	e.HTTPErrorHandler = NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(mw.DualAuth(nil, agents, nil), mw.AgentReadOnlyGuard(), mw.WorkspaceRLS(f.db, projects),
		mw.RequireWorkspaceMemberScoped(f.db), mw.RequireTaskProjectMember(f.db))
	h := NewRuntimeHandler(repo)
	api.POST("/workspaces/:ws_id/runtime/bindings/:binding_id/google-stage-receipt", h.GoogleStageReceipt)
	api.PUT("/workspaces/:ws_id/runtime/google-stage/native-attestation", h.SaveGoogleStageNative)
	api.PUT("/workspaces/:ws_id/runtime/google-stage/spend-attestation", h.SaveGoogleStageSpend)
	endpoint := "/api/v1/workspaces/" + f.receiver.String() + "/runtime/bindings/" + lane + "/google-stage-receipt?resource_owner_workspace_id=" + f.owner.String()
	nativeURL := "/api/v1/workspaces/" + f.owner.String() + "/runtime/google-stage/native-attestation"
	spendURL := "/api/v1/workspaces/" + f.owner.String() + "/runtime/google-stage/spend-attestation"
	call := func(method, path, key string, payload any, code int) *httptest.ResponseRecorder {
		t.Helper()
		body, marshalErr := json.Marshal(payload)
		require.NoError(t, marshalErr)
		req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		if key != "" {
			req.Header.Set("X-Agent-Key", key)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, code, rec.Code, "%s %s: %s", method, path, rec.Body)
		return rec
	}
	fence := domain.RuntimeStageFence{
		RuntimeStageCatalog: domain.RuntimeStageCatalog{CatalogRevision: admission.CatalogRevision, CatalogDigest: admission.CatalogDigest},
		AdmissionRevision:   admission.Revision,
	}
	q := domain.RuntimeStageQuery{Lane: lane, AgentID: worker, TaskID: task, ArtifactID: task.String(), ArtifactRevision: sha,
		ProfileID: profileRef, Fence: fence, ProfileRevision: admission.ProfileRevision, PoolSetDigest: admission.PoolSetDigest}
	read := func(decision, reason string) domain.RuntimeStageReceipt {
		t.Helper()
		result := call(http.MethodPost, endpoint, workerKey, q, http.StatusOK)
		require.Equal(t, "private, no-store", result.Header().Get("Cache-Control"))
		for _, private := range []string{"fixture-gemini", "credential_ref", "grant_fingerprint", "api_key"} {
			require.NotContains(t, result.Body.String(), private)
		}
		var receipt domain.RuntimeStageReceipt
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &receipt))
		require.Equal(t, q, receipt.Query)
		require.Equal(t, decision, receipt.Decision)
		require.Equal(t, reason, receipt.Reason)
		require.Equal(t, "allowed", receipt.AdmissionStatus)
		require.False(t, receipt.LaunchAuthorized)
		require.JSONEq(t, `[["`+profileRef+`",["`+pools[0]+`","`+pools[1]+`"]]]`, mustStageJSON(t, receipt.APIProfilePools))
		return receipt
	}

	observed := time.Now().Unix() - 12
	native := domain.RuntimeStageNativeReport{
		RuntimeStageEvidenceWindow: domain.RuntimeStageEvidenceWindow{SourceRef: "stand:native", ObservedAt: observed, ValidUntil: observed + 80},
		RuntimeStageCatalog:        fence.RuntimeStageCatalog, ProfileID: profileRef,
		ExternalAccountRef: domain.RuntimeGeminiNativeAccount, ExactAccountReady: true, AuthStatus: "verified",
		Pools: map[string]string{pools[0]: "available", pools[1]: "available"},
	}
	spend := domain.RuntimeStageSpendReport{
		RuntimeStageEvidenceWindow: domain.RuntimeStageEvidenceWindow{SourceRef: "stand:spend", ObservedAt: observed, ValidUntil: observed + 70},
		Query:                      q, SpendStatus: "available",
	}
	call(http.MethodPost, endpoint, "", q, http.StatusUnauthorized)
	call(http.MethodPost, endpoint, peerKey, q, http.StatusForbidden)
	call(http.MethodPut, nativeURL, spendKey, native, http.StatusForbidden)
	call(http.MethodPut, spendURL, nativeKey, spend, http.StatusForbidden)
	call(http.MethodPut, nativeURL, workerKey, native, http.StatusForbidden)
	call(http.MethodPut, spendURL, workerKey, spend, http.StatusForbidden)
	require.Equal(t, "unknown", read("hold", "stage_native_unavailable").SpendStatus)
	wrongNative := native
	wrongNative.ExternalAccountRef = "other-account"
	call(http.MethodPut, nativeURL, nativeKey, wrongNative, http.StatusBadRequest)
	require.False(t, read("hold", "stage_native_unavailable").ExactAccountReady)
	stale := native
	stale.ObservedAt, stale.ValidUntil = observed-60, observed-1
	call(http.MethodPut, nativeURL, nativeKey, stale, http.StatusBadRequest)
	call(http.MethodPut, nativeURL, nativeKey, native, http.StatusNoContent)
	require.Equal(t, "unknown", read("hold", "stage_spend_unknown").SpendStatus)
	call(http.MethodPut, spendURL, spendKey, spend, http.StatusNoContent)

	positive := read("available", "")
	require.Equal(t, domain.RuntimeGeminiNativeAccount, positive.ExternalAccountRef)
	require.True(t, positive.ExactAccountReady)
	require.Equal(t, "verified", positive.AuthStatus)
	require.Equal(t, "available", positive.SpendStatus)
	require.True(t, positive.APIStageComplete)
	require.NotEmpty(t, positive.SourceRef)
	require.Equal(t, native.SourceRef, positive.NativeSourceRef)
	require.Equal(t, spend.SourceRef, positive.SpendSourceRef)
	require.Equal(t, observed, positive.ObservedAt)
	require.Greater(t, positive.ValidUntil, time.Now().Unix())
	require.Len(t, positive.PoolEvidence, len(pools))
	call(http.MethodPut, spendURL, spendKey, spend, http.StatusNoContent)
	conflicting := spend
	conflicting.SpendStatus = "exhausted"
	call(http.MethodPut, spendURL, spendKey, conflicting, http.StatusConflict)
	read("available", "")

	diff := q
	diff.ArtifactID = foreign.String()
	call(http.MethodPost, endpoint, workerKey, diff, http.StatusBadRequest)
	diff = q
	diff.ArtifactID, diff.ArtifactRevision = "", ""
	call(http.MethodPost, endpoint, workerKey, diff, http.StatusConflict)
	diff = q
	diff.TaskID, diff.ArtifactID = foreign, foreign.String()
	call(http.MethodPost, endpoint, workerKey, diff, http.StatusNotFound)
	require.NoError(t, memberRepo.DeleteAgent(ctx, p.ID, worker))
	call(http.MethodPost, endpoint, workerKey, q, http.StatusNotFound)
	require.NoError(t, memberRepo.Create(ctx, &domain.ProjectMember{ID: uuid.New(), ProjectID: p.ID, AgentID: &worker, Role: domain.RoleMember}))
	diff = q
	diff.Fence.AdmissionRevision++
	call(http.MethodPost, endpoint, workerKey, diff, http.StatusConflict)
	diff = q
	diff.PoolSetDigest = domain.RuntimePoolSetDigest(pools)
	call(http.MethodPost, endpoint, workerKey, diff, http.StatusConflict)
	for _, changed := range []string{strings.Repeat("b", 40), ""} {
		head.Store(changed)
		call(http.MethodPost, endpoint, workerKey, q, http.StatusConflict)
	}
	head.Store(sha)

	native.ObservedAt++
	native.AuthStatus = "unverified"
	call(http.MethodPut, nativeURL, nativeKey, native, http.StatusNoContent)
	require.Equal(t, "unverified", read("hold", "stage_native_unverified").AuthStatus)
	native.AuthStatus = "verified"

	native.ObservedAt++
	native.Pools = map[string]string{pools[0]: "quota_exhausted"}
	call(http.MethodPut, nativeURL, nativeKey, native, http.StatusNoContent)
	partial := read("hold", "stage_pool_evidence_incomplete")
	require.False(t, partial.APIStageComplete)
	require.Equal(t, "unknown", partial.PoolEvidence[1].Status)
	native.ObservedAt++
	native.Pools[pools[1]] = "quota_exhausted"
	call(http.MethodPut, nativeURL, nativeKey, native, http.StatusNoContent)
	exhausted := read("quota_exhausted", "stage_pool_exhausted")
	require.True(t, exhausted.APIStageComplete)
	for _, pool := range exhausted.PoolEvidence {
		require.Equal(t, "quota_exhausted", pool.Status)
	}
	for _, status := range []string{"unknown", "exhausted", "available"} {
		spend.SpendStatus = status
		spend.ObservedAt++
		call(http.MethodPut, spendURL, spendKey, spend, http.StatusNoContent)
		if status != "available" {
			require.Equal(t, status, read("hold", "stage_spend_"+status).SpendStatus)
		}
	}
	native.ObservedAt++
	native.Pools = map[string]string{pools[0]: "available", pools[1]: "available"}
	call(http.MethodPut, nativeURL, nativeKey, native, http.StatusNoContent)
	read("available", "")

	// Advance the observations past expiry in storage without waiting on wall time.
	_, err = f.db.Exec(`UPDATE runtime_google_stage_spend SET report=jsonb_set(report,'{valid_until}',to_jsonb($2::bigint))
 WHERE task_id=$1`, task, time.Now().Unix()-1)
	require.NoError(t, err)
	require.Equal(t, "unknown", read("hold", "stage_spend_unknown").SpendStatus)
	spend.ObservedAt++
	call(http.MethodPut, spendURL, spendKey, spend, http.StatusNoContent)
	_, err = f.db.Exec(`UPDATE runtime_google_stage_native n SET report=jsonb_set(n.report,'{valid_until}',to_jsonb($2::bigint))
 FROM integration_configs c WHERE c.id=n.integration_id AND c.workspace_id=$1`, f.owner, time.Now().Unix()-1)
	require.NoError(t, err)
	require.False(t, read("hold", "stage_native_unavailable").APIStageComplete)
	native.ObservedAt++
	call(http.MethodPut, nativeURL, nativeKey, native, http.StatusNoContent)

	// Re-reading does not allocate, consume, or update any admission or lease.
	reservationState := func() string {
		t.Helper()
		var state string
		require.NoError(t, f.db.Get(&state, `SELECT jsonb_build_array(
 (SELECT jsonb_agg(r.*) FROM runtime_reservations r WHERE r.task_id=$1),
 (SELECT jsonb_agg(c.*) FROM runtime_reservation_pool_claims c JOIN runtime_reservations r ON r.id=c.reservation_id WHERE r.task_id=$1),
 (SELECT jsonb_agg(a.*) FROM runtime_task_admissions a WHERE a.task_id=$1),
 (SELECT to_jsonb(t) FROM tasks t WHERE t.id=$1))::text`, task))
		return state
	}
	before := reservationState()
	require.True(t, strings.HasPrefix(before, "[null, null, "), before)
	read("available", "")
	read("available", "")
	require.Equal(t, before, reservationState())
	require.Positive(t, forgeRequests.Load(), "QA control must actually read GitLab")

	admissionInput.IfRevision = admission.Revision
	updated, err := repo.SetTaskAdmission(ctx, f.owner, f.receiver, lane, receiver, admissionInput)
	require.NoError(t, err)
	require.Greater(t, updated.Revision, admission.Revision)
	call(http.MethodPost, endpoint, workerKey, q, http.StatusConflict)
	q.Fence.AdmissionRevision = updated.Revision
	require.Equal(t, "unknown", read("hold", "stage_spend_unknown").SpendStatus)

	_, err = f.db.Exec(`UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, spendGrant)
	require.NoError(t, err)
	require.Equal(t, "unknown", read("hold", "stage_sources_unavailable").SpendStatus)
	t.Log("verified live HTTP contract with isolated Postgres, real agent-key auth, read-only QA forge fixture and unchanged reservation/admission state")
}

func mustStageJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}
