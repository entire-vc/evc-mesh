package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type taskDependencyService struct {
	depRepo      repository.TaskDependencyRepository
	taskRepo     repository.TaskRepository
	activityRepo repository.ActivityLogRepository
	projectRepo  repository.ProjectRepository
	resolver     DependencyResolver
	vcsLinks     func(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error)
}

// WithDependencyVCSLinks wires the reader of a blocker's pr links, the records
// delivery evidence is verified against. Without it only manual attestation can
// make evidence trusted.
func WithDependencyVCSLinks(svc TaskDependencyService, f func(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error)) TaskDependencyService {
	if s, ok := svc.(*taskDependencyService); ok {
		s.vcsLinks = f
	}
	return svc
}

// DependencyResolver is told when an edge became satisfied by evidence, so the
// dependents it was holding can leave backlog now instead of at the next sweep.
type DependencyResolver interface {
	CheckDependencyResolution(ctx context.Context, resolvedTaskID uuid.UUID) error
}

// UpdateDependencyConditionInput is a partial update: nil fields are kept.
type UpdateDependencyConditionInput struct {
	Condition   *domain.DependencyCondition
	Criterion   *string
	EvidenceURL *string
	// Evidence claim fields: compared with the blocker's own records, never fetched.
	EvidenceCriterion string
	HeadSHA           string
	Environment       string
	Attest            bool
	// ActorID/ActorAuthorized: who writes and whether they may attest for the blocker.
	ActorID         *uuid.UUID
	ActorAuthorized bool
	// ExpectedGeneration is the edge generation the caller read (CAS).
	ExpectedGeneration *int64
	// RequireVerifiable refuses evidence that would be stored as a bare link
	// (unverified: no criterion named, no attestation). The blocker side of an
	// edge writes only evidence Mesh can check; overwriting a trusted receipt
	// with a link would re-arm the waiter's card.
	RequireVerifiable bool
}

// WithDependencyResolver wires the auto-transition hook into a service built by
// NewTaskDependencyService; any other implementation is returned unchanged.
func WithDependencyResolver(svc TaskDependencyService, r DependencyResolver) TaskDependencyService {
	if s, ok := svc.(*taskDependencyService); ok {
		s.resolver = r
	}
	return svc
}

// blockerWarning explains why a `blocks` edge on t will probably never clear:
// monitors, umbrellas and recurring cards do not reach done by construction.
func blockerWarning(t *domain.Task) string {
	for _, l := range t.Labels {
		if l == "kind:monitor" || l == "kind:umbrella" {
			return "blocker is labelled " + l + " and normally never reaches done, so this dependency may hold the card forever; set a condition (e.g. access_ready) with evidence_url instead"
		}
	}
	if t.RecurringScheduleID != nil {
		return "blocker belongs to a recurring schedule and normally never reaches done, so this dependency may hold the card forever; set a condition (e.g. access_ready) with evidence_url instead"
	}
	return ""
}

// NewTaskDependencyService returns a new TaskDependencyService backed by the given repositories.
// projectRepo may be nil, in which case cross-project edges are refused outright —
// the tenancy boundary cannot be checked without it, and an unverifiable boundary is
// treated as a violated one (see assertSameTenancy).
func NewTaskDependencyService(
	depRepo repository.TaskDependencyRepository,
	taskRepo repository.TaskRepository,
	activityRepo repository.ActivityLogRepository,
	projectRepo repository.ProjectRepository,
) TaskDependencyService {
	return &taskDependencyService{
		depRepo:      depRepo,
		taskRepo:     taskRepo,
		activityRepo: activityRepo,
		projectRepo:  projectRepo,
	}
}

// Create validates and persists a new task dependency.
// It checks that both tasks exist, the dependency is not self-referencing,
// no duplicate exists, and adding it would not create a cycle.
func (s *taskDependencyService) Create(ctx context.Context, dep *domain.TaskDependency) error {
	// Validate not self-referencing.
	if dep.TaskID == dep.DependsOnTaskID {
		return apierror.BadRequest("a task cannot depend on itself")
	}

	// Validate both tasks exist.
	task, err := s.taskRepo.GetByID(ctx, dep.TaskID)
	if err != nil {
		return err
	}
	if task == nil {
		return apierror.NotFound("Task")
	}

	depTask, err := s.taskRepo.GetByID(ctx, dep.DependsOnTaskID)
	if err != nil {
		return err
	}
	if depTask == nil {
		return apierror.NotFound("Task")
	}

	// Tenancy check on the far end of the edge.
	//
	// depends_on_task_id arrives in the request body, where no route parameter names
	// it and the workspace guard therefore cannot see it. Without a check here, "both
	// tasks exist" would be the whole of the validation: a member of any workspace
	// could point one of their own tasks at a stranger's task id and get 201, which
	// both writes an edge across the tenant boundary and — by answering 404 for an id
	// that does not exist and 201 for one that does — turns the endpoint into an
	// oracle for enumerating other tenants' task ids.
	//
	// The boundary is the WORKSPACE, not the project. It was written as same-project
	// because that is trivially inside the same workspace and no cross-project case had
	// been asked for; the guard was never about projects. The cost of the stricter
	// version was real and measured on 2026-09-07 (Robin): three refusals in
	// a single triage pass, on blockers that genuinely cross projects — Billing waiting
	// on a Team Relay site rollout, Spark ↔ Lab, Spark ↔ Argus. With no cross-project
	// `blocks` edge available, the only way left to park such a card is a due_date,
	// which is an alarm clock standing in for an event: it fires whether or not the
	// blocker actually cleared. Same-workspace edges restore the event.
	if tenancyErr := s.assertSameTenancy(ctx, task, depTask); tenancyErr != nil {
		return tenancyErr
	}

	if dep.Condition == "" {
		dep.Condition = domain.DependencyConditionTaskDone
	}
	if !dep.Condition.Valid() {
		return apierror.BadRequest("invalid condition")
	}
	if dep.DependencyType != domain.DependencyTypeBlocks && dep.Condition != domain.DependencyConditionTaskDone {
		return apierror.BadRequest("condition applies to blocks dependencies only")
	}
	if dep.EvidenceURL != nil && strings.TrimSpace(*dep.EvidenceURL) == "" {
		dep.EvidenceURL = nil
	}
	// A URL sent at creation is only a link: trust comes from a verified
	// evidence write (UpdateCondition), never from the URL's presence.
	dep.ConditionMetAt = nil
	dep.Generation = 1
	dep.EvidenceStatus = domain.EvidenceNone
	dep.Criterion = strings.TrimSpace(dep.Criterion)
	if dep.Condition == domain.DependencyConditionTaskDone {
		dep.EvidenceURL = nil
		dep.Criterion = ""
	} else if dep.EvidenceURL != nil {
		dep.EvidenceStatus = domain.EvidenceUnverified
	}
	dep.ConditionSatisfied = dep.EvidenceSatisfied()
	dep.Warning = ""
	if dep.DependencyType == domain.DependencyTypeBlocks && dep.Condition == domain.DependencyConditionTaskDone {
		if w := blockerWarning(depTask); w != "" {
			if s.rejectBlocksOnMonitor(ctx, depTask.ProjectID) {
				return apierror.Conflict(w)
			}
			dep.Warning = w
		}
	}

	// Check for duplicate.
	exists, err := s.depRepo.Exists(ctx, dep.TaskID, dep.DependsOnTaskID)
	if err != nil {
		return err
	}
	if exists {
		return apierror.Conflict("dependency already exists")
	}

	// Check for cycle: if we add taskID -> dependsOnTaskID, then from
	// dependsOnTaskID we should not be able to reach taskID.
	atomicHierarchy := s.atomicHierarchy()
	// PostgreSQL performs the complete graph check under its workspace lock.
	// An unlocked dependency-only walk cannot establish absence of a cycle.
	if dep.DependencyType == domain.DependencyTypeBlocks && !atomicHierarchy {
		hasCycle, err := s.CheckCycle(ctx, dep.TaskID, dep.DependsOnTaskID)
		if err != nil {
			return err
		}
		if hasCycle {
			return apierror.BadRequest("adding this dependency would create a cycle")
		}
	}

	// is_child_of is the only dependency type that also drives the actual
	// parent/subtask hierarchy (parent_task_id), which is what feeds the
	// Subtasks tab and subtask_count. Without this, selecting "Child of" in
	// the Dependencies tab recorded an edge nothing else read.
	if dep.DependencyType == domain.DependencyTypeIsChildOf {
		// Hierarchy does NOT cross projects, even inside one workspace. Unlike blocks
		// and relates_to, an is_child_of edge also writes parent_task_id, which drives
		// subtask_count, the Subtasks tab and the parent-closes-when-children-close
		// rule — all of which are read through a project-scoped lens. A parent in
		// another project would render as a child count nobody can open. Cross-project
		// work is linked with `blocks`/`relates_to`; hierarchy stays inside a project.
		if depTask.ProjectID != task.ProjectID {
			return apierror.BadRequest("is_child_of must stay within one project: a parent in another project would not appear in the child's project views (use blocks or relates_to for cross-project links)")
		}
		if task.ParentTaskID != nil && *task.ParentTaskID != dep.DependsOnTaskID {
			return apierror.Conflict("task already has a parent; remove the existing parent relationship first")
		}
		if !atomicHierarchy {
			hasParentCycle, err := s.hasParentCycle(ctx, dep.TaskID, dep.DependsOnTaskID)
			if err != nil {
				return err
			}
			if hasParentCycle {
				return apierror.BadRequest("adding this dependency would create a cycle in the task hierarchy")
			}
		}
	}

	if dep.ID == uuid.Nil {
		dep.ID = uuid.New()
	}
	dep.CreatedAt = timeNow()

	if err := s.depRepo.Create(ctx, dep); err != nil {
		return err
	}

	if dep.DependencyType == domain.DependencyTypeIsChildOf && !atomicHierarchy {
		parentID := dep.DependsOnTaskID
		task.ParentTaskID = &parentID
		if err := s.taskRepo.Update(ctx, task); err != nil {
			return err
		}
	}

	// The response carries the stored verdict (evidence OR the blocker's own state
	// for the condition), the same value GET returns. The pre-insert value above
	// is the evidence-only fallback if the re-read fails.
	if stored, gerr := s.depRepo.GetByID(ctx, dep.ID); gerr == nil && stored != nil {
		dep.ConditionSatisfied = stored.ConditionSatisfied
	}

	// An edge born already satisfied (condition + evidence on POST, or a typed
	// condition the blocker already meets) can release a parked dependent, the same
	// as the PATCH path. A default task_done edge never triggers this on creation.
	bornSatisfied := dep.EvidenceSatisfied() || (dep.Condition != domain.DependencyConditionTaskDone && dep.ConditionSatisfied)
	if dep.DependencyType == domain.DependencyTypeBlocks && bornSatisfied && s.resolver != nil {
		if rerr := s.resolver.CheckDependencyResolution(ctx, dep.DependsOnTaskID); rerr != nil {
			slog.Warn("task dependency: resolution check after create of satisfied edge failed", "depends_on_task_id", dep.DependsOnTaskID, "error", rerr)
		}
	}

	return nil
}

// rejectBlocksOnMonitor reads the project's opt-in policy; unreadable settings
// mean "off" so a lookup failure never turns the default warning into a refusal.
func (s *taskDependencyService) rejectBlocksOnMonitor(ctx context.Context, projectID uuid.UUID) bool {
	if s.projectRepo == nil {
		return false
	}
	p, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil || p == nil {
		return false
	}
	return p.GetSettings().RejectBlocksOnMonitor
}

// UpdateCondition implements TaskDependencyService.
func (s *taskDependencyService) UpdateCondition(ctx context.Context, id uuid.UUID, in UpdateDependencyConditionInput) (*domain.TaskDependency, error) {
	dep, err := s.depRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if dep == nil {
		return nil, apierror.NotFound("TaskDependency")
	}
	condition := dep.Condition
	if in.Condition != nil {
		condition = *in.Condition
	}
	if !condition.Valid() {
		return nil, apierror.BadRequest("invalid condition")
	}
	if dep.DependencyType != domain.DependencyTypeBlocks && condition != domain.DependencyConditionTaskDone {
		return nil, apierror.BadRequest("condition applies to blocks dependencies only")
	}
	criterion := dep.Criterion
	if in.Criterion != nil {
		criterion = strings.TrimSpace(*in.Criterion)
	}
	if condition == domain.DependencyConditionTaskDone {
		if in.EvidenceURL != nil && strings.TrimSpace(*in.EvidenceURL) != "" {
			return nil, apierror.BadRequest("evidence_url needs a condition other than task_done")
		}
		criterion = ""
	}
	upd := domain.DependencyConditionUpdate{Condition: condition, Criterion: criterion, ExpectedGeneration: in.ExpectedGeneration}
	if condition != dep.Condition || criterion != dep.Criterion {
		// Changing what the edge waits for is a decision about the generation the
		// caller saw: the server never substitutes a fresh one for it.
		if in.ExpectedGeneration == nil {
			return nil, apierror.BadRequest("expected_generation is required to change condition or criterion")
		}
	} else if upd.ExpectedGeneration == nil {
		// Evidence-only or an unchanged re-send: verified against the current
		// edge in this request, written with CAS on the generation just read.
		g := dep.Generation
		upd.ExpectedGeneration = &g
	}
	if upd.ExpectedGeneration != nil && *upd.ExpectedGeneration != dep.Generation {
		return nil, apierror.Conflict("dependency condition changed since it was read; re-read and resend")
	}
	if in.EvidenceURL != nil && strings.TrimSpace(*in.EvidenceURL) == "" {
		// An explicit blank clears the evidence and re-arms the edge.
		upd.Evidence = &domain.DependencyEvidence{Status: domain.EvidenceNone}
	}
	if in.EvidenceURL != nil && strings.TrimSpace(*in.EvidenceURL) != "" {
		next := *dep
		next.Condition, next.Criterion = condition, criterion
		claim := domain.EvidenceClaim{URL: *in.EvidenceURL, Criterion: in.EvidenceCriterion, HeadSHA: in.HeadSHA, Environment: in.Environment, Attest: in.Attest}
		var links []domain.VCSLink
		if s.vcsLinks != nil && (condition == domain.DependencyConditionShipped || condition == domain.DependencyConditionDeployed || condition == domain.DependencyConditionAccepted) {
			var lerr error
			if links, lerr = s.vcsLinks(ctx, dep.DependsOnTaskID); lerr != nil {
				return nil, lerr
			}
		}
		ev := domain.VerifyDependencyEvidence(next, claim, links, in.ActorAuthorized)
		if ev.Status == domain.EvidenceInvalid {
			return nil, apierror.BadRequest("evidence invalid: " + ev.Reason)
		}
		if in.RequireVerifiable && ev.Status == domain.EvidenceUnverified {
			return nil, apierror.BadRequest("evidence unverified: " + ev.Reason)
		}
		ev.ActorID = in.ActorID
		if ev.Status == domain.EvidenceTrusted {
			// Same receipt re-sent for the same generation keeps its met-time.
			if dep.ConditionMetAt != nil && dep.EvidenceStatus == domain.EvidenceTrusted && dep.Condition == condition &&
				dep.Criterion == criterion && dep.EvidenceURL != nil && *dep.EvidenceURL == ev.URL {
				ev.MetAt = dep.ConditionMetAt
			} else {
				now := timeNow()
				ev.MetAt = &now
			}
		}
		upd.Evidence = &ev
	}
	updated, err := s.depRepo.UpdateCondition(ctx, id, upd)
	if err != nil {
		if errors.Is(err, domain.ErrStaleDependencyGeneration) {
			return nil, apierror.Conflict("dependency condition changed since it was read; re-read and resend the evidence")
		}
		return nil, err
	}
	if updated == nil {
		return nil, apierror.NotFound("TaskDependency")
	}
	if updated.ConditionSatisfied && !dep.ConditionSatisfied && s.resolver != nil {
		if rerr := s.resolver.CheckDependencyResolution(ctx, updated.DependsOnTaskID); rerr != nil {
			slog.Warn("task dependency: resolution check after condition met failed", "depends_on_task_id", updated.DependsOnTaskID, "error", rerr)
		}
	}
	return updated, nil
}

func (s *taskDependencyService) atomicHierarchy() bool {
	writer, ok := s.depRepo.(interface{ AtomicHierarchy() bool })
	return ok && writer.AtomicHierarchy()
}

// hasParentCycle reports whether making newParentID the parent of taskID
// would create a cycle in the parent_task_id tree, i.e. whether taskID is
// already an ancestor of newParentID.
func (s *taskDependencyService) hasParentCycle(ctx context.Context, taskID, newParentID uuid.UUID) (bool, error) {
	current := newParentID
	visited := make(map[uuid.UUID]bool)
	for {
		if current == taskID {
			return true, nil
		}
		if visited[current] {
			return false, nil
		}
		visited[current] = true

		t, err := s.taskRepo.GetByID(ctx, current)
		if err != nil {
			return false, err
		}
		if t == nil || t.ParentTaskID == nil {
			return false, nil
		}
		current = *t.ParentTaskID
	}
}

// Delete removes a task dependency.
//
// Removing an is_child_of edge also clears the parent_task_id it set. Without
// this, Create's side effect is one-way and the pair traps the user: the edge
// is the only UI that can set a parent, and Create refuses a second one
// ("remove the existing parent relationship first") — so once the edge is gone
// the task is parented permanently. PATCH cannot help either; parent_task_id is
// accepted on create but not on updateTaskRequest.
func (s *taskDependencyService) Delete(ctx context.Context, id uuid.UUID) error {
	return s.deleteEdge(ctx, id, func() error { return s.depRepo.Delete(ctx, id) })
}

// DeleteIfGeneration deletes the edge only at the expected generation; the
// hierarchy undo below runs only after the delete succeeded.
func (s *taskDependencyService) DeleteIfGeneration(ctx context.Context, taskID, id uuid.UUID, gen int64) error {
	return s.deleteEdge(ctx, id, func() error {
		err := s.depRepo.DeleteIfGeneration(ctx, taskID, id, gen)
		if errors.Is(err, domain.ErrStaleDependencyGeneration) {
			return apierror.Conflict("dependency changed since it was read (generation mismatch); re-read and retry")
		}
		return err
	})
}

// DeleteIfOwned deletes the edge only at the expected generation and only
// while the typed wait ownerWaitID owns it.
func (s *taskDependencyService) DeleteIfOwned(ctx context.Context, taskID, id uuid.UUID, gen int64, ownerWaitID uuid.UUID) error {
	return s.deleteEdge(ctx, id, func() error {
		err := s.depRepo.DeleteIfOwned(ctx, taskID, id, gen, ownerWaitID)
		if errors.Is(err, domain.ErrStaleDependencyGeneration) {
			return apierror.Conflict("dependency changed since it was read or is not owned by this wait (generation or owner mismatch); re-read and retry")
		}
		return err
	})
}

func (s *taskDependencyService) deleteEdge(ctx context.Context, id uuid.UUID, del func() error) error {
	// Read the edge before deleting it — afterwards its type and endpoints are gone.
	// A read failure must not block the delete: the edge removal is what the caller
	// asked for, and leaving it in place because we could not check its type would
	// be the worse failure. Treat unknown as "nothing to undo".
	dep, getErr := s.depRepo.GetByID(ctx, id)
	if getErr != nil {
		dep = nil
	}

	if err := del(); err != nil {
		return err
	}

	if s.atomicHierarchy() || dep == nil || dep.DependencyType != domain.DependencyTypeIsChildOf {
		return nil
	}

	task, err := s.taskRepo.GetByID(ctx, dep.TaskID)
	if err != nil {
		return err
	}
	// Only clear a parent this edge is actually responsible for. If the task has
	// since been re-parented elsewhere, deleting this stale edge must not detach it.
	if task == nil || task.ParentTaskID == nil || *task.ParentTaskID != dep.DependsOnTaskID {
		return nil
	}
	task.ParentTaskID = nil
	return s.taskRepo.Update(ctx, task)
}

// ListByTask returns all dependencies for the given task.
func (s *taskDependencyService) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error) {
	return s.depRepo.ListByTask(ctx, taskID)
}

// ListByTaskBothDirections implements TaskDependencyService.
func (s *taskDependencyService) ListByTaskBothDirections(ctx context.Context, taskID uuid.UUID) (outgoing, incoming []domain.EnrichedTaskDependency, err error) {
	outDeps, err := s.depRepo.ListByTask(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	inDeps, err := s.depRepo.ListDependents(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}

	// One cache shared across both directions: a small dependency set commonly
	// repeats the same related task (e.g. several is_child_of edges all pointing
	// at the same parent), and this keeps it to one GetByID per distinct task.
	cache := make(map[uuid.UUID]*domain.Task)
	get := func(id uuid.UUID) (*domain.Task, error) {
		if t, ok := cache[id]; ok {
			return t, nil
		}
		// `getErr`, not `err`: this closure sits inside a function with a NAMED
		// `err` result, so a plain `:=` here shadows it (govet/shadow). Harmless
		// today because every path returns explicitly, but it is one `return`
		// away from silently returning a nil error over a real failure.
		t, getErr := s.taskRepo.GetByID(ctx, id)
		if getErr != nil {
			return nil, getErr
		}
		cache[id] = t
		return t, nil
	}

	outgoing, err = enrichDependencies(outDeps, func(d domain.TaskDependency) uuid.UUID { return d.DependsOnTaskID }, get)
	if err != nil {
		return nil, nil, err
	}
	incoming, err = enrichDependencies(inDeps, func(d domain.TaskDependency) uuid.UUID { return d.TaskID }, get)
	if err != nil {
		return nil, nil, err
	}
	return outgoing, incoming, nil
}

// enrichDependencies attaches the related task's title/status to each dependency,
// where relatedID picks the OTHER task in the edge (the one that is not the task
// the list was fetched for).
func enrichDependencies(
	deps []domain.TaskDependency,
	relatedID func(domain.TaskDependency) uuid.UUID,
	get func(uuid.UUID) (*domain.Task, error),
) ([]domain.EnrichedTaskDependency, error) {
	out := make([]domain.EnrichedTaskDependency, len(deps))
	for i, d := range deps {
		out[i] = domain.EnrichedTaskDependency{TaskDependency: d}
		t, err := get(relatedID(d))
		if err != nil {
			return nil, err
		}
		if t != nil {
			title := t.Title
			status := t.StatusID
			out[i].RelatedTaskTitle = &title
			out[i].RelatedTaskStatusID = &status
		}
	}
	return out, nil
}

// CheckCycle implements DFS cycle detection.
// It checks whether adding an edge taskID -> dependsOnTaskID would create a cycle.
// A cycle exists if, starting from dependsOnTaskID and following existing "depends on"
// edges, we can reach taskID.
func (s *taskDependencyService) CheckCycle(ctx context.Context, taskID, dependsOnTaskID uuid.UUID) (bool, error) {
	visited := make(map[uuid.UUID]bool)
	return s.dfs(ctx, dependsOnTaskID, taskID, visited)
}

// dfs traverses dependencies from current looking for target.
// Returns true if target is reachable from current.
func (s *taskDependencyService) dfs(ctx context.Context, current, target uuid.UUID, visited map[uuid.UUID]bool) (bool, error) {
	if current == target {
		return true, nil
	}
	if visited[current] {
		return false, nil
	}
	visited[current] = true

	deps, err := s.depRepo.ListByTask(ctx, current)
	if err != nil {
		return false, err
	}

	for _, dep := range deps {
		if dep.DependencyType == domain.DependencyTypeRelatesTo || dep.DependencyType == domain.DependencyTypeIsChildOf {
			continue
		}
		found, err := s.dfs(ctx, dep.DependsOnTaskID, target, visited)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}

	return false, nil
}

// assertSameTenancy refuses an edge whose two ends are not in the same workspace.
//
// Fails CLOSED, and that direction is the point: this is a tenancy boundary, so
// "could not resolve one of the projects" must never read as "they matched". A nil
// projectRepo, an unreadable project row, or a missing project all refuse. The cost is
// a legitimate cross-project edge occasionally refused during a database blip; the cost
// of the other direction is the cross-tenant write and the id-enumeration oracle this
// check exists to prevent.
func (s *taskDependencyService) assertSameTenancy(ctx context.Context, task, depTask *domain.Task) error {
	if task.ProjectID == depTask.ProjectID {
		return nil
	}
	if s.projectRepo == nil {
		return apierror.BadRequest("cannot verify that both tasks are in the same workspace (project lookup unavailable); cross-project dependencies are refused until it is")
	}
	srcWS, srcOK := s.workspaceOf(ctx, task.ProjectID)
	dstWS, dstOK := s.workspaceOf(ctx, depTask.ProjectID)
	if !srcOK || !dstOK || srcWS != dstWS {
		// ONE refusal for all three outcomes — different workspace, unreadable
		// project, missing project — and deliberately so.
		//
		// Distinguishing them would answer, for an id the caller supplied, whether
		// its project row exists: the same enumeration oracle in a new shape, one
		// level up from the task ids this check was written to protect. It also keeps
		// the failure CLOSED: "I could not establish that these are the same tenant"
		// and "they are not the same tenant" have to reach the caller as the same
		// refusal, or the first quietly becomes permission.
		//
		// The message names only the rule, never the target.
		return apierror.BadRequest("depends_on_task_id must be a task in the same workspace")
	}
	return nil
}

// workspaceOf resolves a project's workspace. The bool is false for every reason the
// answer is not trustworthy — repository error, missing row — so the caller has one
// thing to check rather than an error it might forward as success.
func (s *taskDependencyService) workspaceOf(ctx context.Context, projectID uuid.UUID) (uuid.UUID, bool) {
	proj, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		slog.Warn("task dependency: cannot resolve workspace of project, refusing cross-project edge", "project_id", projectID, "error", err)
		return uuid.Nil, false
	}
	if proj == nil {
		slog.Warn("task dependency: project has no row, refusing cross-project edge", "project_id", projectID)
		return uuid.Nil, false
	}
	return proj.WorkspaceID, true
}
