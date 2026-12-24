package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	githubapi "github.com/entire-vc/evc-mesh/internal/integration/github"
	gitlabapi "github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// ---------------------------------------------------------------------------
// Local test doubles. We define them inline rather than reusing the wider
// mock_services_test.go pile so the vcs_link orchestrator's contract is
// readable in one file.
// ---------------------------------------------------------------------------

// fakeVCSLinkRepo is an in-memory VCSLinkRepository.
type fakeVCSLinkRepo struct {
	mu    sync.Mutex
	links map[uuid.UUID]*domain.VCSLink
	// upsertKey: (task_id|provider|link_type|external_id|url) → link.ID
	upsertKey map[string]uuid.UUID
	// projectOf maps a task to its project for ProjectHasPRLinkToRepo.
	projectOf func(uuid.UUID) uuid.UUID
	// createErr/upsertErr, when set, are returned by Create/Upsert instead of
	// succeeding — used to exercise vcsLinkService.Create's and
	// HandleGitHubPullRequestEvent's error branches (a DB failure on either
	// path, e.g. an internal ticket's Upsert).
	createErr error
	upsertErr error
	// upsertErrFor fails Upsert only for links of this task.
	upsertErrFor uuid.UUID
	// listByTaskErrFor fails ListByTask only for this task.
	listByTaskErrFor uuid.UUID
}

func newFakeVCSLinkRepo() *fakeVCSLinkRepo {
	return &fakeVCSLinkRepo{
		links:     map[uuid.UUID]*domain.VCSLink{},
		upsertKey: map[string]uuid.UUID{},
	}
}

// The url is part of the key, as md5(url) is part of idx_vcs_links_unique: the
// same number in two projects is two links.
func conflictKey(taskID uuid.UUID, p domain.VCSProvider, lt domain.VCSLinkType, eid, url string) string {
	return taskID.String() + "|" + string(p) + "|" + string(lt) + "|" + eid + "|" + domain.NormalizeVCSURL(url)
}

func (r *fakeVCSLinkRepo) Create(_ context.Context, l *domain.VCSLink) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	// Mirrors VCSLinkRepo.Create (an internal ticket defect 3): refuse — rather than
	// silently insert a second row — when an existing link on this task
	// already names the same real-world url, regardless of its provider.
	targetURL := domain.NormalizeVCSURL(l.URL)
	for _, existing := range r.links {
		if existing.TaskID == l.TaskID && existing.LinkType == l.LinkType && domain.NormalizeVCSURL(existing.URL) == targetURL {
			return apierror.Conflict(fmt.Sprintf(
				"a %s link for this url already exists on this task (id=%s) — re-link with an explicit status to correct it instead of adding a new one",
				l.LinkType, existing.ID,
			))
		}
	}
	r.links[l.ID] = l
	r.upsertKey[conflictKey(l.TaskID, l.Provider, l.LinkType, l.ExternalID, l.URL)] = l.ID
	return nil
}

func (r *fakeVCSLinkRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.VCSLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.links[id], nil
}

func (r *fakeVCSLinkRepo) Delete(_ context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.links, id)
	return nil
}

func (r *fakeVCSLinkRepo) ListByTask(_ context.Context, taskID uuid.UUID) ([]domain.VCSLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listByTaskErrFor != uuid.Nil && taskID == r.listByTaskErrFor {
		return nil, fmt.Errorf("list links of task %s failed", taskID)
	}
	var out []domain.VCSLink
	for _, l := range r.links {
		if l.TaskID == taskID {
			out = append(out, *l)
		}
	}
	return out, nil
}

func (r *fakeVCSLinkRepo) Upsert(_ context.Context, l *domain.VCSLink) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.upsertErr != nil {
		return false, r.upsertErr
	}
	if r.upsertErrFor != uuid.Nil && l.TaskID == r.upsertErrFor {
		return false, errors.New("upsert failed for task")
	}
	key := conflictKey(l.TaskID, l.Provider, l.LinkType, l.ExternalID, l.URL)
	if existingID, ok := r.upsertKey[key]; ok {
		existing := r.links[existingID]
		existing.Status = l.Status
		existing.Title = l.Title
		existing.Metadata = mergeFakeMetadata(existing.Metadata, l.Metadata)
		existing.URL = l.URL
		switch {
		case l.Status != domain.VCSLinkStatusMerged:
			existing.MergedAt = nil
		case existing.MergedAt == nil:
			existing.MergedAt = l.MergedAt
		}
		l.MergedAt = existing.MergedAt
		// Mirrors real Postgres: id/created_at are never touched by the
		// update branch — reflect the row's actual values back into l, same
		// contract as VCSLinkRepo.Upsert.
		l.ID = existing.ID
		l.CreatedAt = existing.CreatedAt
		return false, nil
	}
	r.links[l.ID] = l
	r.upsertKey[key] = l.ID
	return true, nil
}

func (r *fakeVCSLinkRepo) SetPipelineStatus(_ context.Context, id uuid.UUID, pipelineID int64, status, sha string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.links[id]
	if !ok || (l.PipelineID != nil && *l.PipelineID > pipelineID) {
		return false, nil
	}
	l.PipelineID, l.PipelineStatus = &pipelineID, &status
	var meta map[string]interface{}
	_ = json.Unmarshal(l.Metadata, &meta)
	if meta == nil {
		meta = map[string]interface{}{}
	}
	meta[domain.VCSLinkMetaPipelineSHA] = strings.TrimSpace(sha)
	l.Metadata, _ = json.Marshal(meta)
	return true, nil
}

func (r *fakeVCSLinkRepo) ConfirmGitLabMR(_ context.Context, taskID, id uuid.UUID, status domain.VCSLinkStatus, headSHA string, mergedAt *time.Time) (*domain.VCSLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.links[id]
	if !ok || l.TaskID != taskID || l.Provider != domain.VCSProviderGitLab || l.LinkType != domain.VCSLinkTypePR {
		return nil, nil
	}
	patch, _ := json.Marshal(map[string]string{domain.VCSLinkMetaHeadSHA: headSHA})
	l.Metadata = mergeFakeMetadata(l.Metadata, patch)
	l.Status = status
	now := time.Now().UTC()
	l.StatusSyncedAt = &now
	if status != domain.VCSLinkStatusMerged {
		l.MergedAt = nil
	} else if l.MergedAt == nil {
		l.MergedAt = mergedAt
	}
	return l, nil
}

func (r *fakeVCSLinkRepo) SetMergedAt(_ context.Context, id uuid.UUID, at time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.links[id]
	if !ok || at.IsZero() || l.MergedAt != nil || l.Status != domain.VCSLinkStatusMerged {
		return false, nil
	}
	u := at.UTC()
	l.MergedAt = &u
	return true, nil
}

func (r *fakeVCSLinkRepo) ListMergedPRLinksWithoutMergedAt(_ context.Context, afterID uuid.UUID, limit int) ([]domain.VCSLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.VCSLink
	for _, l := range r.links {
		if l.LinkType == domain.VCSLinkTypePR && l.Status == domain.VCSLinkStatusMerged && l.MergedAt == nil &&
			bytes.Compare(l.ID[:], afterID[:]) > 0 {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].ID[:], out[j].ID[:]) < 0 })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *fakeVCSLinkRepo) ListOpenTasksWithMergedPR(context.Context, int, int) ([]repository.MergedPROpenTask, error) {
	return nil, nil
}

// ProjectHasPRLinkToRepo mirrors the SQL: projectOf stands in for the tasks
// join; without it no task belongs to any project.
func (r *fakeVCSLinkRepo) ProjectHasPRLinkToRepo(_ context.Context, projectID uuid.UUID, repo string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.links {
		if r.projectOf == nil || r.projectOf(l.TaskID) != projectID || l.LinkType != domain.VCSLinkTypePR || l.IsRelatesTo() || l.IsReviewSubject() {
			continue
		}
		if vcsRepoKey(l.URL) == strings.ToLower(repo) {
			return true, nil
		}
	}
	return false, nil
}

func (r *fakeVCSLinkRepo) ListByExternalID(_ context.Context, p domain.VCSProvider, lt domain.VCSLinkType, eid string) ([]domain.VCSLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.VCSLink
	for _, l := range r.links {
		if l.Provider == p && l.LinkType == lt && l.ExternalID == eid {
			out = append(out, *l)
		}
	}
	return out, nil
}

// fakeTaskRepo holds tasks by ID; only GetByID is exercised by the orchestrator.
type fakeTaskRepo struct {
	tasks map[uuid.UUID]*domain.Task
}

func (r *fakeTaskRepo) Create(context.Context, *domain.Task, *domain.ActivityLog) error {
	return nil
}
func (r *fakeTaskRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Task, error) {
	return r.tasks[id], nil
}

// GetByShortID mirrors the postgres behaviour the resolver depends on: prefix
// match, apierror.NotFound on no match, apierror.BadRequest when the prefix is
// ambiguous. A fake that just returned nil would make the ambiguity test pass
// for the wrong reason.
func (r *fakeTaskRepo) GetByShortID(_ context.Context, prefix string) (*domain.Task, error) {
	var hits []*domain.Task
	for id, tk := range r.tasks {
		if strings.HasPrefix(id.String(), strings.ToLower(prefix)) {
			hits = append(hits, tk)
		}
	}
	switch len(hits) {
	case 0:
		return nil, apierror.NotFound("Task")
	case 1:
		return hits[0], nil
	default:
		return nil, apierror.BadRequest("ambiguous short ID: multiple tasks match")
	}
}
func (r *fakeTaskRepo) Search(context.Context, uuid.UUID, repository.TaskFilter, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (r *fakeTaskRepo) Update(_ context.Context, t *domain.Task) error {
	r.tasks[t.ID] = t
	return nil
}
func (r *fakeTaskRepo) Delete(context.Context, uuid.UUID) error { return nil }
func (r *fakeTaskRepo) List(context.Context, uuid.UUID, repository.TaskFilter, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (r *fakeTaskRepo) ListByAssignee(context.Context, uuid.UUID, uuid.UUID, domain.AssigneeType, repository.AssigneeTaskFilter) ([]domain.Task, int, error) {
	return nil, 0, nil
}
func (r *fakeTaskRepo) ListSubtasks(context.Context, uuid.UUID) ([]domain.Task, error) {
	return nil, nil
}
func (r *fakeTaskRepo) CountByStatus(context.Context, uuid.UUID) (map[uuid.UUID]int, error) {
	return nil, nil
}
func (r *fakeTaskRepo) CountByStatusCategory(context.Context, uuid.UUID) (map[domain.StatusCategory]int, error) {
	return nil, nil
}
func (r *fakeTaskRepo) ListByStatusCategory(context.Context, uuid.UUID, domain.StatusCategory, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (r *fakeTaskRepo) ListAllBacklogTasks(context.Context) ([]domain.Task, error) {
	return nil, nil
}
func (r *fakeTaskRepo) AtomicCheckout(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time) error {
	return nil
}
func (r *fakeTaskRepo) ReleaseCheckout(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (r *fakeTaskRepo) ExtendCheckout(context.Context, uuid.UUID, uuid.UUID, time.Time) error {
	return nil
}
func (r *fakeTaskRepo) ExtendCheckoutsOnHeartbeat(context.Context, uuid.UUID) (int64, error) {
	return 0, nil
}
func (r *fakeTaskRepo) MoveToProject(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (r *fakeTaskRepo) ForceReleaseCheckout(context.Context, uuid.UUID) error  { return nil }
func (r *fakeTaskRepo) ReleaseExpiredCheckouts(context.Context) (int64, error) { return 0, nil }
func (r *fakeTaskRepo) FindStaleUnleasedInProgress(context.Context, time.Duration) ([]domain.Task, error) {
	return nil, nil
}
func (r *fakeTaskRepo) FindExpiredInProgressCheckouts(context.Context) ([]domain.Task, error) {
	return nil, nil
}
func (r *fakeTaskRepo) FindDueBacklogTasks(context.Context) ([]domain.Task, error) {
	return nil, nil
}
func (r *fakeTaskRepo) ListByUserActive(context.Context, uuid.UUID, uuid.UUID, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (r *fakeTaskRepo) ListOpenByRecurringScheduleID(context.Context, uuid.UUID, uuid.UUID) ([]domain.Task, error) {
	return nil, nil
}

func (r *fakeTaskRepo) TouchUpdatedAt(context.Context, uuid.UUID) error { return nil }

func (r *fakeTaskRepo) ArmHumanGate(context.Context, domain.ArmHumanGateInput) error { return nil }
func (r *fakeTaskRepo) SetHumanGate(context.Context, uuid.UUID, bool) error          { return nil }
func (r *fakeTaskRepo) SetHumanGateClass(context.Context, uuid.UUID, domain.HumanGateClass) error {
	return nil
}
func (r *fakeTaskRepo) FindSoftTimedOutGates(context.Context, time.Time) ([]domain.HumanGateSoftTimeoutCandidate, error) {
	return nil, nil
}
func (r *fakeTaskRepo) FindExpiredDefaultGates(context.Context, time.Time) ([]domain.HumanGateDefaultTimeoutCandidate, error) {
	return nil, nil
}
func (r *fakeTaskRepo) SetShipped(context.Context, uuid.UUID, bool) error { return nil }
func (r *fakeTaskRepo) SetRuntimeState(context.Context, uuid.UUID, *domain.RuntimeState) error {
	return nil
}
func (r *fakeTaskRepo) SetDodCheck(context.Context, uuid.UUID, string, string, string) error {
	return nil
}

// fakeStatusRepo holds task_status rows per project.
type fakeStatusRepo struct {
	byID        map[uuid.UUID]*domain.TaskStatus
	byProject   map[uuid.UUID][]domain.TaskStatus
	defaultByPr map[uuid.UUID]uuid.UUID
}

func newFakeStatusRepo() *fakeStatusRepo {
	return &fakeStatusRepo{
		byID:        map[uuid.UUID]*domain.TaskStatus{},
		byProject:   map[uuid.UUID][]domain.TaskStatus{},
		defaultByPr: map[uuid.UUID]uuid.UUID{},
	}
}

func (r *fakeStatusRepo) addStatus(projectID uuid.UUID, slug string, cat domain.StatusCategory) *domain.TaskStatus {
	s := &domain.TaskStatus{
		ID:        uuid.New(),
		ProjectID: projectID,
		Slug:      slug,
		Name:      slug,
		Category:  cat,
	}
	r.byID[s.ID] = s
	r.byProject[projectID] = append(r.byProject[projectID], *s)
	return s
}

func (r *fakeStatusRepo) Create(context.Context, *domain.TaskStatus) error { return nil }
func (r *fakeStatusRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
	return r.byID[id], nil
}
func (r *fakeStatusRepo) Update(context.Context, *domain.TaskStatus, ...bool) error { return nil }
func (r *fakeStatusRepo) Delete(context.Context, uuid.UUID) error                   { return nil }
func (r *fakeStatusRepo) ListByProject(_ context.Context, pid uuid.UUID) ([]domain.TaskStatus, error) {
	return r.byProject[pid], nil
}
func (r *fakeStatusRepo) GetDefaultForProject(_ context.Context, pid uuid.UUID) (*domain.TaskStatus, error) {
	if id, ok := r.defaultByPr[pid]; ok {
		return r.byID[id], nil
	}
	return nil, nil
}
func (r *fakeStatusRepo) Reorder(context.Context, uuid.UUID, []uuid.UUID) error { return nil }

// fakeTaskService is a minimal TaskService that only implements MoveTask
// against the fake task + status repos. The orchestrator only calls MoveTask
// — every other method is a no-op so the fake can implement the interface.
type fakeTaskService struct {
	taskRepo   *fakeTaskRepo
	statusRepo *fakeStatusRepo
	moveCalls  []moveCall
	// moveErrOnce, when set, is returned by the next MoveTask (which then
	// changes nothing, like the real guarded transition) and cleared.
	moveErrOnce error
}

func (t *fakeTaskService) Create(context.Context, *domain.Task) error { return nil }
func (t *fakeTaskService) GetByID(_ context.Context, id uuid.UUID) (*domain.Task, error) {
	return t.taskRepo.tasks[id], nil
}
func (t *fakeTaskService) GetByShortID(context.Context, string) (*domain.Task, error) {
	return nil, nil
}
func (t *fakeTaskService) Search(context.Context, uuid.UUID, repository.TaskFilter, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (t *fakeTaskService) Update(context.Context, *domain.Task) error { return nil }
func (t *fakeTaskService) Delete(context.Context, uuid.UUID) error    { return nil }
func (t *fakeTaskService) List(context.Context, uuid.UUID, repository.TaskFilter, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (t *fakeTaskService) MoveTask(_ context.Context, taskID uuid.UUID, input MoveTaskInput) error {
	if input.StatusID == nil {
		return nil
	}
	if err := t.moveErrOnce; err != nil {
		t.moveErrOnce = nil
		return err
	}
	t.moveCalls = append(t.moveCalls, moveCall{taskID: taskID, input: input})
	tk := t.taskRepo.tasks[taskID]
	if tk != nil {
		tk.StatusID = *input.StatusID
	}
	return nil
}
func (t *fakeTaskService) AssignTask(context.Context, uuid.UUID, AssignTaskInput) error { return nil }
func (t *fakeTaskService) CreateSubtask(context.Context, uuid.UUID, CreateSubtaskInput) (*domain.Task, error) {
	return nil, nil
}
func (t *fakeTaskService) ListSubtasks(context.Context, uuid.UUID) ([]domain.Task, error) {
	return nil, nil
}
func (t *fakeTaskService) GetMyTasks(context.Context, uuid.UUID, uuid.UUID, domain.AssigneeType, repository.AssigneeTaskFilter) ([]domain.Task, int, error) {
	return nil, 0, nil
}
func (t *fakeTaskService) GetDefaultStatus(context.Context, uuid.UUID) (*domain.TaskStatus, error) {
	return nil, nil
}
func (t *fakeTaskService) BulkUpdate(context.Context, uuid.UUID, BulkUpdateTasksInput) BulkUpdateTasksResult {
	return BulkUpdateTasksResult{}
}
func (t *fakeTaskService) CheckoutTask(context.Context, uuid.UUID, int, map[string]interface{}, ...domain.CheckoutScope) (*CheckoutResult, error) {
	return nil, nil
}
func (t *fakeTaskService) ForceReleaseCheckout(context.Context, uuid.UUID, ...domain.CheckoutExpectation) error {
	return nil
}
func (t *fakeTaskService) SelfReleaseCheckout(context.Context, uuid.UUID, ...domain.CheckoutExpectation) error {
	return nil
}
func (t *fakeTaskService) ReleaseCheckout(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (t *fakeTaskService) ExtendCheckout(context.Context, uuid.UUID, uuid.UUID, int, ...domain.CheckoutExpectation) (*CheckoutResult, error) {
	return nil, nil
}
func (t *fakeTaskService) MoveToProjectBatch(context.Context, domain.MoveBatchInput) (*domain.MoveBatchResult, error) {
	return nil, nil
}

func (t *fakeTaskService) MoveToProject(context.Context, uuid.UUID, uuid.UUID) (*domain.Task, error) {
	return nil, nil
}
func (t *fakeTaskService) GetStatusByID(context.Context, uuid.UUID) (*domain.TaskStatus, error) {
	return nil, nil
}
func (t *fakeTaskService) GetUserActiveTasks(context.Context, uuid.UUID, uuid.UUID, pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (t *fakeTaskService) SupersedeRecurringInstances(context.Context, uuid.UUID, uuid.UUID) (worked, missed int, err error) {
	return 0, 0, nil
}

func (t *fakeTaskService) FindOpenRecurringInstance(context.Context, uuid.UUID) (*domain.Task, error) {
	return nil, nil
}

func (t *fakeTaskService) RepeatOpenInstance(context.Context, uuid.UUID) error { return nil }

func (t *fakeTaskService) ArmHumanGate(context.Context, domain.ArmHumanGateInput) error { return nil }
func (t *fakeTaskService) ClearHumanGate(context.Context, uuid.UUID) error              { return nil }
func (t *fakeTaskService) SetHumanGate(context.Context, uuid.UUID, bool) error          { return nil }
func (t *fakeTaskService) SetHumanGateClass(context.Context, uuid.UUID, domain.HumanGateClass) error {
	return nil
}
func (t *fakeTaskService) TriageEntryGate(context.Context, *domain.Task) (ok, strict bool) {
	return true, false
}
func (t *fakeTaskService) TriageEntryStrict(context.Context, uuid.UUID) bool { return false }
func (t *fakeTaskService) TriageParkDueHours(context.Context, uuid.UUID) int {
	return domain.DefaultTriageParkDueHours
}
func (t *fakeTaskService) ShipTask(context.Context, uuid.UUID, bool) error { return nil }
func (t *fakeTaskService) SetRuntimeState(context.Context, uuid.UUID, *domain.RuntimeState) (*domain.RuntimeState, error) {
	return nil, nil
}
func (t *fakeTaskService) SetDodCheck(context.Context, uuid.UUID, string, string, string) error {
	return nil
}
func (t *fakeTaskService) ValidateAssigneeForProject(_ context.Context, _ uuid.UUID, _ *uuid.UUID, assigneeType domain.AssigneeType) (domain.AssigneeType, error) {
	return assigneeType, nil
}

// fakeCommentService captures Create calls so tests can assert on the comment
// body and authorship.
type fakeCommentService struct {
	created   []*domain.Comment
	createErr error
}

func (c *fakeCommentService) Create(_ context.Context, comment *domain.Comment) error {
	if c.createErr != nil {
		return c.createErr
	}
	c.created = append(c.created, comment)
	return nil
}
func (c *fakeCommentService) Update(context.Context, *domain.Comment) error { return nil }
func (c *fakeCommentService) Delete(context.Context, uuid.UUID) error       { return nil }
func (c *fakeCommentService) ListByTask(context.Context, uuid.UUID, repository.CommentFilter, pagination.Params) (*pagination.Page[domain.Comment], error) {
	return nil, nil
}
func (c *fakeCommentService) ListByAuthor(context.Context, uuid.UUID, repository.CommentViewFilter) (*domain.CommentViewPage, error) {
	return nil, nil
}
func (c *fakeCommentService) ListRecentByWorkspace(context.Context, uuid.UUID, repository.CommentViewFilter) (*domain.CommentViewPage, error) {
	return nil, nil
}
func (c *fakeCommentService) GetHumanGateOwner(context.Context, uuid.UUID) (*domain.HumanGateInfo, error) {
	return nil, nil
}
func (c *fakeCommentService) RecordHumanGateDecision(context.Context, domain.RecordHumanGateDecisionInput) (*domain.HumanGateDecision, error) {
	return nil, nil
}
func (c *fakeCommentService) RevokeHumanGateDecision(context.Context, domain.RevokeHumanGateDecisionInput) error {
	return nil
}
func (c *fakeCommentService) CheckAgentGateArm(context.Context, uuid.UUID, string, string, string) error {
	return nil
}

func (c *fakeCommentService) ListHumanGateDecisions(context.Context, uuid.UUID) ([]domain.HumanGateDecision, error) {
	return nil, nil
}
func (c *fakeCommentService) ReconcileClosedFollowUpPending(context.Context) (delivered, retried, escalated int, err error) {
	return 0, 0, 0, nil
}

func (c *fakeCommentService) ReconcileMarkerGateClasses(context.Context) (int, error) { return 0, nil }

// ---------------------------------------------------------------------------
// Test fixtures.
// ---------------------------------------------------------------------------

type harness struct {
	// siblingID is the done card seedProjectRepos gave the project.
	siblingID  uuid.UUID
	repo       *fakeVCSLinkRepo
	taskRepo   *fakeTaskRepo
	statusRepo *fakeStatusRepo
	taskSvc    *fakeTaskService
	commentSvc *fakeCommentService
	svc        VCSLinkService
	projectID  uuid.UUID
	statusIDs  map[domain.StatusCategory]uuid.UUID
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	projectID := uuid.New()
	statusRepo := newFakeStatusRepo()
	todo := statusRepo.addStatus(projectID, "todo", domain.StatusCategoryTodo)
	inProgress := statusRepo.addStatus(projectID, "in_progress", domain.StatusCategoryInProgress)
	review := statusRepo.addStatus(projectID, "review", domain.StatusCategoryReview)
	done := statusRepo.addStatus(projectID, "done", domain.StatusCategoryDone)

	taskRepo := &fakeTaskRepo{tasks: map[uuid.UUID]*domain.Task{}}
	taskSvc := &fakeTaskService{taskRepo: taskRepo, statusRepo: statusRepo}
	commentSvc := &fakeCommentService{}
	repo := newFakeVCSLinkRepo()

	svc := NewVCSLinkService(repo,
		WithVCSTaskRepo(taskRepo),
		WithVCSStatusRepo(statusRepo),
		WithVCSTaskService(taskSvc),
		WithVCSCommentService(commentSvc),
	)

	siblingID := seedProjectRepos(repo, taskRepo, projectID, harnessProjectRepos...)

	return &harness{
		siblingID:  siblingID,
		repo:       repo,
		taskRepo:   taskRepo,
		statusRepo: statusRepo,
		taskSvc:    taskSvc,
		commentSvc: commentSvc,
		svc:        svc,
		projectID:  projectID,
		statusIDs: map[domain.StatusCategory]uuid.UUID{
			domain.StatusCategoryTodo:       todo.ID,
			domain.StatusCategoryInProgress: inProgress.ID,
			domain.StatusCategoryReview:     review.ID,
			domain.StatusCategoryDone:       done.ID,
		},
	}
}

// harnessProjectRepos are the repositories the harness project already works
// in: a title/branch reference from one of them binds the MR to the task
// A test of a foreign repository uses a url outside this list.
var harnessProjectRepos = []string{
	"https://github.com/example/repo/pull/1",
	"https://github.com/o/r/pull/1",
	"https://github.com/entire-vc/evc-mesh/pull/1",
	"https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/1",
	"https://git.example.com/g/p/-/merge_requests/1",
	"https://git.example.invalid/throwaway/repo/-/merge_requests/1",
}

// seedProjectRepos gives projectID a done sibling card linking a merged PR/MR
// of each repository, and teaches repo which project a task belongs to.
func seedProjectRepos(repo *fakeVCSLinkRepo, taskRepo *fakeTaskRepo, projectID uuid.UUID, urls ...string) uuid.UUID {
	repo.projectOf = func(id uuid.UUID) uuid.UUID {
		if tk := taskRepo.tasks[id]; tk != nil {
			return tk.ProjectID
		}
		return uuid.Nil
	}
	sibling := &domain.Task{ID: uuid.New(), ProjectID: projectID}
	taskRepo.tasks[sibling.ID] = sibling
	for _, u := range urls {
		repo.links[uuid.New()] = &domain.VCSLink{
			ID: uuid.New(), TaskID: sibling.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
			ExternalID: "1", URL: u, Status: domain.VCSLinkStatusMerged, Metadata: []byte("{}"),
		}
	}
	return sibling.ID
}

func (h *harness) makeTask(t *testing.T, cat domain.StatusCategory) *domain.Task {
	t.Helper()
	id := uuid.New()
	statusID, ok := h.statusIDs[cat]
	require.True(t, ok, "unknown status category %s", cat)
	tk := &domain.Task{ID: id, ProjectID: h.projectID, StatusID: statusID}
	h.taskRepo.tasks[id] = tk
	return tk
}

func mergedClosedEvent(prNum int, taskID uuid.UUID, title string) GitHubWebhookEvent {
	return GitHubWebhookEvent{
		Action:    "closed",
		PRNumber:  prNum,
		PRTitle:   title,
		PRBody:    "",
		PRHTMLURL: "https://github.com/example/repo/pull/" + uintToString(prNum),
		PRState:   "closed",
		PRMerged:  true,
		MergeSHA:  "deadbeefcafebabe",
	}
}

func uintToString(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	pos := len(buf)
	if n < 0 {
		n = -n
	}
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[pos:])
}

// ---------------------------------------------------------------------------
// Test 1 (spec): PR merged, task=in_progress → moves to review.
// ---------------------------------------------------------------------------
func TestHandlePR_MergedFromInProgress_TransitionsToReview(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := mergedClosedEvent(101, task.ID, "MESH-"+task.ID.String())

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.True(t, res.Transitioned)
	assert.Equal(t, "in_progress", res.OldStatus)
	assert.Equal(t, "review", res.NewStatus)

	// Task actually moved.
	assert.Equal(t, h.statusIDs[domain.StatusCategoryReview], h.taskRepo.tasks[task.ID].StatusID)

	// MoveTask was called once.
	require.Len(t, h.taskSvc.moveCalls, 1)
	assert.Equal(t, task.ID, h.taskSvc.moveCalls[0].taskID)

	// Comment posted.
	require.Len(t, h.commentSvc.created, 1)
	c := h.commentSvc.created[0]
	assert.Equal(t, task.ID, c.TaskID)
	assert.Equal(t, domain.ActorTypeSystem, c.AuthorType)
	assert.Equal(t, uuid.Nil, c.AuthorID)
	require.NotNil(t, c.SystemCode)
	assert.Equal(t, SysCodeVCSWebhook, *c.SystemCode)
	assert.Contains(t, c.Body, "PR #101 merged")
	assert.Contains(t, c.Body, "moved to review")

	// Link upserted with status=merged.
	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusMerged, links[0].Status)
}

// ---------------------------------------------------------------------------
// Test 2 (spec): PR merged, task=review → moves to done.
// ---------------------------------------------------------------------------
func TestHandlePR_MergedFromReview_TransitionsToDone(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	ev := mergedClosedEvent(202, task.ID, "MESH-"+task.ID.String())

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.True(t, res.Transitioned)
	assert.Equal(t, "review", res.OldStatus)
	assert.Equal(t, "done", res.NewStatus)
	assert.Equal(t, h.statusIDs[domain.StatusCategoryDone], h.taskRepo.tasks[task.ID].StatusID)
	require.Len(t, h.commentSvc.created, 1)
	assert.Contains(t, h.commentSvc.created[0].Body, "moved to done")
}

// ---------------------------------------------------------------------------
// Test 3 (spec): PR merged, task=todo → no transition.
// ---------------------------------------------------------------------------
func TestHandlePR_MergedFromTodo_NoTransition(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryTodo)

	ev := mergedClosedEvent(303, task.ID, "MESH-"+task.ID.String())

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "source_status_not_eligible", res.Reason)
	assert.Equal(t, "todo", res.OldStatus)

	// Task did NOT move.
	assert.Equal(t, h.statusIDs[domain.StatusCategoryTodo], h.taskRepo.tasks[task.ID].StatusID)
	assert.Empty(t, h.taskSvc.moveCalls, "MoveTask must not be called")

	require.Len(t, h.commentSvc.created, 1)
	assert.Contains(t, h.commentSvc.created[0].Body, "no auto-transition")
}

// ---------------------------------------------------------------------------
// Test 4 (spec): PR closed without merge → comment posted, no status change.
// ---------------------------------------------------------------------------
func TestHandlePR_ClosedWithoutMerge_NoStatusChange(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := GitHubWebhookEvent{
		Action:    "closed",
		PRNumber:  404,
		PRTitle:   "MESH-" + task.ID.String(),
		PRState:   "closed",
		PRMerged:  false,
		PRHTMLURL: "https://github.com/example/repo/pull/404",
	}

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "closed_without_merge", res.Reason)
	assert.Empty(t, h.taskSvc.moveCalls)

	require.Len(t, h.commentSvc.created, 1)
	assert.Contains(t, h.commentSvc.created[0].Body, "closed without merge")

	// Link should be present with status=closed (handler upserts before exit).
	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusClosed, links[0].Status)
}

// ---------------------------------------------------------------------------
// Test 5a (spec): Multi-PR — only 1 merged → no transition.
// ---------------------------------------------------------------------------
func TestHandlePR_MultiPR_PartialMerge_NoTransition(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	// Pre-populate a second OPEN PR linked to the same task so the merge of
	// PR #500 triggers "awaiting other PRs" rather than a transition.
	pendingLinkID := uuid.New()
	_, err := h.repo.Upsert(context.Background(), &domain.VCSLink{
		ID:         pendingLinkID,
		TaskID:     task.ID,
		Provider:   domain.VCSProviderGitHub,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "501",
		Status:     domain.VCSLinkStatusOpen,
		CreatedAt:  time.Now().Add(-time.Hour),
	})
	require.NoError(t, err)

	ev := mergedClosedEvent(500, task.ID, "MESH-"+task.ID.String())
	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "awaiting_other_prs", res.Reason)
	assert.Empty(t, h.taskSvc.moveCalls)

	require.Len(t, h.commentSvc.created, 1)
	assert.Contains(t, h.commentSvc.created[0].Body, "Awaiting 1 more PR")
}

// ---------------------------------------------------------------------------
// Test 5b (spec): Multi-PR — all merged → transition fires on the last one.
// ---------------------------------------------------------------------------
func TestHandlePR_MultiPR_AllMerged_TransitionsOnLast(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	// Pre-populate an already-merged PR #600 so the merge of #601 closes the set.
	_, err := h.repo.Upsert(context.Background(), &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     task.ID,
		Provider:   domain.VCSProviderGitHub,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "600",
		Status:     domain.VCSLinkStatusMerged,
		CreatedAt:  time.Now().Add(-time.Hour),
	})
	require.NoError(t, err)

	ev := mergedClosedEvent(601, task.ID, "MESH-"+task.ID.String())
	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.True(t, res.Transitioned)
	assert.Equal(t, "review", res.NewStatus)
	assert.Equal(t, h.statusIDs[domain.StatusCategoryReview], h.taskRepo.tasks[task.ID].StatusID)
}

// ---------------------------------------------------------------------------
// Test 8 (spec): MESH-<uuid> in body but not title → resolves, but only as a
// mention: the body is free text that quotes other cards.
// ---------------------------------------------------------------------------
func TestHandlePR_MeshRefInBody_ResolvesAsMention(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := GitHubWebhookEvent{
		Action:    "closed",
		PRNumber:  701,
		PRTitle:   "feat: random title",
		PRBody:    "Closes MESH-" + task.ID.String() + ".\n\nDetails ...",
		PRState:   "closed",
		PRMerged:  true,
		PRHTMLURL: "https://github.com/example/repo/pull/701",
		MergeSHA:  "abc1234",
	}

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.Equal(t, task.ID, res.TaskID)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "mentioned_only", res.Reason)
	links := h.linksFor(task.ID)
	require.Len(t, links, 1)
	assert.True(t, links[0].IsRelatesTo())
}

// ---------------------------------------------------------------------------
// Test 9 (spec): no MESH ref but external_id matches an existing link → resolves.
// ---------------------------------------------------------------------------
func TestHandlePR_NoMeshRef_FallsBackToExternalID(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	// Pre-populate an open link for PR #800 — simulates a prior delivery (e.g.
	// "opened" event that ran when the PR title still had the MESH ref).
	_, err := h.repo.Upsert(context.Background(), &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     task.ID,
		Provider:   domain.VCSProviderGitHub,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "800",
		URL:        "https://github.com/example/repo/pull/800",
		Status:     domain.VCSLinkStatusOpen,
		CreatedAt:  time.Now().Add(-time.Hour),
	})
	require.NoError(t, err)

	// New close-event without MESH ref in title or body.
	ev := GitHubWebhookEvent{
		Action:    "closed",
		PRNumber:  800,
		PRTitle:   "fix: typo",
		PRBody:    "",
		PRState:   "closed",
		PRMerged:  true,
		PRHTMLURL: "https://github.com/example/repo/pull/800",
		MergeSHA:  "f00b1234",
	}

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.Equal(t, task.ID, res.TaskID, "external_id fallback should resolve to the originally-linked task")
	assert.True(t, res.Transitioned)
}

// ---------------------------------------------------------------------------
// Sanity: action=opened just upserts the link, no transition.
// ---------------------------------------------------------------------------
func TestHandlePR_ActionOpened_NoTransition(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := GitHubWebhookEvent{
		Action:    "opened",
		PRNumber:  900,
		PRTitle:   "MESH-" + task.ID.String(),
		PRState:   "open",
		PRMerged:  false,
		PRHTMLURL: "https://github.com/example/repo/pull/900",
	}

	res, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "not_closed", res.Reason)
	assert.Empty(t, h.taskSvc.moveCalls)

	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusOpen, links[0].Status)
}

// ---------------------------------------------------------------------------
// HandleGitLabMergeRequestEvent — GitLab counterpart of the
// HandleGitHubPullRequestEvent tests above. Both delegate their terminal-
// state handling to the same applyPRTransitionPolicy, so these tests exist
// to prove GitLab payloads actually REACH that shared policy correctly
// (task-ref resolution, link upsert, state→terminal mapping) — not to
// re-verify transition mechanics the GitHub tests above already cover.
// ---------------------------------------------------------------------------

func mergedMREvent(iid int, taskID uuid.UUID, title string) GitLabWebhookEvent {
	return GitLabWebhookEvent{
		Action:      "merge",
		MRIID:       iid,
		MRTitle:     title,
		MRBody:      "",
		MRURL:       "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/" + uintToString(iid),
		MRState:     "merged",
		MergeSHA:    "deadbeefcafebabe",
		ProjectPath: "entire-vc/evc-mesh",
	}
}

func TestHandleMR_MergedFromInProgress_TransitionsToReview(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := mergedMREvent(101, task.ID, "MESH-"+task.ID.String())

	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.True(t, res.Transitioned)
	assert.Equal(t, "in_progress", res.OldStatus)
	assert.Equal(t, "review", res.NewStatus)
	assert.Equal(t, h.statusIDs[domain.StatusCategoryReview], h.taskRepo.tasks[task.ID].StatusID)

	require.Len(t, h.commentSvc.created, 1)
	c := h.commentSvc.created[0]
	assert.Contains(t, c.Body, "MR !101 merged")
	assert.Contains(t, c.Body, "moved to review")
	assert.JSONEq(t, `{"source":"gitlab-webhook"}`, string(c.Metadata))

	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusMerged, links[0].Status)
	assert.Equal(t, domain.VCSProviderGitLab, links[0].Provider)
	assert.Equal(t, "101", links[0].ExternalID)
}

func TestHandleMR_MergedFromReview_TransitionsToDone(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	ev := mergedMREvent(202, task.ID, "MESH-"+task.ID.String())

	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.True(t, res.Transitioned)
	assert.Equal(t, "done", res.NewStatus)
	assert.Equal(t, h.statusIDs[domain.StatusCategoryDone], h.taskRepo.tasks[task.ID].StatusID)
}

func TestHandleMR_ClosedWithoutMerge_NoStatusChange(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := GitLabWebhookEvent{
		Action:      "close",
		MRIID:       303,
		MRTitle:     "MESH-" + task.ID.String(),
		MRState:     "closed",
		MRURL:       "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/303",
		ProjectPath: "entire-vc/evc-mesh",
	}

	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "closed_without_merge", res.Reason)
	assert.Empty(t, h.taskSvc.moveCalls)

	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusClosed, links[0].Status)

	require.Len(t, h.commentSvc.created, 1)
	assert.Contains(t, h.commentSvc.created[0].Body, "MR !303 closed without merge")
}

// GitLab's "opened" and transient "locked" states must NOT be treated as
// terminal — only "merged"/"closed" trigger the transition policy at all
// (mirrors TestHandlePR_ActionOpened_NoTransition's "not_closed" gate).
func TestHandleMR_StillOpen_NoTransition(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := GitLabWebhookEvent{
		Action:      "open",
		MRIID:       900,
		MRTitle:     "MESH-" + task.ID.String(),
		MRState:     "opened",
		MRURL:       "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/900",
		ProjectPath: "entire-vc/evc-mesh",
	}

	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "not_closed", res.Reason)
	assert.Empty(t, h.taskSvc.moveCalls)

	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusOpen, links[0].Status)
}

func TestHandleMR_MeshRefInBody_ResolvesAsMention(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	ev := GitLabWebhookEvent{
		Action:      "merge",
		MRIID:       404,
		MRTitle:     "fix: unrelated title",
		MRBody:      "Refs MESH-" + task.ID.String(),
		MRState:     "merged",
		MergeSHA:    "cafebabe",
		MRURL:       "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/404",
		ProjectPath: "entire-vc/evc-mesh",
	}

	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.Equal(t, task.ID, res.TaskID)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "mentioned_only", res.Reason)
	assert.Equal(t, h.statusIDs[domain.StatusCategoryInProgress], h.taskRepo.tasks[task.ID].StatusID)
}

// A multi-MR task must wait for every linked PR/MR (of either provider) to
// go terminal before transitioning — proves HandleGitLabMergeRequestEvent
// feeds into the SAME shared pendingCount check the GitHub tests exercise
// (TestHandlePR_MultiPR_PartialMerge_NoTransition), not a parallel copy of
// it that could silently diverge.
func TestHandleMR_MultiMR_PartialMerge_NoTransition(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	// A still-open sibling MR already linked to the task.
	sibling := &domain.VCSLink{
		ID:         uuid.New(),
		TaskID:     task.ID,
		Provider:   domain.VCSProviderGitLab,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "500",
		URL:        "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/500",
		Status:     domain.VCSLinkStatusOpen,
	}
	require.NoError(t, h.repo.Create(context.Background(), sibling))

	ev := mergedMREvent(501, task.ID, "MESH-"+task.ID.String())
	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, res.Transitioned)
	assert.Equal(t, "awaiting_other_prs", res.Reason)
	assert.Empty(t, h.taskSvc.moveCalls)
}

// ---------------------------------------------------------------------------
// Create: link_type canonicalisation.
// ---------------------------------------------------------------------------

// The HTTP edge normalises link_type, but the service is the last shared
// choke point before the repository — and the uniqueness index treats "pr"
// and "pull_request" as different links to the same PR. Canonicalising here
// too means no caller can split the vocabulary, whichever entry point it
// uses.
func TestVCSLinkService_Create_CanonicalisesLinkType(t *testing.T) {
	for _, given := range []string{"pr", "pull_request", "PR", "Pull_Request"} {
		t.Run(given, func(t *testing.T) {
			h := newHarness(t)
			task := h.makeTask(t, domain.StatusCategoryInProgress)

			link, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
				TaskID:     task.ID,
				LinkType:   domain.VCSLinkType(given),
				ExternalID: "42",
				URL:        "https://github.com/entire-vc/evc-mesh/pull/42",
			})
			require.NoError(t, err)
			assert.Equal(t, domain.VCSLinkTypePR, link.LinkType)

			stored, err := h.repo.GetByID(context.Background(), link.ID)
			require.NoError(t, err)
			assert.Equal(t, domain.VCSLinkTypePR, stored.LinkType)
		})
	}
}

// An unrecognised value is left untouched rather than coerced — the service
// is not the validation layer, and silently rewriting an unknown type would
// hide a caller's mistake instead of surfacing it.
func TestVCSLinkService_Create_LeavesUnknownLinkTypeAlone(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	link, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkType("tag"),
		ExternalID: "v1.2.3",
		URL:        "https://github.com/entire-vc/evc-mesh/releases/tag/v1.2.3",
	})
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkType("tag"), link.LinkType)
}

// ---------------------------------------------------------------------------
// Create: status defaulting and explicit-status re-link.
//
// Root cause under test: add_vcs_link previously had no way to record a PR's
// status at link time, so a link created for an already-merged PR sat with
// status="" forever — no webhook fires for a merge that happened before the
// link existed — and the done-evidence gate (service.MoveTask)
// blocks any non-merged/non-closed PR link unconditionally.
// ---------------------------------------------------------------------------

// A caller that omits status on a PR link gets an explicit "open", not an
// ambiguous "". The done-evidence gate's inequality check already treated ""
// the same as "open" (blocks either way), so this is a data-quality fix, not
// a behavior change: the stored value now says what we actually know.
func TestVCSLinkService_Create_DefaultsEmptyStatusToOpenForPRLink(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	link, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "42",
		URL:        "https://github.com/entire-vc/evc-mesh/pull/42",
	})
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkStatusOpen, link.Status)

	stored, err := h.repo.GetByID(context.Background(), link.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkStatusOpen, stored.Status)
}

// Non-PR link types (commit, branch) have no meaningful "open/merged/closed"
// state — VCSLinkStatus is documented as "PRs only" — so an omitted status
// must stay empty rather than being defaulted to "open", which would be a
// meaningless claim about a commit.
func TestVCSLinkService_Create_DoesNotDefaultStatusForNonPRLinkTypes(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	link, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypeCommit,
		ExternalID: "deadbeef",
		URL:        "https://github.com/entire-vc/evc-mesh/commit/deadbeef",
	})
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkStatus(""), link.Status)
}

// The core fix: a caller who knows the PR is already merged (the exact
// scenario a webhook can never cover, since it was merged before the link
// existed) can say so at link time and have it stick.
func TestVCSLinkService_Create_ExplicitMergedStatusIsStored(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	link, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "40",
		URL:        "https://github.com/entire-vc/evc-mesh-mcp/pull/40",
		Status:     domain.VCSLinkStatusMerged,
	})
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkStatusMerged, link.Status)

	stored, err := h.repo.GetByID(context.Background(), link.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkStatusMerged, stored.Status)
}

// An explicit status leaves a visible trail distinguishing "someone declared
// this" from "this was measured" (webhook delivery, or a live GitHub check —
// an internal ticket): a gate that a caller can silence by self-declaration only
// protects until the first agent it inconveniences, unless the declaration
// itself is attributable.
func TestVCSLinkService_Create_ExplicitStatusStampsManualDeclarationTrail(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	agentID := uuid.New()
	ctx := actorctx.WithActor(context.Background(), agentID, domain.ActorTypeAgent)

	link, _, err := h.svc.Create(ctx, domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "40",
		URL:        "https://github.com/entire-vc/evc-mesh-mcp/pull/40",
		Status:     domain.VCSLinkStatusMerged,
	})
	require.NoError(t, err)

	var meta map[string]interface{}
	require.NoError(t, json.Unmarshal(link.Metadata, &meta))
	declRaw, ok := meta["status_declared_manually"]
	require.True(t, ok, "metadata must record that this status was declared, not measured")
	decl, ok := declRaw.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "merged", decl["status"])
	assert.Equal(t, "agent", decl["by_type"])
	assert.Equal(t, agentID.String(), decl["by_id"])
	assert.NotEmpty(t, decl["at"])

	// The trail must round-trip through a read, not just be present on the
	// synchronous response.
	stored, err := h.repo.GetByID(context.Background(), link.ID)
	require.NoError(t, err)
	var storedMeta map[string]interface{}
	require.NoError(t, json.Unmarshal(stored.Metadata, &storedMeta))
	assert.Contains(t, storedMeta, "status_declared_manually")
}

// An implicit status (the default "open" a PR link gets when the caller
// doesn't say otherwise) is not a declaration of anything — it must not be
// stamped, since there's nothing here anyone claimed to know.
func TestVCSLinkService_Create_ImplicitStatusDoesNotStampManualDeclarationTrail(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)

	link, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "41",
		URL:        "https://github.com/entire-vc/evc-mesh/pull/41",
	})
	require.NoError(t, err)

	var meta map[string]interface{}
	require.NoError(t, json.Unmarshal(link.Metadata, &meta))
	assert.NotContains(t, meta, "status_declared_manually")
}

// Re-linking with an explicit status must succeed even when a link to the
// same (task, provider, link_type, external_id) already exists — that
// uniqueness collision is exactly what made a3bdf4ad's rows permanently
// uncorrectable before this fix: the only way to record the real status was
// to add_vcs_link again, and a plain insert 409s/500s on the unique index.
func TestVCSLinkService_Create_ExplicitStatusUpsertsOnExistingLink(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	// First call: no status known yet (mirrors the historical add_vcs_link
	// behavior before this fix) — lands as "open".
	first, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "40",
		URL:        "https://github.com/entire-vc/evc-mesh-mcp/pull/40",
	})
	require.NoError(t, err)
	require.Equal(t, domain.VCSLinkStatusOpen, first.Status)
	require.True(t, created, "the first call for a new (task,provider,link_type,external_id) must insert")

	// Second call: the caller now knows it's merged and re-links with an
	// explicit status. Must not error, and must not create a second row.
	second, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "40",
		URL:        "https://github.com/entire-vc/evc-mesh-mcp/pull/40",
		Status:     domain.VCSLinkStatusMerged,
	})
	require.NoError(t, err, "re-linking with an explicit status must succeed, not fail on the unique index")

	// The core regression: the upsert branch used to echo back a
	// freshly-generated id/created_at instead of the row it actually updated,
	// making a correctly-applied update look like a newly created duplicate.
	// Equality, not mere presence — a vacuous "field exists" assert would pass
	// on the broken code too.
	assert.False(t, created, "an update onto an existing link must report created=false")
	assert.Equal(t, first.ID, second.ID, "the upsert response must carry the EXISTING row's id, not a freshly generated one")
	assert.Equal(t, first.CreatedAt, second.CreatedAt, "the upsert response must carry the EXISTING row's created_at, not time.Now()")

	stored, err := h.repo.GetByID(context.Background(), second.ID)
	require.NoError(t, err)
	assert.Equal(t, first.ID, stored.ID, "the response id must match what a follow-up GET actually returns")
	assert.Equal(t, first.CreatedAt, stored.CreatedAt)

	links, err := h.repo.ListByTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "re-linking the same PR must update the existing row, not duplicate it")
	assert.Equal(t, domain.VCSLinkStatusMerged, links[0].Status)
}

// A caller that omits status keeps the plain-insert path (explicitStatus ==
// false must call repo.Create, never repo.Upsert). Proved by colliding on
// the same (task, provider, link_type, external_id) as an existing 'merged'
// link without stating a status: if this ever went through Upsert instead,
// the second call's defaulted "open" would silently overwrite the existing
// row's real status. It must not — an accidental duplicate/uninformed
// add_vcs_link call is a distinct case from "I'm correcting the status"
// (that case is Test_ExplicitStatusUpsertsOnExistingLink above).
//
// 3: this used to succeed silently and insert a SECOND row
// (repo.Create had no notion of "this url already exists under a different
// provider"). The correct behavior is a loud refusal, and the original row
// must be left exactly as it was either way.
func TestVCSLinkService_Create_ImplicitStatusOnExistingLinkFailsLoudlyAndLeavesOriginalUntouched(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	merged, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "40",
		URL:        "https://github.com/entire-vc/evc-mesh-mcp/pull/40",
		Status:     domain.VCSLinkStatusMerged,
	})
	require.NoError(t, err)
	require.Equal(t, domain.VCSLinkStatusMerged, merged.Status)

	// Same url, no status — the exact shape of an accidental duplicate
	// add_vcs_link call.
	_, _, err = h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "40",
		URL:        "https://github.com/entire-vc/evc-mesh-mcp/pull/40",
	})
	require.Error(t, err, "an implicit-status add on an already-linked url must fail loudly, not silently duplicate")
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 409, apiErr.StatusCode())

	// The original row, addressed by its own ID, must still say 'merged'.
	stillMerged, err := h.repo.GetByID(context.Background(), merged.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.VCSLinkStatusMerged, stillMerged.Status,
		"a refused implicit-status Create must not reset the existing row's status")

	links, err := h.repo.ListByTask(context.Background(), task.ID)
	require.NoError(t, err)
	assert.Len(t, links, 1, "the refused call must not have inserted a second row")
}

// The same collision, but arriving under a DIFFERENT (corrected) provider —
// the exact shape of an internal ticket defect 3's live repro: after the provider
// inference fix, a plain add_vcs_link with no status on an already-linked
// GitLab MR previously slipped past the (task_id, provider, link_type,
// external_id) unique index (different provider = no conflict there) and
// silently created a second row.
func TestVCSLinkService_Create_ImplicitStatusDifferentProviderSameURLFailsLoudly(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryReview)

	mrURL := "https://git.example.invalid/entire-vc/team-relay-ops/-/merge_requests/14"
	wrong, _, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		Provider:   domain.VCSProviderGitHub, // mis-inferred, mirrors the pre-!72 bug
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "14",
		URL:        mrURL,
	})
	require.NoError(t, err)

	_, _, err = h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID:     task.ID,
		Provider:   domain.VCSProviderGitLab, // corrected provider, same url
		LinkType:   domain.VCSLinkTypePR,
		ExternalID: "14",
		URL:        mrURL,
	})
	require.Error(t, err, "a corrected-provider implicit-status add on the same url must still refuse")
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 409, apiErr.StatusCode())

	links, err := h.repo.ListByTask(context.Background(), task.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "the refused call must not have inserted a duplicate under the corrected provider")
	assert.Equal(t, wrong.ID, links[0].ID)
}

// ---------------------------------------------------------------------------
// Create: required-field validation. Each returns created=false alongside the
// error — nothing was persisted, so true would misreport the outcome.
// ---------------------------------------------------------------------------

func TestVCSLinkService_Create_RequiresTaskID(t *testing.T) {
	h := newHarness(t)
	link, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		LinkType: domain.VCSLinkTypePR, ExternalID: "1", URL: "https://github.com/o/r/pull/1",
	})
	require.Error(t, err)
	assert.Nil(t, link)
	assert.False(t, created)
}

func TestVCSLinkService_Create_RequiresURL(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	link, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID: task.ID, LinkType: domain.VCSLinkTypePR, ExternalID: "1",
	})
	require.Error(t, err)
	assert.Nil(t, link)
	assert.False(t, created)
}

func TestVCSLinkService_Create_RequiresExternalID(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	link, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID: task.ID, LinkType: domain.VCSLinkTypePR, URL: "https://github.com/o/r/pull/1",
	})
	require.Error(t, err)
	assert.Nil(t, link)
	assert.False(t, created)
}

func TestVCSLinkService_Create_RequiresLinkType(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	link, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID: task.ID, ExternalID: "1", URL: "https://github.com/o/r/pull/1",
	})
	require.Error(t, err)
	assert.Nil(t, link)
	assert.False(t, created)
}

// ---------------------------------------------------------------------------
// Create: repository failures on both the upsert and plain-insert branches
// must surface as a wrapped error and created=false, never a silent partial
// success.
// ---------------------------------------------------------------------------

func TestVCSLinkService_Create_UpsertRepoErrorIsWrapped(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	h.repo.upsertErr = errors.New("db unavailable")

	link, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID: task.ID, LinkType: domain.VCSLinkTypePR, ExternalID: "1",
		URL: "https://github.com/o/r/pull/1", Status: domain.VCSLinkStatusMerged,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "db unavailable")
	assert.Nil(t, link)
	assert.False(t, created)
}

func TestVCSLinkService_Create_PlainInsertRepoErrorIsWrapped(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	h.repo.createErr = errors.New("db unavailable")

	link, created, err := h.svc.Create(context.Background(), domain.CreateVCSLinkInput{
		TaskID: task.ID, LinkType: domain.VCSLinkTypePR, ExternalID: "1",
		URL: "https://github.com/o/r/pull/1",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "db unavailable")
	assert.Nil(t, link)
	assert.False(t, created)
}

// The webhook orchestrator's own Upsert call (distinct from Create's) must
// also propagate a repo failure rather than silently reporting success.
func TestHandlePR_UpsertRepoError_Propagates(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	h.repo.upsertErr = errors.New("db unavailable")

	ev := mergedClosedEvent(999, task.ID, "MESH-"+task.ID.String())
	_, err := h.svc.HandleGitHubPullRequestEvent(context.Background(), ev)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "db unavailable")
}

func (r *fakeTaskRepo) AcquireCheckout(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time, domain.CheckoutScope) (*domain.CheckoutLease, error) {
	return nil, nil
}
func (r *fakeTaskRepo) CompareReleaseCheckout(context.Context, uuid.UUID, domain.CheckoutExpectation) (*domain.CheckoutLease, error) {
	return nil, nil
}
func (r *fakeTaskRepo) ExtendScopedCheckout(context.Context, uuid.UUID, domain.CheckoutExpectation, time.Time) (*domain.CheckoutLease, error) {
	return nil, nil
}

// Retry-safety: a delivery whose link upsert succeeded but whose
// transition failed transiently now gets a 5xx and is redelivered. The
// redelivery must complete the transition exactly once and post exactly one
// comment — the failed attempt returns BEFORE any comment is written (every
// comment in applyPRTransitionPolicy is posted only on a path that then
// returns success), and MoveTask commits nothing when it errors.
func TestHandleMR_RedeliveryAfterTransitionFailure_TransitionsOnceOneComment(t *testing.T) {
	h := newHarness(t)
	task := h.makeTask(t, domain.StatusCategoryInProgress)
	h.taskSvc.moveErrOnce = errors.New("db unavailable")

	ev := mergedMREvent(515, task.ID, "MESH-"+task.ID.String())
	_, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.Error(t, err)
	assert.Empty(t, h.commentSvc.created, "a failed attempt must not leave a comment behind")
	assert.Equal(t, h.statusIDs[domain.StatusCategoryInProgress], h.taskRepo.tasks[task.ID].StatusID)

	res, err := h.svc.HandleGitLabMergeRequestEvent(context.Background(), ev)
	require.NoError(t, err)
	assert.True(t, res.Transitioned)
	assert.Equal(t, "review", res.NewStatus)
	assert.Equal(t, h.statusIDs[domain.StatusCategoryReview], h.taskRepo.tasks[task.ID].StatusID)
	require.Len(t, h.taskSvc.moveCalls, 1)
	require.Len(t, h.commentSvc.created, 1)
	assert.Contains(t, h.commentSvc.created[0].Body, "MR !515 merged")

	links, _ := h.repo.ListByTask(context.Background(), task.ID)
	require.Len(t, links, 1)
	assert.Equal(t, domain.VCSLinkStatusMerged, links[0].Status)
}

type vcsLinkErrRepo struct {
	*fakeVCSLinkRepo
	listByExtErr  error
	listByTaskErr error
	repoProbeErr  error
}

func (r *vcsLinkErrRepo) ListByExternalID(ctx context.Context, p domain.VCSProvider, lt domain.VCSLinkType, eid string) ([]domain.VCSLink, error) {
	if r.listByExtErr != nil {
		return nil, r.listByExtErr
	}
	return r.fakeVCSLinkRepo.ListByExternalID(ctx, p, lt, eid)
}

func (r *vcsLinkErrRepo) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error) {
	if r.listByTaskErr != nil {
		return nil, r.listByTaskErr
	}
	return r.fakeVCSLinkRepo.ListByTask(ctx, taskID)
}

func (r *vcsLinkErrRepo) ProjectHasPRLinkToRepo(ctx context.Context, projectID uuid.UUID, repo string) (bool, error) {
	if r.repoProbeErr != nil {
		return false, r.repoProbeErr
	}
	return r.fakeVCSLinkRepo.ProjectHasPRLinkToRepo(ctx, projectID, repo)
}

type vcsTaskErrRepo struct {
	*fakeTaskRepo
	getErrFor map[uuid.UUID]error
}

func (r *vcsTaskErrRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
	if err := r.getErrFor[id]; err != nil {
		return nil, err
	}
	return r.fakeTaskRepo.GetByID(ctx, id)
}

type vcsErrProjectRepo struct {
	repository.ProjectRepository
	err error
}

func (r *vcsErrProjectRepo) GetByID(context.Context, uuid.UUID) (*domain.Project, error) {
	return nil, r.err
}

type vcsErrDepResolver struct{ err error }

func (r vcsErrDepResolver) CheckDependencyResolution(context.Context, uuid.UUID) error {
	return r.err
}

type stubHeadPipelineSource struct {
	hp    gitlabapi.HeadPipeline
	found bool
	err   error
}

func (s stubHeadPipelineSource) GetMergeRequestHeadPipeline(context.Context, string, int) (gitlabapi.HeadPipeline, bool, error) {
	return s.hp, s.found, s.err
}

func TestVCSLinkService_LoggingErrorPaths(t *testing.T) {
	ctx := context.Background()

	// 1. applyPRTransitionPolicy + closeReviewSubjects + noteMention comment failures.
	h := newHarness(t)
	h.commentSvc.createErr = errors.New("comment create failed")
	svc := h.svc.(*vcsLinkService)

	// Closed without merge
	tClosed := h.makeTask(t, domain.StatusCategoryInProgress)
	_, err := svc.applyPRTransitionPolicy(ctx, tClosed.ID, false, "PR #1", "abc1234", "github-webhook")
	require.NoError(t, err)

	// Awaiting other PRs (one merged, one open link)
	tAwait := h.makeTask(t, domain.StatusCategoryInProgress)
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: tAwait.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "10", URL: "https://github.com/o/r/pull/10", Status: domain.VCSLinkStatusOpen,
	}))
	_, err = svc.applyPRTransitionPolicy(ctx, tAwait.ID, true, "PR #11", "abc1234", "github-webhook")
	require.NoError(t, err)

	// in_progress: post_merge_ac_pending and held_by_controller
	tAC := h.makeTask(t, domain.StatusCategoryInProgress)
	tAC.Labels = []string{LabelPostMergeAC}
	_, err = svc.applyPRTransitionPolicy(ctx, tAC.ID, true, "PR #12", "abc1234", "github-webhook")
	require.NoError(t, err)

	tCtrl := h.makeTask(t, domain.StatusCategoryInProgress)
	tCtrl.RuntimeState = &domain.RuntimeState{Kind: domain.RuntimeKindWorking}
	_, err = svc.applyPRTransitionPolicy(ctx, tCtrl.ID, true, "PR #13", "abc1234", "github-webhook")
	require.NoError(t, err)

	// review: autoDoneBlocked (human gate), post_merge_ac_pending, held_by_controller, transitioned
	tGate := h.makeTask(t, domain.StatusCategoryReview)
	tGate.HumanGate = true
	_, err = svc.applyPRTransitionPolicy(ctx, tGate.ID, true, "PR #14", "abc1234", "github-webhook")
	require.NoError(t, err)

	tRevAC := h.makeTask(t, domain.StatusCategoryReview)
	tRevAC.Labels = []string{LabelPostMergeAC}
	_, err = svc.applyPRTransitionPolicy(ctx, tRevAC.ID, true, "PR #15", "abc1234", "github-webhook")
	require.NoError(t, err)

	tRevCtrl := h.makeTask(t, domain.StatusCategoryReview)
	tRevCtrl.RuntimeState = &domain.RuntimeState{Kind: domain.RuntimeKindWorking}
	_, err = svc.applyPRTransitionPolicy(ctx, tRevCtrl.ID, true, "PR #16", "abc1234", "github-webhook")
	require.NoError(t, err)

	tTodo := h.makeTask(t, domain.StatusCategoryTodo)
	_, err = svc.applyPRTransitionPolicy(ctx, tTodo.ID, true, "PR #17", "abc1234", "github-webhook")
	require.NoError(t, err)

	tDone := h.makeTask(t, domain.StatusCategoryReview)
	_, err = svc.applyPRTransitionPolicy(ctx, tDone.ID, true, "PR #18", "abc1234", "github-webhook")
	require.NoError(t, err)

	// noteMention with comment failure
	svc.noteMention(ctx, tTodo.ID, true, "PR #19", "body_only", "github-webhook")

	// 2. closeReviewSubjects branches: unmerged comment fail, ownDeliveryLink comment fail,
	//    autoDoneBlocked comment fail, get task error, missing done status, move error, closed comment fail.
	revURL := "https://github.com/o/r/pull/999"
	primaryID := uuid.New()
	rClosed := h.makeTask(t, domain.StatusCategoryReview)
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: rClosed.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "999", URL: revURL, Status: domain.VCSLinkStatusOpen, Metadata: []byte(`{"role":"review"}`),
	}))
	svc.closeReviewSubjects(ctx, uuid.Nil, domain.VCSProviderGitHub, "999", revURL, primaryID, false, "PR #999", "sha1", "github-webhook")

	rOwn := h.makeTask(t, domain.StatusCategoryReview)
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: rOwn.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "999", URL: revURL, Status: domain.VCSLinkStatusOpen, Metadata: []byte(`{"role":"review"}`),
	}))
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: rOwn.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "998", URL: "https://github.com/o/r/pull/998", Status: domain.VCSLinkStatusOpen,
	}))
	rBlocked := h.makeTask(t, domain.StatusCategoryReview)
	rBlocked.HumanGate = true
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: rBlocked.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "999", URL: revURL, Status: domain.VCSLinkStatusOpen, Metadata: []byte(`{"role":"review"}`),
	}))
	rMoveErr := h.makeTask(t, domain.StatusCategoryReview)
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: rMoveErr.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "999", URL: revURL, Status: domain.VCSLinkStatusOpen, Metadata: []byte(`{"role":"review"}`),
	}))
	// Missing task lookup error
	missingID := uuid.New()
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: missingID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "999", URL: revURL, Status: domain.VCSLinkStatusOpen, Metadata: []byte(`{"role":"review"}`),
	}))
	// Project without done status
	noDoneProj := uuid.New()
	noDoneRev := h.statusRepo.addStatus(noDoneProj, "review", domain.StatusCategoryReview)
	rNoDone := &domain.Task{ID: uuid.New(), ProjectID: noDoneProj, StatusID: noDoneRev.ID, Title: "no done"}
	h.taskRepo.tasks[rNoDone.ID] = rNoDone
	require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
		ID: uuid.New(), TaskID: rNoDone.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "999", URL: revURL, Status: domain.VCSLinkStatusOpen, Metadata: []byte(`{"role":"review"}`),
	}))

	h.taskSvc.moveErrOnce = errors.New("move blocked")
	taskErrWrap := &vcsTaskErrRepo{fakeTaskRepo: h.taskRepo, getErrFor: map[uuid.UUID]error{missingID: errors.New("lookup fail")}}
	svcClose := NewVCSLinkService(h.repo,
		WithVCSTaskRepo(taskErrWrap), WithVCSStatusRepo(h.statusRepo),
		WithVCSTaskService(h.taskSvc), WithVCSCommentService(h.commentSvc),
	).(*vcsLinkService)
	svcClose.closeReviewSubjects(ctx, uuid.Nil, domain.VCSProviderGitHub, "999", revURL, primaryID, true, "PR #999", "sha1", "github-webhook")

	// Successful move but failing postSystemComment
	h.taskSvc.moveErrOnce = nil
	svcClose.closeReviewSubjects(ctx, uuid.Nil, domain.VCSProviderGitHub, "999", revURL, primaryID, true, "PR #999", "sha1", "github-webhook")

	// 3. Multiple historical links log on GitHub & GitLab webhooks + resolveTaskRef maxRefCandidates + lookupRef error + bindStrength probe error.
	tMulti := h.makeTask(t, domain.StatusCategoryInProgress)
	tOther := h.makeTask(t, domain.StatusCategoryInProgress)
	for _, tid := range []uuid.UUID{tMulti.ID, tOther.ID} {
		require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
			ID: uuid.New(), TaskID: tid, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
			ExternalID: "700", URL: "https://github.com/o/r/pull/700", Status: domain.VCSLinkStatusOpen,
		}))
		require.NoError(t, h.repo.Create(ctx, &domain.VCSLink{
			ID: uuid.New(), TaskID: tid, Provider: domain.VCSProviderGitLab, LinkType: domain.VCSLinkTypePR,
			ExternalID: "701", URL: "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/701", Status: domain.VCSLinkStatusOpen,
		}))
	}
	_, err = svc.HandleGitHubPullRequestEvent(ctx, GitHubWebhookEvent{
		Action: "closed", PRState: "closed", PRMerged: true, PRNumber: 700, Repository: "o/r", PRHTMLURL: "https://github.com/o/r/pull/700", PRTitle: "no ref here",
	})
	require.NoError(t, err)
	_, err = svc.HandleGitLabMergeRequestEvent(ctx, GitLabWebhookEvent{
		Action: "merge", MRState: "merged", MRIID: 701, ProjectPath: "entire-vc/evc-mesh", MRURL: "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/701", MRTitle: "no ref here",
	})
	require.NoError(t, err)

	// Too many candidates (> maxRefCandidates) + projectInWorkspace (nil and err projectRepo) + bindStrength probe error.
	var manyRefs strings.Builder
	for i := 0; i <= maxRefCandidates+2; i++ {
		manyRefs.WriteString(" MESH-")
		manyRefs.WriteString(uuid.New().String())
	}
	errRepo := &vcsLinkErrRepo{fakeVCSLinkRepo: h.repo, repoProbeErr: errors.New("probe boom")}
	svcRef := NewVCSLinkService(errRepo, WithVCSTaskRepo(taskErrWrap), WithVCSStatusRepo(h.statusRepo), WithVCSTaskService(h.taskSvc), WithVCSCommentService(h.commentSvc)).(*vcsLinkService)
	svcRef.resolveTaskRef(ctx, uuid.New(), TaskRefSource{Name: "body", Text: manyRefs.String()})

	badID := uuid.New()
	taskErrWrap.getErrFor[badID] = errors.New("task lookup failed")
	svcRef.lookupRef(ctx, uuid.New(), TaskRef{Full: badID, Kind: "uuid"})
	_ = svcRef.projectInWorkspace(ctx, uuid.New(), uuid.New())

	svcProjErr := NewVCSLinkService(errRepo, WithVCSProjectRepo(&vcsErrProjectRepo{err: errors.New("proj lookup boom")})).(*vcsLinkService)
	_ = svcProjErr.projectInWorkspace(ctx, uuid.New(), uuid.New())

	tProbe := h.makeTask(t, domain.StatusCategoryInProgress)
	_ = svcRef.bindStrength(ctx, tProbe.ID, TaskRef{Source: "title"}, "https://github.com/o/r/pull/700")

	// 4. syncSecondaryLinks errors, closeReviewSubjects list error, syncMergedGitHubEvidence list error, syncMergedPipeline errors, PatchMetadata depResolver error.
	wsID := uuid.New()
	projRepo := newFakeProjectRepo()
	projRepo.put(h.projectID, wsID)
	extErrRepo := &vcsLinkErrRepo{fakeVCSLinkRepo: h.repo, listByExtErr: errors.New("list ext failed"), listByTaskErr: errors.New("list task failed")}
	svcExtErr := NewVCSLinkService(extErrRepo,
		WithVCSTaskRepo(h.taskRepo), WithVCSStatusRepo(h.statusRepo),
		WithVCSTaskService(h.taskSvc), WithVCSCommentService(h.commentSvc),
		WithVCSProjectRepo(projRepo),
		WithVCSGitHubEvidenceSource(func(context.Context, uuid.UUID) (githubapi.PullRequestEvidenceSource, bool) { return nil, true }),
		WithVCSMRPipelineSource(func(context.Context, uuid.UUID) (MRHeadPipelineSource, bool) {
			return stubHeadPipelineSource{err: errors.New("gl head pipeline failed")}, true
		}),
		WithVCSDependencyResolver(vcsErrDepResolver{err: errors.New("dep check failed")}),
	).(*vcsLinkService)
	svcExtErr.syncSecondaryLinks(ctx, GitLabWebhookEvent{WorkspaceID: wsID, MRIID: 701, ProjectPath: "entire-vc/evc-mesh", MRURL: "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/701"}, tMulti.ID, domain.VCSLinkStatusMerged, "sha1")
	svcExtErr.closeReviewSubjects(ctx, uuid.Nil, domain.VCSProviderGitHub, "700", revURL, primaryID, true, "PR #700", "sha1", "github-webhook")
	svcExtErr.syncMergedGitHubEvidence(ctx, GitHubWebhookEvent{Repository: "o/r", PRNumber: 700}, tMulti.ID)
	svcExtErr.syncMergedPipeline(ctx, GitLabWebhookEvent{ProjectPath: "entire-vc/evc-mesh", MRIID: 701})

	// syncMergedPipeline HandleGitLabPipelineEvent failure.
	svcPipeStoreErr := NewVCSLinkService(extErrRepo,
		WithVCSMRPipelineSource(func(context.Context, uuid.UUID) (MRHeadPipelineSource, bool) {
			return stubHeadPipelineSource{found: true, hp: gitlabapi.HeadPipeline{ID: 1, Status: "success", SHA: "abc"}}, true
		}),
	).(*vcsLinkService)
	svcPipeStoreErr.syncMergedPipeline(ctx, GitLabWebhookEvent{ProjectPath: "entire-vc/evc-mesh", MRIID: 701, MRURL: "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/701"})

	// Secondary link upsert failure.
	svcWithProj := NewVCSLinkService(h.repo, WithVCSTaskRepo(h.taskRepo), WithVCSProjectRepo(projRepo)).(*vcsLinkService)
	h.repo.upsertErrFor = tOther.ID
	svcWithProj.syncSecondaryLinks(ctx, GitLabWebhookEvent{WorkspaceID: wsID, MRIID: 701, HeadSHA: "newhead", ProjectPath: "entire-vc/evc-mesh", MRURL: "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/701"}, tMulti.ID, domain.VCSLinkStatusMerged, "mergesha")
	h.repo.upsertErrFor = uuid.Nil

	// PatchMetadata dependency resolution error on deployed object.
	depLink := &domain.VCSLink{
		ID: uuid.New(), TaskID: tMulti.ID, Provider: domain.VCSProviderGitHub, LinkType: domain.VCSLinkTypePR,
		ExternalID: "777", URL: "https://github.com/o/r/pull/777", Status: domain.VCSLinkStatusMerged,
	}
	require.NoError(t, h.repo.Create(ctx, depLink))
	svcPatchErr := NewVCSLinkService(h.repo, WithVCSTaskRepo(h.taskRepo), WithVCSDependencyResolver(vcsErrDepResolver{err: errors.New("dep resolve boom")}))
	_, err = svcPatchErr.PatchMetadata(ctx, tMulti.ID, depLink.ID, map[string]any{"deployed": map[string]any{"sha": "0123456789abcdef0123456789abcdef01234567", "environment": "prod"}})
	require.NoError(t, err)
}

// mergeFakeMetadata mirrors the Postgres upsert's `metadata || patch`: keys of
// the patch overwrite, every other stored key survives.
func mergeFakeMetadata(stored, patch []byte) []byte {
	var a, b map[string]any
	if json.Unmarshal(stored, &a) != nil || a == nil {
		return patch
	}
	if json.Unmarshal(patch, &b) != nil {
		return patch
	}
	for k, v := range b {
		a[k] = v
	}
	out, _ := json.Marshal(a)
	return out
}
