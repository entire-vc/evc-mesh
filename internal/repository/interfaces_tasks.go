package repository

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// CustomFieldFilter defines filter conditions for a single custom field.
type CustomFieldFilter struct {
	Eq    interface{} // exact equality: custom_fields->>'slug' = value
	Gte   *float64    // numeric >=
	Lte   *float64    // numeric <=
	In    []string    // value in set
	IsSet *bool       // whether the field key exists in the JSONB
}

// TaskFilter defines filtering options for listing tasks.
type TaskFilter struct {
	StatusIDs      []uuid.UUID
	StatusCategory *domain.StatusCategory // filter by status category via join on task_statuses
	AssigneeID     *uuid.UUID
	AssigneeType   *domain.AssigneeType
	Priority       *domain.Priority
	ParentTaskID   *uuid.UUID
	Labels         []string
	Search         string
	HasDueDate     *bool
	HumanGate      *bool
	// RuntimeKind keeps tasks whose effective runtime_state has this kind. For
	// `working` that includes cards with no stored state but a live checkout.
	RuntimeKind  *domain.RuntimeKind
	CustomFields map[string]CustomFieldFilter // key = field slug
}

// AssigneeTaskFilter narrows the principal's own task feed (GET /agents/me/tasks
// and its long-poll twin).
//
// These three used to be applied — or not applied at all — AFTER the whole feed
// had been read out of Postgres and marshalled into Go: the repository returned
// every task carrying the principal's id (836 rows / ~1 MB for one real agent),
// and the handler then dropped the ones whose status category did not match. A
// request that answered with an empty array cost exactly as much as one that
// answered with everything. Putting them in the SQL is the whole point of the
// type; nothing here is a convenience.
type AssigneeTaskFilter struct {
	// StatusCategory keeps only tasks whose status belongs to this category.
	StatusCategory *domain.StatusCategory
	// StatusCategories keeps tasks whose status belongs to any of these
	// categories (?status_category=todo,review,...). Set only when the caller
	// named two or more; a single category stays in StatusCategory. One request
	// instead of one per category is what keeps a many-agent poller off the DB.
	StatusCategories []domain.StatusCategory
	// ProjectID keeps only tasks in one project.
	ProjectID *uuid.UUID
	// Limit caps the number of rows returned. 0 means no limit — the feed is how
	// an agent discovers work, so truncation is opt-in and always reported back
	// via the total the call returns.
	Limit int
}

// TaskRepository manages persistence for tasks.
// TaskBatchMover moves a set of connected tasks into another project in one
// transaction, under the completion graph lock, with the guard's atomic-move
// flag set only for the duration of the project UPDATE.
type TaskBatchMover interface {
	MoveBatchToProject(ctx context.Context, in domain.MoveBatchInput) (*domain.MoveBatchResult, error)
}

type TaskRepository interface {
	// Create inserts task and — atomically, in the same DB transaction — the
	// task.created activity log entry describing it, when activity is non-nil.
	// Real service call sites (task_service.go) always build and pass a real
	// entry: a task created without its audit event silently understated every
	// journal-coverage guarantee the product makes (measured: 314/3709 system-
	// created tasks over 30 days lost their event to a post-commit, unguarded,
	// non-retried write). If the activity insert fails, the whole
	// transaction rolls back — the task and its creation event commit together
	// or not at all. activity == nil is only for callers (test fixtures) that
	// have no workspace context to build a real entry from and don't care about
	// the audit trail for their scenario.
	Create(ctx context.Context, task *domain.Task, activity *domain.ActivityLog) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error)
	// GetByShortID resolves the first task whose UUID starts with the given hex prefix.
	// prefix must be 6–12 hex chars. Returns apierror.NotFound if no match, apierror.BadRequest if ambiguous.
	GetByShortID(ctx context.Context, prefix string) (*domain.Task, error)
	Update(ctx context.Context, task *domain.Task) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, projectID uuid.UUID, filter TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error)
	// Search searches tasks across all projects in a workspace by text query.
	Search(ctx context.Context, workspaceID uuid.UUID, filter TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error)
	// ListByAssignee is workspace-scoped by contract: see the implementation for why
	// the predicate is mandatory rather than a filter.
	//
	// Returns the matching page and the TOTAL number of matches, so a caller that
	// asked for a limit can tell a full answer from a truncated one. With
	// filter.Limit == 0 there is no truncation and total equals len(tasks).
	ListByAssignee(ctx context.Context, workspaceID, assigneeID uuid.UUID, assigneeType domain.AssigneeType, filter AssigneeTaskFilter) (tasks []domain.Task, total int, err error)
	// ListByUserActive returns tasks assigned to a user in a workspace, excluding done/cancelled categories.
	ListByUserActive(ctx context.Context, workspaceID, userID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error)
	ListSubtasks(ctx context.Context, parentTaskID uuid.UUID) ([]domain.Task, error)
	CountByStatus(ctx context.Context, projectID uuid.UUID) (map[uuid.UUID]int, error)
	CountByStatusCategory(ctx context.Context, projectID uuid.UUID) (map[domain.StatusCategory]int, error)
	ListByStatusCategory(ctx context.Context, workspaceID uuid.UUID, category domain.StatusCategory, pg pagination.Params) (*pagination.Page[domain.Task], error)
	// ListAllBacklogTasks returns every non-deleted task currently in a backlog-category
	// status, across ALL workspaces — global by design, mirroring FindDueBacklogTasks
	// rather than the workspace-scoped ListByStatusCategory. Used by
	// BacklogPromotionAdvisoryService, which must see every backlog card
	// the way <ops-repo>/scripts/mesh-intake-sweep.py does (full visibility under its own agent
	// key), not one caller's workspace.
	ListAllBacklogTasks(ctx context.Context) ([]domain.Task, error)
	// AtomicCheckout acquires an exclusive application-level lock on the task for the
	// given agent. Returns ErrCheckoutConflict if locked by another non-expired agent.
	AtomicCheckout(ctx context.Context, taskID, agentID, token uuid.UUID, expiresAt time.Time) error
	AcquireCheckout(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time, domain.CheckoutScope) (*domain.CheckoutLease, error)
	CompareReleaseCheckout(context.Context, uuid.UUID, domain.CheckoutExpectation) (*domain.CheckoutLease, error)
	ExtendScopedCheckout(context.Context, uuid.UUID, domain.CheckoutExpectation, time.Time) (*domain.CheckoutLease, error)
	// ReleaseCheckout clears the checkout fields. Returns ErrInvalidCheckoutToken when
	// the provided token does not match.
	ReleaseCheckout(ctx context.Context, taskID, token uuid.UUID) error
	// ExtendCheckout extends the checkout deadline. Returns ErrInvalidCheckoutToken when
	// the provided token does not match or the checkout has already expired.
	ExtendCheckout(ctx context.Context, taskID, token uuid.UUID, newExpires time.Time) error
	// ExtendCheckoutsOnHeartbeat pushes checkout_expires forward, by each
	// project's own mid_pipeline.heartbeat_checkout_extend_minutes (default 30),
	// for every live checkout the given agent currently holds in a project that
	// has mid_pipeline.heartbeat_extends_checkout enabled. Ownership-verified by
	// checked_out_by = agentID, not a checkout token — heartbeat authenticates
	// the agent itself, not any one specific checkout. Returns the number of
	// checkouts extended (0 is a normal, non-error outcome: the agent may hold
	// no checkout, or hold one in a project that has not opted in).
	ExtendCheckoutsOnHeartbeat(ctx context.Context, agentID uuid.UUID) (int64, error)
	// ForceReleaseCheckout clears the checkout fields without token verification.
	// Used by the service layer for auto-release on terminal status transitions
	// and for admin force-unlock. Returns nil even when no checkout was held.
	ForceReleaseCheckout(ctx context.Context, taskID uuid.UUID) error
	// ReleaseExpiredCheckouts clears checkout fields on all tasks whose
	// checkout_expires has passed. Returns the number of locks released.
	// Called by the background reaper goroutine in cmd/api/main.go.
	ReleaseExpiredCheckouts(ctx context.Context) (int64, error)
	// FindExpiredInProgressCheckouts returns tasks whose checkout_expires is in the
	// past and whose status category is in_progress. These tasks have an expired
	// lease and are candidates for auto-return to todo by the lease reaper.
	FindExpiredInProgressCheckouts(ctx context.Context) ([]domain.Task, error)
	// FindStaleUnleasedInProgress returns tasks in the in_progress category that
	// hold NO checkout at all and have not been touched for olderThan.
	//
	// This is the blind spot of FindExpiredInProgressCheckouts, which requires a
	// non-null checkout_expires: a task whose lease is gone rather than expired is
	// invisible to it, and equally invisible to the agent feed (which polls
	// status_category=todo). Nothing returns such a task to circulation, so it sits
	// in_progress indefinitely — measured at 245h on prod.
	FindStaleUnleasedInProgress(ctx context.Context, olderThan time.Duration) ([]domain.Task, error)
	// FindDueBacklogTasks returns every task in a "backlog" category status whose
	// due_date has passed, whatever its labels. These are CANDIDATES for
	// auto-promotion back to "todo"; the promotion sweeper applies the guards that
	// decide which of them actually move.
	FindDueBacklogTasks(ctx context.Context) ([]domain.Task, error)
	// MoveToProject atomically reassigns a task to a different project, assigning it
	// the given target status and a new task_number within that project.
	// Returns apierror.NotFound("Task") if the task does not exist or is soft-deleted.
	MoveToProject(ctx context.Context, taskID, targetProjectID, targetStatusID uuid.UUID) error
	// ListOpenByRecurringScheduleID returns non-terminal (not done/cancelled/deleted)
	// tasks belonging to the given recurring schedule, excluding exceptTaskID.
	// Used by SupersedeRecurringInstances to close previous open instances.
	ListOpenByRecurringScheduleID(ctx context.Context, scheduleID, exceptTaskID uuid.UUID) ([]domain.Task, error)
	// TouchUpdatedAt bumps updated_at to now() without touching any other column.
	// Used when a recurring tick repeats onto a still-open previous instance instead
	// of creating a sibling (RepeatOpenInstance) — the comment alone doesn't move
	// the task's own updated_at, and a single-column update avoids the fetch/blind-
	// overwrite race a full Update(task) round-trip would risk.
	TouchUpdatedAt(ctx context.Context, id uuid.UUID) error
	// SetHumanGate atomically sets the human_gate sticky flag without touching other fields.
	// Pass true to arm the gate, false to clear it (human sign-off received). Arming also
	// stamps human_gate_armed_at = now() and leaves human_gate_class untouched (whatever
	// SetHumanGateClass most recently set, default 'hard'); clearing resets
	// human_gate_class back to 'hard' — fail-closed, so a class configured for one ask
	// never silently carries over onto the task's next, unrelated ask.
	// ArmHumanGate arms the gate and writes the full ask (author, reason,
	// recommended default, deadline, class) in ONE statement. The only supported
	// way to arm a gate — SetHumanGate(true) survives for legacy callers but leaves
	// the gate authorless. Re-arming an already-armed gate refreshes the ask without
	// resetting human_gate_armed_at (so a repeat ping cannot keep a soft gate alive).
	ArmHumanGate(ctx context.Context, in domain.ArmHumanGateInput) error
	SetHumanGate(ctx context.Context, taskID uuid.UUID, value bool) error
	// SetHumanGateClass classifies the task's (currently armed or next) human_gate as
	// domain.HumanGateClassHard (never timed out) or domain.HumanGateClassSoft (eligible
	// for FindSoftTimedOutGates once armed past the sweep's window). Mechanism-only:
	// nothing in the arm/release path calls this on its own — see contract §5.
	SetHumanGateClass(ctx context.Context, taskID uuid.UUID, class domain.HumanGateClass) error
	// FindSoftTimedOutGates returns armed, soft-classified gates whose
	// human_gate_armed_at is at or before cutoff. A hard-classified gate is excluded by
	// the human_gate_class predicate itself, never by cutoff — passing an arbitrarily
	// far-future cutoff still cannot select one (see task_repo_human_gate_class_db_test.go).
	// A gate with a gate_deadline set is EXCLUDED here regardless of class or age — it
	// is owned end to end by FindExpiredDefaultGates instead; see that
	// method's doc for why the two must not both act on the same row.
	FindSoftTimedOutGates(ctx context.Context, cutoff time.Time) ([]domain.HumanGateSoftTimeoutCandidate, error)
	// FindExpiredDefaultGates returns armed, non-hard gates whose gate_deadline is at or
	// before now AND which carry a non-empty recommended_default — the default-on-timeout
	// sweep applies each one's own stated fallback and records it as a
	// decision. A hard-classified gate is excluded by the class predicate itself, and a
	// gate with no stated default never reaches here because it never had a gate_deadline
	// computed for it in the first place (see ArmHumanGate).
	FindExpiredDefaultGates(ctx context.Context, now time.Time) ([]domain.HumanGateDefaultTimeoutCandidate, error)
	// SetShipped atomically sets the is_shipped flag. Pass true to mark the task as
	// terminally shipped; false to clear the flag (unship).
	SetShipped(ctx context.Context, taskID uuid.UUID, value bool) error
	// SetDodCheck upserts a single named gate entry in the task's dod_checks JSONB column.
	// status must be "pending", "pass", or "fail". reporter identifies the caller.
	SetDodCheck(ctx context.Context, taskID uuid.UUID, gateName, status, reporter string) error
	// SetRuntimeState stores the (already normalized) runtime state; nil clears it.
	// Touches only runtime_state — not updated_at/version, so it never races a PATCH.
	SetRuntimeState(ctx context.Context, taskID uuid.UUID, state *domain.RuntimeState) error
}

// TaskStatusRepository manages persistence for task statuses.
type TaskStatusRepository interface {
	Create(ctx context.Context, status *domain.TaskStatus) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error)
	Update(ctx context.Context, status *domain.TaskStatus, defaultChange ...bool) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error)
	GetDefaultForProject(ctx context.Context, projectID uuid.UUID) (*domain.TaskStatus, error)
	Reorder(ctx context.Context, projectID uuid.UUID, statusIDs []uuid.UUID) error
}

// TaskDependencyRepository manages persistence for task dependencies.
type TaskDependencyRepository interface {
	Create(ctx context.Context, dep *domain.TaskDependency) error
	// GetByID returns the dependency, or (nil, nil) when it does not exist.
	// Deleting an is_child_of edge has to undo the parent_task_id it set, and
	// that needs the edge's type and endpoints before the row goes away.
	GetByID(ctx context.Context, id uuid.UUID) (*domain.TaskDependency, error)
	Delete(ctx context.Context, id uuid.UUID) error
	// DeleteIfGeneration deletes the edge only when it hangs off taskID and is
	// still at generation gen: the predicate is part of the DELETE, not a prior
	// read. No such edge for taskID -> apierror NotFound; the edge exists with
	// another generation -> domain.ErrStaleDependencyGeneration, nothing is
	// deleted and no trigger runs.
	DeleteIfGeneration(ctx context.Context, taskID, id uuid.UUID, gen int64) error
	// DeleteIfOwned is DeleteIfGeneration that also requires the edge to be
	// owned by the typed wait ownerWaitID, in the same DELETE. An edge with no
	// owner or another owner -> domain.ErrStaleDependencyGeneration.
	DeleteIfOwned(ctx context.Context, taskID, id uuid.UUID, gen int64, ownerWaitID uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error)
	ListDependents(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error)
	// HasActiveAgentWaiters reports unresolved agent waits and open agent tasks that
	// would be held by a blocks edge with the given target status category.
	HasActiveAgentWaiters(ctx context.Context, targetID uuid.UUID, targetCategory domain.StatusCategory) (bool, error)
	Exists(ctx context.Context, taskID, dependsOnTaskID uuid.UUID) (bool, error)
	// UpdateCondition sets the edge's condition, evidence and met-time and
	// returns the stored row, or (nil, nil) when the edge does not exist.
	UpdateCondition(ctx context.Context, id uuid.UUID, upd domain.DependencyConditionUpdate) (*domain.TaskDependency, error)
	// DeployedTasks returns the subset of taskIDs with a VCS link that records a
	// deploy (metadata.deployed with sha and at) — the "deployed" input of
	// domain.TaskDependency.Released.
	DeployedTasks(ctx context.Context, taskIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// ClosedFollowUpReopenWindow is the storm-limit window the whole mechanism
// must agree on: the service's read-side check (skip the reopen after ≥3
// reopens inside this window) and TryReopen's SQL CASE (reset the counter
// when the last reopen is older than the window) are two ends of one
// mechanism. It lives here because both sides already depend on this package,
// and two independent constants would be free to drift apart silently — the
// failure shape being a counter that never resets while the reader thinks it
// expired, or vice versa.
const ClosedFollowUpReopenWindow = 24 * time.Hour

// ClosedFollowUpReopenLimit is the other half of the storm guard: at most
// this many reopens of one root inside ClosedFollowUpReopenWindow. It lives
// beside the window for the same anti-drift reason: the SQL side enforces it
// (TryReopen refuses the limit+1-th increment in the very UPDATE that records
// one) and the service side narrates it to commenters — two copies would be
// free to disagree silently.
const ClosedFollowUpReopenLimit = 3

// ReopenClaim is the record of one storm-limit slot TryReopen took: the id of
// the claim's row in the reopen-claim ledger. Compensation deletes THAT row
// and recomputes the window from the survivors — the count and the anchor
// both (a count-only giveback leaves the window anchored at the failed
// attempt's instant and stretches it over reopens that never delivered, and a
// healthy repeat a day later inherits a half-burned budget, codex-review P2,
// MR !1078, round 5).
//
// The id is a fresh uuid per claim, never a timestamp: two claims inside one
// timestamptz microsecond are still two claims, and a compensation must never
// free a slot that was not ours (round 9). And because every claim has its
// own row, a claim displaced by a later one is still compensable — the
// single-pin-column variant silently leaked its slot into the window (round
// 10).
type ReopenClaim struct {
	ID uuid.UUID
}

// ClosedFollowUpRootRepository persists the identity of a finding the
// closed-card follow-up mechanism routes. The PK on
// (source_task_id, finding_key) is the whole concurrency story: Claim is an
// INSERT ... ON CONFLICT DO NOTHING, so exactly one of N racing claims wins
// and the losers read the winner's root task via Get.
type ClosedFollowUpRootRepository interface {
	// Claim atomically records rootTaskID as THE root for
	// (sourceTaskID, findingKey). Returns claimed=true when this caller won
	// the race and must create the card; claimed=false when a root already
	// exists and the caller must take the repeat branch.
	Claim(ctx context.Context, sourceTaskID uuid.UUID, findingKey string, rootTaskID uuid.UUID, now time.Time) (bool, error)
	// Get returns the root row, or (nil, nil) when this finding has no root yet.
	Get(ctx context.Context, sourceTaskID uuid.UUID, findingKey string) (*domain.ClosedFollowUpRoot, error)
	// TryReopen atomically consumes one of the ClosedFollowUpReopenLimit
	// reopen slots inside the window anchored at last_reopened_at: the same
	// CASE that resets an expired window to 1 also computes the next count,
	// and the limit+1-th increment is refused in the same statement. Under N
	// racing repeats of one finding at most limit slots exist, so the stored
	// count can never exceed the repeats actually delivered — a
	// read-check-record split let every racer pass the check and inflate the
	// counter (codex-review P1, MR !1078). Taking a slot also records the
	// claim's row in the reopen-claim ledger. Returns true with the slot held
	// and its claim id; false with a zero claim when the window is exhausted
	// (or the row is gone).
	TryReopen(ctx context.Context, sourceTaskID uuid.UUID, findingKey string, now time.Time) (bool, ReopenClaim, error)
	// CompensateReopen gives back a reopen slot taken by TryReopen when the
	// reopen it was taken FOR never delivered (the todo lookup, the
	// shipped-flag clear or the move failed afterwards). Deletes the claim's
	// OWN ledger row and recomputes the count and the window anchor from the
	// claims that survive inside the window: every claim is independently
	// compensable (a displaced claim's slot comes back too, round 10), and a
	// compensation can never free a slot that was not ours (round 9). A claim
	// id that no longer exists (double compensation, or Delete took the root)
	// is a clean no-op.
	CompensateReopen(ctx context.Context, sourceTaskID uuid.UUID, findingKey string, claim ReopenClaim) error
	// Delete removes the claim. Compensation for the one failure that must
	// not leave a phantom: the claim won but the card creation failed, so the
	// row would otherwise point at a card that does not exist.
	Delete(ctx context.Context, sourceTaskID uuid.UUID, findingKey string) error
}

// ClosedFollowUpPendingRepository is the visible-failure half of the
// closed-card follow-up mechanism: when a
// finding's delivery cannot complete — the identity store or the root card
// could not be read, the claim written, the card created — the finding is
// parked here for the reconcile job instead of being dropped. The contract's
// rule: a read error is never "dedup clean".
type ClosedFollowUpPendingRepository interface {
	// Enqueue records that comment's finding delivery failed inline.
	// Idempotent on the comment PK; an existing row keeps its attempts — a
	// re-enqueue must never buy the finding a fresh reconcile budget.
	Enqueue(ctx context.Context, p *domain.ClosedFollowUpPending) error
	// ListDue returns pending rows with attempts < maxAttempts, oldest
	// first, at most limit rows: the reconcile job's every-5-minutes batch.
	// A row at or past the budget is listed too while EITHER notice stamp
	// is still NULL (escalated_at / noticed_at) — the notices, not the
	// delivery, are what those rows are retried for, and the row retires
	// only when both have landed.
	ListDue(ctx context.Context, maxAttempts, limit int) ([]domain.ClosedFollowUpPending, error)
	// MarkAttempt records one more failed reconcile attempt and returns the
	// row's new attempts value (the caller escalates to a human when it
	// reaches the max). Atomic increment, not a read-modify-write: two
	// reconciling instances must not lose counts.
	MarkAttempt(ctx context.Context, commentID uuid.UUID, lastErr string) (int, error)
	// MarkEscalated records that the escalation notice has LANDED where a
	// human reads it; only after this does the row leave the due set. A
	// notice that failed to write must stay listed so a later pass retries
	// it — the counter alone must never freeze an untold human out of the
	// queue (codex-review P1, round 3).
	MarkEscalated(ctx context.Context, commentID uuid.UUID, at time.Time) error
	// MarkNoticed records that the park's «не подтверждена» notice has
	// landed on the source card. While it is unset, every reconcile pass
	// that works the row retries the notice — a queued finding its
	// commenter cannot see is a queue, not a delivery (codex-review P1,
	// round 4).
	MarkNoticed(ctx context.Context, commentID uuid.UUID, at time.Time) error
	// ClaimForReconcile atomically leases one row to the calling pass:
	// true when the row was unleased (or its lease expired) and is now
	// held until leaseUntil, false when another pass holds it. The lease
	// is what keeps one finding delivered exactly once across concurrent
	// passes — ListDue carries no lock.
	ClaimForReconcile(ctx context.Context, commentID uuid.UUID, leaseUntil time.Time) (bool, error)
	// ReleaseClaim drops the lease at the end of a pass's row unit — the
	// ONLY release besides the row's delete (progress writes hold the lease
	// to here, so the unit is covered whole; without this call a kept row
	// would wait out the entire TTL and halve its own retry cadence).
	ReleaseClaim(ctx context.Context, commentID uuid.UUID) error
	// Delete removes the row once delivery succeeded (or its comment/source
	// vanished and there is nothing left to deliver).
	Delete(ctx context.Context, commentID uuid.UUID) error
}

// CustomFieldDefinitionRepository manages persistence for custom field definitions.
type CustomFieldDefinitionRepository interface {
	Create(ctx context.Context, field *domain.CustomFieldDefinition) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.CustomFieldDefinition, error)
	Update(ctx context.Context, field *domain.CustomFieldDefinition) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.CustomFieldDefinition, error)
	ListVisibleToAgents(ctx context.Context, projectID uuid.UUID) ([]domain.CustomFieldDefinition, error)
	Reorder(ctx context.Context, projectID uuid.UUID, fieldIDs []uuid.UUID) error
}

// SavedViewRepository manages persistence for saved views.
type SavedViewRepository interface {
	Create(ctx context.Context, view *domain.SavedView) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.SavedView, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateSavedViewInput) (*domain.SavedView, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID, userID uuid.UUID) ([]domain.SavedView, error)
}

// ProjectUpdateRepository manages persistence for project status updates.
type ProjectUpdateRepository interface {
	Create(ctx context.Context, update *domain.ProjectUpdate) error
	List(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ProjectUpdate], error)
	GetLatest(ctx context.Context, projectID uuid.UUID) (*domain.ProjectUpdate, error)
}

// InitiativeRepository manages persistence for initiatives.
type InitiativeRepository interface {
	Create(ctx context.Context, initiative *domain.Initiative) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Initiative, error)
	Update(ctx context.Context, initiative *domain.Initiative) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, workspaceID uuid.UUID) ([]domain.Initiative, error)
	LinkProject(ctx context.Context, initiativeID, projectID uuid.UUID) error
	UnlinkProject(ctx context.Context, initiativeID, projectID uuid.UUID) error
	// ListLinkedProjects returns the linked projects the viewer may open.
	ListLinkedProjects(ctx context.Context, initiativeID uuid.UUID, viewer domain.ProjectViewer) ([]domain.Project, error)
	// Progress counts the tasks of the linked projects the viewer may open:
	// total excludes cancelled, completed is the done category.
	Progress(ctx context.Context, initiativeID uuid.UUID, viewer domain.ProjectViewer) (total, completed int, err error)
	// GetByProjectID returns all initiatives that have the given project linked.
	GetByProjectID(ctx context.Context, projectID uuid.UUID) ([]domain.Initiative, error)
}

// TaskListRevisionRepository reads the per-project task_list_revision counter
// (ADR-0004, dev-docs/adrs/0004-task-list-revision-and-stale-cursor.md). The
// counter itself is incremented entirely by DB triggers (migration
// 20260821004) on writes to tasks/artifacts/vcs_links -- there is
// deliberately no Increment/Bump method here, since no Go code path should
// ever need to bump it directly (a call site that did would race the
// trigger-driven writers and double-count). GetRevision is read-only,
// consumed by the future list_tasks handler (subtask #6, not built here) to
// stamp/validate the `list_revision` pagination field.
type TaskListRevisionRepository interface {
	// GetRevision returns the current revision for projectID, or 0 if no row
	// exists yet (a project created before the backfill ran, or a project with
	// zero tasks/artifacts/vcs_links so far -- both self-heal to a real row on
	// the first trigger-driven bump).
	GetRevision(ctx context.Context, projectID uuid.UUID) (int64, error)
}

// RecurringRepository manages persistence for recurring task schedules.
type RecurringRepository interface {
	Create(ctx context.Context, schedule *domain.RecurringSchedule) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.RecurringSchedule, error)
	Update(ctx context.Context, schedule *domain.RecurringSchedule) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.RecurringSchedule], error)
	// FindDue returns active schedules where next_run_at <= now and (last_triggered_at IS NULL OR last_triggered_at < next_run_at),
	// using SELECT FOR UPDATE SKIP LOCKED for safe concurrent access.
	FindDue(ctx context.Context) ([]domain.RecurringSchedule, error)
	// IncrementInstance atomically sets instance_count, last_triggered_at, and next_run_at in one UPDATE.
	IncrementInstance(ctx context.Context, id uuid.UUID, nextRunAt *time.Time) error
	// AdvanceNextRun updates only next_run_at (without touching instance_count or last_triggered_at).
	// Used on createInstance failure so the poisoned tick is skipped and the schedule doesn't loop every 60s.
	AdvanceNextRun(ctx context.Context, id uuid.UUID, nextRunAt *time.Time) error
	// RecordFailure advances next_run_at past the failing cycle, increments consecutive_failures,
	// and stores the last error message. Prevents infinite 60s retry on a poisoned INSERT.
	RecordFailure(ctx context.Context, id uuid.UUID, nextRunAt *time.Time, errMsg string) error
	// Quarantine marks a schedule inactive (is_active=false, quarantined_at=NOW()).
	// Called after consecutive_failures reaches the configured threshold.
	Quarantine(ctx context.Context, id uuid.UUID) error
	// ResetConsecutiveFailures clears the failure counter and last_error after a successful instance creation.
	ResetConsecutiveFailures(ctx context.Context, id uuid.UUID) error
	// RecordMissedOutcome increments consecutive_missed_outcomes and stamps last_missed_at,
	// returning the post-increment count. Called when a rollover supersedes an instance
	// that received no real work (separate pathology from RecordFailure/createInstance erroring).
	RecordMissedOutcome(ctx context.Context, id uuid.UUID) (int, error)
	// ResetConsecutiveMissedOutcomes clears the missed-outcome counter after a rollover
	// finds at least one superseded instance that had real work.
	ResetConsecutiveMissedOutcomes(ctx context.Context, id uuid.UUID) error
	// GetInstanceHistory returns lightweight summaries for all task instances of a schedule.
	GetInstanceHistory(ctx context.Context, scheduleID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.RecurringInstanceSummary], error)
}

// TaskTemplateRepository manages persistence for reusable task templates.
type TaskTemplateRepository interface {
	Create(ctx context.Context, tmpl *domain.TaskTemplate) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.TaskTemplate, error)
	List(ctx context.Context, projectID uuid.UUID) ([]domain.TaskTemplate, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateTemplateInput) (*domain.TaskTemplate, error)
	Delete(ctx context.Context, id uuid.UUID) error
}

// AutoTransitionRuleRepository manages persistence for auto-transition rules.
type AutoTransitionRuleRepository interface {
	List(ctx context.Context, projectID uuid.UUID) ([]domain.AutoTransitionRule, error)
	Get(ctx context.Context, id uuid.UUID) (*domain.AutoTransitionRule, error)
	Create(ctx context.Context, rule *domain.AutoTransitionRule) error
	Update(ctx context.Context, rule *domain.AutoTransitionRule) error
	Delete(ctx context.Context, id uuid.UUID) error
}

// TaskExternalRefRepository manages task_external_refs.
type TaskExternalRefRepository interface {
	// Get returns the binding of a task, nil when there is none.
	Get(ctx context.Context, taskID uuid.UUID) (*domain.TaskExternalRef, error)
	// Put creates the binding. When one exists with the same hash the ref is
	// updated; with a different hash the stored row is returned unchanged and
	// changed=false.
	Put(ctx context.Context, in *domain.TaskExternalRef) (stored *domain.TaskExternalRef, changed bool, err error)
}

// TaskWaitRepository manages task_waits — the one active wait of an agent on a
// card (typed outcomes, docs/api/typed-outcomes.md).
type TaskWaitRepository interface {
	// Declare stores w as the active wait of (w.TaskID, w.AgentID). An earlier
	// active wait of the same pair is resolved as superseded in the same
	// transaction. ID and CreatedAt are filled in.
	Declare(ctx context.Context, w *domain.TaskWait) error

	// GetActive returns the active wait of agentID on the task, or of any
	// agent when agentID is nil (newest first). (nil, nil) when there is none.
	GetActive(ctx context.Context, taskID uuid.UUID, agentID *uuid.UUID) (*domain.TaskWait, error)

	// Resolve ends an active wait. Returns false when it was already resolved.
	Resolve(ctx context.Context, id uuid.UUID, resolution domain.WaitResolution) (bool, error)

	// GetForTask returns a wait of the task (active or not) and the task's
	// workspace; (nil, Nil, nil) when the task has no such wait.
	GetForTask(ctx context.Context, taskID, waitID uuid.UUID) (*domain.TaskWait, uuid.UUID, error)

	// ResolveWithCause ends a wait of the task, recording who and why, and
	// clears the task's runtime_state written from it. An already resolved
	// wait comes back unchanged with resolved=false; a missing one is NotFound.
	ResolveWithCause(ctx context.Context, taskID, waitID uuid.UUID, resolution domain.WaitResolution, cause string, by uuid.UUID) (w *domain.TaskWait, resolved bool, err error)
}

// NamedResultWaitRepository supplies authoritative snapshots and an atomic,
// immutable delivery receipt. Generic wait resolution cannot replace a claim.
type NamedResultWaitRepository interface {
	ResultSnapshot(ctx context.Context, w *domain.TaskWait) (*domain.NamedResultSnapshot, error)
	ClaimResult(ctx context.Context, taskID, waitID, actorID, authWorkspaceID uuid.UUID, connector bool, claim domain.NamedResultClaim, resolution domain.WaitResolution, cause string) (*domain.TaskWait, bool, error)
}

// TurnOutcomeRepository manages turn_outcomes. Append-only by design: there is
// no update or delete, and the table refuses UPDATE.
type TurnOutcomeRepository interface {
	Append(ctx context.Context, o *domain.TurnOutcome) error

	// ListByTask returns the task's outcomes newest first, limited to one
	// session when sessionID is non-nil.
	ListByTask(ctx context.Context, taskID uuid.UUID, sessionID *string, limit int) ([]domain.TurnOutcome, error)
}

// DecisionRequestRepository manages decision_requests — questions one agent
// asks another.
type DecisionRequestRepository interface {
	// Open stores an open request, or returns the open one already asked with
	// the same question by the same agent to the same addressee on the same
	// card (reused=true).
	Open(ctx context.Context, r *domain.DecisionRequest) (stored *domain.DecisionRequest, reused bool, err error)

	// GetByID returns the request, or (nil, nil) when none matches.
	GetByID(ctx context.Context, id uuid.UUID) (*domain.DecisionRequest, error)

	// Answer marks an open request answered. Returns false when it is not open.
	Answer(ctx context.Context, id uuid.UUID, answerCommentID *uuid.UUID) (bool, error)

	// Withdraw marks an open request withdrawn. Returns false when it is not open.
	Withdraw(ctx context.Context, id uuid.UUID) (bool, error)

	// ListOpenForAgent returns the open requests addressed to agentID on live
	// cards of workspaceID, oldest first, at most limit, strictly after the
	// optional cursor. Membership requires a home workspace or an active grant.
	ListOpenForAgent(ctx context.Context, agentID, workspaceID uuid.UUID, limit int, after *domain.DecisionInboxCursor) ([]domain.InboxDecisionRequest, error)
}
