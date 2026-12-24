package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	"github.com/entire-vc/evc-mesh/internal/netutil"
)

func TestRuntimeOrdinaryReviewDB(t *testing.T) {
	t.Run("legacy_fingerprint_matches_runner_reporter", func(t *testing.T) {
		access := &domain.RuntimeLegacyRepositoryAccess{ConfigDigest: strings.Repeat("d", 64),
			Repositories: []domain.RepositoryRef{
				{Provider: "gitlab", Host: "git.example", ProjectPath: "team/mesh"},
				{Provider: "gitlab", Host: "git.example", ProjectPath: "team/support"},
			}}
		got, err := ordinaryLegacyPolicyDigest(access)
		require.NoError(t, err)
		require.Equal(t, "733ba5a7dc1916564f31194881f99a01c86b08c4f0906fee3cbd1d01c9154378", got)
	})
	for _, mode := range []string{"prefer", "strict"} {
		t.Run(mode, func(t *testing.T) {
			testRuntimeOrdinaryReviewDB(t, mode)
		})
	}
}

func testRuntimeOrdinaryReviewDB(t *testing.T, mode string) {
	ctx := t.Context()
	f := seedReservation(t, func(c *domain.RuntimeCatalog) {
		reserve := c.Profiles["reserve"]
		reserve.Model, reserve.ModelDeveloper, reserve.ModelFamily = "kimi", "moonshot", "kimi"
		c.Profiles["reserve"] = reserve
		google := reserve
		google.AccountRef, google.Model, google.ModelDeveloper, google.ModelFamily = "google", "gemini", "google", "gemini"
		c.Profiles["google"] = google
		account := c.Accounts["reserve"]
		account.CredentialRef = "cred:prepared-google"
		account.QuotaPoolsByMode = map[string][]string{"subscription": {"google-window"}}
		c.Accounts["google"] = account
		pool := c.Pools["reserve-window"]
		pool.ResourceRef = "google-window"
		c.Pools["google-window"] = pool

		b := c.Bindings["worker-b"]
		b.PermittedProfiles = append(b.PermittedProfiles, "google")
		b.Policy.QA.Mode = mode
		b.Policy.PrimaryProfiles = []string{"reserve", "preferred", "google"}
		b.Policy.QuotaEdges = map[string][]string{}
		b.Policy.PreferredAccounts = map[string]string{}
		b.Policy.MaxAttempts = 3
		c.Bindings["worker-b"] = b
	})
	enabled := true
	_, err := f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{
		IfRevision: 1, Enabled: &enabled, PermittedProfiles: f.catalog.Bindings["worker-b"].PermittedProfiles,
	})
	require.NoError(t, err)
	snapshot, err := f.repo.Inventory(ctx, f.owner, f.ownerActor)
	require.NoError(t, err)
	report := func(googleAvailable, codexFresh bool) {
		t.Helper()
		now := time.Now().Add(-time.Second)
		pools := map[string]domain.RuntimePoolObservation{
			"reserve-window": {State: "exhausted", Verified: true, ObservedAt: now},
			"shared-window":  {State: "available", Verified: true, ObservedAt: now},
			"long-window":    {State: "available", Verified: true, ObservedAt: now},
			"google-window":  {State: "unknown", ObservedAt: now},
		}
		if googleAvailable {
			pools["google-window"] = domain.RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now}
		}
		models := map[string]domain.RuntimeModelObservation{}
		for _, ref := range []string{"reserve", "preferred", "google"} {
			p := f.catalog.Profiles[ref]
			observed := now
			if ref == "preferred" && !codexFresh {
				observed = now.Add(-time.Hour)
			}
			models[ref] = domain.RuntimeModelObservation{Model: p.Model, ModelDeveloper: p.ModelDeveloper, ModelFamily: p.ModelFamily, ObservedAt: observed}
		}
		require.NoError(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, domain.RuntimeReport{
			SchemaVersion: 2, Revision: snapshot.Revision, Digest: snapshot.Digest, Status: "applied",
			Capabilities: f.catalog.Controllers["runner-a"].Capabilities, Pools: pools, Profiles: models,
		}))
	}
	report(false, true)

	task, request := f.checkedOutTask(t)
	status := &domain.TaskStatus{ID: uuid.New(), ProjectID: f.project, Name: "Review", Slug: "review", Category: domain.StatusCategoryReview, Color: "#000000"}
	require.NoError(t, NewTaskStatusRepo(f.db).Create(ctx, status))
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET status_id=$2,assignee_type='agent',assignee_id=$3,
 reviewer_type='agent',reviewer_id=$4,status_changed_at=clock_timestamp(),result_kind='change'
 WHERE id=$1`, task, status.ID, f.worker.AgentID, uuid.New())
	require.NoError(t, err)

	exactHead := strings.Repeat("a", 40)
	const primaryPath = "/team/mesh/-/merge_requests/12"
	const secondPath = "/team/support/-/merge_requests/13"
	var forgeMu sync.Mutex
	forge := struct {
		origin, head          string
		reviewer, author      int
		secondaryAccess, hold bool
		unavailable           bool
	}{head: exactHead, reviewer: 52, author: 51, secondaryAccess: true}
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forgeMu.Lock()
		defer forgeMu.Unlock()
		var result any
		switch r.URL.Path {
		case "/api/v4/projects/team/mesh/merge_requests/12":
			if forge.unavailable {
				http.Error(w, "GitLab unavailable", http.StatusServiceUnavailable)
				return
			}
			labels := []string{}
			if forge.hold {
				labels = append(labels, "hold")
			}
			result = map[string]any{"project_id": 41, "source_project_id": 41, "iid": 12, "sha": forge.head,
				"web_url": forge.origin + primaryPath, "state": "opened", "draft": false, "labels": labels,
				"author": map[string]int{"id": forge.author}, "reviewers": []map[string]int{{"id": forge.reviewer}}}
		case "/api/v4/projects/team/support/merge_requests/13":
			result = map[string]any{"project_id": 42, "source_project_id": 42, "iid": 13, "sha": strings.Repeat("b", 40),
				"web_url": forge.origin + secondPath, "state": "merged", "draft": false}
		case "/api/v4/projects/41":
			result = map[string]any{"id": 41, "path_with_namespace": "team/mesh", "repository_access_level": "private"}
		case "/api/v4/projects/42":
			result = map[string]any{"id": 42, "path_with_namespace": "team/support", "repository_access_level": "private"}
		case "/api/v4/projects/41/members/all/52", "/api/v4/projects/42/members/all/52":
			if r.URL.Path == "/api/v4/projects/42/members/all/52" && !forge.secondaryAccess {
				http.NotFound(w, r)
				return
			}
			result = map[string]any{"id": 52, "state": "active", "access_level": 20, "expires_at": nil}
		default:
			t.Errorf("unexpected GitLab request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	}))
	defer server.Close()
	changeForge := func(change func()) {
		forgeMu.Lock()
		defer forgeMu.Unlock()
		change()
	}
	changeForge(func() { forge.origin = server.URL })
	client := gitlab.NewClient(server.URL, "runtime-fixture")
	f.repo.WithRuntimeReviewGitLab(func(_ context.Context, ws uuid.UUID) (RuntimeReviewGitLab, bool) {
		return client, ws == f.receiver
	})
	binding, err := f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	require.True(t, binding.OrdinaryReviewScopeV1)
	require.True(t, binding.OrdinaryLegacyAccessV1)
	for id, path := range map[string]string{"12": primaryPath, "13": secondPath} {
		_, insertErr := f.db.ExecContext(ctx, `INSERT INTO vcs_links(task_id,provider,link_type,external_id,url)
 VALUES ($1,'gitlab','pr',$2,$3)`, task, id, server.URL+path)
		require.NoError(t, insertErr)
	}
	// Auxiliary links can include unrelated MRs.
	_, err = f.db.ExecContext(ctx, `INSERT INTO vcs_links(task_id,provider,link_type,external_id,url,metadata)
 VALUES ($1,'gitlab','commit','commit-ref',$2 || '/team/mesh/-/commit/abc','{}'),
        ($1,'gitlab','branch','branch-ref',$2 || '/team/mesh/-/tree/main','{}'),
        ($1,'gitlab','reference','ref',$2 || '/other/project/-/merge_requests/1','{}'),
        ($1,'gitlab','pr','review-ref',$2 || '/other/project/-/merge_requests/2','{"role":"review"}'),
        ($1,'gitlab','pr','mention-ref',$2 || '/other/project/-/merge_requests/3','{"relation":"relates_to"}')`,
		task, server.URL)
	require.NoError(t, err)
	setAccess := func(paths ...string) {
		t.Helper()
		repos := make([]domain.RepositoryRef, 0, len(paths))
		for _, path := range paths {
			repos = append(repos, domain.RepositoryRef{Provider: "gitlab", Host: strings.TrimPrefix(server.URL, "http://"), ProjectPath: path})
		}
		data, marshalErr := json.Marshal(repos)
		require.NoError(t, marshalErr)
		_, updateErr := f.db.ExecContext(ctx, `UPDATE agents SET repository_access=$2,repository_access_revision=COALESCE(repository_access_revision,0)+1 WHERE id=$1`, f.worker.AgentID, data)
		require.NoError(t, updateErr)
	}
	setAccess("team/mesh", "team/support")

	author := domain.RuntimeAuthor{AgentID: uuid.New(), ModelDeveloper: "developer-a", ModelFamily: "family-a"}
	attestation := domain.RuntimeProvenanceReport{ControllerRef: "runner-a", ArtifactID: task, ArtifactRevision: exactHead, Complete: true,
		Authors: []domain.RuntimeAuthor{author}}
	input := domain.RuntimePreviewInput{Purpose: "new_launch", ArtifactID: task, ArtifactRevision: exactHead, RequiredCapabilities: []string{"code"}}
	preview := func() *domain.RuntimePreview {
		t.Helper()
		p, previewErr := f.repo.Preview(ctx, f.owner, f.receiver, "worker-b", f.worker, input)
		require.NoError(t, previewErr)
		require.False(t, p.LaunchAuthorized)
		return p
	}
	refused := func(reason string) {
		t.Helper()
		p := preview()
		require.Equal(t, reason, p.Reason)
		require.Empty(t, p.SelectedProfileID)
		require.Empty(t, p.OrdinaryReviewDigest)
	}
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	refused("sibling_evidence_unknown")
	attestation.OrdinaryReview = &domain.RuntimeNativeReviewer{AgentID: f.worker.AgentID, GitLabUserID: 52, MergeRequestURL: server.URL + primaryPath}
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", f.worker, attestation))
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	if mode == "strict" {
		refused("sibling_evidence_unknown")
		acquire := f.acquireInput(t, "preferred", task, request, "strict-review-worker", "strict-review-key")
		acquire.OrdinaryReview = &domain.RuntimeOrdinaryReviewInput{ArtifactID: task, ArtifactRevision: exactHead,
			RequiredCapabilities: input.RequiredCapabilities, PreviewDigest: strings.Repeat("a", 64)}
		_, _, acquireErr := f.acquire(acquire)
		requireReason(t, acquireErr, http.StatusConflict, "ordinary_review_scope_changed")
		require.Zero(t, f.activeCount(t))
		return
	}
	// Runner's advisory reserve precedes checkout. A preview at this point
	// can select a profile, but only a new preview under checkout can admit it.
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET checked_out_by=NULL,checkout_token=NULL,
 checkout_expires=NULL,checkout_request_id=NULL,checkout_generation=0 WHERE id=$1`, task)
	require.NoError(t, err)
	advisory := preview()
	require.Equal(t, "preferred", advisory.SelectedProfileID, "%s: %+v", advisory.Reason, advisory.Trace)
	require.Equal(t, domain.RuntimeOrdinaryReviewPreferFallback, advisory.Reason)
	require.NotEmpty(t, advisory.OrdinaryReviewDigest)
	stale := f.acquireInput(t, "preferred", task, request, "before-checkout-worker", "before-checkout-key")
	stale.OrdinaryReview = &domain.RuntimeOrdinaryReviewInput{ArtifactID: task, ArtifactRevision: exactHead,
		RequiredCapabilities: input.RequiredCapabilities, PreviewDigest: advisory.OrdinaryReviewDigest}
	_, _, err = f.acquire(stale)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_changed")
	require.Zero(t, f.activeCount(t))
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET checked_out_by=$2,checkout_token=$3,
 checkout_expires=now()+interval '1 hour',checkout_generation=1,checkout_request_id=$4 WHERE id=$1`,
		task, f.worker.AgentID, uuid.New(), request)
	require.NoError(t, err)

	p := preview()
	require.NotEqual(t, advisory.OrdinaryReviewDigest, p.OrdinaryReviewDigest)
	_, _, err = f.acquire(stale)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_changed")
	require.Zero(t, f.activeCount(t))
	require.Equal(t, "preferred", p.SelectedProfileID, "%s: %+v", p.Reason, p.Trace)
	require.Equal(t, domain.RuntimeOrdinaryReviewPreferFallback, p.Reason)
	require.NotEmpty(t, p.OrdinaryReviewDigest)
	var trace []string
	for _, step := range p.Trace {
		trace = append(trace, step.Reason)
	}
	require.Equal(t, []string{"quota_blocked", "not_independent", "pool_evidence_unavailable", domain.RuntimeOrdinaryReviewPreferFallback}, trace)

	entryProbe := f.acquireInput(t, "preferred", task, request, "review-entry-worker", "review-entry-key")
	entryProbe.OrdinaryReview = &domain.RuntimeOrdinaryReviewInput{ArtifactID: task, ArtifactRevision: exactHead,
		RequiredCapabilities: input.RequiredCapabilities, PreviewDigest: p.OrdinaryReviewDigest}
	entryRefused := func() {
		t.Helper()
		refused("sibling_evidence_unknown")
		_, _, acquireErr := f.acquire(entryProbe)
		requireReason(t, acquireErr, http.StatusConflict, "ordinary_review_scope_changed")
		require.Zero(t, f.activeCount(t))
	}
	setResultKind := func(kind domain.ResultKind) {
		t.Helper()
		_, updateErr := f.db.ExecContext(ctx, `UPDATE tasks SET result_kind=$2 WHERE id=$1`, task, kind)
		require.NoError(t, updateErr)
	}
	setResultKind(domain.ResultKindOps)
	entryRefused()
	setResultKind(domain.ResultKindChange)

	setPrimaryLink := func(linkType domain.VCSLinkType, metadata string) {
		t.Helper()
		_, updateErr := f.db.ExecContext(ctx, `UPDATE vcs_links SET link_type=$3,metadata=$4
 WHERE task_id=$1 AND url=$2`, task, server.URL+primaryPath, linkType, metadata)
		require.NoError(t, updateErr)
	}
	setPrimaryLink(domain.VCSLinkTypeReference, `{}`)
	entryRefused()
	setPrimaryLink(domain.VCSLinkTypePR, `{"role":"review"}`)
	entryRefused()
	setPrimaryLink(domain.VCSLinkTypePR, `{"relation":"relates_to"}`)
	entryRefused()
	setPrimaryLink(domain.VCSLinkTypePR, `{}`)
	require.Equal(t, p.OrdinaryReviewDigest, preview().OrdinaryReviewDigest)

	// The same task, reviewer, MR and HEAD can enter a new review. Freshness
	// alone cannot make evidence from the previous review entry usable.
	var reviewOpenedAt time.Time
	err = f.db.GetContext(ctx, &reviewOpenedAt, `UPDATE tasks SET status_changed_at=clock_timestamp()
 WHERE id=$1 RETURNING status_changed_at`, task)
	require.NoError(t, err)
	entryRefused()
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	reopened := preview()
	require.Equal(t, domain.RuntimeOrdinaryReviewPreferFallback, reopened.Reason)
	require.NotEmpty(t, reopened.OrdinaryReviewDigest)
	require.NotEqual(t, entryProbe.OrdinaryReview.PreviewDigest, reopened.OrdinaryReviewDigest)
	_, _, err = f.acquire(entryProbe)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_changed")
	require.Zero(t, f.activeCount(t))

	report(true, true)
	independent := preview()
	require.Equal(t, "google", independent.SelectedProfileID)
	require.Equal(t, "independent_reviewer_available", independent.Reason)
	report(false, false)
	refused("sibling_evidence_unknown")
	report(false, true)
	_, err = f.db.ExecContext(ctx, `UPDATE runtime_artifact_provenance SET recorded_at=clock_timestamp()-interval '1 hour' WHERE artifact_id=$1`, task)
	require.NoError(t, err)
	refused("sibling_evidence_unknown")
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))

	changeForge(func() { forge.author = 52 })
	refused("sibling_evidence_unknown")
	changeForge(func() { forge.author, forge.reviewer = 51, 53 })
	refused("sibling_evidence_unknown")
	changeForge(func() { forge.reviewer, forge.hold = 52, true })
	refused("sibling_evidence_unknown")
	changeForge(func() { forge.hold, forge.secondaryAccess = false, false })
	refused("sibling_evidence_unknown")
	changeForge(func() { forge.secondaryAccess = true })
	setAccess("team/mesh")
	refused("sibling_evidence_unknown")
	setAccess("team/mesh", "team/support")

	// A normally assigned native reviewer may still use the legacy Runner policy.
	// The controller attests the loaded policy; Mesh still verifies each GitLab repo.
	useLegacyAccess := func() {
		t.Helper()
		_, resetErr := f.db.ExecContext(ctx, `UPDATE agents SET repository_access=NULL,
 repository_access_revision=NULL WHERE id=$1`, f.worker.AgentID)
		require.NoError(t, resetErr)
	}
	useLegacyAccess()
	refused("sibling_evidence_unknown")
	legacy := &domain.RuntimeLegacyRepositoryAccess{ObservedAt: time.Now().Add(-time.Second),
		ConfigDigest: strings.Repeat("d", 64), Repositories: []domain.RepositoryRef{
			{Provider: "gitlab", Host: strings.TrimPrefix(server.URL, "http://"), ProjectPath: "team/mesh"},
			{Provider: "gitlab", Host: strings.TrimPrefix(server.URL, "http://"), ProjectPath: "team/support"},
		}}
	attestation.OrdinaryReview.LegacyAccess = legacy
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", f.worker, attestation))
	legacy.ConfigDigest = "invalid"
	require.Error(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	legacy.ConfigDigest = strings.Repeat("d", 64)
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	legacyRoute := preview()
	require.Equal(t, "preferred", legacyRoute.SelectedProfileID, "%s: %+v", legacyRoute.Reason, legacyRoute.Trace)
	require.NotEmpty(t, legacyRoute.OrdinaryReviewDigest)
	policyDigest, err := ordinaryLegacyPolicyDigest(legacy)
	require.NoError(t, err)
	require.NotNil(t, legacyRoute.OrdinaryLegacyPolicyDigest)
	require.Equal(t, policyDigest, *legacyRoute.OrdinaryLegacyPolicyDigest)
	changeForge(func() { forge.secondaryAccess = false })
	refused("sibling_evidence_unknown")
	changeForge(func() { forge.secondaryAccess = true })
	repos := legacy.Repositories
	legacy.Repositories = repos[:1]
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	refused("sibling_evidence_unknown")
	legacy.Repositories = repos
	legacy.ObservedAt = time.Now().Add(-time.Hour)
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	refused("sibling_evidence_unknown")
	legacy.ObservedAt = time.Now().Add(-time.Second)
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	setAccess()
	refused("sibling_evidence_unknown")
	setAccess("team/mesh")
	refused("sibling_evidence_unknown")
	setAccess("team/mesh", "team/support")
	typedRoute := preview()
	require.Equal(t, "preferred", typedRoute.SelectedProfileID)
	require.NotEqual(t, legacyRoute.OrdinaryReviewDigest, typedRoute.OrdinaryReviewDigest)
	require.NotNil(t, typedRoute.OrdinaryLegacyPolicyDigest)
	require.Empty(t, *typedRoute.OrdinaryLegacyPolicyDigest)
	useLegacyAccess()

	p = preview()
	require.Equal(t, "preferred", p.SelectedProfileID)
	acquire := f.acquireInput(t, "preferred", task, request, "ordinary-review-worker", "ordinary-review-key")
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_required")
	cleared := attestation
	cleared.OrdinaryReview = nil
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, cleared))
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_required")

	changeForge(func() { forge.unavailable = true })
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_required")
	require.Zero(t, f.activeCount(t))
	changeForge(func() { forge.unavailable = false })
	_, err = f.db.ExecContext(ctx, `DELETE FROM vcs_links WHERE task_id=$1 AND url=$2`, task, server.URL+primaryPath)
	require.NoError(t, err)
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_required")
	require.Zero(t, f.activeCount(t))
	_, err = f.db.ExecContext(ctx, `INSERT INTO vcs_links(task_id,provider,link_type,external_id,url)
 VALUES ($1,'gitlab','pr','12',$2)`, task, server.URL+primaryPath)
	require.NoError(t, err)

	// A fresh revision should take the existing unscoped admission route. If the
	// forge flips back to the marked revision before consume, no start is issued.
	changeForge(func() { forge.head = strings.Repeat("e", 40) })
	ordinary := f.acquireInput(t, "preferred", task, request, "new-head-worker", "new-head-key")
	old, _, err := f.acquire(ordinary)
	require.NoError(t, err)
	require.Equal(t, domain.RuntimeReservationReserved, old.State)
	changeForge(func() { forge.head = exactHead })
	_, err = f.repo.ConsumeReservation(ctx, f.owner, f.receiver, "worker-b", old.ReservationID, f.worker,
		domain.RuntimeConsumeInput{Fence: old.Fence, CheckoutGeneration: 1, RunLeaseSeconds: 600})
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_required")
	_, err = f.repo.ReleaseReservation(ctx, f.owner, f.receiver, "worker-b", old.ReservationID, f.worker,
		domain.RuntimeReleaseInput{Fence: old.Fence, CheckoutRequestID: &request, CheckoutGeneration: 1,
			Stopped: true, Proof: domain.RuntimeReleaseProof{Kind: domain.RuntimeProofNotStarted}})
	require.NoError(t, err)
	require.Zero(t, f.activeCount(t))

	// A different native reviewer does not inherit this reviewer's obligation.
	other := uuid.New()
	tx, err := f.db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET assignee_id=$2 WHERE id=$1`, task, other)
	require.NoError(t, err)
	connection, err := runtimeConnection(ctx, tx, f.owner, false)
	require.NoError(t, err)
	target := &runtimeAdmissionTarget{connection: connection, binding: f.catalog.Bindings["worker-b"]}
	require.NoError(t, f.repo.admitOrdinaryReview(ctx, tx, target, "worker-b",
		RuntimeActor{AgentID: other, AuthWorkspaceID: f.receiver}, task, "preferred", nil, uuid.Nil))
	require.NoError(t, tx.Rollback())
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	p = preview()
	acquire.OrdinaryReview = &domain.RuntimeOrdinaryReviewInput{ArtifactID: task, ArtifactRevision: exactHead,
		RequiredCapabilities: input.RequiredCapabilities, PreviewDigest: p.OrdinaryReviewDigest}
	changeForge(func() { forge.head = strings.Repeat("c", 40) })
	refused("sibling_evidence_unknown")
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_changed")
	require.Zero(t, f.activeCount(t))
	changeForge(func() { forge.head = exactHead })
	res, _, err := f.acquire(acquire)
	require.NoError(t, err)
	require.Equal(t, domain.RuntimeReservationReserved, res.State)

	consume := func() (*domain.RuntimeReservation, error) {
		return f.repo.ConsumeReservation(ctx, f.owner, f.receiver, "worker-b", res.ReservationID, f.worker,
			domain.RuntimeConsumeInput{Fence: res.Fence, CheckoutGeneration: 1, RunLeaseSeconds: 600})
	}
	assertConsumeRefused := func() {
		t.Helper()
		_, consumeErr := consume()
		requireReason(t, consumeErr, http.StatusConflict, "ordinary_review_scope_changed")
		var state string
		require.NoError(t, f.db.Get(&state, `SELECT state FROM runtime_reservations WHERE id=$1`, res.ReservationID))
		require.Equal(t, domain.RuntimeReservationReserved, state)
	}
	setAccess()
	assertConsumeRefused()
	useLegacyAccess()
	setResultKind(domain.ResultKindOps)
	assertConsumeRefused()
	setResultKind(domain.ResultKindChange)
	setPrimaryLink(domain.VCSLinkTypeReference, `{}`)
	assertConsumeRefused()
	setPrimaryLink(domain.VCSLinkTypePR, `{}`)
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET status_changed_at=clock_timestamp() WHERE id=$1`, task)
	require.NoError(t, err)
	assertConsumeRefused()
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET status_changed_at=$2 WHERE id=$1`, task, reviewOpenedAt)
	require.NoError(t, err)
	changeForge(func() { forge.secondaryAccess = false })
	assertConsumeRefused()
	changeForge(func() { forge.secondaryAccess = true; forge.head = strings.Repeat("d", 40) })
	assertConsumeRefused()
	changeForge(func() { forge.head, forge.reviewer = exactHead, 53 })
	assertConsumeRefused()
	changeForge(func() { forge.reviewer, forge.hold = 52, true })
	assertConsumeRefused()
	changeForge(func() { forge.hold = false })
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET assignee_id=$2 WHERE id=$1`, task, author.AgentID)
	require.NoError(t, err)
	assertConsumeRefused()
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET assignee_id=$2 WHERE id=$1`, task, f.worker.AgentID)
	require.NoError(t, err)
	grant := f.catalog.Controllers["runner-a"].ReporterGrantID
	_, err = f.db.ExecContext(ctx, `UPDATE agent_workspace_grants SET revoked_at=clock_timestamp() WHERE id=$1`, grant)
	require.NoError(t, err)
	assertConsumeRefused()
	_, err = f.db.ExecContext(ctx, `UPDATE agent_workspace_grants SET revoked_at=NULL WHERE id=$1`, grant)
	require.NoError(t, err)
	report(true, true)
	assertConsumeRefused()
	report(false, true)
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET checkout_generation=2 WHERE id=$1`, task)
	require.NoError(t, err)
	assertConsumeRefused()
	_, err = f.db.ExecContext(ctx, `UPDATE tasks SET checkout_generation=1 WHERE id=$1`, task)
	require.NoError(t, err)
	consumed, err := consume()
	require.NoError(t, err)
	require.Equal(t, domain.RuntimeReservationConsumed, consumed.State)
	require.NotNil(t, consumed.ConsumeReceipt)
	var receiptID uuid.UUID
	require.NoError(t, f.db.Get(&receiptID, `SELECT receipt_id FROM runtime_reservations WHERE id=$1 AND state='consumed'`, res.ReservationID))
	require.Equal(t, consumed.ConsumeReceipt.ReceiptID, receiptID)

	attestation.Authors = []domain.RuntimeAuthor{author, {AgentID: f.worker.AgentID, ModelDeveloper: "developer-a", ModelFamily: "family-a"}}
	require.NoError(t, f.repo.Attest(ctx, f.owner, "runner-a", f.reporter, attestation))
	refused("reviewer_is_author_or_identity_unknown")
	_, err = consume()
	requireReason(t, err, http.StatusConflict, "ordinary_review_scope_changed")
}
