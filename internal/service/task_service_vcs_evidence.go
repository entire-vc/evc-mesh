package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	githubapi "github.com/entire-vc/evc-mesh/internal/integration/github"
	gitlabapi "github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
)

// githubLiveCheckTimeout bounds a single done-evidence-gate GitHub round
// trip so an unreachable/slow API can't stall a move_task call — it falls
// back to the cached status instead (see isPRMergedOnGitHub).
const githubLiveCheckTimeout = 5 * time.Second

// gitlabLiveCheckTimeout is githubLiveCheckTimeout's GitLab counterpart (see
// isMRMergedOnGitLab).
const gitlabLiveCheckTimeout = 5 * time.Second

// isPRMergedLive asks the linked provider (GitHub or GitLab) directly
// whether the linked PR/MR has been merged, dispatching on l.Provider.
// workspaceID is the link's OWN task's project's workspace — resolved once
// by the caller (resolveLinkWorkspace) — used to pick a per-workspace
// client when vcsIntegrations is wired (§C1). Returns live=false when no
// check could be performed at all for this link's provider — callers MUST
// treat that as "couldn't verify", never as "not merged", and fall back to
// the cached status instead.
func (s *taskService) isPRMergedLive(ctx context.Context, l domain.VCSLink, workspaceID uuid.UUID) (merged, live bool) {
	switch l.Provider {
	case domain.VCSProviderGitHub:
		return s.isPRMergedOnGitHub(ctx, l, workspaceID)
	case domain.VCSProviderGitLab:
		return s.isMRMergedOnGitLab(ctx, l, workspaceID)
	default:
		return false, false
	}
}

// hasLiveChecker reports whether a live-check client can be resolved for
// the given provider and workspace, independent of whether any particular
// call to it would succeed. Used to distinguish, in the done-evidence
// gate's refusal message, "we never even tried — no access is configured"
// from "we tried and it failed" (the former needs a message that
// says how to fix it — configure the token — not one implying a merge
// attempt is being waited on).
func (s *taskService) hasLiveChecker(ctx context.Context, provider domain.VCSProvider, workspaceID uuid.UUID) bool {
	switch provider {
	case domain.VCSProviderGitHub:
		_, ok := s.resolveGitHubChecker(ctx, workspaceID)
		return ok
	case domain.VCSProviderGitLab:
		_, ok := s.resolveGitLabChecker(ctx, workspaceID)
		return ok
	default:
		return false
	}
}

// resolveGitHubChecker returns the GitHub live-check client that governs
// workspaceID right now. When vcsIntegrations is wired (§C1, production),
// it resolves fresh on every call — an active workspace row wins wholly,
// then env, then disabled — exactly mirroring the config.go/main.go
// start-of-process wiring this replaces, just re-evaluated per call instead
// of baked in at boot. When vcsIntegrations is nil (tests, and any caller
// that still only wires WithGitHubPRChecker), the legacy static client is
// used unconditionally — workspaceID is ignored in that path, matching the
// earlier behavior exactly.
func (s *taskService) resolveGitHubChecker(ctx context.Context, workspaceID uuid.UUID) (githubapi.PullRequestChecker, bool) {
	if s.vcsIntegrations == nil {
		return s.githubPRChecker, s.githubPRChecker != nil
	}
	cfg, _, ok := s.vcsIntegrations.ResolveGitHub(ctx, workspaceID)
	if !ok || cfg.Token == "" {
		return nil, false
	}
	return githubapi.NewClient(cfg.Token), true
}

// resolveGitLabChecker is resolveGitHubChecker's GitLab counterpart. GitLab
// needs BOTH a base URL and a token before a live check can even be
// attempted (self-hosted, no fixed API host like GitHub's) — same gate the
// earlier env-only wiring used.
func (s *taskService) resolveGitLabChecker(ctx context.Context, workspaceID uuid.UUID) (gitlabapi.MergeRequestChecker, bool) {
	if s.vcsIntegrations == nil {
		return s.gitlabMRChecker, s.gitlabMRChecker != nil
	}
	cfg, _, ok := s.vcsIntegrations.ResolveGitLab(ctx, workspaceID)
	if !ok || cfg.BaseURL == "" || cfg.Token == "" {
		return nil, false
	}
	return gitlabapi.NewClient(cfg.BaseURL, cfg.Token), true
}

// resolveProjectWorkspace looks up the workspace that owns projectID —
// the done-evidence gate already has the task's project loaded (task,
// above), so this takes the project id directly rather than re-fetching the
// task. Returns ok=false when the project can't be resolved (e.g.
// projectRepo not wired in a test) so callers fall back to the legacy
// static-client path instead of blocking on an unresolvable workspace.
func (s *taskService) resolveProjectWorkspace(ctx context.Context, projectID uuid.UUID) (uuid.UUID, bool) {
	if s.projectRepo == nil {
		return uuid.Nil, false
	}
	proj, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil || proj == nil {
		return uuid.Nil, false
	}
	return proj.WorkspaceID, true
}

// isPRMergedOnGitHub asks GitHub directly whether the linked PR has been
// merged, bypassing the (possibly stale) cached vcs_links.status. Returns
// live=false when the check could not be performed at all — no checker
// resolvable for this workspace, the URL doesn't parse as a GitHub PR, or
// the API call itself failed — callers MUST treat that as "couldn't
// verify", never as "not merged", and fall back to the cached status
// instead.
func (s *taskService) isPRMergedOnGitHub(ctx context.Context, l domain.VCSLink, workspaceID uuid.UUID) (merged, live bool) {
	if l.Provider != domain.VCSProviderGitHub {
		return false, false
	}
	checker, ok := s.resolveGitHubChecker(ctx, workspaceID)
	if !ok {
		return false, false
	}
	owner, repo, number, ok := githubapi.ParsePullRequestURL(l.URL)
	if !ok {
		return false, false
	}
	ghCtx, cancel := context.WithTimeout(ctx, githubLiveCheckTimeout)
	defer cancel()
	state, err := checker.GetPullRequestState(ghCtx, owner, repo, number)
	if err != nil {
		slog.Warn("done evidence gate: live github check failed, falling back to cached status",
			"owner", owner,
			"repo", repo,
			"number", number,
			"link_id", l.ID,
			"task_id", l.TaskID,
			"cached_status", l.Status,
			"error", err,
		)
		return false, false
	}
	return state.Merged, true
}

// isMRMergedOnGitLab asks GitLab directly whether the linked MR has been
// merged — GitLab counterpart of isPRMergedOnGitHub, see its doc comment
// for the live/merged contract callers must honor.
func (s *taskService) isMRMergedOnGitLab(ctx context.Context, l domain.VCSLink, workspaceID uuid.UUID) (merged, live bool) {
	if l.Provider != domain.VCSProviderGitLab {
		return false, false
	}
	checker, ok := s.resolveGitLabChecker(ctx, workspaceID)
	if !ok {
		return false, false
	}
	projectPath, iid, ok := gitlabapi.ParseMergeRequestURL(l.URL)
	if !ok {
		return false, false
	}
	glCtx, cancel := context.WithTimeout(ctx, gitlabLiveCheckTimeout)
	defer cancel()
	state, err := checker.GetMergeRequestState(glCtx, projectPath, iid)
	if err != nil {
		slog.Warn("done evidence gate: live gitlab check failed, falling back to cached status",
			"project", projectPath,
			"iid", iid,
			"link_id", l.ID,
			"task_id", l.TaskID,
			"cached_status", l.Status,
			"error", err,
		)
		return false, false
	}
	return state.Merged, true
}

// healVCSLinkStatus persists a live-verified "merged" status so future reads
// don't need another GitHub round trip and don't hit the same stale block.
// Best-effort: a failure here does not block the move — the caller already
// independently verified the PR is merged via the live GitHub check, and
// this is only a cache write, not the source of truth.
func (s *taskService) healVCSLinkStatus(ctx context.Context, l domain.VCSLink) {
	l.Status = domain.VCSLinkStatusMerged
	if _, err := s.vcsLinkRepo.Upsert(ctx, &l); err != nil {
		slog.Warn("done evidence gate: failed to self-heal vcs_link status to merged", "link_id", l.ID, "error", err)
	}
}

// DoneEvidenceError is returned when a task is moved to done but evidence is
// missing or a linked PR has not been merged (or explicitly closed) yet.
type DoneEvidenceError struct {
	// PRURL, PRTitle and PRStatus are set when a specific unmerged PR
	// triggered the block. PRStatus is the recorded vcs_links.status value
	// ("open", or "" for a link created before status tracking existed).
	PRURL    string
	PRTitle  string
	PRStatus string
	// PRProvider is the recorded vcs_links.provider value ("github" or
	// "gitlab"). It decides the wording of the "could not verify live"
	// branch below: a GitHub link and a GitLab link that both failed live
	// verification (or never got a checker wired at all) need to name their
	// own system, not each other's — saying "against GitHub" for a GitLab
	// link names the wrong reason and sends the reader looking in the wrong
	// place.
	PRProvider string
	// PRStatusCheckedLive is true when this block reflects a provider API
	// call made just now (the gate asked GitHub/GitLab directly and it said
	// "not merged") rather than the cached vcs_links.status. This is
	// current truth, not a stale cache — the message must not invite a
	// "maybe it's just stale" re-link when it isn't.
	PRStatusCheckedLive bool
	// PRLinkedAt is when this VCS link was first recorded. Only rendered
	// when PRStatusCheckedLive is false, to make clear the cached status
	// might be stale (e.g. the provider was unreachable, so the gate fell
	// back to this recorded value) rather than currently verified.
	PRLinkedAt time.Time
	// PRProviderAccessConfigured is whether a live-check client resolves for
	// PRProvider (and the link's workspace) at all, independent of whether
	// this specific call succeeded — set from taskService.hasLiveChecker at
	// the moment the gate runs, since DoneEvidenceError itself has no access
	// to the service. Decides
	// which fallback wording unverifiableLiveCheckReason uses: "no access is
	// configured, state the status explicitly" reads very differently from
	// "we asked and couldn't verify" — the first tells the
	// reader how to unblock themselves right now, the second implies a
	// transient failure worth retrying.
	PRProviderAccessConfigured bool
}

func (e *DoneEvidenceError) Error() string {
	if e.PRURL == "" {
		return "done requires evidence: add a PR/VCS link, artifact upload, or comment with proof before closing"
	}
	ref := e.PRTitle
	if ref == "" {
		ref = e.PRURL
	}
	// No "justification comment" escape hatch exists on this branch —
	// VCSLinkCount > 0 blocks unconditionally on an unmerged/unrecorded
	// PR link, comments are only consulted when there is NO VCS link at
	// all. A message promising one taught agents to write a comment,
	// hit the same 422 again, and conclude the gate itself was broken.
	if e.PRStatusCheckedLive {
		// The gate just asked the provider and got a definitive "not
		// merged" — don't suggest "if that's stale", there is no cache
		// involved here. This branch is only reachable when isPRMergedLive
		// returned live=true, i.e. a real API call against the link's own
		// provider just succeeded — name that provider, not a hardcoded one.
		return fmt.Sprintf(
			"PR «%s» is not merged (verified live against %s just now) — merge it first, or if this "+
				"read is wrong, re-link it with an explicit status (add_vcs_link ... status=merged)", ref, liveCheckProviderName(e.PRProvider))
	}
	// Live verification was unavailable (no checker wired, the URL doesn't
	// parse, or the provider API call itself failed) — fall back to the
	// cached record, same as before this fix, but say so explicitly plus
	// WHEN that record was made, so the reader understands "this might be
	// stale" rather than "the PR/MR is genuinely still open".
	linkedAt := e.PRLinkedAt.UTC().Format(time.RFC3339)
	verifyNote := unverifiableLiveCheckReason(e.PRProvider, e.PRProviderAccessConfigured)
	if e.PRStatus == "" {
		// The likely cause: the link was created for a PR that was already
		// merged before linking — no webhook will ever arrive to fix that
		// after the fact.
		return fmt.Sprintf(
			"PR «%s» has no recorded merge status (linked %s; %s) — if it's "+
				"actually merged, re-link it with an explicit status (add_vcs_link ... status=merged); if it "+
				"genuinely isn't merged yet, merge it first", ref, linkedAt, verifyNote)
	}
	return fmt.Sprintf(
		"PR «%s» is not merged (recorded status: %s, linked %s; %s) — if "+
			"that's stale, re-link it with an explicit status (add_vcs_link ... status=merged); otherwise merge it first",
		ref, e.PRStatus, linkedAt, verifyNote)
}

// liveCheckProviderName renders PRProvider as the human-facing name used in
// the "verified live against X" message (DoneEvidenceError.Error(),
// PRStatusCheckedLive branch) — that branch is only reachable after a real
// API call against the link's own provider just succeeded, so the name
// shown must track which provider that was.
func liveCheckProviderName(provider string) string {
	switch domain.VCSProvider(provider) {
	case domain.VCSProviderGitLab:
		return "GitLab"
	case domain.VCSProviderGitHub, "":
		return "GitHub"
	default:
		return provider
	}
}

// unverifiableLiveCheckReason explains, per provider, why the done-evidence
// gate fell back to the cached vcs_links.status instead of a fresh check.
// checkerConfigured distinguishes two different facts that both fall back
// to the cache but call for different reader action: "no live
// check client is wired for this provider at all" (the reader's actual next
// step is to configure access, or state the status explicitly right now —
// nothing will ever get better on its own) versus "a checker IS wired but
// this particular attempt failed" (transient — unreachable API, unparseable
// URL — worth a retry, and the token/URL don't need looking at). Before this
// distinction existed, an unconfigured GitLab link (the reported case:
// MESH_GITLAB_TOKEN unset entirely) got a message that read exactly like a
// live probe had been attempted and failed, when no attempt was possible at
// all — telling the reader to wait for something that would never resolve
// itself.
func unverifiableLiveCheckReason(provider string, checkerConfigured bool) string {
	switch domain.VCSProvider(provider) {
	case domain.VCSProviderGitLab:
		if !checkerConfigured {
			return "no GitLab access is configured (MESH_GITLAB_URL/MESH_GITLAB_TOKEN unset) — state the status explicitly"
		}
		return "could not verify live against GitLab just now — state the status explicitly if this is stale"
	case domain.VCSProviderGitHub, "":
		return "could not verify live against GitHub"
	default:
		return fmt.Sprintf("could not verify live: no live check exists yet for provider %q", provider)
	}
}

// dodBlockingGates returns the names of required DoD gates that have not yet passed.
// An empty slice means the task is clear to move to done.
func dodBlockingGates(settings domain.ProjectSettings, checks domain.DodChecks) []string {
	var blocking []string
	for _, g := range settings.DodGates {
		if !g.Required {
			continue
		}
		check, ok := checks[g.Name]
		if !ok || check.Status != domain.DodCheckPass {
			blocking = append(blocking, g.Name)
		}
	}
	return blocking
}

// SetRuntimeState validates and stores the runtime state of a card, or clears it
// when state is nil, and returns the effective state read back from the row.
func (s *taskService) SetRuntimeState(ctx context.Context, taskID uuid.UUID, state *domain.RuntimeState) (*domain.RuntimeState, error) {
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, apierror.NotFound("Task")
	}
	if state != nil {
		if vErr := state.Normalize(time.Now().UTC()); vErr != nil {
			return nil, vErr
		}
	}
	if setErr := s.taskRepo.SetRuntimeState(ctx, taskID, state); setErr != nil {
		return nil, setErr
	}
	updated, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, apierror.NotFound("Task")
	}
	return updated.RuntimeState, nil
}

// SetDodCheck upserts a named gate entry in the task's dod_checks map.
// Returns an error if the gate name is not in the project's dod_gates config.
func (s *taskService) SetDodCheck(ctx context.Context, taskID uuid.UUID, gateName, status, reporter string) error {
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return apierror.NotFound("Task")
	}

	// Validate gate name against project config when projectRepo is wired.
	if s.projectRepo != nil {
		proj, projErr := s.projectRepo.GetByID(ctx, task.ProjectID)
		if projErr == nil && proj != nil {
			settings := proj.GetSettings()
			if len(settings.DodGates) > 0 {
				found := false
				for _, g := range settings.DodGates {
					if g.Name == gateName {
						found = true
						break
					}
				}
				if !found {
					return apierror.BadRequest(fmt.Sprintf("gate %q is not configured for this project", gateName))
				}
			}
		}
	}

	return s.taskRepo.SetDodCheck(ctx, taskID, gateName, status, reporter)
}

// ShipTask marks the task as terminally shipped when shipped=true. Once shipped,
// MoveTask to any non-done category is rejected with TaskShippedError.
// Pass shipped=false to clear the flag (unship).
func (s *taskService) ShipTask(ctx context.Context, taskID uuid.UUID, shipped bool) error {
	if err := s.taskRepo.SetShipped(ctx, taskID, shipped); err != nil {
		return err
	}
	if shipped {
		if task, err := s.taskRepo.GetByID(ctx, taskID); err == nil && task != nil {
			pkgmetrics.RecordTaskShipped(task.ProjectID.String())
		}
		// Dependents held by a "shipped" or "deployed" edge on this task are released
		// by the flag alone, with no status move to fire the usual resolution.
		if s.autoTransSvc != nil {
			if err := s.autoTransSvc.CheckDependencyResolution(ctx, taskID); err != nil {
				slog.Warn("ship task: dependency resolution after ship failed", "task_id", taskID, "error", err)
			}
		}
	}
	return nil
}

// resultFenceStateOf is a task read as the state a result fence is checked
// against outside the row lock (the early check of a fenced write).
func resultFenceStateOf(t *domain.Task) domain.ResultFenceState {
	return domain.ResultFenceState{Holder: t.CheckedOutBy, Token: t.CheckoutToken, Expires: t.CheckoutExpires,
		SessionID: t.CheckoutSessionID, Generation: t.CheckoutGeneration, InputRevision: t.InputRevision, Now: time.Now()}
}
