package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	githubapi "github.com/entire-vc/evc-mesh/internal/integration/github"
	gitlabapi "github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/metrics"
)

// vcsLinkService implements VCSLinkService.
type vcsLinkService struct {
	repo        repository.VCSLinkRepository
	taskRepo    repository.TaskRepository
	statusRepo  repository.TaskStatusRepository
	taskSvc     TaskService
	commentSvc  CommentService
	projectRepo repository.ProjectRepository
	// pipelineSource resolves a per-workspace GitLab client to read an MR's
	// head pipeline when the MR merges; nil disables that sync.
	pipelineSource func(ctx context.Context, workspaceID uuid.UUID) (MRHeadPipelineSource, bool)
	// mrStateSource resolves a per-workspace GitLab client to read an MR's live
	// state when a link is added without a status; nil disables that check.
	mrStateSource func(ctx context.Context, workspaceID uuid.UUID) (gitlabapi.MergeRequestChecker, bool)
	// depResolver is told when a deploy is recorded so dependents waiting on a
	// "deployed" edge leave backlog now; nil skips that.
	depResolver DependencyResolver
	// githubEvidence resolves a per-workspace GitHub client to read a merged
	// PR's head commit and checks; nil disables that sync.
	githubEvidence func(ctx context.Context, workspaceID uuid.UUID) (githubapi.PullRequestEvidenceSource, bool)
	// mrEvidence resolves a per-workspace GitLab client to read a merged MR's
	// head commit and head pipeline for a link no webhook reached; nil
	// disables that sync.
	mrEvidence func(ctx context.Context, workspaceID uuid.UUID) (gitlabapi.MergeRequestEvidenceSource, bool)
}

// WithVCSGitHubEvidenceSource lets the PR-merged webhook store the PR's head
// commit and check result on its links, the GitHub counterpart of
// WithVCSMRPipelineSource, so the delivery-proof gate does not depend on a
// GitLab-only pipeline hook.
func WithVCSGitHubEvidenceSource(f func(ctx context.Context, workspaceID uuid.UUID) (githubapi.PullRequestEvidenceSource, bool)) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.githubEvidence = f }
}

// vcsLinkCreateLiveCheckTimeout bounds the GitLab round trip Create makes to
// learn an MR's real state. Link creation never fails because of it.
const vcsLinkCreateLiveCheckTimeout = 3 * time.Second

// WithVCSMRStateSource lets Create ask GitLab for the state of an MR linked
// without an explicit status, so a link to an MR that merged before any webhook
// could see it is stored as merged/closed instead of open forever. It mirrors
// the checker the done gate resolves (taskService.resolveGitLabChecker).
func WithVCSMRStateSource(f func(ctx context.Context, workspaceID uuid.UUID) (gitlabapi.MergeRequestChecker, bool)) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.mrStateSource = f }
}

// MRHeadPipelineSource reads the head pipeline of a GitLab merge request.
// ok=false with a nil error means the MR has no pipeline.
type MRHeadPipelineSource interface {
	GetMergeRequestHeadPipeline(ctx context.Context, projectPath string, iid int) (gitlabapi.HeadPipeline, bool, error)
}

// WithVCSMRPipelineSource lets the merge webhook pull the MR's head pipeline,
// so pipeline_status does not depend on a Pipeline Hook that may never have
// reached a link (the link is created by the merge event itself).
func WithVCSMRPipelineSource(f func(ctx context.Context, workspaceID uuid.UUID) (MRHeadPipelineSource, bool)) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.pipelineSource = f }
}

// VCSLinkServiceOption configures optional dependencies on vcsLinkService.
// They are optional in the sense that the basic CRUD path works without
// them; HandleGitHubPullRequestEvent requires all four to be wired.
type VCSLinkServiceOption func(*vcsLinkService)

// WithVCSTaskRepo injects the task repository used to read project_id and
// the current status of a task when applying transitions.
func WithVCSTaskRepo(r repository.TaskRepository) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.taskRepo = r }
}

// WithVCSStatusRepo injects the task status repository used to resolve
// status slugs to IDs within a project.
func WithVCSStatusRepo(r repository.TaskStatusRepository) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.statusRepo = r }
}

// WithVCSTaskService injects the task service used to apply MoveTask.
func WithVCSTaskService(svc TaskService) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.taskSvc = svc }
}

// WithVCSCommentService injects the comment service used to post system
// auto-transition comments authored as Gary.
func WithVCSCommentService(svc CommentService) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.commentSvc = svc }
}

// WithVCSProjectRepo injects the project repository used to look up a
// resolved task's workspace, so webhook task-ref resolution can be scoped to
// the workspace whose secret validated the request. Optional in
// the same sense the others are documented to be: without it, workspace
// scoping fails closed (taskInWorkspace refuses rather than guesses) for any
// caller that actually passes a non-nil workspaceID; a caller that always
// passes uuid.Nil (unscoped) never touches this dependency at all.
func WithVCSProjectRepo(r repository.ProjectRepository) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.projectRepo = r }
}

// WithVCSDependencyResolver injects the resolver run after a deploy is recorded
// on a link, so a dependent held by a "deployed" dependency edge is released
// without waiting for the next sweep.
func WithVCSDependencyResolver(r DependencyResolver) VCSLinkServiceOption {
	return func(s *vcsLinkService) { s.depResolver = r }
}

// NewVCSLinkService creates a new VCSLinkService.
func NewVCSLinkService(repo repository.VCSLinkRepository, opts ...VCSLinkServiceOption) VCSLinkService {
	s := &vcsLinkService{repo: repo}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Create creates a new VCS link, or updates an existing one when the caller
// supplies an explicit status (see the explicitStatus branch below). The
// returned bool is true when a new row was inserted, false when an existing
// one was updated in place — the handler uses it to pick 201 vs 200.
func (s *vcsLinkService) Create(ctx context.Context, input domain.CreateVCSLinkInput) (*domain.VCSLink, bool, error) {
	if input.TaskID == uuid.Nil {
		return nil, false, apierror.BadRequest("task_id is required")
	}
	if input.URL == "" {
		return nil, false, apierror.BadRequest("url is required")
	}
	if input.ExternalID == "" {
		return nil, false, apierror.BadRequest("external_id is required")
	}
	if input.LinkType == "" {
		return nil, false, apierror.BadRequest("link_type is required")
	}

	provider := input.Provider
	if provider == "" {
		provider = domain.VCSProviderGitHub
	}

	// Canonicalise here as well as at the HTTP edge: the uniqueness index and
	// every downstream reader assume one spelling per concept, so an alias
	// must never reach the repository regardless of which caller supplied it.
	linkType := input.LinkType
	if canonical, ok := domain.ParseVCSLinkType(string(linkType)); ok {
		linkType = canonical
	}

	metadata := input.Metadata
	if metadata == nil {
		metadata = []byte("{}")
	}

	// PR links carry a status the done-evidence gate reads (service.MoveTask,
	// an internal ticket). A caller that omits it leaves the column "" — which is not
	// "open", it's "unknown", but the gate's inequality check
	// (Status != merged && Status != closed) treats "" exactly like "open"
	// and blocks anyway. Make that implicit behavior explicit so the stored
	// value never lies about what we actually know: an empty status IS the
	// safe default (fail closed), not a bug to route around with silence.
	//
	// explicitStatus (before defaulting) also decides Create vs Upsert below
	// — track it here, not by re-checking input.Status later.
	// An explicit add of a PR/MR the webhook stored as a relates_to mention
	// binds it: the caller states this PR/MR is the card's own work
	// The repository merges metadata, so the mark is cleared by
	// writing it empty; relation_bound records who bound it and when. Without
	// a status the binding touches only metadata, so no live check runs.
	var mention *domain.VCSLink
	if linkType == domain.VCSLinkTypePR {
		mention = s.relatesToLinkFor(ctx, input.TaskID, input.URL)
	}
	if mention != nil {
		metadata = bindMentionMetadata(ctx, metadata, time.Now())
	}

	explicitStatus := input.Status != ""
	status := input.Status
	liveVerified := false
	if !explicitStatus && linkType == domain.VCSLinkTypePR && mention == nil {
		status = domain.VCSLinkStatusOpen
		// No webhook can report an MR that merged before this link existed, so
		// ask GitLab once instead of storing "open" for ever. Best effort.
		if provider == domain.VCSProviderGitLab {
			if live, ok := s.liveGitLabLinkStatus(ctx, input.TaskID, input.URL); ok {
				status = live
				liveVerified = true
			}
		}
	}

	if explicitStatus {
		// A hand-declared status (add_vcs_link ... status=merged) is the
		// documented way to correct a stale/missing record — but the same
		// call is indistinguishable in shape from declaring something merged
		// that isn't. A gate removable by self-declaration only protects
		// until the first agent it inconveniences, so record WHO
		// declared it and WHEN, distinguishable from a status the done-
		// evidence gate measured itself (webhook delivery or a live GitHub
		// check) — those never go through this branch. Merges into whatever
		// metadata the caller already supplied rather than discarding it.
		actorID, actorType := actorctx.FromContext(ctx)
		metadata = stampManualStatusDeclaration(metadata, status, actorID, actorType, time.Now())
	}

	link := &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     input.TaskID,
		Provider:   provider,
		LinkType:   linkType,
		ExternalID: input.ExternalID,
		URL:        input.URL,
		Title:      input.Title,
		Status:     status,
		Metadata:   metadata,
		CreatedAt:  time.Now(),
	}

	if input.Fence != nil || input.Receipt != nil {
		store, ok := s.repo.(interface {
			WriteLink(context.Context, domain.VCSLinkWrite) (*domain.VCSLinkWriteResult, error)
		})
		if !ok {
			return nil, false, apierror.InternalError("guarded VCS link writes are unavailable")
		}
		write := domain.VCSLinkWrite{Link: link, Upsert: liveVerified || explicitStatus, Fence: input.Fence, Receipt: input.Receipt}
		if mention != nil && !write.Upsert {
			write.BindTo = &mention.ID
			link.Metadata = bindMentionMetadata(ctx, nil, time.Now())
		}
		result, err := store.WriteLink(ctx, write)
		if err != nil {
			return nil, false, wrapVCSLinkRepoErr(err)
		}
		return result.Link, result.Created, nil
	}

	if liveVerified {
		// GitLab itself reported a terminal state. Upsert (not Create) because
		// only Upsert stamps status_synced_at, the "confirmed at" mark the
		// done gate and staleness checks read; this status is measured, not
		// self-declared, so no status_declared_manually trail is written.
		created, err := s.repo.Upsert(ctx, link)
		if err != nil {
			return nil, false, wrapVCSLinkRepoErr(err)
		}
		// A merged MR's HEAD and pipeline arrive only by webhook, and none
		// will come for a merge that happened before this link existed.
		return s.syncCreatedGitLabLink(ctx, link), created, nil
	}

	if explicitStatus {
		// A caller who explicitly states the status knows something the
		// stored row might not — most commonly, linking a PR that was
		// already merged before the link existed (no webhook
		// will ever arrive for that after the fact) or correcting a link
		// created before status tracking existed. Upsert so this succeeds
		// whether or not the link already exists, instead of failing on
		// (task_id, provider, link_type, external_id) uniqueness — the
		// exact wall that made a3bdf4ad's rows permanently uncorrectable.
		// A caller that does NOT pass status keeps the plain-Create path
		// below unchanged: an accidental duplicate add still fails loudly
		// instead of silently resetting an existing 'merged' row to 'open'.
		//
		// Upsert mutates link's ID/CreatedAt in place to the actual persisted
		// row when this call updated an existing one (see its doc) — so link
		// is safe to return as-is either way.
		created, err := s.repo.Upsert(ctx, link)
		if err != nil {
			return nil, false, wrapVCSLinkRepoErr(err)
		}
		// A merged MR's HEAD and pipeline arrive only by webhook, and none
		// will come for a merge that happened before this link existed.
		return s.syncCreatedGitLabLink(ctx, link), created, nil
	}

	if mention != nil {
		// Without a status the plain path would refuse the existing row as a
		// duplicate; binding touches only the relation, never the stored
		// status a webhook measured.
		bound, err := s.repo.MergeMetadata(ctx, input.TaskID, mention.ID, bindMentionMetadata(ctx, nil, time.Now()))
		if err != nil {
			return nil, false, wrapVCSLinkRepoErr(err)
		}
		if bound == nil {
			return nil, false, apierror.NotFound("vcs link")
		}
		return bound, false, nil
	}

	if err := s.repo.Create(ctx, link); err != nil {
		return nil, false, wrapVCSLinkRepoErr(err)
	}
	return link, true, nil
}

// relatesToLinkFor returns the task's relates_to PR/MR link to rawURL, or nil.
// A lookup failure is nil: the caller then takes its ordinary path.
func (s *vcsLinkService) relatesToLinkFor(ctx context.Context, taskID uuid.UUID, rawURL string) *domain.VCSLink {
	if rawURL == "" {
		return nil
	}
	links, err := s.repo.ListByTask(ctx, taskID)
	if err != nil {
		return nil
	}
	for _, l := range filterLinksByURL(links, rawURL) {
		if l.LinkType == domain.VCSLinkTypePR && l.IsRelatesTo() {
			return &l
		}
	}
	return nil
}

// bindMentionMetadata merges into base the clearing of the relates_to mark
// and a relation_bound stamp (who bound the mention and when).
func bindMentionMetadata(ctx context.Context, base []byte, at time.Time) []byte {
	m := map[string]any{}
	if len(base) > 0 {
		_ = json.Unmarshal(base, &m)
	}
	m["relation"] = ""
	m[domain.VCSLinkMetaRelationBound] = actorStamp(ctx, at)
	out, err := json.Marshal(m)
	if err != nil {
		return base
	}
	return out
}

// wrapVCSLinkRepoErr wraps a repository error for logging context, EXCEPT
// when it is already an *apierror.Error — the repo returns
// apierror.Conflict directly for a caller-actionable identity collision, and
// the HTTP layer's error mapping type-asserts on *apierror.Error rather than
// unwrapping (handleError in task_handler.go), so wrapping it here would
// silently downgrade a clear 409 into a generic 500.
func wrapVCSLinkRepoErr(err error) error {
	var apiErr *apierror.Error
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return fmt.Errorf("create vcs link: %w", err)
}

// liveGitLabLinkStatus asks GitLab for the current state of the MR a new link
// names. ok=true only when GitLab answered merged or closed; every other
// outcome (no source wired, task or workspace unresolvable, URL not an MR URL,
// no token, timeout, API error, MR still open) returns ok=false and the caller
// keeps its "open" default. It never returns an error: a GitLab problem must
// not fail link creation.
func (s *vcsLinkService) liveGitLabLinkStatus(ctx context.Context, taskID uuid.UUID, mrURL string) (domain.VCSLinkStatus, bool) {
	if s.mrStateSource == nil || s.taskRepo == nil || s.projectRepo == nil {
		return "", false
	}
	projectPath, iid, ok := gitlabapi.ParseMergeRequestURL(mrURL)
	if !ok {
		return "", false
	}
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil {
		return "", false
	}
	proj, err := s.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil || proj == nil {
		return "", false
	}
	checker, ok := s.mrStateSource(ctx, proj.WorkspaceID)
	if !ok || checker == nil {
		return "", false
	}
	checkCtx, cancel := context.WithTimeout(ctx, vcsLinkCreateLiveCheckTimeout)
	defer cancel()
	state, err := checker.GetMergeRequestState(checkCtx, projectPath, iid)
	if err != nil {
		slog.Warn("vcs link: live gitlab state unavailable for new link, storing open", "project", projectPath, "iid", iid, "task_id", taskID, "error", err)
		return "", false
	}
	switch {
	case state.Merged || state.State == "merged":
		return domain.VCSLinkStatusMerged, true
	case state.State == "closed":
		return domain.VCSLinkStatusClosed, true
	}
	return "", false
}

// GetByID retrieves a VCS link by ID.
func (s *vcsLinkService) GetByID(ctx context.Context, id uuid.UUID) (*domain.VCSLink, error) {
	link, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get vcs link: %w", err)
	}
	if link == nil {
		return nil, apierror.NotFound("VCSLink")
	}
	return link, nil
}

// Delete removes a VCS link by ID.
func (s *vcsLinkService) Delete(ctx context.Context, id uuid.UUID) error {
	if err := s.repo.Delete(ctx, id); err != nil {
		return fmt.Errorf("delete vcs link: %w", err)
	}
	return nil
}

// PatchMetadata validates the agent patch against the whitelist and merges it
// key by key. Writes are idempotent per (link, key): a value equal to the
// stored one is not rewritten, and re-reporting the same deployed sha and
// environment keeps the original deployed.at.
//
// A commit link (a repository without merge requests) takes ship_sha only: it
// has no MR, CI or deploy semantics. Every write that changes ship_sha, on pr
// and commit links alike, is stamped ship_set {by_id, by_type, at} from the
// caller, so the gate can tell an independent SHIP from the author's own.
func (s *vcsLinkService) PatchMetadata(ctx context.Context, taskID, linkID uuid.UUID, patch map[string]any) (*domain.VCSLink, error) {
	if len(patch) == 0 {
		return nil, apierror.BadRequest("metadata patch is empty")
	}
	existing, err := s.repo.GetByID(ctx, linkID)
	if err != nil {
		return nil, fmt.Errorf("get vcs link: %w", err)
	}
	if existing == nil || existing.TaskID != taskID ||
		existing.LinkType != domain.VCSLinkTypePR && existing.LinkType != domain.VCSLinkTypeCommit {
		return nil, apierror.NotFound("VCSLink")
	}
	commit := existing.LinkType == domain.VCSLinkTypeCommit
	var stored map[string]json.RawMessage
	if len(existing.Metadata) > 0 {
		_ = json.Unmarshal(existing.Metadata, &stored)
	}
	out := make(map[string]any, len(patch))
	for k, v := range patch {
		if !domain.AgentWritableVCSMetadataKeys[k] {
			return nil, apierror.BadRequest("metadata key " + strconv.Quote(k) + " is not writable; allowed: ship_sha, implementation_sha, merged_sha, ci_verdict, deployed, acceptance, role")
		}
		if commit && k != domain.VCSLinkMetaShipSHA {
			return nil, apierror.BadRequest("metadata key " + strconv.Quote(k) + " is not writable on a commit link; allowed: ship_sha")
		}
		val, vErr := normalizeVCSMetadataValue(k, v, existing)
		if vErr != nil {
			return nil, vErr
		}
		raw, mErr := json.Marshal(val)
		if mErr != nil {
			return nil, apierror.BadRequest(k + " is not valid JSON")
		}
		if old, ok := stored[k]; ok && jsonEqual(old, raw) {
			continue
		}
		out[k] = val
	}
	if _, named := patch[domain.VCSLinkMetaRole]; named {
		// role=review lifts the link out of the done-evidence gate, so the
		// write is attributed the same way a hand-declared status is. A
		// marker that is already there without a stamp (bound from a review
		// card's description) is stamped by the first PATCH that names it;
		// an existing stamp stands.
		if _, stamped := stored[domain.VCSLinkMetaRoleSet]; !stamped {
			out[domain.VCSLinkMetaRoleSet] = actorStamp(ctx, time.Now())
		}
	}
	if _, changed := out[domain.VCSLinkMetaShipSHA]; changed {
		// Restamped on every new value (an unchanged one is skipped above), so
		// the stamp always names whoever wrote the ship_sha that is stored.
		out[domain.VCSLinkMetaShipSet] = actorStamp(ctx, time.Now())
	}
	if len(out) == 0 {
		return existing, nil
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal metadata patch: %w", err)
	}
	link, err := s.repo.MergeMetadata(ctx, taskID, linkID, body)
	if err != nil {
		return nil, fmt.Errorf("patch vcs link metadata: %w", err)
	}
	if link == nil {
		return nil, apierror.NotFound("VCSLink")
	}
	if _, deployed := out[domain.VCSLinkMetaDeployed]; deployed && s.depResolver != nil {
		if rerr := s.depResolver.CheckDependencyResolution(ctx, taskID); rerr != nil {
			slog.Warn("vcs link: dependency resolution after deploy failed", "task_id", taskID, "error", rerr)
		}
	}
	return link, nil
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return string(xb) == string(yb)
}

var vcsEnvironmentRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// decodeStrict unmarshals v into dst and rejects unknown fields.
func decodeStrict(key string, v, dst any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return apierror.BadRequest(key + " must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(dst); err != nil {
		return apierror.BadRequest(key + ": " + err.Error())
	}
	return nil
}

// normalizeVCSMetadataValue validates one whitelisted metadata value and
// returns its canonical form.
func normalizeVCSMetadataValue(key string, v any, existing *domain.VCSLink) (any, error) {
	switch key {
	case domain.VCSLinkMetaShipSHA, domain.VCSLinkMetaImplementationSHA, domain.VCSLinkMetaMergedSHA:
		str, ok := v.(string)
		if !ok || !domain.IsFullCommitSHA(str) {
			return nil, apierror.BadRequest(key + " must be a 40-character lowercase hex string")
		}
		return str, nil
	case domain.VCSLinkMetaCIVerdict:
		var c domain.VCSCIVerdict
		if err := decodeStrict(key, v, &c); err != nil {
			return nil, err
		}
		status, ok := domain.NormalizePipelineStatus(c.Status)
		if !ok {
			return nil, apierror.BadRequest("ci_verdict.status is not a known pipeline status")
		}
		if c.SHA != "" && !domain.IsFullCommitSHA(c.SHA) {
			return nil, apierror.BadRequest("ci_verdict.sha must be a 40-character lowercase hex string")
		}
		if c.PipelineID < 0 {
			return nil, apierror.BadRequest("ci_verdict.pipeline_id must be positive")
		}
		c.Status = status
		return c, nil
	case domain.VCSLinkMetaDeployed:
		var d domain.VCSDeployed
		if err := decodeStrict(key, v, &d); err != nil {
			return nil, err
		}
		if !domain.IsFullCommitSHA(d.SHA) {
			return nil, apierror.BadRequest("deployed.sha must be a 40-character lowercase hex string")
		}
		d.Environment = domain.NormalizeVCSEnvironment(d.Environment) // "production" is stored as "prod"
		if !vcsEnvironmentRe.MatchString(d.Environment) {
			return nil, apierror.BadRequest("deployed.environment must be 1-32 chars of a-z, 0-9, _ or -")
		}
		if prev := existing.Deployed(); prev != nil && prev.SHA == d.SHA && prev.Environment == d.Environment && prev.At != nil {
			d.At = prev.At // same deploy reported again: the first deployed_at stands
		} else if d.At == nil {
			now := time.Now().UTC()
			d.At = &now
		}
		return d, nil
	case domain.VCSLinkMetaAcceptance:
		var a domain.VCSAcceptance
		if err := decodeStrict(key, v, &a); err != nil {
			return nil, err
		}
		a.Result = strings.ToLower(strings.TrimSpace(a.Result))
		if a.Result != "passed" && a.Result != "failed" {
			return nil, apierror.BadRequest("acceptance.result must be passed or failed")
		}
		if a.SHA != "" && !domain.IsFullCommitSHA(a.SHA) {
			return nil, apierror.BadRequest("acceptance.sha must be a 40-character lowercase hex string")
		}
		return a, nil
	case domain.VCSLinkMetaRole:
		// Only a review subject can be declared; the gate keeps every other
		// open pr link blocking, so no other value has a meaning here.
		if str, ok := v.(string); !ok || str != domain.VCSLinkRoleReview {
			return nil, apierror.BadRequest(`role must be "review"`)
		}
		return domain.VCSLinkRoleReview, nil
	}
	return nil, apierror.BadRequest("metadata key " + strconv.Quote(key) + " is not writable")
}

// actorStamp records who wrote a metadata value and when (role_set, ship_set).
func actorStamp(ctx context.Context, at time.Time) map[string]any {
	actorID, actorType := actorctx.FromContext(ctx)
	stamp := map[string]any{"at": at.UTC().Format(time.RFC3339)}
	if actorType != "" {
		stamp["by_type"] = string(actorType)
	}
	if actorID != uuid.Nil {
		stamp["by_id"] = actorID.String()
	}
	return stamp
}

// PatchShipSHAByURL resolves the pr links naming mrURL (number from the last
// path segment, url compared after normalisation, so another project's same
// number never matches) inside workspaceID and merges ship_sha into each.
func (s *vcsLinkService) PatchShipSHAByURL(ctx context.Context, workspaceID uuid.UUID, mrURL, shipSHA string, mayAccessTask func(taskID uuid.UUID) bool) ([]domain.VCSLink, error) {
	if !domain.IsFullCommitSHA(shipSHA) {
		return nil, apierror.BadRequest("ship_sha must be a 40-character lowercase hex string")
	}
	u, err := url.Parse(strings.TrimSpace(mrURL))
	if err != nil || u.Host == "" {
		return nil, apierror.BadRequest("url must be an absolute MR/PR url")
	}
	iid := path.Base(strings.TrimRight(u.Path, "/"))
	if n, convErr := strconv.Atoi(iid); convErr != nil || n <= 0 {
		return nil, apierror.BadRequest("url must end with the MR/PR number")
	}
	var links []domain.VCSLink
	for _, provider := range []domain.VCSProvider{domain.VCSProviderGitLab, domain.VCSProviderGitHub} {
		found, listErr := s.repo.ListByExternalID(ctx, provider, domain.VCSLinkTypePR, iid)
		if listErr != nil {
			return nil, fmt.Errorf("list vcs links: %w", listErr)
		}
		links = append(links, filterLinksByURL(found, mrURL)...)
	}
	links = s.filterLinksInWorkspace(ctx, workspaceID, links)
	if mayAccessTask != nil {
		reachable := links[:0]
		for _, l := range links {
			if mayAccessTask(l.TaskID) {
				reachable = append(reachable, l)
			}
		}
		links = reachable
	}
	// A link the caller may not reach answers like a link that does not exist.
	if len(links) == 0 {
		return nil, apierror.NotFound("VCSLink")
	}
	out := make([]domain.VCSLink, 0, len(links))
	for _, l := range links {
		if l.ShipSHA() == shipSHA {
			// Retried publish (glab-merge after codex-review): nothing to write.
			out = append(out, l)
			continue
		}
		patched, patchErr := s.PatchMetadata(ctx, l.TaskID, l.ID, map[string]any{domain.VCSLinkMetaShipSHA: shipSHA})
		if patchErr != nil {
			return nil, patchErr
		}
		out = append(out, *patched)
	}
	return out, nil
}

// ListByTask returns all VCS links for a given task.
func (s *vcsLinkService) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error) {
	links, err := s.repo.ListByTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("list vcs links: %w", err)
	}
	return links, nil
}

// HandleGitHubPullRequestEvent applies the webhook → task transition policy.
func (s *vcsLinkService) HandleGitHubPullRequestEvent(ctx context.Context, ev GitHubWebhookEvent) (PRHandleResult, error) {
	if s.taskRepo == nil || s.statusRepo == nil || s.taskSvc == nil || s.commentSvc == nil {
		return PRHandleResult{}, errors.New("vcsLinkService: missing dependency for HandleGitHubPullRequestEvent (taskRepo/statusRepo/taskSvc/commentSvc must be wired)")
	}

	// 1. Resolve task_id from any recognised reference spelling in the title,
	//    body or head branch, then fall back to a previously-linked
	//    (provider, link_type, external_id).
	sources := []TaskRefSource{
		{Name: "title", Text: ev.PRTitle},
		{Name: "body", Text: ev.PRBody},
		{Name: "branch", Text: ev.PRBranch},
	}
	taskID, matched, outcome, candidates := s.resolveTaskRef(ctx, ev.WorkspaceID, sources...)
	viaMention := taskID != uuid.Nil
	if taskID != uuid.Nil {
		slog.Info("vcs webhook: pr resolved",
			"repo", ev.Repository,
			"pr", ev.PRNumber,
			"task_id", taskID,
			"via", matched.Kind,
			"src", matched.Source,
			"raw", truncate(matched.Raw, 60),
		)
		// A stored link naming a DIFFERENT task is the fingerprint of an
		// earlier mislink: the payload is legible now, so whatever is on file
		// was written when it was not. Upsert keys on task_id, so the old row
		// survives untouched beside the new one and nothing else would ever
		// mention it. Say so — the previous version of this bug was invisible
		// precisely because the wrong row was silent.
		if stale, err := s.repo.ListByExternalID(ctx, domain.VCSProviderGitHub, domain.VCSLinkTypePR, strconv.Itoa(ev.PRNumber)); err == nil {
			for _, l := range filterLinksByURL(stale, ev.PRHTMLURL) {
				if l.TaskID != taskID {
					slog.Warn("vcs webhook: stored pr link points at different task, leaving stale row for review",
						"repo", ev.Repository,
						"pr", ev.PRNumber,
						"stored_task_id", l.TaskID,
						"payload_task_id", taskID,
						"link_id", l.ID,
					)
				}
			}
		}
	}
	if taskID == uuid.Nil && outcome == refAmbiguous {
		// Do NOT fall back to the stored link here. The fallback below exists
		// for payloads that name nothing — a PR linked by hand once, whose
		// later deliveries should keep updating that link. An AMBIGUOUS payload
		// is the opposite situation: the fresh read disagreed with itself, and
		// reusing history would make every redelivery re-confirm whatever was
		// stored first. That is not hypothetical — PR #433 attached itself to
		// the task its body quoted as an example, and because each subsequent
		// delivery took this fallback, the refusal added one commit earlier
		// could never undo it. A link that can only be corrected by hand is a
		// link that stays wrong.
		//
		// What an ambiguous delivery MAY do is refresh the status of a link that
		// already names exactly this PR on one of the tasks the payload mentioned:
		// the PR's own state is not in doubt, only which task it belongs to. It
		// never picks a task, creates a link, or transitions a task, so the #433
		// protection is untouched; without this a merged PR left its link open
		// for ever whenever the body quoted a second task id.
		synced, err := s.syncExistingLinksOnAmbiguousRef(ctx, ev.WorkspaceID, domain.VCSProviderGitHub,
			strconv.Itoa(ev.PRNumber), ev.PRHTMLURL, candidates, githubLinkStatus(ev), []byte("{}"), ev.PRMergedAt)
		recordAmbiguousTaskRef(domain.VCSProviderGitHub, fmt.Sprintf("%s#%d", ev.Repository, ev.PRNumber), ev.PRHTMLURL, len(candidates), synced)
		if err != nil {
			return PRHandleResult{Reason: "ambiguous_task_ref"}, err
		}
		return PRHandleResult{Reason: "ambiguous_task_ref", LinksSynced: synced}, nil
	}
	if taskID == uuid.Nil {
		links, err := s.repo.ListByExternalID(ctx, domain.VCSProviderGitHub, domain.VCSLinkTypePR, strconv.Itoa(ev.PRNumber))
		if err != nil {
			return PRHandleResult{}, fmt.Errorf("list vcs links by external_id: %w", err)
		}
		// A PR number is a small, guessable integer with no workspace
		// component — without this filter, a workspace B secret could
		// silently reuse a stored link belonging to a task in workspace A
		// just by naming the right number (same class the
		// title/body/branch path is scoped against in lookupRef).
		links = s.filterLinksInWorkspace(ctx, ev.WorkspaceID, filterLinksByURL(links, ev.PRHTMLURL))
		switch {
		case len(links) == 0:
			// Say what was looked at, not just that nothing was found: for six
			// weeks this branch was taken 444 times and left no trace at all,
			// so "200 and silence" was indistinguishable from a healthy webhook.
			slog.Info("vcs webhook: pr no_task_ref",
				"repo", ev.Repository,
				"pr", ev.PRNumber,
				"candidates", len(ExtractTaskRefs(sources...)),
				"title", truncate(ev.PRTitle, 80),
				"body", truncate(ev.PRBody, 160),
				"branch", truncate(ev.PRBranch, 60),
			)
			return PRHandleResult{Reason: "no_task_ref"}, nil
		case len(links) == 1:
			taskID = links[0].TaskID
		default:
			// Multiple historical links; ListByExternalID orders by created_at
			// DESC so the first row is the newest association.
			slog.Info("vcs webhook: PR has multiple historical task links, using newest",
				"pr", ev.PRNumber,
				"links", len(links),
				"task_id", links[0].TaskID,
			)
			taskID = links[0].TaskID
		}
	}

	// 2. Compute target link status.
	linkStatus := githubLinkStatus(ev)

	// 2b. A mention from a repository the task's project does not use is a
	//     reference, never the card's own deliverable (see vcs_link_foreign_repo.go).
	//     Only a native mention goes on to the binding rule.
	foreign := viaMention && s.isForeignRepoMention(ctx, taskID, domain.VCSProviderGitHub, ev.Repository, ev.PRHTMLURL)
	var bind prBinding
	if !foreign {
		bind = s.bindStrength(ctx, taskID, matched, ev.PRHTMLURL)
	}
	linkType, linkMeta := domain.VCSLinkTypePR, bind.metadata([]byte("{}"))
	if foreign {
		linkType, linkMeta = domain.VCSLinkTypeReference, referenceOnlyMetadata(nil)
	}

	// 3. Upsert the link so subsequent webhooks update the same row.
	link := &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     taskID,
		Provider:   domain.VCSProviderGitHub,
		LinkType:   linkType,
		ExternalID: strconv.Itoa(ev.PRNumber),
		URL:        ev.PRHTMLURL,
		Title:      ev.PRTitle,
		Status:     linkStatus,
		Metadata:   linkMeta,
		CreatedAt:  time.Now(),
		MergedAt:   ev.PRMergedAt,
	}
	if _, err := s.repo.Upsert(ctx, link); err != nil {
		return PRHandleResult{TaskID: taskID}, fmt.Errorf("upsert vcs link: %w", err)
	}

	// 4. Transitions only happen on action=closed. Open / synchronize /
	//    reopened just sync the link row (already done above) and exit.
	if ev.Action != "closed" {
		return PRHandleResult{TaskID: taskID, Reason: "not_closed"}, nil
	}
	if ev.PRMerged && !foreign {
		s.syncMergedGitHubEvidence(ctx, ev, taskID)
	}

	if foreign {
		res := s.finishForeignMention(ctx, taskID, ev.PRMerged, fmt.Sprintf("PR #%d", ev.PRNumber), shortSHA(ev.MergeSHA), mrRepoName(ev.Repository, ev.PRHTMLURL), "github-webhook")
		s.closeReviewSubjects(ctx, ev.WorkspaceID, domain.VCSProviderGitHub, strconv.Itoa(ev.PRNumber), ev.PRHTMLURL, taskID,
			ev.PRMerged, fmt.Sprintf("PR #%d", ev.PRNumber), shortSHA(ev.MergeSHA), "github-webhook")
		return res, nil
	}

	var (
		res PRHandleResult
		err error
	)
	if bind.bound {
		res, err = s.applyPRTransitionPolicy(ctx, taskID, ev.PRMerged,
			fmt.Sprintf("PR #%d", ev.PRNumber), shortSHA(ev.MergeSHA), "github-webhook")
	} else {
		res = s.noteMention(ctx, taskID, ev.PRMerged, fmt.Sprintf("PR #%d", ev.PRNumber), bind.reason, "github-webhook")
	}
	s.closeReviewSubjects(ctx, ev.WorkspaceID, domain.VCSProviderGitHub, strconv.Itoa(ev.PRNumber), ev.PRHTMLURL, taskID,
		ev.PRMerged, fmt.Sprintf("PR #%d", ev.PRNumber), shortSHA(ev.MergeSHA), "github-webhook")
	return res, err
}

// HandleGitLabMergeRequestEvent applies the same webhook → task transition
// policy as HandleGitHubPullRequestEvent — task-ref resolution,
// link upsert, and the in_progress→review→done transition are identical
// once GitHub's "PR" and GitLab's "MR" are reduced to (task ref, terminal
// state); only the wire-level field names and vocabulary differ.
func (s *vcsLinkService) HandleGitLabMergeRequestEvent(ctx context.Context, ev GitLabWebhookEvent) (PRHandleResult, error) {
	if s.taskRepo == nil || s.statusRepo == nil || s.taskSvc == nil || s.commentSvc == nil {
		return PRHandleResult{}, errors.New("vcsLinkService: missing dependency for HandleGitLabMergeRequestEvent (taskRepo/statusRepo/taskSvc/commentSvc must be wired)")
	}

	// 1. Resolve task_id from any recognised reference spelling in the title,
	//    body or source branch, then fall back to a previously-linked
	//    (provider, link_type, external_id).
	sources := []TaskRefSource{
		{Name: "title", Text: ev.MRTitle},
		{Name: "body", Text: ev.MRBody},
		{Name: "branch", Text: ev.MRBranch},
	}
	taskID, matched, outcome, candidates := s.resolveTaskRef(ctx, ev.WorkspaceID, sources...)
	viaMention := taskID != uuid.Nil
	// primaryUnambiguous: the payload (or exactly one stored link) names the
	// primary card. Only then may the same MR's other existing links be refreshed.
	primaryUnambiguous := viaMention
	if taskID != uuid.Nil {
		slog.Info("vcs webhook: mr resolved",
			"project", ev.ProjectPath,
			"iid", ev.MRIID,
			"task_id", taskID,
			"via", matched.Kind,
			"src", matched.Source,
			"raw", truncate(matched.Raw, 60),
		)
		if stale, err := s.repo.ListByExternalID(ctx, domain.VCSProviderGitLab, domain.VCSLinkTypePR, strconv.Itoa(ev.MRIID)); err == nil {
			for _, l := range filterLinksByURL(stale, ev.MRURL) {
				if l.TaskID != taskID {
					slog.Warn("vcs webhook: stored mr link points at different task, leaving stale row for review",
						"project", ev.ProjectPath,
						"iid", ev.MRIID,
						"stored_task_id", l.TaskID,
						"payload_task_id", taskID,
						"link_id", l.ID,
					)
				}
			}
		}
	}
	if taskID == uuid.Nil && outcome == refAmbiguous {
		// See the identical guard in HandleGitHubPullRequestEvent: an
		// ambiguous payload must not fall back to whatever was stored for a
		// prior delivery of the same MR — that reuse is what let PR #433
		// stick to the wrong task irreversibly. It may only refresh the status
		// of links that already name this exact MR on a mentioned task.
		synced, err := s.syncExistingLinksOnAmbiguousRef(ctx, ev.WorkspaceID, domain.VCSProviderGitLab,
			strconv.Itoa(ev.MRIID), ev.MRURL, candidates, gitlabLinkStatus(ev.MRState), gitLabLinkMetadata(ev.HeadSHA, ""), nil)
		recordAmbiguousTaskRef(domain.VCSProviderGitLab, fmt.Sprintf("%s!%d", ev.ProjectPath, ev.MRIID), ev.MRURL, len(candidates), synced)
		if err != nil {
			return PRHandleResult{Reason: "ambiguous_task_ref"}, err
		}
		if synced > 0 && ev.MRState == "merged" {
			s.syncMergedPipeline(ctx, ev)
		}
		return PRHandleResult{Reason: "ambiguous_task_ref", LinksSynced: synced}, nil
	}
	if taskID == uuid.Nil {
		links, err := s.repo.ListByExternalID(ctx, domain.VCSProviderGitLab, domain.VCSLinkTypePR, strconv.Itoa(ev.MRIID))
		if err != nil {
			return PRHandleResult{}, fmt.Errorf("list vcs links by external_id: %w", err)
		}
		// See the identical comment in HandleGitHubPullRequestEvent: an MR
		// iid is just as guessable as a PR number, so the same workspace
		// filter applies here.
		links = s.filterLinksInWorkspace(ctx, ev.WorkspaceID, filterLinksByURL(links, ev.MRURL))
		switch {
		case len(links) == 0:
			slog.Info("vcs webhook: mr no_task_ref",
				"project", ev.ProjectPath,
				"iid", ev.MRIID,
				"candidates", len(ExtractTaskRefs(sources...)),
				"title", truncate(ev.MRTitle, 80),
				"body", truncate(ev.MRBody, 160),
				"branch", truncate(ev.MRBranch, 60),
			)
			return PRHandleResult{Reason: "no_task_ref"}, nil
		case len(links) == 1:
			taskID = links[0].TaskID
			primaryUnambiguous = true
		default:
			// Multiple historical links; ListByExternalID orders by created_at
			// DESC so the first row is the newest association.
			slog.Info("vcs webhook: MR has multiple historical task links, using newest",
				"iid", ev.MRIID,
				"links", len(links),
				"task_id", links[0].TaskID,
			)
			taskID = links[0].TaskID
		}
	}

	// 2. Compute target link status. GitLab's `state` already distinguishes
	//    merged from closed (unlike GitHub's open/closed-only `state`, which
	//    needs the separate `merged` boolean), so this is a direct mapping.
	linkStatus := gitlabLinkStatus(ev.MRState)

	// 2b. A mention from a repository the task's project does not use is a
	//     reference, never the card's own deliverable (see vcs_link_foreign_repo.go).
	//     Only a native mention goes on to the binding rule.
	foreign := viaMention && s.isForeignRepoMention(ctx, taskID, domain.VCSProviderGitLab, ev.ProjectPath, ev.MRURL)
	var bind prBinding
	if !foreign {
		bind = s.bindStrength(ctx, taskID, matched, ev.MRURL)
	}
	var mergeSHA string
	if primaryUnambiguous && bind.bound {
		mergeSHA = s.gitLabWebhookMergeSHA(ctx, ev, taskID)
	}
	primaryMergeSHA := mergeSHA
	if bind.reviewSubject {
		primaryMergeSHA = ""
	}
	linkType, linkMeta := domain.VCSLinkTypePR, bind.metadata(gitLabLinkMetadata(ev.HeadSHA, primaryMergeSHA))
	if foreign {
		linkType, linkMeta = domain.VCSLinkTypeReference, referenceOnlyMetadata(gitLabLinkMetadata(ev.HeadSHA, ""))
	}

	// 3. Upsert the link so subsequent webhooks update the same row.
	link := &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     taskID,
		Provider:   domain.VCSProviderGitLab,
		LinkType:   linkType,
		ExternalID: strconv.Itoa(ev.MRIID),
		URL:        ev.MRURL,
		Title:      ev.MRTitle,
		Status:     linkStatus,
		Metadata:   linkMeta,
		CreatedAt:  time.Now(),
	}
	if _, err := s.repo.Upsert(ctx, link); err != nil {
		return PRHandleResult{TaskID: taskID}, fmt.Errorf("upsert vcs link: %w", err)
	}
	// The Merge Request Hook carries no merge time; read GitLab's own
	// merged_at for the link now. Best effort: an unread time stays NULL for
	// the backfill sweeper, never the delivery time.
	if linkStatus == domain.VCSLinkStatusMerged && link.MergedAt == nil {
		if _, err := s.fillMergedAt(ctx, *link); err != nil {
			slog.Warn("vcs webhook: mr merged_at read failed", "project", ev.ProjectPath, "iid", ev.MRIID, "error", err)
		}
	}

	// 3b. Refresh the exact-MR evidence on the other cards' existing links. Runs
	//     before the terminal-state early return below, so an open MR's new head
	//     reaches them too; it never creates a link or moves a card.
	if primaryUnambiguous {
		s.syncSecondaryLinks(ctx, ev, taskID, linkStatus, mergeSHA)
	}

	// 4. Transitions only happen once the MR reaches a terminal state.
	//    GitLab has no single boolean equivalent to GitHub's
	//    action=="closed" gate — `state` already carries this distinction.
	if linkStatus != domain.VCSLinkStatusMerged && linkStatus != domain.VCSLinkStatusClosed {
		return PRHandleResult{TaskID: taskID, Reason: "not_closed"}, nil
	}

	merged := linkStatus == domain.VCSLinkStatusMerged
	if foreign {
		res := s.finishForeignMention(ctx, taskID, merged, fmt.Sprintf("MR !%d", ev.MRIID), shortSHA(ev.MergeSHA), mrRepoName(ev.ProjectPath, ev.MRURL), "gitlab-webhook")
		s.closeReviewSubjects(ctx, ev.WorkspaceID, domain.VCSProviderGitLab, strconv.Itoa(ev.MRIID), ev.MRURL, taskID,
			merged, fmt.Sprintf("MR !%d", ev.MRIID), shortSHA(ev.MergeSHA), "gitlab-webhook")
		return res, nil
	}
	if merged {
		s.syncMergedPipeline(ctx, ev)
	}
	var (
		res PRHandleResult
		err error
	)
	if bind.bound {
		res, err = s.applyPRTransitionPolicy(ctx, taskID, merged,
			fmt.Sprintf("MR !%d", ev.MRIID), shortSHA(ev.MergeSHA), "gitlab-webhook")
	} else {
		res = s.noteMention(ctx, taskID, merged, fmt.Sprintf("MR !%d", ev.MRIID), bind.reason, "gitlab-webhook")
	}
	s.closeReviewSubjects(ctx, ev.WorkspaceID, domain.VCSProviderGitLab, strconv.Itoa(ev.MRIID), ev.MRURL, taskID,
		merged, fmt.Sprintf("MR !%d", ev.MRIID), shortSHA(ev.MergeSHA), "gitlab-webhook")
	return res, err
}

// gitLabWebhookMergeSHA accepts commit evidence only from the verified,
// terminal MR event for this project and IID. A verified legacy secret is
// unscoped, so the primary task must still identify a workspace.
func (s *vcsLinkService) gitLabWebhookMergeSHA(ctx context.Context, ev GitLabWebhookEvent, primary uuid.UUID) string {
	_, actorType := actorctx.FromContext(ctx)
	if actorType != domain.ActorTypeSystem || ev.MRState != "merged" ||
		!domain.IsFullCommitSHA(ev.MergeSHA) || ev.MRIID <= 0 ||
		!mrURLNamesProject(ev.MRURL, ev.ProjectPath, strconv.Itoa(ev.MRIID)) {
		return ""
	}
	if ev.WorkspaceID == uuid.Nil && s.workspaceOfTask(ctx, primary) == uuid.Nil {
		return ""
	}
	return ev.MergeSHA
}

// syncSecondaryLinks copies the delivery's status, head and any trusted merge SHA onto links of
// OTHER cards that already name exactly this MR: same provider, external id and
// full URL, and the URL must really be ev.ProjectPath's !iid (an empty or
// disagreeing project/URL matches nothing). The workspace is the delivering
// one; a legacy delivery without it is narrowed to the primary card's own
// workspace, and when that cannot be proven nothing is written. Writes go
// through Upsert on the stored row, so other metadata (ship_sha, CI, binding)
// survives, no link is created and no card moves. Failures are logged and never
// fail the delivery: the primary has already been written.
func (s *vcsLinkService) syncSecondaryLinks(ctx context.Context, ev GitLabWebhookEvent, primary uuid.UUID, status domain.VCSLinkStatus, mergeSHA string) {
	iid := strconv.Itoa(ev.MRIID)
	if !mrURLNamesProject(ev.MRURL, ev.ProjectPath, iid) {
		slog.Warn("vcs webhook secondary sync skipped: url does not match project", "project", ev.ProjectPath, "url", ev.MRURL, "iid", iid)
		return
	}
	workspaceID := ev.WorkspaceID
	if workspaceID == uuid.Nil {
		workspaceID = s.workspaceOfTask(ctx, primary)
		if workspaceID == uuid.Nil {
			slog.Warn("vcs webhook secondary sync skipped: legacy delivery without a provable workspace", "project", ev.ProjectPath, "url", ev.MRURL, "primary", primary.String())
			return
		}
	} else if !s.taskInWorkspace(ctx, primary, workspaceID) {
		return
	}
	links, err := s.repo.ListByExternalID(ctx, domain.VCSProviderGitLab, domain.VCSLinkTypePR, iid)
	if err != nil {
		slog.Warn("vcs webhook: secondary sync list failed", "project", ev.ProjectPath, "iid", ev.MRIID, "error", err)
		return
	}
	headPatch := gitLabLinkMetadata(ev.HeadSHA, "")
	mergePatch := gitLabLinkMetadata(ev.HeadSHA, mergeSHA)
	wantHead := strings.TrimSpace(ev.HeadSHA)
	for _, l := range s.filterLinksInWorkspace(ctx, workspaceID, filterLinksByURL(links, ev.MRURL)) {
		if l.TaskID == primary || l.Provider != domain.VCSProviderGitLab || l.ExternalID != iid {
			continue
		}
		hasMergeEvidence := mergeSHA != "" && gitlabLinkIsDelivery(l)
		if l.Status == status && l.HeadSHA() == wantHead &&
			(!hasMergeEvidence || l.Delivery().MergedSHA == mergeSHA) {
			continue
		}
		l := l
		l.Status = status
		l.Metadata = headPatch
		if hasMergeEvidence {
			l.Metadata = mergePatch
		}
		if _, err := s.repo.Upsert(ctx, &l); err != nil {
			slog.Warn("vcs webhook: secondary sync upsert failed", "project", ev.ProjectPath, "iid", ev.MRIID, "task_id", l.TaskID, "error", err)
		}
	}
}

// workspaceOfTask returns the workspace owning taskID, or uuid.Nil when it
// cannot be proven (missing repo, lookup error, unknown task or project).
func (s *vcsLinkService) workspaceOfTask(ctx context.Context, taskID uuid.UUID) uuid.UUID {
	if s.taskRepo == nil || s.projectRepo == nil {
		return uuid.Nil
	}
	t, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil || t == nil {
		return uuid.Nil
	}
	p, err := s.projectRepo.GetByID(ctx, t.ProjectID)
	if err != nil || p == nil {
		return uuid.Nil
	}
	return p.WorkspaceID
}

// mrURLNamesProject reports whether rawURL is the merge request projectPath!iid.
func mrURLNamesProject(rawURL, projectPath, iid string) bool {
	projectPath = strings.Trim(projectPath, "/")
	if rawURL == "" || projectPath == "" || iid == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	return strings.TrimRight(u.Path, "/") == "/"+projectPath+"/-/merge_requests/"+iid
}

// githubLinkStatus maps a pull_request delivery to the status its link stores.
func githubLinkStatus(ev GitHubWebhookEvent) domain.VCSLinkStatus {
	linkStatus := domain.VCSLinkStatus(strings.ToLower(ev.PRState))
	if ev.PRMerged {
		linkStatus = domain.VCSLinkStatusMerged
	}
	if ev.Action == "closed" && !ev.PRMerged {
		linkStatus = domain.VCSLinkStatusClosed
	}
	if linkStatus == "" {
		linkStatus = domain.VCSLinkStatusOpen
	}
	return linkStatus
}

// gitlabLinkStatus maps a GitLab MR `state` to the status its link stores.
func gitlabLinkStatus(mrState string) domain.VCSLinkStatus {
	switch mrState {
	case "merged":
		return domain.VCSLinkStatusMerged
	case "closed":
		return domain.VCSLinkStatusClosed
	default: // "opened", "locked" (locked is transient while GitLab processes a merge)
		return domain.VCSLinkStatusOpen
	}
}

// recordAmbiguousTaskRef makes a refused delivery visible: a warn-level
// structured line and a counter. Before this, an ambiguous merge event left one
// log line without the MR url and no metric, so ten links went stale unseen.
func recordAmbiguousTaskRef(provider domain.VCSProvider, ref, prURL string, candidates, synced int) {
	outcome := "none"
	if synced > 0 {
		outcome = "status_synced"
	}
	slog.Warn("vcs webhook ambiguous_task_ref",
		"provider", string(provider),
		"ref", ref,
		"url", prURL,
		"candidates", candidates,
		"links_synced", synced,
	)
	metrics.RecordVCSWebhookAmbiguousTaskRef(string(provider), outcome)
}

// syncExistingLinksOnAmbiguousRef refreshes the status (and head metadata) of
// links that already name exactly this PR/MR on one of candidates — the tasks
// an ambiguous payload mentioned — and returns how many it wrote.
//
// It is deliberately narrower than the "payload names nothing" fallback: the
// link must match by external id AND url (an iid alone is reused across
// projects), live in the delivering workspace, and belong to a mentioned task.
// An empty url matches nothing here, because without it a same-numbered MR of
// another project could not be told apart. It writes through Upsert on the
// stored row itself, so it can neither create a link nor choose a task, and it
// never reaches applyPRTransitionPolicy or closeReviewSubjects: no task moves.
func (s *vcsLinkService) syncExistingLinksOnAmbiguousRef(ctx context.Context, workspaceID uuid.UUID, provider domain.VCSProvider, externalID, rawURL string, candidates []uuid.UUID, status domain.VCSLinkStatus, metadata []byte, mergedAt *time.Time) (int, error) {
	if rawURL == "" || len(candidates) == 0 {
		return 0, nil
	}
	links, err := s.repo.ListByExternalID(ctx, provider, domain.VCSLinkTypePR, externalID)
	if err != nil {
		return 0, fmt.Errorf("list vcs links by external_id: %w", err)
	}
	links = s.filterLinksInWorkspace(ctx, workspaceID, filterLinksByURL(links, rawURL))
	mentioned := make(map[uuid.UUID]bool, len(candidates))
	for _, id := range candidates {
		mentioned[id] = true
	}
	synced := 0
	for _, l := range links {
		if !mentioned[l.TaskID] {
			continue
		}
		l := l
		l.Status = status
		l.Metadata = metadata
		if l.MergedAt == nil {
			l.MergedAt = mergedAt
		}
		if _, err := s.repo.Upsert(ctx, &l); err != nil {
			return synced, fmt.Errorf("upsert vcs link: %w", err)
		}
		synced++
	}
	return synced, nil
}

// syncMergedGitHubEvidence stores the merged PR's head commit and check result
// on the task's link to it. Best effort, like syncMergedPipeline: a GitHub
// failure is logged and the delivery-proof gate stays closed.
func (s *vcsLinkService) syncMergedGitHubEvidence(ctx context.Context, ev GitHubWebhookEvent, taskID uuid.UUID) {
	if s.githubEvidence == nil {
		return
	}
	src, ok := s.githubEvidence(ctx, ev.WorkspaceID)
	if !ok {
		return
	}
	links, err := s.repo.ListByTask(ctx, taskID)
	if err != nil {
		slog.Warn("vcs webhook: list links for github sync failed", "repo", ev.Repository, "pr", ev.PRNumber, "error", err)
		return
	}
	_, _ = syncGitHubLinks(ctx, s.repo, src, filterLinksByURL(links, ev.PRHTMLURL), true)
}

// syncMergedPipeline stores the MR's head pipeline on its links at merge time.
// Best effort: a GitLab failure is logged and leaves pipeline_status as it was,
// so the delivery-proof gate stays closed rather than guessing.
func (s *vcsLinkService) syncMergedPipeline(ctx context.Context, ev GitLabWebhookEvent) {
	if s.pipelineSource == nil || ev.ProjectPath == "" {
		return
	}
	src, ok := s.pipelineSource(ctx, ev.WorkspaceID)
	if !ok {
		return
	}
	hp, found, err := src.GetMergeRequestHeadPipeline(ctx, ev.ProjectPath, ev.MRIID)
	if err != nil {
		slog.Warn("vcs webhook: mr head pipeline sync failed", "project", ev.ProjectPath, "iid", ev.MRIID, "error", err)
		return
	}
	if !found {
		return
	}
	if _, err := s.HandleGitLabPipelineEvent(ctx, GitLabPipelineEvent{
		PipelineID: hp.ID, Status: hp.Status, SHA: hp.SHA, MRIID: ev.MRIID,
		MRURL: ev.MRURL, ProjectPath: ev.ProjectPath, WorkspaceID: ev.WorkspaceID,
	}); err != nil {
		slog.Warn("vcs webhook: store head pipeline failed", "project", ev.ProjectPath, "iid", ev.MRIID, "error", err)
	}
}

// HandleGitLabPipelineEvent records the latest pipeline state on every link
// that names this MR (same url, same workspace). It only updates existing
// links: a pipeline for an MR no task refers to is not a reason to create one.
func (s *vcsLinkService) HandleGitLabPipelineEvent(ctx context.Context, ev GitLabPipelineEvent) (PipelineHandleResult, error) {
	if ev.MRIID == 0 || ev.MRURL == "" {
		return PipelineHandleResult{Reason: "no_merge_request"}, nil
	}
	status, ok := domain.NormalizePipelineStatus(ev.Status)
	if !ok {
		slog.Warn("vcs webhook: unknown pipeline status", "project", ev.ProjectPath, "iid", ev.MRIID, "pipeline_id", ev.PipelineID, "status", ev.Status)
		return PipelineHandleResult{Reason: "unknown_status"}, nil
	}
	links, err := s.repo.ListByExternalID(ctx, domain.VCSProviderGitLab, domain.VCSLinkTypePR, strconv.Itoa(ev.MRIID))
	if err != nil {
		return PipelineHandleResult{}, fmt.Errorf("list vcs links by external_id: %w", err)
	}
	// The iid is project-scoped, so the url is what tells two projects' !12 apart.
	want := domain.NormalizeVCSURL(ev.MRURL)
	updated := 0
	for _, l := range s.filterLinksInWorkspace(ctx, ev.WorkspaceID, links) {
		if domain.NormalizeVCSURL(l.URL) != want {
			continue
		}
		written, werr := s.repo.SetPipelineStatus(ctx, l.ID, ev.PipelineID, status, ev.SHA)
		if werr != nil {
			return PipelineHandleResult{Updated: updated}, fmt.Errorf("set pipeline status: %w", werr)
		}
		if written {
			updated++
		}
	}
	if updated == 0 {
		return PipelineHandleResult{Reason: "no_link"}, nil
	}
	return PipelineHandleResult{Updated: updated}, nil
}

// closeReviewSubjects settles the review cards bound to this PR/MR (links
// carrying role=review, see taskService.bindReviewSubject) once it reaches a
// terminal state. The task the payload names is the work; a review of it is a
// different card that no title, body or branch mentions, so without this the
// webhook never reaches it.
//
// Matching is by the normalised URL, not by external_id: an MR iid is only
// unique within its project, so !19 of one repository must not settle a
// review of !19 in another. Merged → the review card goes to done from any
// open status (its subject no longer exists to be reviewed), unless the card
// owns its own MR/PR: then it is the implementation and keeps its status;
// closed without merge → comment only. Failures are logged and never fail the delivery: the
// primary transition has already been applied and a redelivery would redo it.
func (s *vcsLinkService) closeReviewSubjects(ctx context.Context, workspaceID uuid.UUID, provider domain.VCSProvider, externalID, rawURL string, primary uuid.UUID, merged bool, refLabel, mergeRefLabel, source string) {
	if s.taskRepo == nil || s.statusRepo == nil || s.taskSvc == nil || s.commentSvc == nil || rawURL == "" {
		return
	}
	links, err := s.repo.ListByExternalID(ctx, provider, domain.VCSLinkTypePR, externalID)
	if err != nil {
		slog.Warn("vcs webhook: review-subjects list failed", "ref", refLabel, "error", err)
		return
	}
	want := domain.NormalizeVCSURL(rawURL)
	for _, l := range s.filterLinksInWorkspace(ctx, workspaceID, links) {
		if l.TaskID == primary || !l.IsReviewSubject() || domain.NormalizeVCSURL(l.URL) != want {
			continue
		}
		l := l
		if merged {
			l.Status = domain.VCSLinkStatusMerged
		} else {
			l.Status = domain.VCSLinkStatusClosed
		}
		if _, err := s.repo.Upsert(ctx, &l); err != nil {
			slog.Warn("vcs webhook: review-subject upsert failed", "task_id", l.TaskID, "error", err)
			continue
		}
		if !merged {
			body := fmt.Sprintf("🤖 Auto: %s closed without merge — the review card stays open.", refLabel)
			if cerr := s.postSystemComment(ctx, l.TaskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", l.TaskID, "error", cerr)
			}
			continue
		}
		task, err := s.taskRepo.GetByID(ctx, l.TaskID)
		if err != nil || task == nil {
			slog.Warn("vcs webhook: review-subject get task failed", "task_id", l.TaskID, "error", err)
			continue
		}
		cur, err := s.statusRepo.GetByID(ctx, task.StatusID)
		if err != nil || cur == nil || cur.Category == domain.StatusCategoryDone || cur.Category == domain.StatusCategoryCancelled {
			continue
		}
		// role=review names what the card signs off, not that the card is a
		// review card. A card that owns its own MR/PR is the implementation;
		// its own links drive its status (applyPRTransitionPolicy), the merge of
		// the reference does not. Unknown own links → fail closed.
		own, err := s.ownDeliveryLink(ctx, l.TaskID)
		if err != nil {
			slog.Warn("vcs webhook: review-subject list own links failed", "task_id", l.TaskID, "error", err)
			continue
		}
		if own != nil {
			body := fmt.Sprintf("🤖 Auto: reference %s merged (commit %#q); this card owns its own MR/PR %s — status unchanged.", refLabel, mergeRefLabel, own.URL)
			if cerr := s.postSystemComment(ctx, l.TaskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", l.TaskID, "error", cerr)
			}
			continue
		}
		// Same rule as the primary transition: a card a person has to accept
		// or close is not closed by the merge of the thing it reviews.
		if _, why := autoDoneBlockedReason(task); why != "" {
			body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q). Review card NOT moved to done: %s.", refLabel, mergeRefLabel, why)
			if cerr := s.postSystemComment(ctx, l.TaskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", l.TaskID, "error", cerr)
			}
			continue
		}
		done, err := s.resolveStatusBySlug(ctx, task.ProjectID, "done")
		if err != nil || done == nil {
			slog.Warn("vcs webhook: review-subject no done status", "task_id", l.TaskID, "error", err)
			continue
		}
		if err := s.taskSvc.MoveTask(ctx, l.TaskID, MoveTaskInput{StatusID: &done.ID}); err != nil {
			slog.Warn("vcs webhook: review-subject move task failed", "task_id", l.TaskID, "error", err)
			continue
		}
		body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q) — the reviewed change is in, review card closed.", refLabel, mergeRefLabel)
		if cerr := s.postSystemComment(ctx, l.TaskID, body, source); cerr != nil {
			slog.Warn("vcs webhook: post comment failed", "task_id", l.TaskID, "error", cerr)
		}
	}
}

// ownDeliveryLink returns the first PR/MR link that is the task's own work —
// neither a review subject nor a mere mention — or nil when it has none.
func (s *vcsLinkService) ownDeliveryLink(ctx context.Context, taskID uuid.UUID) (*domain.VCSLink, error) {
	links, err := s.repo.ListByTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	for i := range links {
		if links[i].LinkType == domain.VCSLinkTypePR && !links[i].IsReviewSubject() && !links[i].IsRelatesTo() {
			return &links[i], nil
		}
	}
	return nil, nil
}

// applyPRTransitionPolicy runs the merge/close transition policy shared by
// HandleGitHubPullRequestEvent and HandleGitLabMergeRequestEvent, once each
// has resolved a task and upserted its link: post a comment and stop for a
// close-without-merge; wait for sibling PR/MR links to also go terminal;
// otherwise move the task in_progress→review or review→done. refLabel
// (e.g. "PR #42" / "MR !17") and mergeRefLabel (a short commit label) are
// already formatted for the auto-comment text — this function does not
// know or care which provider it's being called for. source tags the
// posted comment's metadata ("github-webhook" / "gitlab-webhook") so a
// reader can tell which webhook actually triggered a given transition.
func (s *vcsLinkService) applyPRTransitionPolicy(ctx context.Context, taskID uuid.UUID, merged bool, refLabel, mergeRefLabel, source string) (PRHandleResult, error) {
	// 5a. closed without merge — post comment, no status change.
	if !merged {
		body := fmt.Sprintf("🤖 Auto: %s closed without merge — no status change.", refLabel)
		if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
			slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
		}
		return PRHandleResult{TaskID: taskID, Reason: "closed_without_merge"}, nil
	}

	// 5b. closed + merged. Check that all PR/MR links tied to this task are
	//     terminal (merged or closed). If not, this is a partial merge in a
	//     multi-PR task — comment and wait.
	taskLinks, err := s.repo.ListByTask(ctx, taskID)
	if err != nil {
		return PRHandleResult{TaskID: taskID}, fmt.Errorf("list vcs links by task: %w", err)
	}
	var pendingCount int
	for _, l := range taskLinks {
		// A mention is some other task's work; it holds nothing back here.
		if l.LinkType != domain.VCSLinkTypePR || l.IsRelatesTo() {
			continue
		}
		if l.Status != domain.VCSLinkStatusMerged && l.Status != domain.VCSLinkStatusClosed {
			pendingCount++
		}
	}
	if pendingCount > 0 {
		body := fmt.Sprintf("🤖 Auto: %s merged. Awaiting %d more PR(s) before status transition.", refLabel, pendingCount)
		if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
			slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
		}
		return PRHandleResult{TaskID: taskID, Reason: "awaiting_other_prs"}, nil
	}

	// 5c. All PRs/MRs terminal — apply the transition policy.
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return PRHandleResult{TaskID: taskID}, fmt.Errorf("get task %s: %w", taskID, err)
	}
	if task == nil {
		return PRHandleResult{TaskID: taskID, Reason: "task_not_found"}, nil
	}

	currentStatus, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil {
		return PRHandleResult{TaskID: taskID}, fmt.Errorf("get status %s: %w", task.StatusID, err)
	}
	if currentStatus == nil {
		return PRHandleResult{TaskID: taskID, Reason: "current_status_missing"}, nil
	}

	var targetSlug string
	switch currentStatus.Category {
	case domain.StatusCategoryInProgress:
		// The merge is not the end of the work when the AC asks for a run
		// after it; review would stop the executor's lane.
		if match := postMergeACMatch(task); match != "" {
			body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q). Acceptance needs a post-merge check (%q) — task stays in %#q until the assignee runs it.", refLabel, mergeRefLabel, match, currentStatus.Slug)
			if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
			}
			return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: "post_merge_ac_pending"}, nil
		}
		// A card its controller holds is not moved from under it. The executor that
		// waits for this very merge is woken by the merge and decides the status
		// itself; moving the card to review first took it out of the lane's working
		// statuses, the runner ended the attempt as "task left the agent while
		// waiting" and started a second one (09.11).
		if kind := controllerHolds(task); kind != "" {
			body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q). Task stays in %#q: its runner holds it (%s) and the assignee decides the next status.", refLabel, mergeRefLabel, currentStatus.Slug, kind)
			if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
			}
			return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: "held_by_controller"}, nil
		}
		targetSlug = "review"
	case domain.StatusCategoryReview:
		// A merge closes a card in review only when nobody else still has to
		// accept it. A raised human gate and an agent's completion signal both
		// say a person closes this card; the merge is then one fact among
		// others, not the acceptance (25.10 incident). Say so and stop.
		if reason, why := autoDoneBlockedReason(task); reason != "" {
			body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q). Task NOT moved to done: %s.", refLabel, mergeRefLabel, why)
			if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
			}
			return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: reason}, nil
		}
		// The same two guards as in_progress. The merge gate runs while the card
		// sits in review with its reviewer or author; a merge there is not the
		// acceptance when the AC asks for a run after it, and a runner that holds
		// the card is woken by the merge and closes it after that run. Closing it
		// here put a card into done three times without acceptance (#ae690a4a).
		if match := postMergeACMatch(task); match != "" {
			body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q). Task NOT moved to done: acceptance needs a post-merge check (%q), so it stays in %#q until the assignee runs it and closes the card.", refLabel, mergeRefLabel, match, currentStatus.Slug)
			if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
			}
			return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: "post_merge_ac_pending"}, nil
		}
		if kind := controllerHolds(task); kind != "" {
			body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q). Task NOT moved to done: it stays in %#q, held by controller (%s); the merge wakes its runner and the assignee decides the next status.", refLabel, mergeRefLabel, currentStatus.Slug, kind)
			if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
				slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
			}
			return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: "held_by_controller"}, nil
		}
		targetSlug = "done"
	default:
		body := fmt.Sprintf("🤖 Auto: %s merged. Task in %#q; no auto-transition.", refLabel, currentStatus.Slug)
		if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
			slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
		}
		return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: "source_status_not_eligible"}, nil
	}

	targetStatus, err := s.resolveStatusBySlug(ctx, task.ProjectID, targetSlug)
	if err != nil {
		return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug}, fmt.Errorf("resolve target status slug=%s project=%s: %w", targetSlug, task.ProjectID, err)
	}
	if targetStatus == nil {
		return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug, Reason: "target_status_missing"}, nil
	}

	if err := s.taskSvc.MoveTask(ctx, taskID, MoveTaskInput{StatusID: &targetStatus.ID}); err != nil {
		return PRHandleResult{TaskID: taskID, OldStatus: currentStatus.Slug}, fmt.Errorf("move task %s to %s: %w", taskID, targetSlug, err)
	}

	body := fmt.Sprintf("🤖 Auto: %s merged (commit %#q) → moved to %s.", refLabel, mergeRefLabel, targetSlug)
	if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
		slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
	}

	return PRHandleResult{
		TaskID:       taskID,
		OldStatus:    currentStatus.Slug,
		NewStatus:    targetStatus.Slug,
		Transitioned: true,
		Reason:       "transitioned",
	}, nil
}

// controllerHolds returns the runtime kind when a controller currently holds
// the card: a live state of kind working, waiting or queued, either published
// by the runner or derived from a live checkout. A stale state, a stopped one
// and a card nobody reported on return "".
func controllerHolds(t *domain.Task) string {
	if t == nil || t.RuntimeState == nil || t.RuntimeState.Stale {
		return ""
	}
	switch t.RuntimeState.Kind {
	case domain.RuntimeKindWorking, domain.RuntimeKindWaiting, domain.RuntimeKindQueued:
		return string(t.RuntimeState.Kind)
	}
	return ""
}

// prBinding says whether the task a payload resolved to is the PR/MR's own
// work (bound: its merge may move the task) or only mentioned by it.
type prBinding struct {
	bound bool
	// reviewSubject identifies an existing binding that carries a review, not delivery.
	reviewSubject bool
	// reason names why: linked / project_repo when bound; body_only /
	// foreign_repo / repo_unknown / probe_failed when only mentioned.
	reason string
	// wasMention: the stored link is a relates_to one that this delivery binds.
	wasMention bool
}

// metadata returns the link metadata for this binding: a mention is marked
// relates_to; a binding that upgrades an earlier mention clears the mark
// (the repository merges metadata, so leaving the key out would keep it).
func (b prBinding) metadata(base []byte) []byte {
	if b.bound && !b.wasMention {
		return base
	}
	m := map[string]any{}
	_ = json.Unmarshal(base, &m)
	if b.bound {
		m["relation"] = ""
	} else {
		m["relation"] = domain.VCSLinkRelationRelatesTo
	}
	out, err := json.Marshal(m)
	if err != nil {
		return base
	}
	return out
}

// bindStrength decides whether the PR/MR at rawURL is taskID's own work. It is
// when the task already holds a (non-mention) link to this exact PR/MR — set by
// add_vcs_link or an earlier bound delivery — or when the reference came from
// the title or branch AND the repository is one the task's project works in,
// i.e. some card of the project links a PR/MR of the same repository. Anything
// else, notably an id quoted in the description, is a mention (a
// runner MR body naming another project's review card moved it to done).
func (s *vcsLinkService) bindStrength(ctx context.Context, taskID uuid.UUID, ref TaskRef, rawURL string) prBinding {
	var wasMention bool
	if rawURL != "" {
		if links, err := s.repo.ListByTask(ctx, taskID); err == nil {
			for _, l := range filterLinksByURL(links, rawURL) {
				if l.LinkType != domain.VCSLinkTypePR {
					continue
				}
				if !l.IsRelatesTo() {
					return prBinding{bound: true, reason: "linked", reviewSubject: l.IsReviewSubject()}
				}
				wasMention = true
			}
		}
	}
	mention := func(reason string) prBinding {
		return prBinding{reason: reason, wasMention: wasMention}
	}
	if ref.Source != "title" && ref.Source != "branch" {
		return mention("body_only")
	}
	key := vcsRepoKey(rawURL)
	if key == "" || s.taskRepo == nil {
		return mention("repo_unknown")
	}
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil {
		return mention("repo_unknown")
	}
	found, err := s.repo.ProjectHasPRLinkToRepo(ctx, task.ProjectID, key)
	if err != nil {
		slog.Warn("vcs webhook: project repo probe failed", "task_id", taskID, "url", rawURL, "error", err)
		return mention("probe_failed")
	}
	if found {
		return prBinding{bound: true, reason: "project_repo", wasMention: wasMention}
	}
	return mention("foreign_repo")
}

// vcsRepoKey names the repository of a PR/MR url as lowercased host plus
// "group/project", or "" when the url has no PR/MR shape.
func vcsRepoKey(raw string) string {
	repo := RepoFromVCSURL(raw)
	if repo == "" {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host) + "/" + repo
}

// noteMention handles a terminal delivery for a task the PR/MR only mentions:
// the link is already stored as relates_to, the task never moves, and a merge
// leaves one line saying so.
func (s *vcsLinkService) noteMention(ctx context.Context, taskID uuid.UUID, merged bool, refLabel, why, source string) PRHandleResult {
	slog.Info("vcs webhook: mentioned only, no status change", "ref", refLabel, "task_id", taskID, "reason", why)
	if merged {
		body := fmt.Sprintf("🤖 Auto: %s merged — mentioned only, no status change.", refLabel)
		if cerr := s.postSystemComment(ctx, taskID, body, source); cerr != nil {
			slog.Warn("vcs webhook: post comment failed", "task_id", taskID, "error", cerr)
		}
	}
	return PRHandleResult{TaskID: taskID, Reason: "mentioned_only"}
}

// postSystemComment writes a non-internal comment authored as Gary.
// source tags which webhook triggered it ("github-webhook" /
// "gitlab-webhook") in the comment's metadata for provenance.
func (s *vcsLinkService) postSystemComment(ctx context.Context, taskID uuid.UUID, body, source string) error {
	metadata, err := json.Marshal(map[string]string{"source": source})
	if err != nil {
		// Only possible if source somehow isn't valid UTF-8; fall back to a
		// literal rather than fail the whole webhook over a metadata detail.
		metadata = []byte(`{"source":"webhook"}`)
	}
	c := &domain.Comment{
		ID:         uuid.New(),
		TaskID:     taskID,
		AuthorID:   uuid.Nil,
		AuthorType: domain.ActorTypeSystem,
		SystemCode: SysCodePtr(SysCodeVCSWebhook),
		Body:       body,
		Metadata:   metadata,
		IsInternal: false,
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}
	return s.commentSvc.Create(ctx, c)
}

// resolveStatusBySlug looks up a task status by slug within a project.
func (s *vcsLinkService) resolveStatusBySlug(ctx context.Context, projectID uuid.UUID, slug string) (*domain.TaskStatus, error) {
	statuses, err := s.statusRepo.ListByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range statuses {
		if statuses[i].Slug == slug {
			return &statuses[i], nil
		}
	}
	return nil, nil
}

// maxRefCandidates bounds how many candidate references one payload may cost
// in database lookups. A PR body naming more than a dozen ids is prose about
// tasks, not a reference to one.
const maxRefCandidates = 12

// ResolveTaskRef scans the sources for every recognised task-reference spelling
// and returns the task they name — but only when they agree on ONE task.
//
// Existence is checked, not assumed: vcs_links.task_id carries an FK to
// tasks(id), so an unverified id turns into a constraint violation at insert
// time rather than a clean "no reference here". A candidate that resolves to
// nothing is dropped quietly; a PR body may quote a deleted task or one from
// another workspace beside the real reference.
//
// When candidates resolve to SEVERAL different tasks the payload is ambiguous
// and nothing is returned, unless exactly one of them was found in the title.
// This is the same refusal as an ambiguous short prefix, one level up: picking
// the first by position is a guess, and a wrong link silently misattributes a
// pull request. Verified the hard way — the first PR this code saw in
// production was one whose body documented the reference syntax, and it
// attached itself to the unrelated task used as the example.
//
// Returns uuid.Nil when nothing resolves or the payload is ambiguous.
func (s *vcsLinkService) ResolveTaskRef(ctx context.Context, workspaceID uuid.UUID, sources ...TaskRefSource) (uuid.UUID, TaskRef) {
	id, ref, _, _ := s.resolveTaskRef(ctx, workspaceID, sources...)
	return id, ref
}

// refOutcome says WHY ResolveTaskRef came back empty. Callers that fall back to
// stored state need the distinction: "nothing here named a task" invites a
// fallback, whereas "something did and we refused to choose between them" is an
// active disagreement, and treating the two alike lets a wrong link outlive the
// refusal that was supposed to prevent it.
type refOutcome int

const (
	// refNone — no candidate in the payload named an existing task.
	refNone refOutcome = iota
	// refResolved — exactly one task was named (or the title broke the tie).
	refResolved
	// refAmbiguous — several distinct tasks were named and none was decisive.
	refAmbiguous
)

// The fourth result lists the distinct existing tasks the payload named; it is
// only consulted for refAmbiguous, where it bounds which tasks' links an
// ambiguous delivery may refresh (see syncExistingLinksOnAmbiguousRef).
func (s *vcsLinkService) resolveTaskRef(ctx context.Context, workspaceID uuid.UUID, sources ...TaskRefSource) (uuid.UUID, TaskRef, refOutcome, []uuid.UUID) { //nolint:gocritic // unnamedResult: the 4 results are documented above; naming them would shadow the locals below
	type hit struct {
		id  uuid.UUID
		ref TaskRef
	}
	var (
		hits    []hit
		seen    = map[uuid.UUID]bool{}
		checked int
	)

	for _, ref := range ExtractTaskRefs(sources...) {
		if checked >= maxRefCandidates {
			slog.Warn("vcs webhook: stopped candidate scan, payload names too many ids", "max_candidates", maxRefCandidates)
			break
		}
		checked++

		id, ok := s.lookupRef(ctx, workspaceID, ref)
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		hits = append(hits, hit{id: id, ref: ref})
	}

	switch len(hits) {
	case 0:
		return uuid.Nil, TaskRef{}, refNone, nil
	case 1:
		return hits[0].id, hits[0].ref, refResolved, []uuid.UUID{hits[0].id}
	}

	candidates := make([]uuid.UUID, 0, len(hits))
	for _, h := range hits {
		candidates = append(candidates, h.id)
	}

	// Ambiguous. A title is short and deliberate, so a single reference there
	// outranks a crowded body; anything else is a guess we decline to make.
	var fromTitle []hit
	for _, h := range hits {
		if h.ref.Source == "title" {
			fromTitle = append(fromTitle, h)
		}
	}
	if len(fromTitle) == 1 {
		return fromTitle[0].id, fromTitle[0].ref, refResolved, candidates
	}

	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.id.String()+"("+string(h.ref.Kind)+"/"+h.ref.Source+")")
	}
	slog.Warn("vcs webhook: ambiguous payload names multiple distinct tasks, linking none", "tasks", len(hits), "candidates", strings.Join(ids, " "))
	return uuid.Nil, TaskRef{}, refAmbiguous, candidates
}

// lookupRef turns one candidate into a task id, reporting whether it named a
// task that exists AND belongs to workspaceID (uuid.Nil skips the workspace
// check entirely — see WebhookSecret's doc comment for when that's the
// deliberate unscoped case vs. §839b9897's bug). A task that exists but
// belongs to a different workspace is reported exactly like a task that
// doesn't exist at all — the caller (resolveTaskRef) must not be able to
// tell "wrong workspace" apart from "no such task", the same way it already
// cannot tell apart a deleted task from a typo'd id: either distinction
// would let a probing request fingerprint another workspace's task ids.
func (s *vcsLinkService) lookupRef(ctx context.Context, workspaceID uuid.UUID, ref TaskRef) (uuid.UUID, bool) {
	switch {
	case ref.Full != uuid.Nil:
		if s.taskRepo == nil {
			// CRUD-only construction: no way to verify, and the spelling was
			// explicit enough to be taken at face value.
			return ref.Full, true
		}
		t, err := s.taskRepo.GetByID(ctx, ref.Full)
		if err != nil {
			slog.Warn("vcs webhook: lookup task failed", "task_id", ref.Full, "kind", ref.Kind, "error", err)
			return uuid.Nil, false
		}
		if t == nil {
			return uuid.Nil, false
		}
		if !s.projectInWorkspace(ctx, t.ProjectID, workspaceID) {
			return uuid.Nil, false
		}
		return t.ID, true

	case ref.Short != "":
		if s.taskRepo == nil {
			return uuid.Nil, false
		}
		// GetByShortID refuses an ambiguous prefix (apierror.BadRequest) rather
		// than picking one — two tenants behind one 8-hex prefix must not
		// silently resolve to whichever row sorted first.
		t, err := s.taskRepo.GetByShortID(ctx, ref.Short)
		if err != nil {
			slog.Warn("vcs webhook: short id unresolved", "short_id", ref.Short, "kind", ref.Kind, "error", err)
			return uuid.Nil, false
		}
		if t == nil {
			return uuid.Nil, false
		}
		if !s.projectInWorkspace(ctx, t.ProjectID, workspaceID) {
			return uuid.Nil, false
		}
		return t.ID, true
	}
	return uuid.Nil, false
}

// projectInWorkspace reports whether projectID belongs to workspaceID.
// workspaceID==uuid.Nil is the deliberate unscoped case (the request was
// validated by the instance-wide env fallback secret, which isn't owned by
// any one workspace — see WebhookSecret's doc comment) and always returns
// true without touching projectRepo at all.
//
// For any other workspaceID this fails CLOSED: no projectRepo wired, a
// lookup error, or a missing project all return false, never true.
// "Couldn't verify ownership" must never be silently treated as "verified"
// — that is exactly how an internal ticket stayed open, and the same fail-open vs.
// fail-closed distinction CLAUDE-workflow.md §1q Правило 3 draws for the
// merge train applies here.
func (s *vcsLinkService) projectInWorkspace(ctx context.Context, projectID, workspaceID uuid.UUID) bool {
	if workspaceID == uuid.Nil {
		return true
	}
	if s.projectRepo == nil {
		slog.Warn("vcs webhook: workspace scope check refused, no projectRepo wired", "project_id", projectID, "workspace_id", workspaceID)
		return false
	}
	proj, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		slog.Warn("vcs webhook: workspace scope check failed, refusing", "project_id", projectID, "error", err)
		return false
	}
	if proj == nil {
		return false
	}
	return proj.WorkspaceID == workspaceID
}

// taskInWorkspace is projectInWorkspace's task-id-first counterpart, used by
// the "no ref in this payload, fall back to a stored link" path in
// HandleGitHubPullRequestEvent/HandleGitLabMergeRequestEvent — that path
// finds a task via link_type+external_id (a PR/MR number: a small,
// guessable integer with no workspace component at all), so it needs the
// same scoping lookupRef applies to a title/body/branch-named task, just
// starting from a task id instead of an already-fetched *domain.Task.
func (s *vcsLinkService) taskInWorkspace(ctx context.Context, taskID, workspaceID uuid.UUID) bool {
	if workspaceID == uuid.Nil {
		return true
	}
	if s.taskRepo == nil {
		return false
	}
	t, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil || t == nil {
		return false
	}
	return s.projectInWorkspace(ctx, t.ProjectID, workspaceID)
}

// filterLinksByURL keeps the links naming the same PR/MR as rawURL. The
// stored external_id is only the number, which is unique per project, so the
// url is what tells two projects' !88 apart. An empty rawURL filters nothing.
func filterLinksByURL(links []domain.VCSLink, rawURL string) []domain.VCSLink {
	if rawURL == "" {
		return links
	}
	want := domain.NormalizeVCSURL(rawURL)
	out := make([]domain.VCSLink, 0, len(links))
	for _, l := range links {
		if domain.NormalizeVCSURL(l.URL) == want {
			out = append(out, l)
		}
	}
	return out
}

// filterLinksInWorkspace drops every link whose task does not belong to
// workspaceID (a no-op returning links unchanged when workspaceID is
// uuid.Nil — the unscoped env-fallback case). Used by the "no ref named in
// this payload, fall back to whatever's already linked to this PR/MR
// number" branch of HandleGitHubPullRequestEvent/HandleGitLabMergeRequestEvent.
func (s *vcsLinkService) filterLinksInWorkspace(ctx context.Context, workspaceID uuid.UUID, links []domain.VCSLink) []domain.VCSLink {
	if workspaceID == uuid.Nil {
		return links
	}
	out := make([]domain.VCSLink, 0, len(links))
	for _, l := range links {
		if s.taskInWorkspace(ctx, l.TaskID, workspaceID) {
			out = append(out, l)
		}
	}
	return out
}

// stampManualStatusDeclaration records who declared a VCS link's status by
// hand (an explicit status passed to add_vcs_link) and when, as a
// "status_declared_manually" object nested in the link's metadata. This is
// the trail that lets a reader tell a self-declared status apart from one
// the done-evidence gate actually measured (a GitHub webhook delivery, or a
// live API check — see taskService.healVCSLinkStatus, which never calls
// this function). Merges into whatever metadata the caller already
// supplied; falls back to the untouched input on a marshal failure rather
// than losing caller-supplied metadata.
func stampManualStatusDeclaration(raw json.RawMessage, status domain.VCSLinkStatus, actorID uuid.UUID, actorType domain.ActorType, at time.Time) json.RawMessage {
	m := map[string]interface{}{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			m = map[string]interface{}{}
		}
	}
	declaration := map[string]interface{}{
		"status": string(status),
		"at":     at.UTC().Format(time.RFC3339),
	}
	if actorType != "" {
		declaration["by_type"] = string(actorType)
	}
	if actorID != uuid.Nil {
		declaration["by_id"] = actorID.String()
	}
	m["status_declared_manually"] = declaration

	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// gitLabLinkMetadata always updates head_sha, including to "" when the
// current head is unknown. Omitting an unproven merged_sha preserves any
// earlier merge receipt when Upsert merges the patch.
func gitLabLinkMetadata(headSHA, mergeSHA string) []byte {
	meta := map[string]string{domain.VCSLinkMetaHeadSHA: strings.TrimSpace(headSHA)}
	if mergeSHA != "" {
		meta[domain.VCSLinkMetaMergedSHA] = mergeSHA
	}
	b, _ := json.Marshal(meta) // a string map cannot fail to marshal
	return b
}

// autoDoneBlockedReason says whether a merge must leave a card in review where
// it is, and why. The reason is the stable PRHandleResult.Reason; the text goes
// into the card's automation comment.
func autoDoneBlockedReason(task *domain.Task) (reason, why string) {
	switch {
	case task.HumanGate:
		return "human_gate_active", "it has an active human gate, so a person has to accept it"
	case task.CompletionSignal:
		return "completion_signal_pending", "the executor already signalled completion and the card waits for a person to accept and close it"
	}
	return "", ""
}
