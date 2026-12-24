package domain

import (
	"slices"
	"time"

	"github.com/google/uuid"
)

type RuntimePreviewInput struct {
	Purpose              string    `json:"purpose"` // new_launch or quota_reserve
	SourceProfileID      string    `json:"source_profile_id,omitempty"`
	RequiredCapabilities []string  `json:"required_capabilities"`
	ArtifactID           uuid.UUID `json:"artifact_id,omitempty"`
	ArtifactRevision     string    `json:"artifact_revision,omitempty"`
}

type RuntimeTrace struct {
	ProfileID string `json:"profile_id"`
	Reason    string `json:"reason"`
}

type RuntimePreview struct {
	SelectedProfileID    string         `json:"selected_profile_id,omitempty"`
	SelectedAccountRef   string         `json:"selected_account_ref,omitempty"`
	PreferredAccountRef  string         `json:"preferred_account_ref,omitempty"`
	Reason               string         `json:"reason"`
	Trace                []RuntimeTrace `json:"trace"`
	Revision             int64          `json:"revision"`
	LaunchAuthorized     bool           `json:"launch_authorized"`
	ArtifactRevision     string         `json:"artifact_revision,omitempty"`
	QAMode               string         `json:"qa_mode,omitempty"`
	QACompromise         bool           `json:"qa_compromise"`
	OrdinaryReviewDigest string         `json:"ordinary_review_digest,omitempty"`
	// Present alongside a scoped digest: empty for typed Mesh policy, or the
	// fingerprint of the loaded Runner policy the server used for legacy access.
	OrdinaryLegacyPolicyDigest *string `json:"ordinary_review_legacy_policy_digest,omitempty"`
}

// RuntimeCandidateEvidence is assembled from fresh authorized controller reports
// and persisted exact-SHA attestations. It is never decoded from preview JSON.
type RuntimeCandidateEvidence struct {
	ControllerCurrent bool
	// CapacityBlocked is a read-only snapshot of durable pool claims. A
	// preview never acquires capacity; reserve/admit must still check it.
	CapacityBlocked bool
	// CapacityUnknown means the pool is full but an occupying claim is past
	// its lease or otherwise unresolved; it cannot prove temporary capacity.
	CapacityUnknown      bool
	Pools                map[string]RuntimePoolObservation
	ActualModelDeveloper string
	ActualModelFamily    string
}

// Author classes of exact-SHA provenance. The empty class is a lane under a
// runtime controller and must carry its model. off_host (a lane outside any
// controller) and human may omit the model until a verified receipt names it.
const (
	RuntimeAuthorClassOffHost = "off_host"
	RuntimeAuthorClassHuman   = "human"
)

type RuntimeAuthor struct {
	AgentID        uuid.UUID `json:"agent_id"`
	AuthorClass    string    `json:"author_class,omitempty"` // "" (controller lane), "off_host", "human"
	ModelDeveloper string    `json:"model_developer,omitempty"`
	ModelFamily    string    `json:"model_family,omitempty"`
}

// ValidRuntimeAuthorClass accepts only the controller lane ("") and the two
// external classes.
func ValidRuntimeAuthorClass(class string) bool {
	return class == "" || class == RuntimeAuthorClassOffHost || class == RuntimeAuthorClassHuman
}

// IsExternal reports an author outside any runtime controller.
func (a RuntimeAuthor) IsExternal() bool {
	return a.AuthorClass == RuntimeAuthorClassOffHost || a.AuthorClass == RuntimeAuthorClassHuman
}

// HasModel reports a fully known model (developer and family).
func (a RuntimeAuthor) HasModel() bool {
	return a.ModelDeveloper != "" && a.ModelFamily != ""
}

// isControllerBoundAgent reports an agent bound to a runtime controller: such an
// agent is a controller lane and can never claim an external author class.
func isControllerBoundAgent(c *RuntimeCatalog, agentID uuid.UUID) bool {
	if c == nil {
		return false
	}
	for _, b := range c.Bindings {
		if b.Binding.AgentID == agentID {
			return true
		}
	}
	return false
}

// IsControllerBoundAgent is isControllerBoundAgent for the attestation path.
func IsControllerBoundAgent(c *RuntimeCatalog, agentID uuid.UUID) bool {
	return isControllerBoundAgent(c, agentID)
}

// MergeRuntimeAuthors unions provenance authors without losing a known model.
// Entries are distinct by (agent, class, developer, family), so every model of
// a multi-model receipt is kept. An unmodeled external entry is dropped when the
// same agent has a modeled or controller-lane entry: a receipt replaces the
// unknown model, and a later unmodeled attestation cannot hide a known one.
func MergeRuntimeAuthors(previous, report []RuntimeAuthor) []RuntimeAuthor {
	all := make([]RuntimeAuthor, 0, len(previous)+len(report))
	for _, a := range append(slices.Clone(report), previous...) {
		if !slices.Contains(all, a) {
			all = append(all, a)
		}
	}
	known := func(agent uuid.UUID) bool {
		return slices.ContainsFunc(all, func(a RuntimeAuthor) bool {
			return a.AgentID == agent && (!a.IsExternal() || a.HasModel())
		})
	}
	merged := make([]RuntimeAuthor, 0, len(all))
	for _, a := range all {
		if a.IsExternal() && !a.HasModel() && known(a.AgentID) {
			continue
		}
		merged = append(merged, a)
	}
	return merged
}

// RuntimeProvenanceReport is what a controller attests about one exact artifact
// revision. Complete=false means authorship may be larger than Authors.
type RuntimeProvenanceReport struct {
	ControllerRef    string                 `json:"controller_ref"`
	ArtifactID       uuid.UUID              `json:"-"` // from the route, never the body
	ArtifactRevision string                 `json:"artifact_revision"`
	Complete         bool                   `json:"complete"`
	Authors          []RuntimeAuthor        `json:"authors"`
	OrdinaryReview   *RuntimeNativeReviewer `json:"ordinary_review,omitempty"`
}

// RuntimeNativeReviewer is attested by the authorized provenance reporter
// after its authenticated identity and native assignment readback.
type RuntimeNativeReviewer struct {
	AgentID         uuid.UUID                      `json:"agent_id"`
	GitLabUserID    int                            `json:"gitlab_user_id"`
	MergeRequestURL string                         `json:"merge_request_url"`
	LegacyAccess    *RuntimeLegacyRepositoryAccess `json:"legacy_access,omitempty"`
}

// RuntimeLegacyRepositoryAccess describes the running Runner's local policy.
// A current typed Mesh access revision always takes precedence.
type RuntimeLegacyRepositoryAccess struct {
	ObservedAt   time.Time       `json:"observed_at"`
	ConfigDigest string          `json:"config_digest"`
	Repositories []RepositoryRef `json:"repositories"`
}

type RuntimeProvenance struct {
	ArtifactID uuid.UUID
	Revision   string
	Authors    []RuntimeAuthor
	Complete   bool

	// OrdinaryReviewerID is set only by the server after verifying the native
	// assignment and the reviewer's access to every repository.
	OrdinaryReviewerID uuid.UUID `json:"-"`
}

const RuntimeOrdinaryReviewPreferFallback = "ordinary_review_prefer_fallback"

// runtimeIndependentOfModeled is the first-pass preference when an external
// author's model is unknown: the candidate must differ from every author whose
// model is known. It never makes the pick "independent".
func runtimeIndependentOfModeled(candidate RuntimeCandidateEvidence, provenance *RuntimeProvenance) bool {
	if candidate.ActualModelDeveloper == "" || candidate.ActualModelFamily == "" {
		return false
	}
	for _, author := range provenance.Authors {
		if author.HasModel() && (author.ModelDeveloper == candidate.ActualModelDeveloper || author.ModelFamily == candidate.ActualModelFamily) {
			return false
		}
	}
	return true
}

func runtimeIndependent(candidate RuntimeCandidateEvidence, provenance *RuntimeProvenance) bool {
	if candidate.ActualModelDeveloper == "" || candidate.ActualModelFamily == "" {
		return false
	}
	for _, author := range provenance.Authors {
		if author.ModelDeveloper == "" || author.ModelFamily == "" || author.ModelDeveloper == candidate.ActualModelDeveloper || author.ModelFamily == candidate.ActualModelFamily {
			return false
		}
	}
	return true
}

// PreviewRuntime is read-only. A successful selection never grants launch or
// spend authority; the controller must obtain its fenced execution reservation.
func PreviewRuntime(c *RuntimeCatalog, binding RuntimeBinding, revision int64, enabled bool, admitted []string, evidence map[string]RuntimeCandidateEvidence, provenance *RuntimeProvenance, request RuntimePreviewInput, now time.Time) (result RuntimePreview) {
	result = RuntimePreview{Reason: "no_available_route", Trace: []RuntimeTrace{}, Revision: revision, ArtifactRevision: request.ArtifactRevision}
	if !enabled || !binding.Enabled {
		result.Reason = "integration_or_admission_disabled"
		return result
	}
	if request.Purpose != "new_launch" && request.Purpose != "quota_reserve" {
		result.Reason = "request_state_invalid"
		return result
	}
	if (request.Purpose == "new_launch" && request.SourceProfileID != "") || (request.Purpose == "quota_reserve" && request.SourceProfileID == "") {
		result.Reason = "request_state_invalid"
		return result
	}
	review := request.ArtifactID != uuid.Nil || request.ArtifactRevision != ""
	hasUnmodeledExternal := false
	if review {
		result.QAMode = binding.Policy.QA.Mode
		if provenance == nil || !provenance.Complete || len(provenance.Authors) == 0 || provenance.ArtifactID != request.ArtifactID || provenance.Revision != request.ArtifactRevision {
			result.Reason = "exact_sha_provenance_unavailable"
			return result
		}
		for _, author := range provenance.Authors {
			if author.AgentID == uuid.Nil || author.AgentID == binding.Binding.AgentID {
				result.Reason = "reviewer_is_author_or_identity_unknown"
				return result
			}
		}
		for _, author := range provenance.Authors {
			if !ValidRuntimeAuthorClass(author.AuthorClass) || (author.ModelDeveloper == "") != (author.ModelFamily == "") {
				result.Reason = "exact_sha_provenance_unavailable"
				return result
			}
			if !author.IsExternal() {
				// A controller lane always knows its model.
				if !author.HasModel() {
					result.Reason = "exact_sha_provenance_unavailable"
					return result
				}
				continue
			}
			// A controller-bound lane cannot pose as off_host/human, even
			// from a stored row.
			if isControllerBoundAgent(c, author.AgentID) {
				result.Reason = "exact_sha_provenance_unavailable"
				return result
			}
			if !author.HasModel() {
				hasUnmodeledExternal = true
			}
		}
		// Strict QA never reviews an artifact whose author's model is unknown,
		// quota fallback included.
		if hasUnmodeledExternal && binding.Policy.QA.Mode == "strict" {
			result.Reason = "exact_sha_provenance_unavailable"
			return result
		}
	}
	assess := func(ref string) string {
		profile, ok := c.Profiles[ref]
		if !ok || !slices.Contains(binding.PermittedProfiles, ref) || !slices.Contains(admitted, ref) {
			return "profile_not_permitted"
		}
		if !profile.Enabled || !c.Controllers[profile.ControllerRef].Enabled {
			return "profile_disabled"
		}
		account := c.Accounts[profile.AccountRef]
		if profile.ExecutionMode == "api" && !slices.Contains(binding.Policy.PrimaryProfiles, ref) && !slices.Contains(binding.Policy.APIReserveProviders, account.Provider) {
			return "api_not_opted_in"
		}
		observation, ok := evidence[ref]
		if !ok || !observation.ControllerCurrent {
			return "controller_unavailable"
		}
		for _, cap := range request.RequiredCapabilities {
			if !slices.Contains(profile.Capabilities, cap) {
				return "capability_missing"
			}
		}
		quota, threshold, stale := false, false, false
		unknown := ""
		if observation.CapacityUnknown {
			unknown = "capacity_evidence_unknown"
		}
		for _, ref := range account.QuotaPoolsByMode[profile.ExecutionMode] {
			pool, _ := c.ResolvePool(ref)
			fact, found := observation.Pools[pool]
			if !found || fact.ObservedAt.IsZero() || fact.ObservedAt.After(now) || now.Sub(fact.ObservedAt) > time.Duration(binding.Policy.EvidenceMaxAgeSeconds)*time.Second {
				unknown = "pool_evidence_unavailable"
				continue
			}
			// A fresh confirmed stale carrier is not quota evidence either way.
			if fact.CredentialStale() {
				stale = true
				continue
			}
			if !fact.Verified {
				unknown = "pool_evidence_unavailable"
				continue
			}
			switch fact.State {
			case "available":
			case "exhausted":
				quota = true
			case "threshold":
				if c.Pools[pool].ThresholdRef == "" || c.Pools[pool].ThresholdRef != fact.ThresholdRef || fact.EvidenceKind != "configured_threshold" {
					if unknown == "" {
						unknown = "pool_evidence_unknown"
					}
					continue
				}
				threshold = true
			default:
				if unknown == "" {
					unknown = "pool_evidence_unknown"
				}
			}
		}
		// Any confirmed blocking window rules this account out. An unknown
		// sibling window cannot make it usable or hide its quota route trigger.
		if quota {
			return "quota_blocked"
		}
		if threshold {
			return "threshold_blocked"
		}
		if unknown != "" {
			return unknown
		}
		// Every unresolved window is a stale credential carrier, nothing else.
		if stale {
			return RuntimePoolErrorCredentialStale
		}
		if review && binding.Policy.QA.Mode != "off" && observation.CapacityBlocked {
			return "capacity_blocked"
		}
		return "available"
	}
	// Strict QA fallback is decided over ALL permitted alternatives, outside the
	// route attempt limit. A limit cannot hide one independent usable/unknown
	// option and manufacture permission to relax strict. Only confirmed quota
	// exhaustion counts toward it: a configured soft threshold is a routing
	// trigger, not proof that every independent option is spent, and neither
	// is a switched-off (profile_disabled) independent reviewer.
	qaFilter := review && binding.Policy.QA.Mode != "off"
	relaxable := func() bool {
		independent, allQuota := 0, true
		for _, ref := range binding.PermittedProfiles {
			if !slices.Contains(admitted, ref) {
				continue
			}
			observation := evidence[ref]
			if observation.ActualModelDeveloper == "" || observation.ActualModelFamily == "" {
				return false
			}
			if !runtimeIndependent(observation, provenance) {
				continue
			}
			independent++
			if assess(ref) != "quota_blocked" {
				allQuota = false
			}
		}
		return binding.Policy.QA.QuotaFallback && independent > 0 && allQuota
	}
	// Preference changes the account within an explicitly ordered provider
	// group, never the order of unrelated providers or downstream quota edges.
	groups := func(refs []string) [][]string {
		var groups [][]string
		for _, ref := range refs {
			profile := c.Profiles[ref]
			provider := c.Accounts[profile.AccountRef].Provider
			if len(groups) == 0 {
				groups = append(groups, []string{ref})
				continue
			}
			last := groups[len(groups)-1]
			previous := c.Profiles[last[0]]
			if c.Accounts[previous.AccountRef].Provider != provider || previous.ExecutionMode != profile.ExecutionMode {
				groups = append(groups, []string{ref})
			} else {
				groups[len(groups)-1] = append(last, ref)
			}
		}
		for _, group := range groups {
			provider := c.Accounts[c.Profiles[group[0]].AccountRef].Provider
			preferred := binding.Policy.PreferredAccounts[provider]
			if preferred != "" {
				slices.SortStableFunc(group, func(a, b string) int {
					aPreferred, bPreferred := c.Profiles[a].AccountRef == preferred, c.Profiles[b].AccountRef == preferred
					if aPreferred == bPreferred {
						return 0
					}
					if aPreferred {
						return -1
					}
					return 1
				})
			}
		}
		return groups
	}
	// route runs the primary/edge walk. With accept set, an available profile that
	// is not acceptable (not an independent reviewer) is skipped like a blocked
	// one, so every primary/edge/attempt/purpose rule still applies to the reviewer.
	// terminal means result.Reason is final.
	attemptLimited := false
	temporaryAttemptEligible := map[string]bool{}
	route := func(accept func(string) bool) (selected string, terminal bool) {
		result.Trace = []RuntimeTrace{}
		temporaryAttemptEligible = map[string]bool{}
		visited := map[string]bool{}
		attempts := 0
		unknownSeen := false
		// credential_stale is unknown evidence everywhere except one place: a
		// node reached through a quota edge of an already open fallback.
		unknown := func(reason string) bool {
			return reason == "pool_evidence_unknown" || reason == "pool_evidence_unavailable" || reason == "controller_unavailable" || reason == RuntimePoolErrorCredentialStale || reason == "capacity_blocked" || reason == "capacity_evidence_unknown"
		}
		// A queue item carries how it was reached: viaEdge is true only for the
		// targets of a quota edge that a quota trigger, a switched-off node
		// (profile_disabled) or a traversed stale node inside it opened. A
		// switched-off primary therefore makes stale carriers behind its edges
		// passable, on purpose: the operator took it off the route. The context
		// belongs to the item, not to the profile: a later primary that is also
		// some edge's target is still inspected as a primary.
		type pendingGroup struct {
			refs    []string
			viaEdge bool
		}
		edges := func(ref string) []pendingGroup {
			var out []pendingGroup
			for _, group := range groups(binding.Policy.QuotaEdges[ref]) {
				out = append(out, pendingGroup{refs: group, viaEdge: true})
			}
			return out
		}
		passable := func(reason string, viaEdge bool) bool {
			return reason == RuntimePoolErrorCredentialStale && viaEdge
		}
		inspect := func(ref string, filtered, viaEdge bool) string {
			if visited[ref] {
				return "already_visited"
			}
			visited[ref] = true
			// Unknown carriers spend no attempt today, but restoring them
			// would. They cannot prove a temporary miss past that budget.
			temporaryAttemptEligible[ref] = attempts < binding.Policy.MaxAttempts
			reason := assess(ref)
			// Missing QA evidence excludes this candidate, without spending an
			// attempt or vetoing another reviewer whose evidence is complete.
			// A passable stale node is a try like a blocked one.
			if review && unknown(reason) && !passable(reason, viaEdge) {
				unknownSeen = true
				result.Trace = append(result.Trace, RuntimeTrace{ProfileID: ref, Reason: reason})
				return reason
			}
			// not_independent is a filter, not a try: it spends no attempt, so a
			// run of same-family profiles cannot exhaust max_attempts before an
			// independent one is reached.
			if reason == "available" && filtered && accept != nil && !accept(ref) {
				result.Trace = append(result.Trace, RuntimeTrace{ProfileID: ref, Reason: "not_independent"})
				return "not_independent"
			}
			if attempts >= binding.Policy.MaxAttempts {
				attemptLimited = true
				return "attempt_limit"
			}
			attempts++
			result.Trace = append(result.Trace, RuntimeTrace{ProfileID: ref, Reason: reason})
			return reason
		}
		// blocked opens a node's quota edges. profile_disabled (the profile or
		// its controller has enabled=false) is the operator taking that node off
		// the route, so it is passed over like spent quota, wherever it stands:
		// first primary, later primary or edge target. Like a blocked node it is
		// a try and spends an attempt (inspect counts it).
		blocked := func(reason string) bool {
			return reason == "quota_blocked" || reason == "threshold_blocked" || reason == "not_independent" || reason == "profile_disabled"
		}
		walk := func(pending []pendingGroup, edgesLast bool) string {
			for len(pending) > 0 {
				group := pending[0]
				pending = pending[1:]
				var children []pendingGroup
				for _, ref := range group.refs {
					reason := inspect(ref, true, group.viaEdge)
					if reason == "available" {
						return ref
					}
					if reason == "attempt_limit" {
						result.Reason = reason
						return ""
					}
					// Inside an open quota fallback a stale carrier is not
					// usable, but its own quota edges may still be walked.
					if passable(reason, group.viaEdge) {
						children = append(children, edges(ref)...)
						continue
					}
					if unknown(reason) {
						if review {
							continue
						}
						result.Reason = "sibling_evidence_unknown"
						return ""
					}
					if blocked(reason) {
						children = append(children, edges(ref)...)
					}
				}
				if edgesLast {
					pending = append(pending, children...)
				} else {
					pending = append(children, pending...)
				}
			}
			if unknownSeen {
				result.Reason = "sibling_evidence_unknown"
			}
			return ""
		}
		if request.Purpose == "quota_reserve" {
			if !slices.Contains(binding.PermittedProfiles, request.SourceProfileID) {
				result.Reason = "source_not_permitted"
				return "", true
			}
			reason := inspect(request.SourceProfileID, false, false)
			// Only spent quota on the running source asks for a reserve; a
			// switched-off source is not one (a new launch reroutes instead).
			if reason != "quota_blocked" && reason != "threshold_blocked" {
				result.Reason = "source_has_no_sole_quota_trigger"
				return "", true
			}
			return walk(edges(request.SourceProfileID), false), false
		}
		primaryGroups := groups(binding.Policy.PrimaryProfiles)
		first := primaryGroups[0][0]
		reason := inspect(first, true, false)
		switch {
		case reason == "available":
			return first, false
		case blocked(reason) || (review && unknown(reason)):
			var pending []pendingGroup
			if len(primaryGroups[0]) > 1 {
				pending = append(pending, pendingGroup{refs: primaryGroups[0][1:]})
			}
			for _, group := range primaryGroups[1:] {
				pending = append(pending, pendingGroup{refs: group})
			}
			// Every remaining primary group is tried before any reserve edge.
			// Unknown evidence is not a quota trigger and cannot open an edge.
			if blocked(reason) {
				pending = append(pending, edges(first)...)
			}
			return walk(pending, true), false
		default:
			// Passthrough, deliberately: the server has not proven the primary
			// unusable. Unknown evidence outside review (controller_unavailable,
			// pool_evidence_*, credential_stale), profile_not_permitted and
			// capability_missing land here; an unproven miss never moves a lane
			// onto a reserve or a paid profile.
			result.Reason = "primary_has_no_sole_quota_trigger"
			return "", true
		}
	}
	// This proof is deliberately separate from assess's quota-first route
	// triggers. A quota trace cannot prove independence, nor can one exhausted
	// window hide an unknown sibling. Only profiles visited by the ordinary
	// route count; restoring an unrelated permitted profile cannot help it.
	defer func() {
		if !qaFilter || hasUnmodeledExternal || attemptLimited || result.SelectedProfileID != "" {
			return
		}
		switch result.Reason {
		case "no_available_route", "strict_independent_review_unavailable", "sibling_evidence_unknown":
		default:
			return
		}
		independentBlocked := false
		for _, step := range result.Trace {
			profile := c.Profiles[step.ProfileID]
			fact := evidence[step.ProfileID]
			if fact.CapacityUnknown {
				return
			}
			// These are permanent exclusions, never evidence of a temporary
			// binding failure. In particular, disabled is not unavailable.
			switch assess(step.ProfileID) {
			case "profile_disabled":
				continue
			case "available", "quota_blocked", RuntimePoolErrorCredentialStale, "capacity_blocked":
			default:
				return
			}
			blocked := fact.CapacityBlocked
			for _, ref := range c.Accounts[profile.AccountRef].QuotaPoolsByMode[profile.ExecutionMode] {
				pool, ok := c.ResolvePool(ref)
				if !ok {
					return
				}
				window, ok := fact.Pools[pool]
				if !ok || window.ObservedAt.IsZero() || window.ObservedAt.After(now) || now.Sub(window.ObservedAt) > time.Duration(binding.Policy.EvidenceMaxAgeSeconds)*time.Second {
					return
				}
				switch {
				case window.CredentialStale(), window.Verified && window.State == "exhausted":
					blocked = true
				case window.Verified && window.State == "available":
				default:
					return
				}
			}
			if blocked && temporaryAttemptEligible[step.ProfileID] && runtimeIndependent(fact, provenance) {
				independentBlocked = true
			}
		}
		if independentBlocked {
			result.Reason = "independent_route_temporarily_unavailable"
			result.QAMode = binding.Policy.QA.Mode
			result.QACompromise = false
		}
	}()
	var accept func(string) bool
	switch {
	case qaFilter && hasUnmodeledExternal:
		// Only "prefer" reaches here: prefer a reviewer independent of the
		// authors whose model is known; the pick stays a QA compromise.
		accept = func(ref string) bool {
			return runtimeIndependentOfModeled(evidence[ref], provenance)
		}
	case qaFilter:
		accept = func(ref string) bool {
			observation := evidence[ref]
			return observation.ActualModelDeveloper != "" && observation.ActualModelFamily != "" && runtimeIndependent(observation, provenance)
		}
	}
	selected, terminal := route(accept)
	if terminal {
		return result
	}
	independentPick := selected != "" && qaFilter && !hasUnmodeledExternal
	ordinaryFallback := false
	if selected == "" && result.Reason == "sibling_evidence_unknown" && qaFilter &&
		request.Purpose == "new_launch" && binding.Policy.QA.Mode == "prefer" &&
		provenance.OrdinaryReviewerID != uuid.Nil && provenance.OrdinaryReviewerID == binding.Binding.AgentID {
		// The first walk already checked routing, admission and pool health.
		// Take a freshly modeled candidate that it skipped only for family,
		// within the attempt budget at that point. Keep the unknown evidence
		// in the trace and do not traverse any additional quota edges.
		for _, step := range result.Trace {
			fact := evidence[step.ProfileID]
			if step.Reason == "not_independent" && temporaryAttemptEligible[step.ProfileID] &&
				fact.ActualModelDeveloper != "" && fact.ActualModelFamily != "" {
				selected = step.ProfileID
				ordinaryFallback = true
				result.Trace = append(result.Trace, RuntimeTrace{ProfileID: selected, Reason: RuntimeOrdinaryReviewPreferFallback})
				break
			}
		}
	}
	if selected == "" && qaFilter && (result.Reason == "no_available_route" || result.Reason == "attempt_limit") {
		switch {
		case binding.Policy.QA.Mode == "strict" && !relaxable():
			result.Reason = "strict_independent_review_unavailable"
			return result
		case binding.Policy.QA.Mode == "strict" || binding.Policy.QA.Mode == "prefer":
			if binding.Policy.QA.Mode == "strict" {
				result.QAMode = "prefer"
				result.QACompromise = true
			}
			selected, terminal = route(nil)
			if terminal {
				return result
			}
		}
	}
	if selected != "" {
		result.SelectedProfileID = selected
		result.SelectedAccountRef = c.Profiles[selected].AccountRef
		provider := c.Accounts[result.SelectedAccountRef].Provider
		result.PreferredAccountRef = binding.Policy.PreferredAccounts[provider]
		result.Reason = "profile_available"
		if independentPick {
			result.Reason = "independent_reviewer_available"
		}
		if ordinaryFallback {
			result.Reason = RuntimeOrdinaryReviewPreferFallback
			result.QACompromise = true
		}
		if qaFilter && hasUnmodeledExternal {
			result.QAMode = "prefer"
			result.QACompromise = true
		}
	}
	return result
}
