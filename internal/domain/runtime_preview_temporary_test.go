package domain

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPreviewIndependentRouteTemporary(t *testing.T) {
	const temporary = "independent_route_temporarily_unavailable"
	for _, cause := range []string{"quota", "quota_fallback", "binding", "capacity"} {
		t.Run(cause+"_recovers_same_artifact_head", func(t *testing.T) {
			c, b, facts, now := reviewFixture(t)
			provenance, request := reviewRequest()
			b.Policy.PrimaryProfiles = []string{"reserve"}
			b.Policy.QuotaEdges = map[string][]string{}
			b.Policy.QA.QuotaFallback = false
			switch cause {
			case "quota", "quota_fallback":
				b.Policy.QA.QuotaFallback = cause == "quota_fallback"
				facts["reserve"].Pools["reserve-window"] = exhaustedObservation(now)
			case "binding":
				facts["reserve"].Pools["reserve-window"] = staleObservation(now)
			case "capacity":
				f := facts["reserve"]
				f.CapacityBlocked = true
				facts["reserve"] = f
			}
			blocked := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
			require.Equal(t, temporary, blocked.Reason)
			require.Empty(t, blocked.SelectedProfileID)
			require.Empty(t, blocked.SelectedAccountRef)
			require.False(t, blocked.LaunchAuthorized)
			require.False(t, blocked.QACompromise)
			require.Equal(t, b.Policy.QA.Mode, blocked.QAMode)
			facts["reserve"].Pools["reserve-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
			f := facts["reserve"]
			f.CapacityBlocked = false
			facts["reserve"] = f
			recovered := PreviewRuntime(c, b, 1, true, b.PermittedProfiles, facts, provenance, request, now)
			require.Equal(t, "independent_reviewer_available", recovered.Reason)
			require.Equal(t, "reserve", recovered.SelectedProfileID)
			require.Equal(t, blocked.ArtifactRevision, recovered.ArtifactRevision)
			require.Equal(t, blocked.Revision, recovered.Revision)
			require.False(t, recovered.LaunchAuthorized)
		})
	}

	cases := []string{"unknown_author", "unknown_model", "incomplete", "wrong_head", "wrong_artifact", "self_review", "same_family", "second_author", "unmodeled_external", "conflicting_author", "forbidden_binding", "not_permitted", "disabled_binding", "disabled_profile", "missing_capability", "api_not_opted_in", "unknown_controller", "missing_model", "mixed_unknown", "mixed_stale", "mixed_capacity_unknown", "capacity_unknown", "unknown_sibling", "unroutable", "attempt_limit", "attempt_limit_after_blocked", "capacity_after_attempt_limit", "binding_after_attempt_limit"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			c, b, facts, now := reviewFixture(t)
			provenance, request := reviewRequest()
			b.Policy.PrimaryProfiles = []string{"reserve"}
			b.Policy.QuotaEdges = map[string][]string{}
			b.Policy.QA.QuotaFallback = false
			facts["reserve"].Pools["reserve-window"] = exhaustedObservation(now)
			admitted := b.PermittedProfiles
			switch name {
			case "unknown_author":
				provenance.Authors[0].AgentID = uuid.Nil
			case "unknown_model":
				provenance.Authors[0].ModelFamily = ""
			case "incomplete":
				provenance.Complete = false
			case "wrong_head":
				provenance.Revision = "other-head"
			case "wrong_artifact":
				provenance.ArtifactID = uuid.New()
			case "self_review":
				b.Binding.AgentID = provenance.Authors[0].AgentID
			case "same_family", "second_author":
				author := RuntimeAuthor{AgentID: uuid.New(), ModelDeveloper: "developer-b", ModelFamily: "family-b"}
				if name == "same_family" {
					author.ModelDeveloper = "another-developer"
					provenance.Authors = []RuntimeAuthor{author}
				} else {
					provenance.Authors = append(provenance.Authors, author)
				}
			case "unmodeled_external":
				provenance.Authors = append(provenance.Authors, RuntimeAuthor{AgentID: uuid.New(), AuthorClass: RuntimeAuthorClassHuman})
			case "conflicting_author":
				other := b
				other.Binding.AgentID = provenance.Authors[0].AgentID
				c.Bindings["author-lane"] = other
				provenance.Authors[0].AuthorClass = RuntimeAuthorClassOffHost
			case "forbidden_binding":
				admitted = []string{"preferred"}
			case "not_permitted":
				b.PermittedProfiles = []string{"preferred"}
			case "disabled_binding":
				b.Enabled = false
			case "disabled_profile":
				p := c.Profiles["reserve"]
				p.Enabled = false
				c.Profiles["reserve"] = p
			case "missing_capability":
				request.RequiredCapabilities = []string{"unavailable-capability"}
			case "api_not_opted_in":
				b.Policy.PrimaryProfiles = []string{"preferred"}
				b.Policy.QuotaEdges = map[string][]string{"preferred": {"reserve"}}
				p := c.Profiles["reserve"]
				p.ExecutionMode = "api"
				c.Profiles["reserve"] = p
			case "unknown_controller":
				f := facts["reserve"]
				f.ControllerCurrent = false
				facts["reserve"] = f
			case "missing_model":
				f := facts["reserve"]
				f.ActualModelFamily = ""
				facts["reserve"] = f
			case "mixed_capacity_unknown", "capacity_unknown":
				f := facts["reserve"]
				f.CapacityUnknown = true
				if name == "capacity_unknown" {
					f.Pools["reserve-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
				}
				facts["reserve"] = f
			case "mixed_unknown", "mixed_stale":
				a := c.Accounts["reserve"]
				a.QuotaPoolsByMode["subscription"] = append(a.QuotaPoolsByMode["subscription"], "long-window")
				c.Accounts["reserve"] = a
				f := RuntimePoolObservation{State: "unknown", ObservedAt: now.Add(-time.Second)}
				if name == "mixed_stale" {
					f = staleObservation(now.Add(-time.Hour))
				}
				facts["reserve"].Pools["long-window"] = f
			case "unknown_sibling":
				b.Policy.PrimaryProfiles = []string{"preferred", "reserve"}
				facts["preferred"].Pools["long-window"] = RuntimePoolObservation{State: "unknown", ObservedAt: now.Add(-time.Second)}
			case "unroutable":
				b.Policy.PrimaryProfiles = []string{"preferred"}
			case "attempt_limit":
				b.Policy.MaxAttempts = 0
			case "attempt_limit_after_blocked":
				b.Policy.PrimaryProfiles = []string{"reserve", "preferred"}
				b.Policy.MaxAttempts = 1
				facts["preferred"].Pools["long-window"] = exhaustedObservation(now)
			case "capacity_after_attempt_limit", "binding_after_attempt_limit":
				b.Policy.PrimaryProfiles = []string{"preferred", "reserve"}
				b.Policy.MaxAttempts = 1
				facts["preferred"].Pools["long-window"] = exhaustedObservation(now)
				f := facts["reserve"]
				f.Pools["reserve-window"] = staleObservation(now)
				if name == "capacity_after_attempt_limit" {
					f.Pools["reserve-window"] = RuntimePoolObservation{State: "available", Verified: true, ObservedAt: now.Add(-time.Second)}
					f.CapacityBlocked = true
				}
				facts["reserve"] = f
			}
			result := PreviewRuntime(c, b, 1, true, admitted, facts, provenance, request, now)
			require.NotEqual(t, temporary, result.Reason)
			require.Empty(t, result.SelectedProfileID)
			require.False(t, result.LaunchAuthorized)
		})
	}
}
