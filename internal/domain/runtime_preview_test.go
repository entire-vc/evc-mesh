package domain

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func runtimeRouteFixture(t *testing.T) (*RuntimeCatalog, RuntimeBinding, map[string]RuntimeCandidateEvidence, time.Time) {
	t.Helper()
	c, err := ParseRuntimeCatalog(runtimeExample(t))
	require.NoError(t, err)
	now := time.Now()
	pools := map[string]RuntimePoolObservation{}
	for ref := range c.Pools {
		pools[ref] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	}
	facts := map[string]RuntimeCandidateEvidence{}
	for ref, p := range c.Profiles {
		facts[ref] = RuntimeCandidateEvidence{ControllerCurrent: true, Pools: pools, ActualModelDeveloper: p.ModelDeveloper, ActualModelFamily: p.ModelFamily}
	}
	return c, c.Bindings["worker-b"], facts, now
}

func TestRuntimePreviewPreferredQuotaAndReset(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	request := RuntimePreviewInput{Purpose: "new_launch", RequiredCapabilities: []string{"code"}}
	decide := func() RuntimePreview {
		return PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
	}
	first := decide()
	require.Equal(t, "preferred", first.SelectedProfileID)
	require.False(t, first.LaunchAuthorized)
	facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	require.Equal(t, "reserve", decide().SelectedProfileID, "all applicable windows must be read")
	facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	require.Equal(t, "preferred", decide().SelectedProfileID, "reset only affects a new selection")
	request.Purpose = "quota_reserve"
	request.SourceProfileID = "reserve"
	result := decide()
	require.Empty(t, result.SelectedProfileID)
	require.Equal(t, "source_has_no_sole_quota_trigger", result.Reason, "an available running backup cannot be moved back")
}

func TestRuntimePreviewUnknownAndDisabledCannotOpenReserve(t *testing.T) {
	for _, state := range []string{"unknown", "auth_error", "network_error", "threshold"} {
		t.Run(state, func(t *testing.T) {
			c, b, facts, now := runtimeRouteFixture(t)
			facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: state, Verified: true, ObservedAt: now.Add(-time.Second)}
			result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
			require.Empty(t, result.SelectedProfileID)
			require.Equal(t, "primary_has_no_sole_quota_trigger", result.Reason)
		})
	}
	c, b, facts, now := runtimeRouteFixture(t)
	result := PreviewRuntime(c, b, 1, false, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
	require.Equal(t, "integration_or_admission_disabled", result.Reason)
}

func TestRuntimePreviewKnownPoolBlockSurvivesUnknownWindow(t *testing.T) {
	for _, blocked := range []string{"exhausted", "threshold"} {
		for _, reverse := range []bool{false, true} {
			for _, uncertain := range []string{"missing", "unverified", "stale", "future", "unknown", "invalid_threshold"} {
				t.Run(fmt.Sprintf("%s/reverse=%t/%s", blocked, reverse, uncertain), func(t *testing.T) {
					c, b, facts, now := runtimeRouteFixture(t)
					account := c.Accounts["preferred"]
					account.QuotaPoolsByMode["subscription"] = []string{"shared-window", "long-window"}
					if reverse {
						slices.Reverse(account.QuotaPoolsByMode["subscription"])
					}
					c.Accounts["preferred"] = account
					pool := c.Pools["long-window"]
					pool.ThresholdRef = "soft-1"
					c.Pools["long-window"] = pool
					pools := facts["preferred"].Pools
					fact := RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
					switch uncertain {
					case "missing":
						delete(pools, "shared-window")
					case "unverified":
						fact.Verified = false
					case "stale":
						fact.ObservedAt = now.Add(-time.Duration(b.Policy.EvidenceMaxAgeSeconds+1) * time.Second)
					case "future":
						fact.ObservedAt = now.Add(time.Second)
					case "unknown":
						fact.State = "unknown"
					case "invalid_threshold":
						fact.State = "threshold"
					}
					if uncertain != "missing" {
						pools["shared-window"] = fact
					}
					pools["long-window"] = RuntimePoolObservation{State: blocked, ThresholdRef: "soft-1", EvidenceKind: "configured_threshold", Verified: true, ObservedAt: now.Add(-time.Second)}
					request := RuntimePreviewInput{Purpose: "new_launch"}
					result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
					require.Equal(t, "reserve", result.SelectedProfileID)
					reason := "quota_blocked"
					if blocked == "threshold" {
						reason = "threshold_blocked"
					}
					require.Equal(t, reason, result.Trace[0].Reason)
					require.False(t, result.LaunchAuthorized)
					// Without a confirmed block, the same uncertainty still stops routing.
					pools["long-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
					result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
					require.Empty(t, result.SelectedProfileID)
					require.Equal(t, "primary_has_no_sole_quota_trigger", result.Reason)
				})
			}
		}
	}
}

func TestRuntimePreviewSharedPoolAliasAndExplicitAPI(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	account := c.Accounts["reserve"]
	account.QuotaPoolsByMode["subscription"] = []string{"another-credential-view"}
	c.Accounts["reserve"] = account
	facts["preferred"].Pools["shared-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	request := RuntimePreviewInput{Purpose: "new_launch"}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
	require.Empty(t, result.SelectedProfileID, "changing credentials cannot multiply or evade a shared pool")
	account.QuotaPoolsByMode["api"] = []string{"reserve-window"}
	c.Accounts["reserve"] = account
	profile := c.Profiles["reserve"]
	profile.ExecutionMode = "api"
	c.Profiles["reserve"] = profile
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
	require.Empty(t, result.SelectedProfileID)
	require.Equal(t, "api_not_opted_in", result.Trace[len(result.Trace)-1].Reason)
	b.Policy.APIReserveProviders = []string{"provider-a"}
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
	require.Equal(t, "reserve", result.SelectedProfileID, "no mandatory local budget")
}

func TestRuntimePreviewExactSHAQAQuotaOnlyFallback(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	artifact := uuid.New()
	provenance := &RuntimeProvenance{ArtifactID: artifact, Revision: "exact-sha", Complete: true, Authors: []RuntimeAuthor{{AgentID: uuid.New(), ModelDeveloper: "developer-a", ModelFamily: "family-a"}}}
	request := RuntimePreviewInput{Purpose: "new_launch", ArtifactID: artifact, ArtifactRevision: "exact-sha"}
	independent := facts["reserve"]
	independent.ActualModelDeveloper = "developer-b"
	independent.ActualModelFamily = "family-b"
	facts["reserve"] = independent
	decide := func() RuntimePreview {
		return PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	}
	require.Equal(t, "reserve", decide().SelectedProfileID)
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	require.Empty(t, decide().SelectedProfileID, "fallback defaults off")
	b.Policy.QA.QuotaFallback = true
	result := decide()
	require.Equal(t, "preferred", result.SelectedProfileID)
	require.True(t, result.QACompromise)
	require.Equal(t, "prefer", result.QAMode)
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "network_error", Verified: true, ObservedAt: now.Add(-time.Second)}
	require.Empty(t, decide().SelectedProfileID, "network failure cannot relax strict")
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	result = decide()
	require.Equal(t, "reserve", result.SelectedProfileID)
	require.False(t, result.QACompromise)
	require.Equal(t, "strict", result.QAMode)
	request.ArtifactRevision = "new-sha"
	require.Equal(t, "exact_sha_provenance_unavailable", decide().Reason)
	request.ArtifactRevision = "exact-sha"
	provenance.Authors[0].AgentID = b.Binding.AgentID
	require.Equal(t, "reviewer_is_author_or_identity_unknown", decide().Reason)
}

func TestRuntimePreviewLaterPrimaryGroupBeforeQuotaEdge(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	c.Accounts["other"] = RuntimeAccount{Provider: "provider-b", CredentialRef: "cred:prepared-other", QuotaPoolsByMode: map[string][]string{"subscription": {"other-window"}}}
	other := c.Profiles["preferred"]
	other.AccountRef = "other"
	c.Profiles["other"] = other
	c.Pools["other-window"] = RuntimePool{Provider: "provider-b", ResourceRef: "other-window", Aliases: []string{}, MaxConcurrency: 1}
	for _, f := range facts {
		f.Pools["other-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	}
	facts["other"] = RuntimeCandidateEvidence{ControllerCurrent: true, Pools: facts["preferred"].Pools, ActualModelDeveloper: other.ModelDeveloper, ActualModelFamily: other.ModelFamily}
	b.PermittedProfiles = append(slices.Clone(b.PermittedProfiles), "other")
	b.Policy.PrimaryProfiles = []string{"preferred", "other"}
	facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
	require.Equal(t, "other", result.SelectedProfileID, "a later primary group precedes quota edges")
}

func TestRuntimeCatalogRedactedHidesCredentialRefs(t *testing.T) {
	c, _, _, _ := runtimeRouteFixture(t)
	out := c.Redacted()
	body, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(body), "cred:prepared")
	require.Equal(t, "cred:prepared-preferred", c.Accounts["preferred"].CredentialRef, "source catalog is not mutated")
	var none *RuntimeCatalog
	require.Nil(t, none.Redacted())
}

func TestRuntimePreviewReserveEdgeNeverPreemptsLaterPrimary(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	exhausted := RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	available := RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	for _, name := range []string{"other", "third"} {
		provider := "provider-" + name
		c.Accounts[name] = RuntimeAccount{Provider: provider, CredentialRef: "cred:" + name, QuotaPoolsByMode: map[string][]string{"subscription": {name + "-window"}}}
		profile := c.Profiles["preferred"]
		profile.AccountRef = name
		c.Profiles[name] = profile
		c.Pools[name+"-window"] = RuntimePool{Provider: provider, ResourceRef: name + "-window", Aliases: []string{}, MaxConcurrency: 1}
		b.PermittedProfiles = append(slices.Clone(b.PermittedProfiles), name)
	}
	for _, f := range facts {
		f.Pools["other-window"], f.Pools["third-window"] = exhausted, available
	}
	for _, name := range []string{"other", "third"} {
		facts[name] = RuntimeCandidateEvidence{ControllerCurrent: true, Pools: facts["preferred"].Pools, ActualModelDeveloper: "developer-a", ActualModelFamily: "family-a"}
	}
	facts["preferred"].Pools["long-window"] = exhausted
	b.Policy.PrimaryProfiles = []string{"preferred", "other", "third"}
	b.Policy.QuotaEdges = map[string][]string{"other": {"reserve"}}
	b.Policy.MaxAttempts = 4
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
	require.Equal(t, "third", result.SelectedProfileID, "a reserve edge never precedes an available later primary")
}

func reviewFixture(t *testing.T) (*RuntimeCatalog, RuntimeBinding, map[string]RuntimeCandidateEvidence, time.Time) {
	c, b, facts, now := runtimeRouteFixture(t)
	independent := facts["reserve"]
	independent.ActualModelDeveloper, independent.ActualModelFamily = "developer-b", "family-b"
	facts["reserve"] = independent
	return c, b, facts, now
}

func reviewRequest() (*RuntimeProvenance, RuntimePreviewInput) {
	artifact := uuid.New()
	provenance := &RuntimeProvenance{ArtifactID: artifact, Revision: "exact-sha", Complete: true, Authors: []RuntimeAuthor{{AgentID: uuid.New(), ModelDeveloper: "developer-a", ModelFamily: "family-a"}}}
	return provenance, RuntimePreviewInput{Purpose: "new_launch", ArtifactID: artifact, ArtifactRevision: "exact-sha"}
}

// A configured soft threshold is a routing trigger, not proof that the independent
// reviewer's quota is spent: it must not let strict QA fall back to a non-independent one.
func TestRuntimePreviewQAThresholdIsNotQuotaProof(t *testing.T) {
	c, b, facts, now := reviewFixture(t)
	provenance, request := reviewRequest()
	b.Policy.QA.QuotaFallback = true
	pool := c.Pools["reserve-window"]
	pool.ThresholdRef = "soft-1"
	c.Pools["reserve-window"] = pool
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "threshold", ThresholdRef: "soft-1", EvidenceKind: "configured_threshold", Verified: true, ObservedAt: now.Add(-time.Second)}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Empty(t, result.SelectedProfileID)
	require.False(t, result.QACompromise)
	require.Equal(t, "strict_independent_review_unavailable", result.Reason)
	// control: the same shape with confirmed exhaustion still relaxes.
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Equal(t, "preferred", result.SelectedProfileID)
	require.True(t, result.QACompromise)
}

// The independent reviewer is found by the normal primary/edge walk, not by the
// first available entry of the permitted list.
func TestRuntimePreviewIndependentReviewerFollowsRouteWalk(t *testing.T) {
	c, b, facts, now := reviewFixture(t)
	provenance, request := reviewRequest()
	c.Accounts["stray"] = RuntimeAccount{Provider: "provider-stray", CredentialRef: "cred:stray", QuotaPoolsByMode: map[string][]string{"subscription": {"stray-window"}}}
	stray := c.Profiles["reserve"]
	stray.AccountRef = "stray"
	c.Profiles["stray"] = stray
	c.Pools["stray-window"] = RuntimePool{Provider: "provider-stray", ResourceRef: "stray-window", Aliases: []string{}, MaxConcurrency: 1}
	for _, f := range facts {
		f.Pools["stray-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	}
	facts["stray"] = RuntimeCandidateEvidence{ControllerCurrent: true, Pools: facts["preferred"].Pools, ActualModelDeveloper: "developer-b", ActualModelFamily: "family-b"}
	b.PermittedProfiles = append(slices.Clone(b.PermittedProfiles), "stray")
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.NotEqual(t, "stray", result.SelectedProfileID, "a profile outside primary_profiles/quota_edges is not routable")
	require.Empty(t, result.SelectedProfileID)
	require.Equal(t, "independent_route_temporarily_unavailable", result.Reason, "the routed independent reviewer has confirmed exhausted quota")
}

// A sibling whose evidence is unknown stops the walk: reserve/API is not reached
// past evidence the controller could not provide.
func TestRuntimePreviewUnknownSiblingStopsWalk(t *testing.T) {
	for _, state := range []string{"unknown", "auth_error", "network_error"} {
		t.Run(state, func(t *testing.T) {
			c, b, facts, now := runtimeRouteFixture(t)
			c.Accounts["other"] = RuntimeAccount{Provider: "provider-b", CredentialRef: "cred:other", QuotaPoolsByMode: map[string][]string{"subscription": {"other-window"}}}
			other := c.Profiles["preferred"]
			other.AccountRef = "other"
			c.Profiles["other"] = other
			c.Pools["other-window"] = RuntimePool{Provider: "provider-b", ResourceRef: "other-window", Aliases: []string{}, MaxConcurrency: 1}
			for _, f := range facts {
				f.Pools["other-window"] = RuntimePoolObservation{State: state, Verified: true, ObservedAt: now.Add(-time.Second)}
			}
			facts["other"] = RuntimeCandidateEvidence{ControllerCurrent: true, Pools: facts["preferred"].Pools, ActualModelDeveloper: other.ModelDeveloper, ActualModelFamily: other.ModelFamily}
			b.PermittedProfiles = append(slices.Clone(b.PermittedProfiles), "other")
			b.Policy.PrimaryProfiles = []string{"preferred", "other"}
			facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
			result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
			require.Empty(t, result.SelectedProfileID)
			require.Equal(t, "sibling_evidence_unknown", result.Reason)
		})
	}
}

func unavailableReviewCandidate(t *testing.T, state string) (*RuntimeCatalog, RuntimeBinding, map[string]RuntimeCandidateEvidence, time.Time) {
	t.Helper()
	c, b, facts, now := reviewFixture(t)
	profile := c.Profiles["reserve"]
	profile.AccountRef = "unavailable"
	c.Profiles["unavailable"] = profile
	c.Accounts["unavailable"] = RuntimeAccount{Provider: c.Accounts["reserve"].Provider, CredentialRef: "cred:unavailable", QuotaPoolsByMode: map[string][]string{"subscription": {"unavailable-window"}}}
	c.Pools["unavailable-window"] = RuntimePool{Provider: c.Accounts["reserve"].Provider, ResourceRef: "unavailable-window", Aliases: []string{}, MaxConcurrency: 1}
	pool := RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	switch state {
	case "unverified":
		pool.Verified = false
	case "stale":
		pool.ObservedAt = now.Add(-time.Duration(b.Policy.EvidenceMaxAgeSeconds+1) * time.Second)
	case "future":
		pool.ObservedAt = now.Add(time.Second)
	case "unknown":
		pool.State = "unknown"
	}
	observation := facts["reserve"]
	observation.Pools = map[string]RuntimePoolObservation{"unavailable-window": pool}
	if state == "missing" {
		observation.Pools = map[string]RuntimePoolObservation{}
	}
	if state == "controller" {
		observation.ControllerCurrent = false
	}
	facts["unavailable"] = observation
	b.PermittedProfiles = append(slices.Clone(b.PermittedProfiles), "unavailable")
	b.Policy.QuotaEdges = map[string][]string{}
	return c, b, facts, now
}

func TestRuntimePreviewQASkipsUnavailableCandidates(t *testing.T) {
	for _, state := range []string{"missing", "unverified", "stale", "future", "unknown", "controller"} {
		for _, order := range []string{"unknown-primary", "unknown-sibling", "available-first"} {
			for _, mode := range []string{"strict", "prefer"} {
				t.Run(state+"/"+order+"/"+mode, func(t *testing.T) {
					c, b, facts, now := unavailableReviewCandidate(t, state)
					provenance, request := reviewRequest()
					b.Policy.QA.Mode = mode
					b.Policy.MaxAttempts = 1
					switch order {
					case "unknown-primary":
						b.Policy.PrimaryProfiles = []string{"unavailable", "reserve"}
					case "unknown-sibling":
						b.Policy.PrimaryProfiles = []string{"preferred", "unavailable", "reserve"}
					case "available-first":
						b.Policy.PrimaryProfiles = []string{"reserve", "unavailable"}
					}
					result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
					require.Equal(t, "reserve", result.SelectedProfileID)
					require.Equal(t, "independent_reviewer_available", result.Reason)
					require.False(t, result.QACompromise)
					require.False(t, result.LaunchAuthorized)
				})
			}
		}
	}
}

func TestRuntimePreviewQAUnknownCandidateCannotOpenQuotaEdgeOrRelaxStrict(t *testing.T) {
	for _, state := range []string{"unverified", "controller"} {
		t.Run(state, func(t *testing.T) {
			c, b, facts, now := unavailableReviewCandidate(t, state)
			provenance, request := reviewRequest()
			b.Policy.QA.Mode = "strict"
			b.Policy.QA.QuotaFallback = true
			b.Policy.PrimaryProfiles = []string{"unavailable", "preferred"}
			b.Policy.QuotaEdges = map[string][]string{"unavailable": {"reserve"}}
			result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
			require.Empty(t, result.SelectedProfileID)
			require.Equal(t, "sibling_evidence_unknown", result.Reason)
			require.False(t, result.QACompromise)
			for _, trace := range result.Trace {
				require.NotEqual(t, "reserve", trace.ProfileID, "unknown evidence is not a quota trigger")
			}
			request.Purpose, request.SourceProfileID = "quota_reserve", "unavailable"
			result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
			require.Empty(t, result.SelectedProfileID)
			require.Equal(t, "source_has_no_sole_quota_trigger", result.Reason)
		})
	}
}

func TestRuntimePreviewOrdinaryReviewPreferWithUnknownSibling(t *testing.T) {
	tests := []struct {
		name     string
		change   string
		selected string
		reason   string
	}{
		{name: "verified reviewer", selected: "preferred", reason: RuntimeOrdinaryReviewPreferFallback},
		{name: "independent reviewer available", change: "google available", selected: "unavailable", reason: "independent_reviewer_available"},
		{name: "missing native review proof", change: "no proof", reason: "sibling_evidence_unknown"},
		{name: "different reviewer", change: "wrong identity", reason: "sibling_evidence_unknown"},
		{name: "author", change: "author", reason: "reviewer_is_author_or_identity_unknown"},
		{name: "coauthor", change: "coauthor", reason: "reviewer_is_author_or_identity_unknown"},
		{name: "different head", change: "new head", reason: "exact_sha_provenance_unavailable"},
		{name: "strict", change: "strict", reason: "sibling_evidence_unknown"},
		{name: "ordinary launch", change: "no artifact", reason: "sibling_evidence_unknown"},
		{name: "quota reserve", change: "quota reserve", reason: "sibling_evidence_unknown"},
		{name: "no quota edge from unknown", change: "unknown edge", reason: "sibling_evidence_unknown"},
		{name: "stale reviewer profile", change: "unknown model", reason: "sibling_evidence_unknown"},
		{name: "unadmitted reviewer profile", change: "not admitted", reason: "sibling_evidence_unknown"},
		{name: "attempt budget exhausted", change: "attempt limit", reason: "sibling_evidence_unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, b, facts, now := unavailableReviewCandidate(t, "unverified")
			provenance, request := reviewRequest()
			provenance.OrdinaryReviewerID = b.Binding.AgentID
			b.Policy.QA.Mode = "prefer"
			b.Policy.MaxAttempts = 3
			b.Policy.PrimaryProfiles = []string{"reserve", "preferred", "unavailable"}
			b.Policy.PreferredAccounts = nil
			facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
			admitted := b.PermittedProfiles
			switch tt.change {
			case "google available":
				facts["unavailable"].Pools["unavailable-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
			case "no proof":
				provenance.OrdinaryReviewerID = uuid.Nil
			case "wrong identity":
				provenance.OrdinaryReviewerID = uuid.New()
			case "author":
				provenance.Authors[0].AgentID = b.Binding.AgentID
			case "coauthor":
				provenance.Authors = append(provenance.Authors, RuntimeAuthor{AgentID: b.Binding.AgentID, ModelDeveloper: "developer-b", ModelFamily: "family-b"})
			case "new head":
				request.ArtifactRevision = "new-sha"
			case "strict":
				b.Policy.QA.Mode = "strict"
				b.Policy.QA.QuotaFallback = true
			case "no artifact":
				request.ArtifactID, request.ArtifactRevision = uuid.Nil, ""
				b.Policy.PrimaryProfiles = []string{"reserve", "unavailable"}
				b.Policy.QuotaEdges = map[string][]string{"unavailable": {"preferred"}}
			case "quota reserve":
				request.Purpose, request.SourceProfileID = "quota_reserve", "reserve"
				b.Policy.QuotaEdges = map[string][]string{"reserve": {"preferred", "unavailable"}}
			case "unknown edge":
				b.Policy.PrimaryProfiles = []string{"reserve", "unavailable"}
				b.Policy.QuotaEdges = map[string][]string{"unavailable": {"preferred"}}
			case "unknown model":
				obs := facts["preferred"]
				obs.ActualModelDeveloper, obs.ActualModelFamily = "", ""
				facts["preferred"] = obs
			case "not admitted":
				admitted = slices.DeleteFunc(slices.Clone(admitted), func(ref string) bool { return ref == "preferred" })
			case "attempt limit":
				b.Policy.MaxAttempts = 1
			}
			result := PreviewRuntime(c, b, 1, true, admitted, facts, provenance, request, now)
			require.Equal(t, tt.selected, result.SelectedProfileID)
			require.Equal(t, tt.reason, result.Reason)
			require.Equal(t, tt.reason == RuntimeOrdinaryReviewPreferFallback, result.QACompromise)
			require.False(t, result.LaunchAuthorized)
			if tt.reason == RuntimeOrdinaryReviewPreferFallback {
				require.Equal(t, []RuntimeTrace{
					{ProfileID: "reserve", Reason: "quota_blocked"},
					{ProfileID: "preferred", Reason: "not_independent"},
					{ProfileID: "unavailable", Reason: "pool_evidence_unavailable"},
					{ProfileID: "preferred", Reason: RuntimeOrdinaryReviewPreferFallback},
				}, result.Trace)
			}
		})
	}
}

func TestRuntimePreviewQAUnavailableCandidateDoesNotAllowAuthorReview(t *testing.T) {
	c, b, facts, now := unavailableReviewCandidate(t, "unverified")
	provenance, request := reviewRequest()
	b.Policy.PrimaryProfiles = []string{"unavailable", "reserve"}
	b.Binding.AgentID = provenance.Authors[0].AgentID
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Empty(t, result.SelectedProfileID)
	require.Equal(t, "reviewer_is_author_or_identity_unknown", result.Reason)
}

func TestRuntimePreviewQAOffSkipsUnavailableCandidate(t *testing.T) {
	c, b, facts, now := unavailableReviewCandidate(t, "unverified")
	provenance, request := reviewRequest()
	b.Policy.QA.Mode = "off"
	b.Policy.MaxAttempts = 1
	b.Policy.PrimaryProfiles = []string{"unavailable", "reserve"}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Equal(t, "reserve", result.SelectedProfileID)
	require.Equal(t, "profile_available", result.Reason)
	require.False(t, result.QACompromise)
	b.Binding.AgentID = provenance.Authors[0].AgentID
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Empty(t, result.SelectedProfileID)
	require.Equal(t, "reviewer_is_author_or_identity_unknown", result.Reason)
}

// A configured threshold on the primary still opens the reserve edge.
func TestRuntimePreviewConfiguredThresholdStillTriggersReserve(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	pool := c.Pools["long-window"]
	pool.ThresholdRef = "soft-1"
	c.Pools["long-window"] = pool
	facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: "threshold", ThresholdRef: "soft-1", EvidenceKind: "configured_threshold", Verified: true, ObservedAt: now.Add(-time.Second)}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
	require.Equal(t, "reserve", result.SelectedProfileID)
	require.Equal(t, "threshold_blocked", result.Trace[0].Reason)
}

// manyFamilyFixture lists n same-family primaries (family-a) and, when
// independent is set, one extra family-b profile at the end of the list.
func manyFamilyFixture(t *testing.T, n int, independent bool) (*RuntimeCatalog, RuntimeBinding, map[string]RuntimeCandidateEvidence, time.Time) {
	t.Helper()
	c, b, facts, now := runtimeRouteFixture(t)
	primaries := []string{}
	add := func(ref, developer, family string) {
		p := c.Profiles["preferred"]
		p.ModelDeveloper, p.ModelFamily = developer, family
		c.Profiles[ref] = p
		f := facts["preferred"]
		f.ActualModelDeveloper, f.ActualModelFamily = developer, family
		facts[ref] = f
		primaries = append(primaries, ref)
	}
	for i := 0; i < n; i++ {
		add(fmt.Sprintf("same-%d", i), "developer-a", "family-a")
	}
	if independent {
		add("other", "developer-b", "family-b")
	}
	b.PermittedProfiles = append(append([]string{}, b.PermittedProfiles...), primaries...)
	b.Policy.PrimaryProfiles = primaries
	b.Policy.QuotaEdges = map[string][]string{}
	b.Policy.MaxAttempts = 2
	return c, b, facts, now
}

func TestRuntimePreviewNotIndependentSpendsNoAttempt(t *testing.T) {
	provenance, request := reviewRequest()

	// same-family only, prefer: falls back to a non-independent profile.
	c, b, facts, now := manyFamilyFixture(t, 6, false)
	b.Policy.QA.Mode = "prefer"
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.NotEmpty(t, result.SelectedProfileID)
	require.NotEqual(t, "attempt_limit", result.Reason)

	// an independent profile behind six same-family ones is still found.
	c, b, facts, now = manyFamilyFixture(t, 6, true)
	b.Policy.QA.Mode = "prefer"
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Equal(t, "other", result.SelectedProfileID)
	require.Equal(t, "independent_reviewer_available", result.Reason)

	// strict without any independent profile still refuses.
	c, b, facts, now = manyFamilyFixture(t, 6, false)
	b.Policy.QA.Mode = "strict"
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Empty(t, result.SelectedProfileID)
}

// max_attempts still bounds the walk over profiles that are actually tried.
func TestRuntimePreviewAttemptLimitStillBoundsQuotaWalk(t *testing.T) {
	c, b, facts, now := manyFamilyFixture(t, 5, false)
	b.Policy.PrimaryProfiles = []string{"same-0"}
	b.Policy.QuotaEdges = map[string][]string{"same-0": {"same-1", "same-2", "same-3", "same-4"}}
	request := RuntimePreviewInput{Purpose: "new_launch", RequiredCapabilities: []string{"code"}}
	for ref := range c.Pools {
		for _, f := range facts {
			f.Pools[ref] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
		}
	}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
	require.Empty(t, result.SelectedProfileID)
	require.LessOrEqual(t, len(result.Trace), b.Policy.MaxAttempts)
}

// externalCase is reviewFixture with one exact-SHA author of a given class.
type externalCase struct {
	c          *RuntimeCatalog
	b          RuntimeBinding
	facts      map[string]RuntimeCandidateEvidence
	now        time.Time
	provenance *RuntimeProvenance
	request    RuntimePreviewInput
}

func (e *externalCase) preview() RuntimePreview {
	return PreviewRuntime(e.c, e.b, 1, true, e.b.PermittedProfiles, e.facts, e.provenance, e.request, e.now)
}

// externalReview gives the author the class; modeled=true keeps the model a
// verified receipt named (developer-a/family-a).
func externalReview(t *testing.T, class string, modeled bool) *externalCase {
	t.Helper()
	c, b, facts, now := reviewFixture(t)
	provenance, request := reviewRequest()
	provenance.Authors[0].AuthorClass = class
	if !modeled {
		provenance.Authors[0].ModelDeveloper, provenance.Authors[0].ModelFamily = "", ""
	}
	return &externalCase{c: c, b: b, facts: facts, now: now, provenance: provenance, request: request}
}

var externalAuthorClasses = []string{RuntimeAuthorClassOffHost, RuntimeAuthorClassHuman}

// An off-host or human author whose model is unknown does not deadlock a
// "prefer" review: a reviewer is selected and the pick is flagged a compromise.
func TestRuntimePreviewExternalAuthorWithoutModelIsPreferCompromise(t *testing.T) {
	for _, class := range externalAuthorClasses {
		t.Run(class, func(t *testing.T) {
			e := externalReview(t, class, false)
			e.b.Policy.QA.Mode = "prefer"
			result := e.preview()
			require.NotEmpty(t, result.SelectedProfileID)
			require.Equal(t, "profile_available", result.Reason)
			require.Equal(t, "prefer", result.QAMode)
			require.True(t, result.QACompromise)
			require.Equal(t, "preferred", result.PreferredAccountRef)
			require.False(t, result.LaunchAuthorized)
		})
	}
}

// A receipt-confirmed model makes an external author an ordinary one: the
// cross-family pick is independent and no compromise, in prefer and strict.
func TestRuntimePreviewExternalAuthorWithReceiptModelIsIndependent(t *testing.T) {
	for _, class := range externalAuthorClasses {
		for _, mode := range []string{"prefer", "strict"} {
			t.Run(class+"/"+mode, func(t *testing.T) {
				e := externalReview(t, class, true)
				e.b.Policy.QA.Mode = mode
				result := e.preview()
				require.Equal(t, "reserve", result.SelectedProfileID, "developer-b reviews a developer-a author")
				require.Equal(t, "independent_reviewer_available", result.Reason)
				require.Equal(t, mode, result.QAMode)
				require.False(t, result.QACompromise)
			})
		}
	}
}

// Invariant #2: the reviewing binding's agent never reviews its own artifact,
// whatever author class or model it was attested with.
func TestRuntimePreviewExternalAuthorCannotReviewItself(t *testing.T) {
	for _, class := range externalAuthorClasses {
		for _, modeled := range []bool{false, true} {
			for _, mode := range []string{"prefer", "strict", "off"} {
				t.Run(fmt.Sprintf("%s/model=%v/%s", class, modeled, mode), func(t *testing.T) {
					e := externalReview(t, class, modeled)
					e.b.Policy.QA.Mode = mode
					e.b.Binding.AgentID = e.provenance.Authors[0].AgentID
					result := e.preview()
					require.Empty(t, result.SelectedProfileID)
					require.Equal(t, "reviewer_is_author_or_identity_unknown", result.Reason)
				})
			}
		}
	}
}

// Strict QA stays fail-closed on an unknown author model, quota fallback included.
func TestRuntimePreviewExternalAuthorWithoutModelFailsClosedUnderStrict(t *testing.T) {
	for _, class := range externalAuthorClasses {
		for _, fallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fallback=%v", class, fallback), func(t *testing.T) {
				e := externalReview(t, class, false)
				e.b.Policy.QA.Mode = "strict"
				e.b.Policy.QA.QuotaFallback = fallback
				result := e.preview()
				require.Empty(t, result.SelectedProfileID)
				require.Equal(t, "exact_sha_provenance_unavailable", result.Reason)
				require.False(t, result.QACompromise)
			})
		}
	}
}

// Invariant #1: a controller lane must know its model, and a controller-bound
// agent cannot dodge that by labelling itself off_host or human.
func TestRuntimePreviewControllerLaneProvenanceStaysStrict(t *testing.T) {
	spoofer := uuid.New()
	bound := func(t *testing.T) *externalCase {
		e := externalReview(t, "", true)
		other := e.c.Bindings["worker-b"]
		other.Binding.AgentID = spoofer
		e.c.Bindings["worker-c"] = other
		e.b.Policy.QA.Mode = "prefer"
		return e
	}
	cases := map[string]func(p *RuntimeProvenance){
		"controller lane without model": func(p *RuntimeProvenance) { p.Authors[0].ModelDeveloper, p.Authors[0].ModelFamily = "", "" },
		"incomplete provenance":         func(p *RuntimeProvenance) { p.Complete = false },
		"unknown author class":          func(p *RuntimeProvenance) { p.Authors[0].AuthorClass = "robot" },
		"half a model": func(p *RuntimeProvenance) {
			p.Authors[0].AuthorClass, p.Authors[0].ModelFamily = RuntimeAuthorClassOffHost, ""
		},
	}
	for _, class := range externalAuthorClasses {
		cases["bound lane as "+class+" without model"] = func(p *RuntimeProvenance) {
			p.Authors[0] = RuntimeAuthor{AgentID: spoofer, AuthorClass: class}
		}
		cases["bound lane as "+class+" with model"] = func(p *RuntimeProvenance) {
			p.Authors[0].AgentID, p.Authors[0].AuthorClass = spoofer, class
		}
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := bound(t)
			mutate(e.provenance)
			result := e.preview()
			require.Empty(t, result.SelectedProfileID)
			require.Equal(t, "exact_sha_provenance_unavailable", result.Reason)
		})
	}
	// Positive control: the same fixture with an honest external author selects.
	e := bound(t)
	e.provenance.Authors[0] = RuntimeAuthor{AgentID: uuid.New(), AuthorClass: RuntimeAuthorClassOffHost}
	require.NotEmpty(t, e.preview().SelectedProfileID)
}

// A mixed artifact (controller lane developer-a + unmodeled off_host) still
// prefers a reviewer independent of the known author, flagged a compromise; when
// that reviewer is spent, prefer falls back and stays a compromise.
func TestRuntimePreviewMixedAuthorsPreferIndependentOfKnownModel(t *testing.T) {
	c, b, facts, now := reviewFixture(t)
	provenance, request := reviewRequest()
	provenance.Authors = append(provenance.Authors, RuntimeAuthor{AgentID: uuid.New(), AuthorClass: RuntimeAuthorClassOffHost})
	b.Policy.QA.Mode = "prefer"
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Equal(t, "reserve", result.SelectedProfileID, "developer-b is independent of the developer-a lane")
	require.Equal(t, "profile_available", result.Reason)
	require.Equal(t, "prefer", result.QAMode)
	require.True(t, result.QACompromise)

	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Equal(t, "preferred", result.SelectedProfileID)
	require.Equal(t, "profile_available", result.Reason)
	require.True(t, result.QACompromise)
}

// QA off reviews an unmodeled external author without a compromise flag.
func TestRuntimePreviewExternalAuthorWithoutModelUnderQAOff(t *testing.T) {
	for _, class := range externalAuthorClasses {
		e := externalReview(t, class, false)
		e.b.Policy.QA.Mode = "off"
		result := e.preview()
		require.Equal(t, "preferred", result.SelectedProfileID, class)
		require.Equal(t, "profile_available", result.Reason)
		require.False(t, result.QACompromise)
	}
}

func TestRuntimePreviewMergeAuthorsKeepsKnownModels(t *testing.T) {
	agent, lane := uuid.New(), uuid.New()
	unmodeled := RuntimeAuthor{AgentID: agent, AuthorClass: RuntimeAuthorClassOffHost}
	modelA := RuntimeAuthor{AgentID: agent, AuthorClass: RuntimeAuthorClassOffHost, ModelDeveloper: "developer-a", ModelFamily: "family-a"}
	modelB := RuntimeAuthor{AgentID: agent, AuthorClass: RuntimeAuthorClassOffHost, ModelDeveloper: "developer-b", ModelFamily: "family-b"}
	laneA := RuntimeAuthor{AgentID: lane, ModelDeveloper: "developer-a", ModelFamily: "family-a"}

	require.Equal(t, []RuntimeAuthor{modelA}, MergeRuntimeAuthors([]RuntimeAuthor{unmodeled}, []RuntimeAuthor{modelA}), "a receipt replaces the unknown model")
	require.Equal(t, []RuntimeAuthor{modelA}, MergeRuntimeAuthors([]RuntimeAuthor{modelA}, []RuntimeAuthor{unmodeled}), "an unmodeled report cannot hide a known model")
	require.ElementsMatch(t, []RuntimeAuthor{modelA, modelB}, MergeRuntimeAuthors([]RuntimeAuthor{modelA}, []RuntimeAuthor{modelB}), "a multi-model receipt keeps both")
	require.ElementsMatch(t, []RuntimeAuthor{laneA, unmodeled}, MergeRuntimeAuthors([]RuntimeAuthor{laneA}, []RuntimeAuthor{unmodeled}), "other agents are added, never dropped")
	require.Equal(t, []RuntimeAuthor{modelA}, MergeRuntimeAuthors(nil, []RuntimeAuthor{unmodeled, modelA, modelA}), "a report is normalised against itself")
}

// disableRuntimeNode switches a profile off the route the way an operator does:
// either the profile itself or its controller gets enabled=false. The controller
// variant first moves every other profile of that controller to a second, enabled
// one, so only the node under test loses its controller.
func disableRuntimeNode(t *testing.T, c *RuntimeCatalog, ref, via string) {
	t.Helper()
	profile, ok := c.Profiles[ref]
	require.True(t, ok, ref)
	switch via {
	case "profile":
		profile.Enabled = false
		c.Profiles[ref] = profile
	case "controller":
		off := profile.ControllerRef
		spare := c.Controllers[off]
		require.True(t, spare.Enabled, "fixture controller %s must start enabled", off)
		c.Controllers["runner-spare"] = spare
		for other, p := range c.Profiles {
			if other != ref && p.ControllerRef == off {
				p.ControllerRef = "runner-spare"
				c.Profiles[other] = p
			}
		}
		disabled := c.Controllers[off]
		disabled.Enabled = false
		c.Controllers[off] = disabled
	default:
		t.Fatalf("unknown disable mode %q", via)
	}
}

// A switched-off primary (profile or controller enabled=false) is passed over
// like a blocked one: its quota edges are walked, not a passthrough on the
// switched-off profile. A reserve request from it is still no quota trigger.
func TestRuntimePreviewDisabledPrimaryFallsThroughQuotaEdge(t *testing.T) {
	for _, via := range []string{"profile", "controller"} {
		t.Run(via, func(t *testing.T) {
			c, b, facts, now := runtimeRouteFixture(t)
			require.Equal(t, c.Profiles["preferred"].ControllerRef, c.Profiles["reserve"].ControllerRef, "the example shares one controller; the controller case needs a second")
			request := RuntimePreviewInput{Purpose: "new_launch"}
			// control: both enabled, the primary is chosen.
			require.Equal(t, "preferred", PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now).SelectedProfileID)

			disableRuntimeNode(t, c, "preferred", via)
			result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
			require.Equal(t, "reserve", result.SelectedProfileID, result.Reason)
			require.NotEqual(t, "primary_has_no_sole_quota_trigger", result.Reason)
			require.Equal(t, "profile_available", result.Reason)
			require.Equal(t, []RuntimeTrace{{ProfileID: "preferred", Reason: "profile_disabled"}, {ProfileID: "reserve", Reason: "available"}}, result.Trace)

			reserve := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "quota_reserve", SourceProfileID: "preferred"}, now)
			require.Empty(t, reserve.SelectedProfileID)
			require.Equal(t, "source_has_no_sole_quota_trigger", reserve.Reason, "a reserve request from a switched-off source is unchanged")
		})
	}
}

// Every remaining primary group still precedes the switched-off primary's edges.
func TestRuntimePreviewDisabledPrimaryTriesLaterPrimaryBeforeEdge(t *testing.T) {
	c, b, facts, now := runtimeRouteFixture(t)
	c.Accounts["other"] = RuntimeAccount{Provider: "provider-b", CredentialRef: "cred:prepared-other", QuotaPoolsByMode: map[string][]string{"subscription": {"other-window"}}}
	other := c.Profiles["preferred"]
	other.AccountRef = "other"
	c.Profiles["other"] = other
	c.Pools["other-window"] = RuntimePool{Provider: "provider-b", ResourceRef: "other-window", Aliases: []string{}, MaxConcurrency: 1}
	for _, f := range facts {
		f.Pools["other-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	}
	facts["other"] = RuntimeCandidateEvidence{ControllerCurrent: true, Pools: facts["preferred"].Pools, ActualModelDeveloper: other.ModelDeveloper, ActualModelFamily: other.ModelFamily}
	b.PermittedProfiles = append(slices.Clone(b.PermittedProfiles), "other")
	b.Policy.PrimaryProfiles = []string{"preferred", "other"}
	disableRuntimeNode(t, c, "preferred", "profile")
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
	require.Equal(t, "other", result.SelectedProfileID, result.Reason)
	require.Equal(t, []RuntimeTrace{{ProfileID: "preferred", Reason: "profile_disabled"}, {ProfileID: "other", Reason: "available"}}, result.Trace)
}

// A(quota_blocked) -> B(switched off) -> C: the switched-off node inside an open
// fallback walks its own quota edges, and it spends an attempt like a blocked one.
func TestRuntimePreviewDisabledNodeInsideChainOpensItsEdges(t *testing.T) {
	for _, via := range []string{"profile", "controller"} {
		t.Run(via, func(t *testing.T) {
			c, b, facts, pools, now := staleChainFixture(t)
			pools["a-window"] = exhaustedObservation(now)
			disableRuntimeNode(t, c, "b", via)
			request := RuntimePreviewInput{Purpose: "new_launch"}
			want := []RuntimeTrace{{ProfileID: "a", Reason: "quota_blocked"}, {ProfileID: "b", Reason: "profile_disabled"}, {ProfileID: "c", Reason: "available"}}

			result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
			require.Equal(t, "c", result.SelectedProfileID, result.Reason)
			require.Equal(t, "profile_available", result.Reason)
			require.Equal(t, want, result.Trace)

			reserve := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, RuntimePreviewInput{Purpose: "quota_reserve", SourceProfileID: "a"}, now)
			require.Equal(t, "c", reserve.SelectedProfileID, reserve.Reason)
			require.Equal(t, want, reserve.Trace)

			b.Policy.MaxAttempts = 2
			limited := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, nil, request, now)
			require.Empty(t, limited.SelectedProfileID)
			require.Equal(t, "attempt_limit", limited.Reason, "a switched-off node spends an attempt")
		})
	}
}

// Strict QA: a switched-off independent reviewer is not spent quota, so it never
// relaxes strict to a same-family reviewer.
func TestRuntimePreviewQADisabledIndependentDoesNotRelaxStrict(t *testing.T) {
	c, b, facts, now := reviewFixture(t)
	provenance, request := reviewRequest()
	b.Policy.QA.Mode = "strict"
	b.Policy.QA.QuotaFallback = true
	// reserve (independent) is the first primary; no account preference reorders the group.
	b.Policy.PreferredAccounts = map[string]string{}
	b.Policy.PrimaryProfiles = []string{"reserve", "preferred"}
	b.Policy.QuotaEdges = map[string][]string{}
	// control: an exhausted independent reviewer relaxes strict to the same-family one.
	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "exhausted", Verified: true, ObservedAt: now.Add(-time.Second)}
	result := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Equal(t, "preferred", result.SelectedProfileID, result.Reason)
	require.True(t, result.QACompromise)

	facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
	disableRuntimeNode(t, c, "reserve", "profile")
	result = PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
	require.Empty(t, result.SelectedProfileID)
	require.False(t, result.QACompromise)
	require.Equal(t, "strict_independent_review_unavailable", result.Reason)
	require.Equal(t, []RuntimeTrace{{ProfileID: "reserve", Reason: "profile_disabled"}, {ProfileID: "preferred", Reason: "not_independent"}}, result.Trace)
}

// Passthrough stays for a primary the server has not proven unusable: missing
// controller evidence or a profile outside the admitted set opens no fallback.
func TestRuntimePreviewUnprovenPrimaryStaysPassthrough(t *testing.T) {
	for _, state := range []string{"controller_unavailable", "profile_not_permitted"} {
		t.Run(state, func(t *testing.T) {
			c, b, facts, now := runtimeRouteFixture(t)
			admitted := b.PermittedProfiles
			switch state {
			case "controller_unavailable":
				observation := facts["preferred"]
				observation.ControllerCurrent = false
				facts["preferred"] = observation
			case "profile_not_permitted":
				admitted = []string{"reserve"}
			}
			result := PreviewRuntime(c, b, 1, true, admitted, facts, nil, RuntimePreviewInput{Purpose: "new_launch"}, now)
			require.Empty(t, result.SelectedProfileID)
			require.Equal(t, "primary_has_no_sole_quota_trigger", result.Reason)
			require.Equal(t, []RuntimeTrace{{ProfileID: "preferred", Reason: state}}, result.Trace)
		})
	}
}
