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
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// timeNow is a package-level variable so tests can override the clock.
var timeNow = time.Now

// uuidPtrChanged reports whether two optional UUIDs differ by value. A raw
// pointer comparison (existing.X != task.X) is wrong here: existing and task
// come from two separate GetByID calls, each allocating its own *uuid.UUID
// for the same underlying value, so it would report "changed" even when the
// value didn't move.
func uuidPtrChanged(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a != b
	}
	return *a != *b
}

// timePtrChanged and floatPtrChanged compare by value: existing and updated
// tasks come from separate reads, so their pointers differ even when unchanged.
func timePtrChanged(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a != b
	}
	return !a.Equal(*b)
}

func floatPtrChanged(a, b *float64) bool {
	if a == nil || b == nil {
		return a != b
	}
	return *a != *b
}

type taskService struct {
	taskRepo          repository.TaskRepository
	statusRepo        repository.TaskStatusRepository
	depRepo           repository.TaskDependencyRepository
	activityRepo      repository.ActivityLogRepository
	customFieldSvc    CustomFieldService
	projectRepo       repository.ProjectRepository
	projectMemberRepo repository.ProjectMemberRepository
	agentRepo         repository.AgentRepository
	userRepo          repository.UserRepository
	commentRepo       repository.CommentRepository
	gatePredicateLog  repository.GatePredicateLogRepository
	vcsLinkRepo       repository.VCSLinkRepository
	githubPRChecker   githubapi.PullRequestChecker  // legacy static client; used only when vcsIntegrations is nil
	gitlabMRChecker   gitlabapi.MergeRequestChecker // legacy static client; used only when vcsIntegrations is nil
	vcsIntegrations   *VCSIntegrationResolver       // resolves a per-workspace client on every call (§C1) — see WithVCSIntegrationResolver
	autoTransSvc      AutoTransitionService
	ruleSvc           RuleService
	rulesConfigSvc    RulesService
	eventBusSvc       EventBusService
	webhookSvc        WebhookService
	agentNotifySvc    AgentNotifyService
	notifySvc         NotificationService
	ctxCacheInv       ContextCacheInvalidator
	wsMembership      WorkspaceMembershipReader
	agentGrantRepo    repository.AgentWorkspaceGrantRepository
	listRevisionRepo  repository.TaskListRevisionRepository
	batchMover        repository.TaskBatchMover

	// reassignReleasesCheckout: a change of assignee ends the previous holder's
	// checkout in the same write (instance setting, default off).
	reassignReleasesCheckout bool
	quotaSvc                 QuotaService
}

// SetQuotaService wires optional quota enforcement into task creation.
func (s *taskService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// NewTaskService returns a new TaskService backed by the given repositories.
// The optional customFieldSvc enables custom field value validation on create/update.
func NewTaskService(
	taskRepo repository.TaskRepository,
	statusRepo repository.TaskStatusRepository,
	depRepo repository.TaskDependencyRepository,
	activityRepo repository.ActivityLogRepository,
	opts ...TaskServiceOption,
) TaskService {
	s := &taskService{
		taskRepo:     taskRepo,
		statusRepo:   statusRepo,
		depRepo:      depRepo,
		activityRepo: activityRepo,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// TaskServiceOption configures optional dependencies for TaskService.
type TaskServiceOption func(*taskService)

// WithCustomFieldService sets the custom field service for value validation.
func WithCustomFieldService(cfs CustomFieldService) TaskServiceOption {
	return func(s *taskService) {
		s.customFieldSvc = cfs
	}
}

// WithTaskBatchMover sets the repository that performs the atomic batch project move.
func WithTaskBatchMover(m repository.TaskBatchMover) TaskServiceOption {
	return func(s *taskService) {
		s.batchMover = m
	}
}

// WithProjectRepo sets the project repository used to resolve workspace_id for activity logging.
func WithProjectRepo(pr repository.ProjectRepository) TaskServiceOption {
	return func(s *taskService) {
		s.projectRepo = pr
	}
}

// WithAutoTransitionService sets the auto-transition service that fires after status changes.
func WithAutoTransitionService(ats AutoTransitionService) TaskServiceOption {
	return func(s *taskService) {
		s.autoTransSvc = ats
	}
}

// WithRuleService sets the optional rule service for governance rule evaluation on task operations.
func WithRuleService(rs RuleService) TaskServiceOption {
	return func(s *taskService) {
		s.ruleSvc = rs
	}
}

// WithEventBusService sets the optional event bus service.
// When set, task mutations (create/update/move/delete) automatically publish events.
func WithEventBusService(ebs EventBusService) TaskServiceOption {
	return func(s *taskService) {
		s.eventBusSvc = ebs
	}
}

// WithWebhookService sets the optional webhook service.
// When set, task lifecycle events (created, assigned, status changed) dispatch outbound webhooks.
func WithWebhookService(ws WebhookService) TaskServiceOption {
	return func(s *taskService) {
		s.webhookSvc = ws
	}
}

// WithAgentNotifyService sets the optional agent notification service.
// When set, task assignments fire push notifications to the assigned agent via
// callback URL and Redis pub/sub (for SSE and long-poll consumers).
func WithAgentNotifyService(ans AgentNotifyService) TaskServiceOption {
	return func(s *taskService) {
		s.agentNotifySvc = ans
	}
}

// WithRulesConfigService sets the optional rules configuration service.
// When set, task creation will apply auto-assign rules from project/workspace config.
func WithRulesConfigService(rcs RulesService) TaskServiceOption {
	return func(s *taskService) {
		s.rulesConfigSvc = rcs
	}
}

// WithContextCacheInvalidator sets an optional cache invalidator that is called
// after every task mutation (create, update, move, delete) so that the
// GET /tasks/:task_id/context cache stays consistent.
func WithContextCacheInvalidator(inv ContextCacheInvalidator) TaskServiceOption {
	return func(s *taskService) {
		s.ctxCacheInv = inv
	}
}

// WithReassignReleasesCheckout makes a change of assignee end the lock of the
// previous holder in the same write as the assignment. Off, a reassignment
// leaves the lock and its extend to the holder (the behaviour before it).
// Turn it on only where every Runner taking locks on the instance sends the
// result-write fence and stops a turn whose lock is gone; otherwise the old
// turn keeps writing next to the new assignee's.
func WithReassignReleasesCheckout(on bool) TaskServiceOption {
	return func(s *taskService) { s.reassignReleasesCheckout = on }
}

// WithNotificationService sets the optional notification service.
// When set, task lifecycle events dispatch in-app notifications to subscribed users.
func WithNotificationService(ns NotificationService) TaskServiceOption {
	return func(s *taskService) {
		s.notifySvc = ns
	}
}

// WithProjectMemberRepoTask sets the project member repo for agent auto-enrollment.
func WithProjectMemberRepoTask(pmr repository.ProjectMemberRepository) TaskServiceOption {
	return func(s *taskService) {
		s.projectMemberRepo = pmr
	}
}

// WithTaskListRevisionRepo sets the repository used to read the per-project
// task_list_revision counter (ADR-0004). When unset, List behaves exactly as
// it did before this option existed: no staleness check, no ListRevision
// stamped on the returned page — callers who never send list_revision are
// completely unaffected either way.
func WithTaskListRevisionRepo(r repository.TaskListRevisionRepository) TaskServiceOption {
	return func(s *taskService) {
		s.listRevisionRepo = r
	}
}

// WithTaskAgentRepo sets the agent repository used to resolve holder names
// when building CheckoutConflictError responses. When unset, the 409 response
// still includes the UUID — only the human-readable name is omitted.
func WithTaskAgentRepo(ar repository.AgentRepository) TaskServiceOption {
	return func(s *taskService) {
		s.agentRepo = ar
	}
}

// WithTaskAgentGrantRepo wires the agent half of the assignee tenancy guard
// (see assertAssigneeInProjectWorkspace) for the multi-workspace case: an
// agent whose HOME workspace (agents.workspace_id) differs from the task's
// workspace is still a legitimate assignee if it holds an active
// agent_workspace_grants connection into that workspace (task U3).
// Without it, the agent branch can only ever see the home row — the same
// gap an internal ticket closed for authentication, not yet closed here for
// assignment — and every guest-workspace assignment refuses with
// "agent belongs to a different workspace" even for a correctly invited,
// actively-granted agent. Optional in the sense that a nil value keeps
// today's home-only behavior (fail-closed still holds; it just never finds
// a grant to check), never optional in the sense of correctness — this is
// load-bearing for the multi-workspace feature exactly like
// WithWorkspaceMembershipReader is for its human counterpart.
func WithTaskAgentGrantRepo(r repository.AgentWorkspaceGrantRepository) TaskServiceOption {
	return func(s *taskService) {
		s.agentGrantRepo = r
	}
}

// WithGatePredicateLog wires the append-only log of gate-arming predicate evaluations
// Optional: when unset, arming still enforces the predicate — the
// guard must not depend on the recorder being present, or "the log was not wired" would
// silently become "the guard is off", which is the disarm-by-omission shape this fleet
// keeps paying for.
func WithGatePredicateLog(r repository.GatePredicateLogRepository) TaskServiceOption {
	return func(s *taskService) {
		s.gatePredicateLog = r
	}
}

// WithUserRepoTask sets the user repository used for assignee_type normalization.
// When set, assigning a human UUID auto-corrects assignee_type to 'user'.
func WithUserRepoTask(ur repository.UserRepository) TaskServiceOption {
	return func(s *taskService) {
		s.userRepo = ur
	}
}

// WithCommentRepoTask enables the review-evidence gate in MoveTask.
// When set, moving a task to review status requires at least one of: artifact,
// VCS link, or comment. Skipped (fails open) if not wired.
func WithCommentRepoTask(cr repository.CommentRepository) TaskServiceOption {
	return func(s *taskService) { s.commentRepo = cr }
}

// WithVCSLinkRepoTask enables the done-evidence gate in MoveTask.
// When set, moving a task to done is blocked if a linked PR is not yet merged.
// Skipped (fails open) if not wired.
func WithVCSLinkRepoTask(vr repository.VCSLinkRepository) TaskServiceOption {
	return func(s *taskService) { s.vcsLinkRepo = vr }
}

// WithGitHubPRChecker enables a LIVE GitHub check in the done-evidence gate:
// when a linked PR's cached status says "not merged", the gate asks GitHub
// directly before blocking, instead of trusting a status that is only ever
// as fresh as the last webhook delivery (a PR merged 9.5h
// earlier still blocked move_task→done because the webhook that would have
// updated the cached record never fired for this particular link).
// Optional: if unset, the gate falls back to the cached status exactly as
// before (fails open on the live check, not on the gate itself).
func WithGitHubPRChecker(c githubapi.PullRequestChecker) TaskServiceOption {
	return func(s *taskService) { s.githubPRChecker = c }
}

// WithGitLabMRChecker enables a LIVE GitLab check in the done-evidence gate,
// mirroring WithGitHubPRChecker for a linked merge request instead of a pull
// request. Optional: if unset, the gate falls back to the
// cached status exactly as before.
func WithGitLabMRChecker(c gitlabapi.MergeRequestChecker) TaskServiceOption {
	return func(s *taskService) { s.gitlabMRChecker = c }
}

// WithVCSIntegrationResolver enables PER-WORKSPACE GitHub/GitLab checkers
// (§C1 of specsintegration-provider-contract): instead of the one
// process-wide client WithGitHubPRChecker/WithGitLabMRChecker wire at
// construction, the done-evidence gate resolves a fresh client for the
// link's own workspace on every call, honoring that workspace's active
// integration row (or the env fallback, or "disabled" — see
// VCSIntegrationResolver's doc comment). Takes priority over
// WithGitHubPRChecker/WithGitLabMRChecker when both are set; they remain
// the fallback path for callers (mainly tests) that construct a taskService
// without a repository.IntegrationRepository to resolve against.
func WithVCSIntegrationResolver(r *VCSIntegrationResolver) TaskServiceOption {
	return func(s *taskService) { s.vcsIntegrations = r }
}

// SetAutoTransitionService implements TaskServiceAutoTransitionConfigurable,
// allowing the auto-transition service to be wired after construction.
func (s *taskService) SetAutoTransitionService(svc AutoTransitionService) {
	s.autoTransSvc = svc
}

// SupersedeRecurringInstances closes all non-terminal instances of scheduleID
// (excluding newTaskID). Each instance closes as done if it had real work —
// an artifact, a VCS link, or a comment that isn't a duplicate of the others
// (see instanceHadRealWork) — or as missed (the project's cancelled-category
// status) otherwise, so a rollover can neither manufacture a false done on a
// zero-work instance nor leave one stuck open forever waiting for evidence
// that will never arrive. Errors on individual tasks are logged and skipped
// — fail-open.
func (s *taskService) SupersedeRecurringInstances(ctx context.Context, scheduleID, newTaskID uuid.UUID) (worked, missed int, err error) {
	openTasks, err := s.taskRepo.ListOpenByRecurringScheduleID(ctx, scheduleID, newTaskID)
	if err != nil {
		return 0, 0, fmt.Errorf("SupersedeRecurringInstances: %w", err)
	}
	if len(openTasks) == 0 {
		return 0, 0, nil
	}
	statuses, err := s.statusRepo.ListByProject(ctx, openTasks[0].ProjectID)
	if err != nil {
		return 0, 0, fmt.Errorf("SupersedeRecurringInstances ListByProject: %w", err)
	}
	var doneStatusID, missedStatusID uuid.UUID
	for _, st := range statuses {
		if st.Category == domain.StatusCategoryDone && doneStatusID == uuid.Nil {
			doneStatusID = st.ID
		}
		if st.Category == domain.StatusCategoryCancelled && missedStatusID == uuid.Nil {
			missedStatusID = st.ID
		}
	}
	if doneStatusID == uuid.Nil {
		slog.Warn("recurring: SupersedeRecurringInstances no done status for project", "project_id", openTasks[0].ProjectID)
		return 0, 0, nil
	}
	for _, task := range openTasks {
		hadWork, workErr := s.instanceHadRealWork(ctx, task)
		if workErr != nil {
			slog.Warn("recurring: SupersedeRecurringInstances evidence check failed, closing as done", "task_id", task.ID, "error", workErr)
			hadWork = true // fail open toward the pre-fix behavior on evidence-check error
		}
		targetStatusID := doneStatusID
		asMissed := false
		if !hadWork {
			if missedStatusID != uuid.Nil {
				targetStatusID = missedStatusID
				asMissed = true
			} else {
				slog.Warn("recurring: SupersedeRecurringInstances no cancelled status, closing as done", "task_id", task.ID, "project_id", task.ProjectID)
			}
		}
		if moveErr := s.MoveTask(ctx, task.ID, MoveTaskInput{StatusID: &targetStatusID}); moveErr != nil {
			slog.Warn("recurring: SupersedeRecurringInstances failed to close task", "task_id", task.ID, "error", moveErr)
			continue
		}
		if asMissed {
			missed++
		} else {
			worked++
		}
	}
	return worked, missed, nil
}

// FindOpenRecurringInstance returns the oldest non-terminal instance of scheduleID,
// or nil if every instance has already reached done/cancelled. Reuses the same
// query SupersedeRecurringInstances closes from — ListOpenByRecurringScheduleID
// orders oldest-first, so with exceptTaskID=uuid.Nil (no task to exclude — this
// runs BEFORE any new instance would exist) the first row is the one instance
// runOneSchedule should repeat onto rather than orphan behind a new sibling.
func (s *taskService) FindOpenRecurringInstance(ctx context.Context, scheduleID uuid.UUID) (*domain.Task, error) {
	open, err := s.taskRepo.ListOpenByRecurringScheduleID(ctx, scheduleID, uuid.Nil)
	if err != nil {
		return nil, fmt.Errorf("FindOpenRecurringInstance: %w", err)
	}
	if len(open) == 0 {
		return nil, nil
	}
	return &open[0], nil
}

// repeatCommentPrefix marks a RepeatOpenInstance system comment. Counting prior
// comments with this prefix (rather than a persisted counter column) is what
// lets N survive across ticks with no schema change — the count only ever grows
// while the instance stays open, and resets naturally once it closes and a
// fresh instance starts its own history.
const repeatCommentPrefix = "🔁 Repeat "

// legacyRepeatCommentPrefix is the Russian prefix the same comments carried before
// they were translated; instances opened earlier still hold comments with it.
const legacyRepeatCommentPrefix = "🔁 Повтор "

// RepeatOpenInstance posts a "🔁 Repeat N" comment on taskID and bumps its
// updated_at, in place of creating a new recurring-schedule instance. See the
// interface doc comment for why this exists.
func (s *taskService) RepeatOpenInstance(ctx context.Context, taskID uuid.UUID) error {
	if s.commentRepo == nil {
		return nil
	}

	n := 1
	page, err := s.commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{IncludeInternal: true}, pagination.Params{PageSize: 200})
	if err != nil {
		slog.Warn("recurring: RepeatOpenInstance ListByTask failed, defaulting to Repeat 1", "task_id", taskID, "error", err)
	} else {
		for _, c := range page.Items {
			if isRepeatInstanceComment(&c) {
				n++
			}
		}
	}

	now := timeNow()
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       taskID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeRecurringRepeat),
		SystemParams: SysParamsJSON(map[string]any{"n": n}),
		Body: fmt.Sprintf("%s%d: the schedule fired again but this instance is not closed yet — no new card was created.",
			repeatCommentPrefix, n),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		return fmt.Errorf("RepeatOpenInstance: create comment on task %s: %w", taskID, err)
	}

	if err := s.taskRepo.TouchUpdatedAt(ctx, taskID); err != nil {
		return fmt.Errorf("RepeatOpenInstance: touch updated_at on task %s: %w", taskID, err)
	}
	return nil
}

// instanceHadRealWork reports whether a recurring-schedule instance received
// real work before being superseded: an artifact, a VCS link, or at least one
// comment that isn't an exact duplicate of the others (the signature left by
// an automated nudge reposting the same idle-lane line on a timer).
func (s *taskService) instanceHadRealWork(ctx context.Context, task domain.Task) (bool, error) {
	if task.ArtifactCount > 0 || task.VCSLinkCount > 0 {
		return true, nil
	}
	if s.commentRepo == nil {
		return false, nil
	}
	return s.commentRepo.HasSubstantiveComment(ctx, task.ID)
}

// ArmHumanGate is the ONE arming path. Everything a reader needs in
// order to know the card is waiting on a human — and on whom, for what, and what happens
// if nobody answers — is written here, on the task, so no client has to re-derive it by
// grepping comment text. That re-derivation existed in 21 places across the fleet and was
// the direct cause of the phantom-gate class, where one driver read another
// driver's instructional boilerplate back as a raised blocker.
//
// Returns *domain.ArmHumanGateValidationError (mapped to 422 by the handler) when
// gate_author is missing, or when recommended_default is missing on an API-sourced arm.
// A marker-sourced arm with no stated default is allowed through — see
// domain.ArmHumanGateSourceMarker for why refusing it there would be worse than the
// bug — but no longer arms with the field left NULL: it is auto-filled with
// domain.DefaultMarkerRecommendedDefault (task 1.4b) so the gate still gets
// a computed gate_deadline and can be resolved by a clock, not only by a human finding
// it. The fill is reported twice — the pre-existing log line, and (new) a task comment
// via postMarkerDefaultAppliedComment, addressed to the gate's own author, once the arm
// has actually landed.
func (s *taskService) ArmHumanGate(ctx context.Context, in domain.ArmHumanGateInput) error {
	in = in.Normalized()
	if err := in.Validate(); err != nil {
		return err
	}
	autoFilledDefault := in.Source == domain.ArmHumanGateSourceMarker && in.RecommendedDefault == ""
	if autoFilledDefault {
		slog.Warn("human gate: Blocking marker armed with no recommended_default, applying system default",
			"task_id", in.TaskID,
			"author_type", in.AuthorType,
			"author_id", in.Author,
		)
		in.RecommendedDefault = domain.DefaultMarkerRecommendedDefault
	}

	// Ownership-takeover guard. This SQL overwrites gate_author
	// unconditionally, re-arm included — which was harmless while gate_author decided
	// nothing, and stops being harmless the moment the recorded author may clear the
	// gate with its own key. Without this, "take over someone else's gate" is two calls:
	// POST /human-gate to become its author, then DELETE to release it. That would hand
	// agents a key to a USER-armed gate through the back door, which is precisely the
	// control this whole card is protecting.
	//
	// Scoped to API arms only. A marker arm must never be refused: it is a live ask
	// arriving through a channel we do not control, refusing it is SILENT to its author
	// and it needs no guard anyway — a marker-armed gate is
	// released by the marker scan, which reads the thread, not gate_author.
	//
	// Fail-closed on a read error, unlike the disposable guard just below: an API arm is
	// refused LOUDLY (the caller sees the error and can retry), so "could not verify" is
	// cheap here and a slipped takeover is not.
	if in.Source == domain.ArmHumanGateSourceAPI {
		existing, err := s.taskRepo.GetByID(ctx, in.TaskID)
		if err != nil {
			return err
		}
		if existing != nil && existing.HumanGate &&
			existing.GateAuthor != nil && *existing.GateAuthor != uuid.Nil &&
			*existing.GateAuthor != in.Author {
			return &domain.ArmHumanGateValidationError{
				Field: "gate_author",
				Message: "task already carries a live gate armed by somebody else — re-arming " +
					"would transfer its authorship to you, and with it the right to clear it. " +
					"Answer the existing ask instead (POST /api/v1/tasks/{task_id}/" +
					"human-gate-decisions), or raise yours on a separate task",
			}
		}
	}

	// Disposable-task guard. A HARD gate on a throwaway/probe card
	// waits forever for a human who is never coming back to it — soft is fine (it
	// self-releases on the default-on-timeout sweep instead of sitting in the queue).
	//
	// Same asymmetry as the recommended_default check above, for the same reason: an
	// API-sourced arm is a program we can fix, so it is refused loudly (422) and the
	// caller can retry with class=soft. A marker-sourced arm is a live human ask
	// arriving through a channel we do not control — refusing it would drop the ask
	// silently for its author (the exact failure class an internal ticket exist to
	// prevent), so it is downgraded to soft instead of refused.
	if in.Class == domain.HumanGateClassHard {
		if task, err := s.taskRepo.GetByID(ctx, in.TaskID); err == nil && task != nil {
			if marker, disposable := isDisposableGateTarget(task); disposable {
				if in.Source == domain.ArmHumanGateSourceAPI {
					return &domain.ArmHumanGateValidationError{
						Field: "class",
						Message: "task is marked disposable (" + marker + ") — a hard human_gate " +
							"on it would wait forever for a human who is never revisiting this card; " +
							"use class=soft instead, or don't gate a throwaway task at all",
					}
				}
				slog.Info("human gate: disposable task Blocking marker downgraded hard to soft", "task_id", in.TaskID, "marker", marker)
				in.Class = domain.HumanGateClassSoft
			}
		}
	}

	// Predicate gate. Evaluated BEFORE the write, and its refusal is
	// returned instead of arming — the audit found 40-45% of asks to the owner were
	// decidable from a rule already written down.
	outcome := domain.GatePredicateAllowed
	if in.Predicate != nil {
		outcome = in.Predicate.Decide()
	}

	// Record the evaluation regardless of outcome. Refusals alone have no denominator:
	// a count of "times the guard fired" reads identically whether it is preventing
	// everything or nothing (the measurement trap in
	// [[count-of-events-is-not-a-measure-of-a-guard]]).
	s.recordGatePredicate(ctx, in, outcome)

	if outcome != domain.GatePredicateAllowed {
		return &domain.ArmHumanGateValidationError{
			Field:   "predicate",
			Message: outcome.RefusalMessage(),
		}
	}

	if err := s.taskRepo.ArmHumanGate(ctx, in); err != nil {
		return err
	}

	if autoFilledDefault {
		s.postMarkerDefaultAppliedComment(ctx, in)
	}
	if in.Source == domain.ArmHumanGateSourceAPI {
		s.postAPIArmHintComment(ctx, in.TaskID)
	}
	return nil
}

// postAPIArmHintComment tells the human, at the moment the gate goes up, which door
// lifts it. An API/button-armed gate leaves no "❓ Blocking" comment, so a reply in
// the thread does not release it; the person reading the card has
// to hear that BEFORE replying, not discover it from silence. Best-effort.
func (s *taskService) postAPIArmHintComment(ctx context.Context, taskID uuid.UUID) {
	if s.commentRepo == nil {
		return
	}
	now := timeNow()
	sysComment := &domain.Comment{
		ID:         uuid.New(),
		TaskID:     taskID,
		AuthorID:   systemActorID,
		AuthorType: domain.ActorTypeSystem,
		SystemCode: SysCodePtr(SysCodeAPIArmHint),
		Body: "🤖 Auto: human_gate was raised through the API/button — " + endpointGateHintMarker +
			" \"Clear gate\" on the card (agent — clear_human_gate), a comment reply does not lift it.",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create API-arm hint failed", "task_id", taskID, "error", err)
	}
}

// postMarkerDefaultAppliedComment tells the gate's own author, on the task itself, that
// their marker armed the gate with no stated recommended_default and the system default
// (domain.DefaultMarkerRecommendedDefault) was applied in its place (task 1.4b,
// an internal ticket) — the log line ArmHumanGate already writes reaches nobody in practice.
// Best-effort like postAssigneeChangeComment: a comment-post failure must never unwind
// the arm that already happened, only be logged loudly.
//
// Reads the just-armed row back rather than recomputing gate_deadline itself: that math
// (armed_at old-on-rearm/NOW()-on-first-arm + the CONFIGURED window, never for a gate
// with no default) lives in exactly one place, TaskRepo.ArmHumanGate's SQL — a second
// implementation here could silently drift from the one that actually wrote the column.
func (s *taskService) postMarkerDefaultAppliedComment(ctx context.Context, in domain.ArmHumanGateInput) {
	if s.commentRepo == nil {
		return
	}
	task, err := s.taskRepo.GetByID(ctx, in.TaskID)
	if err != nil || task == nil {
		slog.Warn("human gate: task lookup after auto-filling recommended_default failed", "task_id", in.TaskID, "error", err)
		return
	}

	deadlineText := "—"
	if task.GateDeadline != nil {
		deadlineText = task.GateDeadline.Format(time.RFC3339)
	}
	now := timeNow()
	body := fmt.Sprintf(
		"⚠️ Gate armed by a marker without an explicit `recommended_default` — the system default was applied:\n"+
			"\"%s\", deadline %s.\nWhen the deadline passes the default is applied automatically.\n"+
			"An explicit default next time avoids this: a `Default: <text>` line in the marker.",
		domain.DefaultMarkerRecommendedDefault, deadlineText,
	)
	if task.HumanGateClass == domain.HumanGateClassHard {
		// A hard gate never auto-applies, so quoting the default
		// reads as an automatic decision and a human believed the question closed.
		body = fmt.Sprintf(
			"⏸ Gate armed, hard class: nothing is applied automatically, the question waits for a human answer (the %s deadline is only for escalation).\n"+
				"The recommended option is not imposed on the answerer — they reply with one word or their own decision.",
			deadlineText,
		)
	}
	armCode := SysCodeGateArmedDefault
	if task.HumanGateClass == domain.HumanGateClassHard {
		armCode = SysCodeGateArmedHard
	}
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(armCode),
		SystemParams: SysParamsJSON(map[string]any{"deadline": deadlineText, "default": domain.DefaultMarkerRecommendedDefault}),
		Body:         body,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create default-applied notice failed", "task_id", task.ID, "error", err)
		return
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}

// recordGatePredicate appends one evaluation to gate_predicate_log. Best-effort by
// design: a logging failure must never turn into a failure to ENFORCE, nor into an arm
// that should have been refused. Failures are logged loudly instead of swallowed, so a
// silently empty table is distinguishable from a genuinely quiet one when the two-week
// ratio is read.
func (s *taskService) recordGatePredicate(ctx context.Context, in domain.ArmHumanGateInput, outcome domain.GatePredicateOutcome) {
	if s.gatePredicateLog == nil {
		return
	}
	p := in.Predicate
	if p == nil {
		// Marker-sourced arms carry no predicate (see ArmHumanGateInput.Predicate).
		// Recorded anyway, with the answers false and the reasons naming their own
		// absence, so marker and API populations can be separated when reading the
		// ratio rather than silently averaged together.
		p = &domain.GateArmPredicate{
			CredentialReason: "(not stated: armed from a Blocking marker)",
			ReversibleReason: "(not stated: armed from a Blocking marker)",
			BlockedReason:    "(not stated: armed from a Blocking marker)",
			CustomerReason:   "(not stated: armed from a Blocking marker)",
		}
	}
	entry := &domain.GatePredicateLogEntry{
		ID:                 uuid.New(),
		TaskID:             in.TaskID,
		ActorID:            in.Author,
		ActorType:          in.AuthorType,
		Outcome:            outcome,
		CredentialExists:   p.CredentialExists,
		Reversible:         p.Reversible,
		BlockedByOtherTask: p.BlockedByOtherTask,
		CustomerVisibleNow: p.CustomerVisibleNow,
		CredentialReason:   p.CredentialReason,
		ReversibleReason:   p.ReversibleReason,
		BlockedReason:      p.BlockedReason,
		CustomerReason:     p.CustomerReason,
		Source:             in.Source,
		CreatedAt:          timeNow(),
	}
	if err := s.gatePredicateLog.Record(ctx, entry); err != nil {
		slog.Warn("human gate: gate_predicate_log record failed", "task_id", in.TaskID, "outcome", outcome, "error", err)
	}
}

// ClearHumanGate releases the gate. The ask metadata (author, reason, recommended
// default, deadline, class) is dropped with it — those fields describe a LIVE question,
// and leaving them on a released task would be residue every reader has to learn to
// ignore. The history stays in the marker comment and in human_gate_decisions.
func (s *taskService) ClearHumanGate(ctx context.Context, taskID uuid.UUID) error {
	return s.SetHumanGate(ctx, taskID, false)
}

// ErrHumanGateAnswerScope refuses a gate release by a personal API token that
// lacks the human_gate:answer scope.
var ErrHumanGateAnswerScope = apierror.Forbidden("personal API token lacks the human_gate:answer scope")

// SetHumanGate arms (value=true) or clears (value=false) the sticky human-gate flag.
//
// Deprecated for ARMING: it leaves the gate authorless, with no reason and no default,
// which is the state an internal ticket exists to eliminate. Use ArmHumanGate to arm and
// ClearHumanGate to release. Kept because the release paths (releaseHumanGate, the
// withdrawal path, the soft-timeout sweep, PATCH {human_gate:false}) legitimately pass
// false, and because the raw PATCH/UI arm has no author to attribute by construction.
func (s *taskService) SetHumanGate(ctx context.Context, taskID uuid.UUID, value bool) error {
	// Only a real true -> false transition returns a triage card to todo: clearing an
	// already-clear gate (a repeated button press, a stray DELETE) must not touch a card
	// that was parked in triage for some other reason.
	var prevGated *domain.Task
	if !value {
		// Every release path (DELETE, PATCH, decision, comment auto-release)
		// funnels here: a personal API token without human_gate:answer must not
		// lift a gate through any of them. Fail closed on a read error.
		if actorctx.IsUserPAT(ctx) && !actorctx.CanAnswerHumanGate(ctx) {
			prev, err := s.taskRepo.GetByID(ctx, taskID)
			if err != nil || prev == nil || prev.HumanGate {
				return ErrHumanGateAnswerScope
			}
		}
		if prev, err := s.taskRepo.GetByID(ctx, taskID); err == nil && prev != nil && prev.HumanGate {
			// Snapshot: the repository wipes gate_author on release, and the hand-back
			// below needs to know who asked.
			snap := *prev
			prevGated = &snap
		}
	}
	if err := s.taskRepo.SetHumanGate(ctx, taskID, value); err != nil {
		return err
	}
	if prevGated != nil {
		s.afterGateClear(ctx, prevGated)
	}
	return nil
}

// SetHumanGateClass classifies the task's human_gate as hard or soft. See
// domain.HumanGateClass.
func (s *taskService) SetHumanGateClass(ctx context.Context, taskID uuid.UUID, class domain.HumanGateClass) error {
	return s.taskRepo.SetHumanGateClass(ctx, taskID, class)
}

// TriageEntryGate exposes passesTriageEntryGate (triage_entry.go) through the
// TaskService interface so callers outside this package — enforceBlockingTriage
// in comment_service.go, specifically — can decide whether to attempt a triage
// move or route around a doomed one without duplicating the config read.
func (s *taskService) TriageEntryGate(ctx context.Context, task *domain.Task) (ok, strict bool) {
	return s.passesTriageEntryGate(ctx, task)
}

// TriageEntryStrict exposes midPipelineConfig(...).TriageStrict() through the
// TaskService interface. See the interface doc for why this project-scoped,
// task-less form exists alongside TriageEntryGate.
func (s *taskService) TriageEntryStrict(ctx context.Context, projectID uuid.UUID) bool {
	return s.midPipelineConfig(ctx, projectID).TriageStrict()
}

// TriageParkDueHours exposes midPipelineConfig(...).TriageParkDue() through the
// TaskService interface, for the same caller as TriageEntryStrict.
func (s *taskService) TriageParkDueHours(ctx context.Context, projectID uuid.UUID) int {
	return s.midPipelineConfig(ctx, projectID).TriageParkDue()
}
