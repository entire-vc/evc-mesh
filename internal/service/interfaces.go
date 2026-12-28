package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/eventbus"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/mdoc"
	"github.com/entire-vc/evc-mesh/pkg/oautherror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// WorkspaceService provides business logic for workspace management.
type WorkspaceService interface {
	Create(ctx context.Context, workspace *domain.Workspace) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Workspace, error)
	GetBySlug(ctx context.Context, slug string) (*domain.Workspace, error)
	Update(ctx context.Context, workspace *domain.Workspace) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByOwner(ctx context.Context, ownerID uuid.UUID) ([]domain.Workspace, error)
	// ListForUser returns workspaces visible to the user: those they are a
	// member of plus those they own.
	ListForUser(ctx context.Context, userID uuid.UUID) ([]domain.Workspace, error)
}

// ProjectService provides business logic for project management.
type ProjectService interface {
	Create(ctx context.Context, project *domain.Project) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Project, error)
	Update(ctx context.Context, project *domain.Project) error
	Archive(ctx context.Context, id uuid.UUID) error
	Unarchive(ctx context.Context, id uuid.UUID) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, workspaceID uuid.UUID, filter repository.ProjectFilter, pg pagination.Params) (*pagination.Page[domain.Project], error)
}

// MoveTaskInput holds parameters for moving a task to a new status and/or position.
type MoveTaskInput struct {
	StatusID     *uuid.UUID          `json:"status_id"`
	Position     *float64            `json:"position"`
	AssigneeID   *uuid.UUID          `json:"assignee_id,omitempty"`   // explicit reassign (skips auto-reassign)
	AssigneeType domain.AssigneeType `json:"assignee_type,omitempty"` // required if AssigneeID is set

	// CAS preconditions — optional, ignored if nil. Either or both can be set.
	// If the current task state does not match, MoveTask returns CASConflictError.
	ExpectedVersion   *int64     `json:"expected_version,omitempty"`
	ExpectedStatusID  *uuid.UUID `json:"expected_status_id,omitempty"`
	ExpectedUpdatedAt *time.Time `json:"expected_updated_at,omitempty"`
	// ExpectedAssigneeID is the assignee the caller read; uuid.Nil means it
	// read the task unassigned.
	ExpectedAssigneeID *uuid.UUID `json:"expected_assignee_id,omitempty"`

	// Source identifies the call origin for audit log: "mcp", "api", "ui".
	// Not bound from the JSON body directly; set by the handler layer.
	Source string `json:"-"`
	// Internal automatic-transition audit context; never bound from user JSON.
	SessionID     *uuid.UUID                `json:"-"`
	CorrelationID *uuid.UUID                `json:"-"`
	Reason        string                    `json:"-"`
	TriggerTaskID *uuid.UUID                `json:"-"`
	Reaper        *domain.ReaperExpectation `json:"-"`
	AlarmDue      *time.Time                `json:"-"`
	AlarmLabels   []string                  `json:"-"`
	// CheckoutStage is set only by checkout auto-progression; never bound from
	// user JSON, and Source alone does not grant it (callers pick their Source).
	CheckoutStage bool `json:"-"`
	// Finish is set only by finish_task: its writes join the move's
	// transaction (domain.TaskTransition.Finish).
	Finish *domain.TaskFinish `json:"-"`
	// Fence makes the move conditional on the caller's checkout and/or
	// input_revision; set by the handler from request headers.
	Fence *domain.ResultFence `json:"-"`
}

// AssignTaskInput holds parameters for assigning a task.
type AssignTaskInput struct {
	// AssignmentDeadline opts a rule into transactional dependency, wait and clock checks.
	AssignmentDeadline *time.Time
	AssigneeID         *uuid.UUID          `json:"assignee_id"`
	AssigneeType       domain.AssigneeType `json:"assignee_type"`
	// Source indicates who or what is making the assignment.
	// When Source == AssignmentSourceHuman the pin is set (or updated by another human).
	// When Source == AssignmentSourceRule or AssignmentSourceSystem and the task is
	// already pinned by a human, AssignTask returns AssignmentPinnedError (422).
	// Defaults to AssignmentSourceSystem when omitted.
	Source domain.AssignmentSource `json:"source"`
	// ExpectedUpdatedAt is an optional compare-and-set precondition. A caller that
	// decided to assign from a snapshot of the task (e.g. "nobody holds the
	// checkout") passes that snapshot's updated_at; the write is refused with a
	// CASConflictError if the task changed since, including a checkout taken in
	// between. The read→write window inside AssignTask is covered by the row version.
	ExpectedUpdatedAt *time.Time `json:"expected_updated_at,omitempty"`
	// ExpectedVersion is the same precondition on the task's row version. Both
	// given must both match.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// CreateSubtaskInput holds parameters for creating a subtask.
type CreateSubtaskInput struct {
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Priority    domain.Priority `json:"priority"`
	// StatusID pins the subtask's initial status. When nil the project's
	// default status is used — never the parent's status.
	StatusID *uuid.UUID `json:"status_id,omitempty"`
	// AssigneeID/AssigneeType mirror CreateTask's field-level contract: when
	// AssigneeID is set and AssigneeType is empty, the caller (handler) infers
	// "agent" so the explicit assignment is not silently clobbered by
	// applyAutoAssign, which only fires when AssigneeType is unassigned.
	AssigneeID     *uuid.UUID          `json:"assignee_id,omitempty"`
	AssigneeType   domain.AssigneeType `json:"assignee_type,omitempty"`
	Labels         []string            `json:"labels,omitempty"`
	CustomFields   json.RawMessage     `json:"custom_fields,omitempty"`
	DueDate        *time.Time          `json:"due_date,omitempty"`
	StartAfter     *time.Time          `json:"start_after,omitempty"`
	EstimatedHours *float64            `json:"estimated_hours,omitempty"`
	// StartAfterWrite carries the raw value, claimed origin and evidence of
	// start_after for the validator (see domain.StartAfterWrite).
	StartAfterWrite *domain.StartAfterWrite `json:"-"`
}

// BulkUpdateTasksInput holds parameters for a bulk task update operation.
type BulkUpdateTasksInput struct {
	TaskIDs      []uuid.UUID          `json:"task_ids"`
	StatusID     *uuid.UUID           `json:"status_id,omitempty"`
	Priority     *domain.Priority     `json:"priority,omitempty"`
	AssigneeID   *uuid.UUID           `json:"assignee_id,omitempty"`
	AssigneeType *domain.AssigneeType `json:"assignee_type,omitempty"`
	Labels       *[]string            `json:"labels,omitempty"`
}

// BulkUpdateTasksResult holds the outcome of a bulk update operation.
type BulkUpdateTasksResult struct {
	Updated int
	Errors  []string
}

// CheckoutResult is returned when a checkout is successfully acquired or extended.
type CheckoutResult struct {
	TaskID          uuid.UUID              `json:"task_id"`
	CheckoutToken   uuid.UUID              `json:"checkout_token"`
	CheckedOutBy    uuid.UUID              `json:"checked_out_by"`
	ExpiresAt       time.Time              `json:"expires_at"`
	DelegationLevel domain.DelegationLevel `json:"delegation_level"`
	ProjectID       uuid.UUID              `json:"project_id"`
	SessionID       *uuid.UUID             `json:"session_id,omitempty"`
	RequestID       *uuid.UUID             `json:"request_id,omitempty"`
	Generation      int64                  `json:"generation"`
}

// CheckoutConflictError is returned when CheckoutTask finds the task locked by
// a different non-expired agent. CheckedOutByName and CheckedOutByKind are
// best-effort: empty when the holder lookup fails (e.g. agent record deleted).
// AcquiredAt is nil when the task has no checkout_acquired_at record (locks
// created before the migration will lack this field).
type CheckoutConflictError struct {
	CheckedOutBy     uuid.UUID
	CheckedOutByName string
	CheckedOutByKind string
	ExpiresAt        time.Time
	AcquiredAt       *time.Time
}

func (e *CheckoutConflictError) Error() string {
	if e.CheckedOutByName != "" {
		return fmt.Sprintf("task is already checked out by %s (%s) until %s", e.CheckedOutByName, e.CheckedOutBy, e.ExpiresAt.Format(time.RFC3339))
	}
	return fmt.Sprintf("task is already checked out by %s until %s", e.CheckedOutBy, e.ExpiresAt.Format(time.RFC3339))
}

// TaskService provides business logic for task management.
type TaskService interface {
	Create(ctx context.Context, task *domain.Task) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error)
	// GetByShortID resolves a task by 6–12 char hex UUID prefix.
	GetByShortID(ctx context.Context, prefix string) (*domain.Task, error)
	Update(ctx context.Context, task *domain.Task) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error)
	// Search searches tasks across all projects in a workspace.
	Search(ctx context.Context, workspaceID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error)
	MoveTask(ctx context.Context, taskID uuid.UUID, input MoveTaskInput) error
	AssignTask(ctx context.Context, taskID uuid.UUID, input AssignTaskInput) error
	CreateSubtask(ctx context.Context, parentTaskID uuid.UUID, input CreateSubtaskInput) (*domain.Task, error)
	ListSubtasks(ctx context.Context, parentTaskID uuid.UUID) ([]domain.Task, error)
	// GetMyTasks lists the principal's tasks inside one workspace. The caller must
	// pass the workspace of the AUTHENTICATED principal, never one taken from the
	// request, or the scoping is decorative.
	//
	// filter is applied in SQL. The second return value is the total number of
	// matches before filter.Limit was applied, so the handler can report a
	// truncated feed as truncated rather than as "no more work".
	GetMyTasks(ctx context.Context, workspaceID, assigneeID uuid.UUID, assigneeType domain.AssigneeType, filter repository.AssigneeTaskFilter) (tasks []domain.Task, total int, err error)
	// GetUserActiveTasks returns non-done/cancelled tasks for a human user in a workspace.
	GetUserActiveTasks(ctx context.Context, workspaceID, userID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error)
	GetDefaultStatus(ctx context.Context, projectID uuid.UUID) (*domain.TaskStatus, error)
	GetStatusByID(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error)
	BulkUpdate(ctx context.Context, projectID uuid.UUID, input BulkUpdateTasksInput) BulkUpdateTasksResult
	// CheckoutTask acquires an exclusive application-level lock on the task for the
	// calling agent. Only agents may checkout. Returns CheckoutConflictError when the
	// task is already locked by a different non-expired agent. sessionMetadata is
	// optional forensic context (hostname, pid, branch, etc.) recorded into the
	// activity log entry — pass nil to omit.
	CheckoutTask(ctx context.Context, taskID uuid.UUID, ttlMinutes int, sessionMetadata map[string]interface{}, scopes ...domain.CheckoutScope) (*CheckoutResult, error)
	// ReleaseCheckout releases the checkout identified by the given token.
	// Returns an error when the token does not match.
	ReleaseCheckout(ctx context.Context, taskID, token uuid.UUID) error
	// SelfReleaseCheckout releases the checkout held by the calling agent without
	// requiring the checkout_token. The caller's identity (from actorctx) must
	// match the current lock holder; otherwise 403 is returned. No-op when the
	// task is not locked.
	SelfReleaseCheckout(ctx context.Context, taskID uuid.UUID, expected ...domain.CheckoutExpectation) error
	// ExtendCheckout extends the checkout TTL identified by the given token.
	// Returns an error when the token does not match or the checkout has expired.
	ExtendCheckout(ctx context.Context, taskID, token uuid.UUID, ttlMinutes int, expected ...domain.CheckoutExpectation) (*CheckoutResult, error)
	// ForceReleaseCheckout clears the checkout without token verification.
	// Intended for admin recovery when the holder cannot release the lock
	// (e.g. crash, lost token). Callers must enforce authorization themselves.
	ForceReleaseCheckout(ctx context.Context, taskID uuid.UUID, expected ...domain.CheckoutExpectation) error
	// MoveToProject moves a task to a different project, resetting status to the
	// target project's default and recalculating task_number atomically.
	// Returns an error if the task is already in the target project.
	MoveToProject(ctx context.Context, taskID, targetProjectID uuid.UUID) (*domain.Task, error)
	// MoveToProjectBatch atomically moves connected tasks into a project (all or nothing).
	MoveToProjectBatch(ctx context.Context, in domain.MoveBatchInput) (*domain.MoveBatchResult, error)
	// SupersedeRecurringInstances closes all non-terminal instances of the given
	// recurring schedule (except newTaskID). An instance that received real work
	// (an artifact, a VCS link, or a comment that isn't a duplicate of the
	// others) closes as done; an instance nothing touched closes as missed
	// instead (the project's cancelled-category status), so a rollover can
	// neither manufacture a false done nor leave zero-work instances piling up
	// forever. Returns how many instances closed each way. Individual failures
	// are logged and skipped to avoid blocking the new instance.
	SupersedeRecurringInstances(ctx context.Context, scheduleID, newTaskID uuid.UUID) (worked, missed int, err error)
	// FindOpenRecurringInstance returns the oldest non-terminal (not done/cancelled)
	// existing instance of scheduleID, or nil if none is open. Called BEFORE
	// createInstance so runOneSchedule can decide whether this tick should create
	// a sibling at all, or call RepeatOpenInstance instead.
	FindOpenRecurringInstance(ctx context.Context, scheduleID uuid.UUID) (*domain.Task, error)
	// RepeatOpenInstance is runOneSchedule's alternative to creating a sibling
	// instance: when the previous instance of a schedule is still open (non-
	// terminal) at the next tick, no new task is created at all — this posts a
	// "🔁 Repeat N" system comment on the SAME open task (N = 1 + how many such
	// comments already exist on it) and bumps its updated_at, so one persistent
	// unresolved check stays one card instead of spawning a new #id every period
	// (the pattern that produced piles of near-identical cards
	// asking the same still-open question). Best-effort: a comment-post failure
	// is returned to the caller (unlike SupersedeRecurringInstances's per-task
	// fail-open) since nothing else marks this tick as having happened.
	RepeatOpenInstance(ctx context.Context, taskID uuid.UUID) error
	// SetHumanGate arms (value=true) or clears (value=false) the sticky human-gate flag.
	// When armed, only a human actor may move the task to backlog/done/cancelled.
	// ArmHumanGate is the single arming path. Validates the input
	// and returns a 422 apierror naming the offending field when gate_author is
	// missing, or when recommended_default is missing on an API-sourced arm.
	ArmHumanGate(ctx context.Context, in domain.ArmHumanGateInput) error
	// ClearHumanGate releases the gate and drops the ask metadata with it.
	ClearHumanGate(ctx context.Context, taskID uuid.UUID) error
	SetHumanGate(ctx context.Context, taskID uuid.UUID, value bool) error
	// SetHumanGateClass classifies the task's human_gate as hard (never timed out) or
	// soft (eligible for HumanGateSoftTimeoutService once armed past its window). See
	// domain.HumanGateClass and docs/human-gate-decision-recorded.md §5.
	SetHumanGateClass(ctx context.Context, taskID uuid.UUID, class domain.HumanGateClass) error
	// TriageEntryGate reports whether task currently qualifies to sit in the
	// triage status category (see qualifiesForTriage, triage_entry.go), and
	// whether the project has mid_pipeline.triage_entry_strict enabled. Used by
	// MoveTask itself, where the task argument is always freshly fetched.
	TriageEntryGate(ctx context.Context, task *domain.Task) (ok, strict bool)
	// TriageEntryStrict reports whether a project has mid_pipeline.triage_entry_strict
	// enabled, without requiring a task. enforceBlockingTriage (comment_service.go)
	// uses this to decide, BEFORE the just-armed gate is even persisted, whether a
	// disqualified gate should be routed to backlog instead of attempting a triage
	// move that TriageEntryGate would refuse anyway — the task it holds in memory
	// predates the ArmHumanGate call and cannot answer that question itself.
	TriageEntryStrict(ctx context.Context, projectID uuid.UUID) bool
	// TriageParkDueHours returns the project's configured triage-fallback wake-up
	// delay (MidPipelineConfig.TriageParkDue), for the same caller as above.
	TriageParkDueHours(ctx context.Context, projectID uuid.UUID) int
	// ShipTask marks the task as terminally shipped (is_shipped=true). Once set,
	// MoveTask to any non-done category returns TaskShippedError (422).
	// Pass shipped=false to clear the flag (unship).
	ShipTask(ctx context.Context, taskID uuid.UUID, shipped bool) error
	// SetDodCheck upserts a named gate entry in the task's dod_checks map.
	// status must be "pending", "pass", or "fail".
	// reporter is a free-form string identifying the caller (e.g. "verify-driver").
	// Returns an error if the gate name is not configured on the project's dod_gates.
	SetDodCheck(ctx context.Context, taskID uuid.UUID, gateName, status, reporter string) error
	// SetRuntimeState validates and stores a card's runtime state (nil clears it) and
	// returns the EFFECTIVE state afterwards (nil when cleared and no live checkout).
	SetRuntimeState(ctx context.Context, taskID uuid.UUID, state *domain.RuntimeState) (*domain.RuntimeState, error)
	// ValidateAssigneeForProject resolves assigneeID's true type via directory
	// lookup (the same resolution every task write path applies before
	// enrolling) and refuses it with AssigneeNotInWorkspaceError if it does not
	// belong to the workspace owning projectID — by calling the same tenancy
	// funnel task writes go through, not a re-implementation of it.
	//
	// It exists for callers that persist an assignee_id without ever going
	// through Create/Update/MoveTask/AssignTask themselves: a task template or a
	// recurring schedule stores the assignee in its own row, and that row is not
	// a task, so none of the seven task write-path guards ever see it. Without
	// this call a foreign assignee saved into a template or schedule is accepted
	// silently and only refused later, at materialization time, as an opaque
	// failed task-creation.
	//
	// assigneeID == nil (or the nil UUID) returns (AssigneeTypeUnassigned, nil)
	// without any lookup — there is nothing to validate. Returns the resolved
	// type so the caller can persist it instead of trusting the caller-supplied
	// one, exactly as Create/Update do for tasks.
	ValidateAssigneeForProject(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) (domain.AssigneeType, error)
}

// TaskServiceAutoTransitionConfigurable extends TaskService with the ability
// to wire an optional AutoTransitionService at runtime.
type TaskServiceAutoTransitionConfigurable interface {
	TaskService
	SetAutoTransitionService(svc AutoTransitionService)
}

// TaskStatusService provides business logic for task status management.
type TaskStatusService interface {
	Create(ctx context.Context, status *domain.TaskStatus) error
	Update(ctx context.Context, status *domain.TaskStatus, defaultChange ...bool) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error)
	// ListByTask returns the statuses of the project owning the given task, so a
	// workspace-gated caller can resolve a status slug for a workspace-gated move.
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskStatus, error)
	Reorder(ctx context.Context, projectID uuid.UUID, statusIDs []uuid.UUID) error
}

// TaskDependencyService provides business logic for task dependencies.
type TaskDependencyService interface {
	Create(ctx context.Context, dep *domain.TaskDependency) error
	Delete(ctx context.Context, id uuid.UUID) error
	// DeleteIfGeneration is Delete as a compare-and-delete on the edge of taskID:
	// 404 when the edge is not taskID's, 409 when its generation is not gen.
	DeleteIfGeneration(ctx context.Context, taskID, id uuid.UUID, gen int64) error
	// DeleteIfOwned is DeleteIfGeneration that also requires the edge to be
	// owned by the typed wait ownerWaitID: 409 when it is not (no owner, another
	// owner, or another generation).
	DeleteIfOwned(ctx context.Context, taskID, id uuid.UUID, gen int64, ownerWaitID uuid.UUID) error
	// UpdateCondition changes an edge's condition and/or evidence. A
	// non-task_done edge with evidence is marked met now; clearing the evidence
	// un-marks it. Returns the stored edge.
	UpdateCondition(ctx context.Context, id uuid.UUID, in UpdateDependencyConditionInput) (*domain.TaskDependency, error)
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error)
	// ListByTaskBothDirections returns taskID's dependencies split by direction,
	// each enriched with the related task's title and status. Outgoing = edges
	// where taskID is task_id (unchanged ListByTask semantics). Incoming = edges
	// where taskID is depends_on_task_id — e.g. the is_child_of edges its own
	// subtasks recorded, which ListByTask alone never surfaced because it only
	// ever queried WHERE task_id = $1.
	ListByTaskBothDirections(ctx context.Context, taskID uuid.UUID) (outgoing, incoming []domain.EnrichedTaskDependency, err error)
	// CheckCycle validates that adding a dependency does not create a circular reference.
	CheckCycle(ctx context.Context, taskID, dependsOnTaskID uuid.UUID) (bool, error)
}

// CustomFieldService provides business logic for custom field definitions.
type CustomFieldService interface {
	Create(ctx context.Context, field *domain.CustomFieldDefinition) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.CustomFieldDefinition, error)
	Update(ctx context.Context, field *domain.CustomFieldDefinition) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.CustomFieldDefinition, error)
	ListVisibleToAgents(ctx context.Context, projectID uuid.UUID) ([]domain.CustomFieldDefinition, error)
	Reorder(ctx context.Context, projectID uuid.UUID, fieldIDs []uuid.UUID) error
	// ValidateValues validates custom field values against their definitions.
	// When isCreate is true, required fields missing from values produce errors.
	ValidateValues(ctx context.Context, projectID uuid.UUID, values map[string]interface{}, isCreate bool) error
}

// CommentService provides business logic for comments.
type CommentService interface {
	Create(ctx context.Context, comment *domain.Comment) error
	Update(ctx context.Context, comment *domain.Comment) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID, filter repository.CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error)
	ListByAuthor(ctx context.Context, authorID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error)
	ListRecentByWorkspace(ctx context.Context, wsID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error)
	// GetHumanGateOwner reports who owns taskID's currently-live human_gate
	// ask, read-only — see the domain.HumanGateInfo and
	// commentService.scanHumanGateOwnership doc comments for the full rule.
	GetHumanGateOwner(ctx context.Context, taskID uuid.UUID) (*domain.HumanGateInfo, error)
	// CheckAgentGateArm gives an agent-key POST /human-gate the checks the marker path
	// has: human addressee, no repeat of an answered ask. Returns a
	// *GateArmRefusedError on refusal.
	CheckAgentGateArm(ctx context.Context, taskID uuid.UUID, addressee, supersedes, canonicalKey string) error
	// RecordHumanGateDecision appends a decision record (the
	// third human_gate exit) and, if the task's gate is currently live,
	// releases it as a CONSEQUENCE of the record — never independently. See
	// docs/human-gate-decision-recorded.md §3 in the evc-mesh repo.
	RecordHumanGateDecision(ctx context.Context, input domain.RecordHumanGateDecisionInput) (*domain.HumanGateDecision, error)
	// RevokeHumanGateDecision appends a revocation row for an existing
	// decision and re-freezes the task's gate (contract §3, P3: a human can
	// always revoke, and the card freezes back so the dispute is recorded).
	// Callers MUST verify the caller is a human user before invoking this —
	// see the handler-level check mirroring task_handler.go's PATCH guard.
	RevokeHumanGateDecision(ctx context.Context, input domain.RevokeHumanGateDecisionInput) error
	// ListHumanGateDecisions returns every decision/revocation row recorded
	// on a task, newest first.
	ListHumanGateDecisions(ctx context.Context, taskID uuid.UUID) ([]domain.HumanGateDecision, error)
	// ReconcileClosedFollowUpPending drains the closed-card follow-up pending
	// queue: one pass re-runs the delivery for every row
	// still under the attempt budget. Called by the cmd/api scheduler with a
	// system actor context; see comment_closed_task_followup.go for the
	// error/outcome contract.
	ReconcileClosedFollowUpPending(ctx context.Context) (delivered, retried, escalated int, err error)
	// ReconcileMarkerGateClasses reclassifies soft every live marker gate armed
	// hard that the current class rule calls soft; returns how
	// many. See human_gate_reclassify.go.
	ReconcileMarkerGateClasses(ctx context.Context) (int, error)
}

// UploadArtifactInput holds parameters for uploading an artifact.
type UploadArtifactInput struct {
	TaskID         uuid.UUID           `json:"task_id"`
	WorkspaceID    uuid.UUID           `json:"-"`
	Name           string              `json:"name"`
	ArtifactType   domain.ArtifactType `json:"artifact_type"`
	MimeType       string              `json:"mime_type"`
	Metadata       json.RawMessage     `json:"metadata"`
	UploadedBy     uuid.UUID           `json:"uploaded_by"`
	UploadedByType domain.UploaderType `json:"uploaded_by_type"`
	Reader         io.Reader           `json:"-"`
	Size           int64               `json:"size"`
	// Fence makes the upload conditional on the caller's checkout.
	Fence *domain.ResultFence `json:"-"`
	// Receipt binds the request's Idempotency-Key to the artifact row.
	Receipt *domain.IdempotencyReceipt `json:"-"`
	// ChecksumSHA256 is stored as checksum_sha256 when the caller has already
	// verified the bytes against it (a confirmed two-step upload); empty
	// otherwise.
	ChecksumSHA256 string `json:"-"`
	// ID, when set, is the artifact's id instead of a fresh one (see
	// UploadDocumentAttachmentInput.ID).
	ID uuid.UUID `json:"-"`
}

// ArtifactService provides business logic for artifact management.
type ArtifactService interface {
	Upload(ctx context.Context, input UploadArtifactInput) (*domain.Artifact, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Artifact, error)
	// GetByIDInWorkspace is the workspace-scoped variant: returns 404 when the
	// artifact belongs to a different workspace (defense-in-depth after wsAccess).
	GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error)
	// GetDownloadURL generates a presigned URL. inline=true omits Content-Disposition
	// so the browser renders the file (image/PDF/etc.) instead of downloading it.
	GetDownloadURL(ctx context.Context, id uuid.UUID, inline bool) (string, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error)
}

// CreateDocumentInput holds parameters for creating a project document.
// ProjectID comes from the route, never from the request body.
type CreateDocumentInput struct {
	ProjectID uuid.UUID  `json:"project_id"`
	ParentID  *uuid.UUID `json:"parent_id"`
	// Slug is optional; an empty one is derived from the title.
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Position int    `json:"position"`

	CreatedBy     uuid.UUID        `json:"created_by"`
	CreatedByType domain.ActorType `json:"created_by_type"`
}

// UpdateDocumentInput holds the fields for partially updating a document. A nil
// field is left alone.
type UpdateDocumentInput struct {
	Title *string `json:"title"`
	// Slug renames the document. The old full path of the document and of its
	// live subtree stays resolvable as an alias (document_path_aliases).
	Slug     *string    `json:"slug"`
	ParentID *uuid.UUID `json:"parent_id"`
	// ClearParent moves the document to the top level. It is a separate flag
	// because an absent parent_id and a null one are the same nil pointer once
	// bound — the same reason updateTaskRequest carries ClearReviewer.
	ClearParent bool    `json:"clear_parent"`
	Position    *int    `json:"position"`
	Body        *string `json:"body"`

	// AppendBody adds text to the end of the document instead of replacing it.
	//
	// A separate field rather than a mode flag on Body, because the two have
	// different conflict semantics and that difference is the point: a replacement
	// overwrites whatever arrived since the writer last read, so it needs
	// BaseVersion to be safe, while an append cannot destroy an edit it never
	// looked at. Appending is also the commonest thing an agent does to a document
	// — a report, a decision record, a run log — and requiring read-compare-write
	// on it would invent a race in the one operation that does not have one.
	//
	// Sending both is refused: "replace the body and also add to it" has no
	// meaning, and picking an order for the caller would silently drop one.
	AppendBody *string `json:"append_body"`

	// Section, with Body, replaces ONE heading's section (the heading line through
	// to the next heading of the same or higher level — exactly what the section
	// read returns) and leaves the rest of the document untouched. Without it,
	// Body is the whole document. This is the write that matches the section
	// read: an agent that read one section and wrote it back as the whole body
	// erased the other sections (2026-10-18/19, two product canons).
	Section *string `json:"section"`

	// AllowShrink lifts the guard that refuses a whole-body replacement which
	// halves the document and drops headings it had.
	AllowShrink bool `json:"allow_shrink"`

	// BaseVersion is the document version the caller believes it is editing. When
	// set, the write lands only if the stored version still matches; a mismatch is
	// DocumentVersionConflictError carrying the version now stored, and nothing is
	// written — not the row, not the object in storage.
	//
	// Absent means an unconditional write. That is a deliberate compatibility
	// choice, not an oversight — see documentService.Update for what it buys and
	// what it costs.
	BaseVersion *int `json:"base_version"`

	// UpdatedBy is the caller, resolved from the request by the handler — never
	// taken from the request body, which would let anyone sign an edit with
	// somebody else's name. It is required rather than optional: a mutation that
	// left "last updated by" as it found it would report the previous editor as
	// the current one, which is worse than the NULL the legacy rows carry.
	UpdatedBy     uuid.UUID        `json:"updated_by"`
	UpdatedByType domain.ActorType `json:"updated_by_type"`
}

// DocumentService provides business logic for project documents: metadata in
// Postgres, markdown body in object storage.
type DocumentService interface {
	Create(ctx context.Context, input CreateDocumentInput) (*domain.Document, error)
	// GetByIDInWorkspace returns the document with its body, and only when it
	// belongs to workspaceID (defense-in-depth after wsAccess).
	GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Document, error)
	Update(ctx context.Context, id, workspaceID uuid.UUID, input UpdateDocumentInput) (*domain.Document, error)
	// Delete soft-deletes the document and its descendants; the stored body is
	// kept. deletedBy is recorded as the last editor of every row it touches — a
	// delete is a change, and the restore path needs to be able to say who made it.
	Delete(ctx context.Context, id, workspaceID, deletedBy uuid.UUID, deletedByType domain.ActorType) error
	ListByProject(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Document], error)
	// Search ranks the project's documents against a query, over title AND
	// content. workspaceID is the tenancy check; an empty query is refused rather
	// than answered with everything.
	Search(ctx context.Context, projectID, workspaceID uuid.UUID, query string, limit int) ([]domain.DocumentSearchHit, error)

	// Outline returns the document's heading structure, computed from the body on
	// every call. See pkg/mdoc for why it is never stored.
	Outline(ctx context.Context, id, workspaceID uuid.UUID) (*DocumentOutline, error)
	// Section returns one heading and the markdown it owns — subsections
	// included, the next sibling excluded. ref is an anchor from the outline or
	// the heading text.
	//
	// It exists so that an agent answering a question about one section does not
	// have to read, and pay for, the whole page.
	Section(ctx context.Context, id, workspaceID uuid.UUID, ref string) (*DocumentSection, error)
	// GetByPath resolves a slug path within a project — "architecture/adr/adr-004"
	// — to the document it names, body included.
	GetByPath(ctx context.Context, projectID uuid.UUID, path string) (*domain.Document, error)
	// ResolveAnchor turns a quotation into a comment anchor against the document's
	// current body: byte offsets plus the quote and its neighbours, the shape
	// document_comments stores.
	ResolveAnchor(ctx context.Context, id, workspaceID uuid.UUID, input ResolveAnchorInput) (*mdoc.Anchor, error)
	// WalkExportTree returns rootID and its live descendants, authorized and
	// ordered for export — the foundation the MD/PDF/DOCX export formats build
	// on. See its implementation for the authorization and ordering contract,
	// and ExportTreeTooLargeError for the size ceiling it enforces.
	WalkExportTree(ctx context.Context, rootID, workspaceID uuid.UUID) ([]domain.Document, error)
}

// ExportScope is which part of a document's tree an export includes.
type ExportScope string

const (
	// ExportScopeSelf is just the requested document, no descendants.
	ExportScopeSelf ExportScope = "self"
	// ExportScopeTree is the requested document plus its live descendants —
	// what DocumentService.WalkExportTree returns.
	ExportScopeTree ExportScope = "tree"
)

// DocumentExportService renders a document — optionally with its live subtree
// — into a downloadable file. It is the HTTP-facing counterpart to
// DocumentService.WalkExportTree: the walk decides WHAT is in an export and
// whether the caller may see it, this decides what bytes get sent.
type DocumentExportService interface {
	// ExportMarkdown renders scope as markdown.
	//
	// ExportScopeSelf returns rootID's stored body verbatim — there is
	// nothing to render, it is markdown already — as a single .md file.
	//
	// ExportScopeTree returns a .zip mirroring the live subtree: one .md file
	// per document, nested under directories named by ancestor slug so the
	// archive's structure matches the tree in Mesh, with every document's
	// live attachments bundled under _attachments/ and the body's attachment
	// links rewritten to the relative path inside the archive.
	//
	// Returns the rendered bytes, a filename (<slug>-<date>.md or .zip), and
	// the MIME type to serve it as.
	ExportMarkdown(ctx context.Context, rootID, workspaceID uuid.UUID, scope ExportScope) (data []byte, filename, contentType string, err error)

	// MergeForExport assembles rootID into ONE format-agnostic intermediate
	// document — heading levels shifted into a single coherent hierarchy, a
	// table of contents, and the colophon fields (title, version, export
	// time) every rendered format needs. It carries no format-specific
	// decision (fonts, page breaks, styling): the PDF and DOCX renderers
	// build from this, not from WalkExportTree's raw document list directly.
	//
	// scope mirrors ExportMarkdown's: ExportScopeSelf merges only rootID
	// (no descendants walked), ExportScopeTree merges the live subtree via
	// WalkExportTree.
	MergeForExport(ctx context.Context, rootID, workspaceID uuid.UUID, scope ExportScope) (*MergedExportDoc, error)

	// ExportPDF renders rootID (via MergeForExport, per scope) as a single
	// PDF: pure Go, no headless Chrome and no other external binary — see
	// the PDF renderer's own doc comment for why that constraint exists and
	// how the Cyrillic requirement is met without one.
	//
	// Returns the rendered bytes, a filename (<slug>-<date>.pdf), and the
	// MIME type to serve it as.
	ExportPDF(ctx context.Context, rootID, workspaceID uuid.UUID, scope ExportScope) (data []byte, filename, contentType string, err error)

	// ExportDOCX renders rootID (via MergeForExport, per scope) as a real
	// OOXML .docx — direct generation of word/document.xml and its
	// supporting parts, no pandoc and no HTML-wrapped-as-.doc: see the DOCX
	// renderer's own doc comment for why both were ruled out and how
	// Cyrillic is handled differently from the PDF renderer.
	//
	// Returns the rendered bytes, a filename (<slug>-<date>.docx), and the
	// MIME type to serve it as.
	ExportDOCX(ctx context.Context, rootID, workspaceID uuid.UUID, scope ExportScope) (data []byte, filename, contentType string, err error)
}

// TOCEntry is one line of a merged export's table of contents.
type TOCEntry struct {
	// Level is 1 for the shallowest heading down to 6 — see
	// MergedExportDoc's doc comment for how a document's own headings are
	// shifted into this shared numbering.
	Level int
	Text  string
	// Anchor addresses the heading within the document it came from (see
	// mdoc.Heading.Anchor). It is NOT guaranteed unique across the whole
	// merged document — two different source documents can each have a
	// heading named "Overview" — because de-duplicating it would mean either
	// rewriting heading text (a visible content change nobody asked for) or
	// injecting HTML anchor ids into the body (a format decision this type
	// deliberately does not make). A renderer that needs cross-document
	// unique addressing builds its own from Level+DocumentID+Anchor.
	Anchor string
	// DocumentID is which document in the subtree this heading came from.
	DocumentID uuid.UUID
}

// MergedExportDoc is the format-agnostic intermediate MergeForExport
// produces: the live subtree concatenated into one document.
//
// Heading levels are shifted per document by that document's depth in the
// tree (0 for the root) — a document's own `#` becomes `##` one level down,
// capped at h6 — so that after concatenation the headings form one coherent
// hierarchy instead of every document restarting at h1. Code fences (mermaid
// included) are never touched by the shift: heading detection is
// fence-aware (see pkg/mdoc.Outline), so a `#` inside a shell example is
// never mistaken for a heading needing to move.
//
// A mermaid code fence gets one addition beyond staying untouched: an
// inserted caption immediately above it. There is no headless-Chrome and no
// mature Go-native mermaid renderer available to this service (see the
// parent an internal ticket), so a mermaid block ships as its literal source —
// captioned, so a reader knows that's deliberate rather than a rendering
// failure, exactly what the parent card's own §3.7 requires.
type MergedExportDoc struct {
	// Title, Version and ExportedAt describe the ROOT document the export
	// was requested for — the export is a snapshot of that document (and
	// its subtree), and Version is what lets someone holding the file tell,
	// a week later, exactly which revision they are looking at.
	Title      string
	Version    int
	ExportedAt time.Time

	TOC []TOCEntry

	// Body is the concatenated, heading-shifted, mermaid-captioned markdown
	// for the whole subtree, in WalkExportTree's order — TOC and colophon
	// NOT included. A renderer building its own native TOC (PDF bookmarks, a
	// DOCX field code) or its own native footer uses the structured fields
	// above instead of parsing this back out.
	Body string
}

// DocumentOutline is a document's heading structure.
type DocumentOutline struct {
	DocumentID uuid.UUID `json:"document_id"`
	Title      string    `json:"title"`
	// Version of the body the outline was computed from, so a caller that reads
	// the outline and then writes has the base_version to write safely with,
	// without a second read.
	Version int            `json:"version"`
	Outline []mdoc.Heading `json:"outline"`
	// URL is the canonical deep-link, same field and same computation as
	// domain.Document.URL — populated by the HTTP handler, empty until then.
	// This is the outline's own default response shape (get_doc with no body/
	// section/version_only argument), which is the path an agent takes far
	// more often than a full-body read, so the link has to live here too or
	// it is effectively never returned.
	URL string `json:"url,omitempty"`
}

// DocumentSection is one heading of a document and the markdown under it.
type DocumentSection struct {
	DocumentID uuid.UUID `json:"document_id"`
	// Version of the body this section was cut from — see DocumentOutline.Version.
	Version int          `json:"version"`
	Heading mdoc.Heading `json:"heading"`
	Content string       `json:"content"`
	// URL is the document's own deep-link (a section has no anchor of its own
	// in the URL — the paragraph-anchor scheme lives client-side in the hash,
	// see web/src/pages/docs.tsx), same computation as domain.Document.URL.
	URL string `json:"url,omitempty"`
}

// ResolveAnchorInput is a quotation to locate in a document.
//
// Prefix and Suffix are optional and are used only to tell repeats of the same
// quote apart. They are not stored as given: the anchor's neighbourhood is taken
// from the document at the match, so an anchor describes where the text is rather
// than what the caller believed was around it.
type ResolveAnchorInput struct {
	Quote  string `json:"quote"`
	Prefix string `json:"prefix"`
	Suffix string `json:"suffix"`
}

// UploadDocumentAttachmentInput holds parameters for uploading a file into a
// document.
//
// WorkspaceID is the caller's, resolved from the route by wsAccess — never taken
// from the request body. It is what makes DocumentID checkable: without it the
// service would attach the file to whatever document id it was handed, including
// another tenant's.
type UploadDocumentAttachmentInput struct {
	DocumentID  uuid.UUID `json:"document_id"`
	WorkspaceID uuid.UUID `json:"workspace_id"`

	Name     string `json:"name"`
	MimeType string `json:"mime_type"`
	// Size is the length the client declared. It is checked against the cap, and
	// then checked again while reading — see documentAttachmentService.Upload.
	Size   int64     `json:"size"`
	Reader io.Reader `json:"-"`

	UploadedBy     uuid.UUID        `json:"uploaded_by"`
	UploadedByType domain.ActorType `json:"uploaded_by_type"`

	// ID, when set, is the attachment's id instead of a fresh one: a confirmed
	// two-step upload fixes it up front, so a retried confirm can find the row
	// an interrupted one already wrote.
	ID uuid.UUID `json:"-"`
}

// DocumentAttachmentService provides business logic for the files uploaded into a
// document: metadata in Postgres, bytes in object storage, handed to the browser
// as presigned URLs.
type DocumentAttachmentService interface {
	Upload(ctx context.Context, input UploadDocumentAttachmentInput) (*domain.DocumentAttachment, error)
	// GetDownloadURL generates a presigned URL, and only when the attachment
	// belongs to workspaceID. inline=true omits Content-Disposition so the browser
	// renders the file — that is what makes an <img> display instead of download.
	GetDownloadURL(ctx context.Context, id, workspaceID uuid.UUID, inline bool) (string, error)
	// ListByDocument lists a document's live attachments, and only when the
	// document belongs to workspaceID.
	ListByDocument(ctx context.Context, documentID, workspaceID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.DocumentAttachment], error)
	// Delete soft-deletes the attachment; the stored object is kept.
	Delete(ctx context.Context, id, workspaceID uuid.UUID) error
}

// CreateDocumentCommentInput holds parameters for commenting on a document.
//
// DocumentID comes from the route and WorkspaceID from the caller's resolved
// tenant — never from the request body. WorkspaceID is what makes DocumentID
// checkable: without it the service would hang the comment off whatever document
// id it was handed, including another tenant's.
type CreateDocumentCommentInput struct {
	DocumentID  uuid.UUID `json:"document_id"`
	WorkspaceID uuid.UUID `json:"workspace_id"`

	// ParentCommentID makes this a reply. The parent must live on the same
	// document and must itself be top-level.
	ParentCommentID *uuid.UUID `json:"parent_comment_id"`

	Body string `json:"body"`

	// Anchor is the selected text this comment is about, absent for a comment on
	// the document as a whole and forbidden on a reply (a reply inherits its
	// parent's anchor rather than carrying a copy that can drift from it).
	//
	// It carries offsets, so it is for a caller that has a selection to measure:
	// the editor, where the numbers fall out of the selection itself. A caller
	// without one sends Quote instead and the server measures.
	Anchor *domain.DocumentCommentAnchor `json:"anchor"`

	// Quote is the text the comment is about, for a caller with no selection — an
	// agent over MCP. The server locates it in the document's markdown with
	// mdoc.ResolveQuote and builds the anchor from where it actually sits.
	//
	// It exists because an agent computing byte offsets itself gets them wrong,
	// and wrong offsets do not fail: they point at different words. Measured on a
	// live Cyrillic body (2026-08-19), a naive character index gave 475 where the
	// byte answer was 853. Quote and Anchor are therefore mutually exclusive —
	// see resolveCommentAnchor for why accepting both is not a convenience.
	Quote string `json:"quote"`

	// QuotePrefix and QuoteSuffix are the text the caller saw immediately before
	// and after the quote, and are used only to tell repeats of one phrase apart.
	// They are not stored as given: the stored neighbourhood is read from the
	// document at the match. Without them a repeated quote is refused rather than
	// guessed at.
	QuotePrefix string `json:"quote_prefix"`
	QuoteSuffix string `json:"quote_suffix"`

	AuthorID   uuid.UUID        `json:"author_id"`
	AuthorType domain.ActorType `json:"author_type"`
}

// UpdateDocumentCommentInput holds the fields for editing a comment.
//
// Only the body: the anchor records what was written about and the author records
// who wrote it, and an edit that could move either would let a comment be
// relabelled onto text its author never read.
type UpdateDocumentCommentInput struct {
	Body string `json:"body"`

	// EditorID/EditorType are the caller. The service refuses an edit by anybody
	// but the author, so these are an authorization input, not a record of one.
	EditorID   uuid.UUID        `json:"editor_id"`
	EditorType domain.ActorType `json:"editor_type"`
}

// ResolveDocumentCommentInput holds the actor and the direction of a resolution
// change. Unlike an edit, resolving is not restricted to the author: the point of
// a resolved thread is that whoever addressed the feedback can put it away.
type ResolveDocumentCommentInput struct {
	// Resolved is the state being asked for, not a toggle: a toggle applied twice
	// by two clients racing on the same thread lands wherever the ordering did.
	Resolved  bool             `json:"resolved"`
	ActorID   uuid.UUID        `json:"actor_id"`
	ActorType domain.ActorType `json:"actor_type"`
}

// DocumentCommentService provides business logic for comments anchored to a
// document's text: threading, resolution and the tenancy checks behind them.
type DocumentCommentService interface {
	Create(ctx context.Context, input CreateDocumentCommentInput) (*domain.DocumentComment, error)
	// ListByDocument lists a document's live comments, and only when the document
	// belongs to workspaceID.
	ListByDocument(ctx context.Context, documentID, workspaceID uuid.UUID, filter repository.DocumentCommentFilter, pg pagination.Params) (*pagination.Page[domain.DocumentComment], error)
	// Update edits the body of the caller's OWN comment; anybody else's is a 403.
	Update(ctx context.Context, id, workspaceID uuid.UUID, input UpdateDocumentCommentInput) (*domain.DocumentComment, error)
	// SetResolved resolves or unresolves a thread. Only a thread root can be
	// resolved — resolution is a property of the conversation, not of one line in
	// it — and it is idempotent, so re-resolving does not rewrite who resolved it.
	SetResolved(ctx context.Context, id, workspaceID uuid.UUID, input ResolveDocumentCommentInput) (*domain.DocumentComment, error)
	// Delete soft-deletes the caller's own comment, and its replies with it.
	Delete(ctx context.Context, id, workspaceID, actorID uuid.UUID, actorType domain.ActorType) error
}

// RegisterAgentInput holds parameters for registering a new agent.
//
// Role/ResponsibilityZone/MaxConcurrentTasks/WorkingHours use pointers so
// Register can tell "omitted, apply a sane default" apart from "explicitly
// set to the zero value" (e.g. MaxConcurrentTasks: 0 on purpose, to pause a
// lane without deleting it).
type RegisterAgentInput struct {
	WorkspaceID   uuid.UUID        `json:"workspace_id"`
	Name          string           `json:"name"`
	AgentType     domain.AgentType `json:"agent_type"`
	Capabilities  map[string]any   `json:"capabilities"`
	ParentAgentID *uuid.UUID       `json:"parent_agent_id,omitempty"`
	// SupervisorUserID is optional: nil means "no supervising user" (the
	// pre-existing behavior for every caller before MCP-OAuth 1/5). Set by
	// oauthService when it creates a connector agent for a consenting user
	// (domain.Agent.SupervisorUserID) — see that field's doc comment.
	SupervisorUserID   *uuid.UUID      `json:"supervisor_user_id,omitempty"`
	Role               *string         `json:"role,omitempty"`
	ResponsibilityZone *string         `json:"responsibility_zone,omitempty"`
	EscalationTo       *string         `json:"escalation_to,omitempty"`
	AcceptsFrom        json.RawMessage `json:"accepts_from,omitempty"`
	MaxConcurrentTasks *int            `json:"max_concurrent_tasks,omitempty"`
	WorkingHours       *string         `json:"working_hours,omitempty"`
}

// RegisterAgentOutput holds the result of agent registration, including the raw API key.
type RegisterAgentOutput struct {
	Agent  *domain.Agent `json:"agent"`
	APIKey string        `json:"api_key"` // Only returned once at registration time
}

// AgentServiceConfigurable allows optional dependencies to be injected after construction.
type AgentServiceConfigurable interface {
	SetAgentActivityLogRepo(repo repository.AgentActivityLogRepository)
	// SetCheckoutHeartbeatExtender wires the optional checkout-lease extension
	// hook (see CheckoutHeartbeatExtender) into Heartbeat. Injected post-
	// construction, same reason as SetAgentActivityLogRepo: cmd/api/main.go
	// builds agentService before taskService (agentService's own
	// authentication is a dependency of almost everything else), so the
	// concrete value satisfying this interface does not exist yet at
	// NewAgentService's call site.
	SetCheckoutHeartbeatExtender(ext CheckoutHeartbeatExtender)
	// SetAgentWorkspaceGrantRepo wires the optional agent-workspace connection
	// repository (task U2). A nil value (never called) makes Authenticate skip
	// the connection lookup entirely and always use the pre-U2 agents-table
	// path — the same behavior every caller had before U2, so an environment
	// that forgets to wire this, or a test that doesn't care, degrades to the
	// old working code path rather than failing.
	SetAgentWorkspaceGrantRepo(repo repository.AgentWorkspaceGrantRepository)
}

// GrantRevocationChecker is an optional capability of AgentService: a fast,
// PK-keyed check of a single agent_workspace_grants row's revoked_at, kept
// separate from Authenticate so cachedAgentAuth (agent_auth_cache.go) can run
// it on a cache HIT without paying Authenticate's full lookup+bcrypt cost.
//
// Why a cache hit needs this at all: a grant can be revoked by ANY process
// against the same database — today that means a direct SQL UPDATE, since
// task U2's scope is the auth read path only (U3 adds a revoke API) — and
// nothing calls cachedAgentAuth.InvalidateAgent for that, unlike
// RotateAPIKey/Delete which invalidate explicitly because they run inside
// this same process. *agentService implements this by delegating to
// grantRepo; a nil grantRepo (never wired) answers false so the check is a
// no-op rather than a crash.
//
// GrantStateChecker is the stronger form: it also reports the grant's current
// role so a role change (PATCH agent-grants) takes effect on warm entries.
type GrantStateChecker interface {
	GrantState(ctx context.Context, grantID uuid.UUID) (revoked bool, role string, err error)
}

type GrantRevocationChecker interface {
	IsGrantRevoked(ctx context.Context, grantID uuid.UUID) (bool, error)
}

// PrimaryKeyStaleChecker is an optional capability of AgentService: whether the
// agent's original key was replaced or revoked since the cached login (digest is
// what that login saw). DELETE .../keys/primary must end a login on every API
// instance at once, not when its cache entry ages out.
type PrimaryKeyStaleChecker interface {
	IsPrimaryKeyStale(ctx context.Context, agentID uuid.UUID, digest string) (bool, error)
}

// AgentKeyRevocationChecker is an optional capability of AgentService, the
// additional-key twin of GrantRevocationChecker: a cache hit for a login made
// with a key from POST /agents/{id}/keys re-checks that row before it is
// trusted, so DELETE .../keys/{id} takes effect on every API instance at once
// and not only on the one that served the DELETE.
type AgentKeyRevocationChecker interface {
	IsAgentKeyRevoked(ctx context.Context, keyID uuid.UUID) (bool, error)
}

// AgentAPIKeyConfigurable wires the additional-key repository after
// construction. Separate from AgentServiceConfigurable so that existing
// implementations of that interface (test doubles) stay valid.
type AgentAPIKeyConfigurable interface {
	SetAgentAPIKeyRepo(repo repository.AgentAPIKeyRepository)
}

// WorkspaceDeletionChecker is an optional capability of AgentService, the
// same shape as GrantRevocationChecker above but for the OTHER thing that can
// go stale under a cache hit: the workspace itself.
//
// A cache hit skips Authenticate entirely, which is also the only place that
// resolves the workspace via workspaceRepo.GetBySlug/GetByID — both of which
// already filter deleted_at IS NULL. So a workspace soft-deleted mid-TTL kept
// answering from a still-warm cache entry as if it still existed, for
// EVERY agent-scoped route, not just ones a revoked grant would also have
// caught (measured live: a guest key kept reading its own
// now-deleted, now-empty workspace's member routes for the rest of the
// cache window). *agentService implements this by delegating to
// workspaceRepo.GetByID; a nil workspaceRepo (never happens outside a
// misconfigured test) would need its own nil guard the same way grantRepo
// gets one in IsGrantRevoked, but there is no code path that constructs
// agentService without one, so none exists here.
type WorkspaceDeletionChecker interface {
	IsWorkspaceDeleted(ctx context.Context, workspaceID uuid.UUID) (bool, error)
}

// CheckoutHeartbeatExtender is the narrow slice of TaskService that
// agentService.Heartbeat needs to push checkout_expires forward on a live
// heartbeat. Kept separate from the wide TaskService interface deliberately:
// depending on TaskService itself here would need it to exist before
// agentService is constructed, and cmd/api/main.go's wiring order is the
// other way around (agentService's Authenticate is what nearly everything
// else — including taskService's own middleware chain — depends on first).
// *taskService satisfies this structurally; no explicit assertion needed.
type CheckoutHeartbeatExtender interface {
	ExtendCheckoutsOnHeartbeat(ctx context.Context, agentID uuid.UUID)
}

// HeartbeatInput holds optional fields for the heartbeat update.
type HeartbeatInput struct {
	Status        string          `json:"status"`
	Message       string          `json:"message"`
	Metadata      json.RawMessage `json:"metadata"`
	CurrentTaskID *uuid.UUID      `json:"current_task_id,omitempty"`
	// Optional self-report of harness / model; "" / nil = leave unchanged.
	AgentType domain.AgentType `json:"agent_type,omitempty"`
	Model     *string          `json:"model,omitempty"`
}

// AgentService provides business logic for agent management.
type AgentService interface {
	Register(ctx context.Context, input RegisterAgentInput) (*RegisterAgentOutput, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Agent, error)
	Update(ctx context.Context, agent *domain.Agent) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, workspaceID uuid.UUID, filter repository.AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error)
	Heartbeat(ctx context.Context, agentID uuid.UUID, input *HeartbeatInput) error
	Authenticate(ctx context.Context, workspaceSlug, apiKey string) (*domain.Agent, error)
	RotateAPIKey(ctx context.Context, agentID uuid.UUID) (string, error)
	// ListSubAgents returns child agents of a parent.
	// When recursive is true, all descendants (up to 10 levels) are returned via a CTE.
	// When recursive is false, only direct children are returned.
	ListSubAgents(ctx context.Context, parentID uuid.UUID, recursive bool) ([]domain.Agent, error)
	// Agent activity log
	CreateActivityLog(ctx context.Context, entry *domain.AgentActivityLog) error
	ListActivityLog(ctx context.Context, agentID uuid.UUID, filter repository.AgentActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.AgentActivityLog], error)
	// TouchLastSeen bumps the agent's last_heartbeat without changing status.
	// Called when an SSE connection is opened.
	TouchLastSeen(ctx context.Context, agentID uuid.UUID) error
	// GetBySlug returns the agent with the given slug in a workspace, or (nil, nil) if not found.
	GetBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error)
}

// PublishEventInput holds parameters for publishing an event to the bus.
type PublishEventInput struct {
	WorkspaceID uuid.UUID        `json:"workspace_id"`
	ProjectID   uuid.UUID        `json:"project_id"`
	TaskID      *uuid.UUID       `json:"task_id"`
	AgentID     *uuid.UUID       `json:"agent_id"`
	EventType   domain.EventType `json:"event_type"`
	Subject     string           `json:"subject"`
	Payload     map[string]any   `json:"payload"`
	Tags        []string         `json:"tags"`
	TTLSeconds  int              `json:"ttl_seconds"`
	// MemoryHint is an optional hint instructing the event pipeline to persist
	// a memory entry from this event. When nil, auto-extraction rules still apply.
	MemoryHint *domain.MemoryHint `json:"memory_hint,omitempty"`
}

// EventBusService provides business logic for the event bus.
type EventBusService interface {
	Publish(ctx context.Context, input PublishEventInput) (*domain.EventBusMessage, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.EventBusMessage, error)
	List(ctx context.Context, projectID uuid.UUID, filter repository.EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EventBusMessage], error)
	ListEnriched(ctx context.Context, projectID uuid.UUID, filter repository.EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EnrichedEventBusMessage], error)
	GetContext(ctx context.Context, projectID uuid.UUID, opts GetContextOptions) ([]domain.EventBusMessage, error)
	CleanupExpired(ctx context.Context) (int64, error)
}

// EventBusServiceConfigurable extends EventBusService with the ability
// to wire an optional NATS JetStream event bus publisher at runtime.
type EventBusServiceConfigurable interface {
	EventBusService
	SetEventBus(publisher eventbus.Publisher, workspaceRepo repository.WorkspaceRepository, projectRepo repository.ProjectRepository)
	SetMemoryService(ms MemoryService)
}

// GetContextOptions defines options for retrieving context from the event bus.
type GetContextOptions struct {
	TaskID    *uuid.UUID
	AgentID   *uuid.UUID
	EventType *domain.EventType
	Tags      []string
	Limit     int
}

// ActivityLogService provides business logic for activity log entries.
type ActivityLogService interface {
	Log(ctx context.Context, entry *domain.ActivityLog) error
	List(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error)
	ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error)
	// Export returns up to limit activity log entries matching the filter, for CSV/JSON export.
	Export(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, limit int) ([]domain.ActivityLog, error)
}

// SavedViewService provides business logic for saved view management.
type SavedViewService interface {
	Create(ctx context.Context, input domain.CreateSavedViewInput) (*domain.SavedView, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.SavedView, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateSavedViewInput, callerID uuid.UUID) (*domain.SavedView, error)
	Delete(ctx context.Context, id, callerID uuid.UUID) error
	ListByProject(ctx context.Context, projectID, userID uuid.UUID) ([]domain.SavedView, error)
}

// CreateProjectUpdateInput holds the fields for creating a project update.
type CreateProjectUpdateInput struct {
	ProjectID  uuid.UUID           `json:"project_id"`
	Title      string              `json:"title"`
	Status     domain.UpdateStatus `json:"status"`
	Summary    string              `json:"summary"`
	Highlights []domain.TextItem   `json:"highlights"`
	Blockers   []domain.TextItem   `json:"blockers"`
	NextSteps  []domain.TextItem   `json:"next_steps"`
	CreatedBy  uuid.UUID           `json:"created_by"`
}

// ProjectUpdateService provides business logic for project updates.
type ProjectUpdateService interface {
	Create(ctx context.Context, input CreateProjectUpdateInput) (*domain.ProjectUpdate, error)
	List(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ProjectUpdate], error)
	GetLatest(ctx context.Context, projectID uuid.UUID) (*domain.ProjectUpdate, error)
}

// CreateInitiativeInput holds the fields for creating an initiative.
type CreateInitiativeInput struct {
	WorkspaceID uuid.UUID               `json:"workspace_id"`
	Name        string                  `json:"name"`
	Description string                  `json:"description"`
	Status      domain.InitiativeStatus `json:"status"`
	TargetDate  *time.Time              `json:"target_date"`
	CreatedBy   uuid.UUID               `json:"created_by"`
}

// UpdateInitiativeInput holds the fields for partially updating an initiative.
type UpdateInitiativeInput struct {
	Name        *string                  `json:"name"`
	Description *string                  `json:"description"`
	Status      *domain.InitiativeStatus `json:"status"`
	TargetDate  *time.Time               `json:"target_date"`
	// ClearTargetDate removes the deadline; TargetDate is then ignored.
	ClearTargetDate bool `json:"clear_target_date"`
}

// InitiativeService provides business logic for initiative management.
type InitiativeService interface {
	Create(ctx context.Context, input CreateInitiativeInput) (*domain.Initiative, error)
	GetByID(ctx context.Context, id uuid.UUID, viewer domain.ProjectViewer) (*domain.Initiative, error)
	Update(ctx context.Context, id uuid.UUID, input UpdateInitiativeInput) (*domain.Initiative, error)
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, workspaceID uuid.UUID, viewer domain.ProjectViewer) ([]domain.Initiative, error)
	LinkProject(ctx context.Context, initiativeID, projectID uuid.UUID) error
	UnlinkProject(ctx context.Context, initiativeID, projectID uuid.UUID) error
}

// TriageService serves the triage inbox and the dashboard task queries, both
// cross-project reads limited to the projects the viewer may read.
type TriageService interface {
	ListTriageTasks(ctx context.Context, q repository.TaskQuery, pg pagination.Params) (*pagination.Page[domain.Task], error)
	QueryTasks(ctx context.Context, q repository.TaskQuery, pg pagination.Params) (*pagination.Page[domain.Task], error)
}

// WebhookService provides business logic for outbound webhook management.
type WebhookService interface {
	Create(ctx context.Context, input domain.CreateWebhookInput) (*domain.WebhookConfig, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.WebhookConfig, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateWebhookInput) (*domain.WebhookConfig, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.WebhookConfig, error)
	ListDeliveries(ctx context.Context, webhookID uuid.UUID, limit int) ([]domain.WebhookDelivery, error)
	// Dispatch finds active webhooks for the given event type and fires HTTP POSTs
	// asynchronously (fire-and-forget). It never blocks or returns an error to the caller.
	Dispatch(ctx context.Context, workspaceID uuid.UUID, eventType string, payload any)
	// TestDelivery sends a test HTTP POST directly to the webhook's URL, bypassing
	// event subscription filtering. The delivery is recorded in the delivery log.
	// It is asynchronous and always returns immediately.
	TestDelivery(ctx context.Context, webhookID uuid.UUID)
}

// VCSLinkService provides business logic for VCS link management.
type VCSLinkService interface {
	// Create creates a new VCS link, or — when input.Status is explicitly set
	// — upserts onto an existing (task_id, provider, link_type, external_id)
	// match. The returned bool is true on insert, false on update; the
	// returned *domain.VCSLink always reflects the actual persisted row
	// (id/created_at included), never a caller-generated value that the
	// database discarded on conflict.
	Create(ctx context.Context, input domain.CreateVCSLinkInput) (link *domain.VCSLink, created bool, err error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.VCSLink, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error)
	// PatchMetadata merges fleet-writable keys into a pr or commit link's
	// metadata without replacing the keys it does not name. Only
	// domain.AgentWritableVCSMetadataKeys are accepted (a commit link: ship_sha
	// only); anything else — head_sha and ship_set included — is
	// apierror.BadRequest. A changed ship_sha is stamped ship_set from the
	// caller. A link that is missing, on another task, or neither pr nor
	// commit is NotFound.
	PatchMetadata(ctx context.Context, taskID, linkID uuid.UUID, patch map[string]any) (*domain.VCSLink, error)
	// PatchShipSHAByURL writes ship_sha onto every pr link of the workspace
	// that names exactly this MR/PR url, so a caller that knows only the MR
	// (not the card id, which public MR text must not carry) can publish the
	// SHIP. Returns the updated links; NotFound when no link names the url.
	// mayAccessTask, when non-nil, drops links on tasks the caller may not
	// reach (project membership), so the url cannot be used to write into a
	// project the caller is not in; nil applies no such filter.
	PatchShipSHAByURL(ctx context.Context, workspaceID uuid.UUID, mrURL, shipSHA string, mayAccessTask func(taskID uuid.UUID) bool) ([]domain.VCSLink, error)
	// SyncLink re-reads one GitLab MR link of taskID from GitLab and stores
	// the merged MR's head commit and head pipeline (the pipeline only when it
	// ran on that head). For a link added after the merge, which no webhook
	// will reach. Never creates links, changes a link's status or moves the
	// card; a link that is not on taskID is NotFound.
	SyncLink(ctx context.Context, taskID, linkID uuid.UUID) (*VCSLinkSyncResult, error)
	// HandleGitHubPullRequestEvent resolves a GitHub PR webhook payload to a
	// task, upserts the corresponding vcs_link, and on action=closed applies
	// the auto transition policy: in_progress → review, review → done. When
	// multiple PRs are linked to the same task, the transition only fires
	// once all of them are merged/closed. Returns a non-error result that the
	// caller may log; an error is only returned for DB/RPC failures, never
	// for "no task ref" or "no transition".
	HandleGitHubPullRequestEvent(ctx context.Context, ev GitHubWebhookEvent) (PRHandleResult, error)
	// HandleGitLabMergeRequestEvent applies the same webhook → task
	// transition policy as HandleGitHubPullRequestEvent, for a GitLab merge
	// request webhook payload instead of a GitHub pull_request one — the
	// two providers' MRs/PRs are policy-equivalent once reduced to (task
	// ref, terminal state).
	HandleGitLabMergeRequestEvent(ctx context.Context, ev GitLabWebhookEvent) (PRHandleResult, error)
	// HandleGitLabPipelineEvent stores the pipeline state of an MR on the
	// links that already name that MR, so the task badge can show it. It
	// never creates a link and never moves a task: an MR nobody linked is
	// ignored (Updated == 0).
	HandleGitLabPipelineEvent(ctx context.Context, ev GitLabPipelineEvent) (PipelineHandleResult, error)
	// ResolveTaskRef finds the first task actually named by any recognised
	// reference spelling in the given texts — MESH-<uuid>, a /t/<id> link, a
	// Refs/Closes keyword, a #<short id>, or a branch segment — and verifies it
	// exists. Returns uuid.Nil when nothing resolves. Exposed so the push
	// (commit) path gets the same recognition as the pull_request path.
	//
	// workspaceID is the workspace whose secret validated the inbound
	// request (uuid.Nil for the unscoped env fallback — see WebhookSecret's
	// doc comment). When non-nil, a candidate naming a task outside that
	// workspace is treated exactly like a candidate naming no task at all —
	// A secret must only ever be able to touch its own
	// workspace's tasks.
	ResolveTaskRef(ctx context.Context, workspaceID uuid.UUID, sources ...TaskRefSource) (uuid.UUID, TaskRef)
}

// GitHubWebhookEvent is a minimal projection of the fields the orchestrator
// reads from a GitHub pull_request webhook payload. Defined in the service
// layer so the handler wire format can evolve independently.
type GitHubWebhookEvent struct {
	Action     string // "opened" | "closed" | "synchronize" | "reopened" | ...
	PRNumber   int
	PRTitle    string
	PRBody     string
	PRHTMLURL  string
	PRState    string
	PRMerged   bool
	PRMergedAt *time.Time // pull_request.merged_at in UTC; nil when not merged or unknown
	MergeSHA   string     // pull_request.merge_commit_sha (empty for non-merge close)
	PRBranch   string     // pull_request.head.ref — branches cut from a task often carry its id
	Repository string     // owner/name
	// WorkspaceID is the workspace whose configured webhook_secret validated
	// this delivery (uuid.Nil when it matched the instance-wide env
	// fallback instead — see WebhookSecret's doc comment). Task-ref
	// resolution is scoped to this workspace so a workspace B secret cannot
	// touch a task in workspace A or C.
	WorkspaceID uuid.UUID
}

// GitLabWebhookEvent is a minimal projection of the fields the orchestrator
// reads from a GitLab "Merge Request Hook" webhook payload's
// object_attributes + project. Defined in the service layer so the handler
// wire format can evolve independently — mirrors GitHubWebhookEvent.
type GitLabWebhookEvent struct {
	Action      string // object_attributes.action: "open" | "close" | "reopen" | "update" | "merge" | "approved" | ...
	MRIID       int    // object_attributes.iid — project-scoped, NOT the global MR id
	MRTitle     string
	MRBody      string // object_attributes.description
	MRURL       string // object_attributes.url
	MRState     string // object_attributes.state: "opened" | "closed" | "merged" | "locked"
	MergeSHA    string // object_attributes.merge_commit_sha (empty for non-merge close)
	HeadSHA     string // object_attributes.last_commit.id — the MR's current head
	MRBranch    string // object_attributes.source_branch — branches cut from a task often carry its id
	ProjectPath string // project.path_with_namespace, e.g. "entire-vc/evc-mesh"
	// WorkspaceID is GitHubWebhookEvent.WorkspaceID's GitLab counterpart —
	// the workspace whose webhook_secret validated this delivery (uuid.Nil
	// for the env fallback). See that field's doc comment.
	WorkspaceID uuid.UUID
}

// GitLabPipelineEvent is the projection of a GitLab "Pipeline Hook" payload
// the service reads: the pipeline and the merge request it ran for.
type GitLabPipelineEvent struct {
	PipelineID  int64
	Status      string // object_attributes.status
	SHA         string // object_attributes.sha: the commit the pipeline ran on
	MRIID       int    // merge_request.iid; 0 for a branch pipeline with no MR
	MRURL       string // merge_request.url
	ProjectPath string // project.path_with_namespace
	// WorkspaceID is the workspace whose webhook secret validated the
	// delivery (uuid.Nil for the env fallback), as in GitLabWebhookEvent.
	WorkspaceID uuid.UUID
}

// PipelineHandleResult reports what a pipeline event did. Reason is a stable
// identifier: "no_merge_request", "unknown_status", "no_link".
type PipelineHandleResult struct {
	Updated int
	Reason  string
}

// PRHandleResult describes what happened when processing a pull_request event.
// Transitioned == false with Reason != "" means the orchestrator deliberately
// did not move the task. Reason values are stable identifiers suitable for
// logging: "no_task_ref", "not_closed", "closed_without_merge",
// "awaiting_other_prs", "source_status_not_eligible", "post_merge_ac_pending",
// "held_by_controller", "human_gate_active", "completion_signal_pending",
// "transitioned".
type PRHandleResult struct {
	TaskID       uuid.UUID
	OldStatus    string // status slug; empty when no task resolved
	NewStatus    string // status slug; empty when no transition
	Transitioned bool
	Reason       string
	// LinksSynced is how many existing links had their status refreshed by an
	// ambiguous_task_ref delivery (no task chosen, no transition). 0 otherwise.
	LinksSynced int
}

// IntegrationService provides business logic for workspace integration configs.
type IntegrationService interface {
	Configure(ctx context.Context, input domain.CreateIntegrationInput) (*domain.IntegrationConfig, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.IntegrationConfig, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateIntegrationInput) (*domain.IntegrationConfig, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.IntegrationConfig, error)
}

// CreateInviteInput holds parameters for creating a workspace invite.
type CreateInviteInput struct {
	WorkspaceID uuid.UUID
	Email       string
	Role        string
	InvitedBy   uuid.UUID
}

// AcceptInviteInput holds parameters for accepting an invite and registering
// (or joining with an already-authenticated session when AuthenticatedUserID is set).
type AcceptInviteInput struct {
	Token               string
	Name                string
	Password            string
	AuthenticatedUserID uuid.UUID
}

// Invite delivery statuses reported by CreateInvite and ResendInvite.
const (
	// InviteDeliverySent means the invitation email was handed to the SMTP server.
	InviteDeliverySent = "sent"
	// InviteDeliveryNotConfigured means no SMTP host is configured, so no email
	// was attempted. This is the normal state of a fresh self-hosted instance,
	// not an error: the invite exists and its link is usable.
	InviteDeliveryNotConfigured = "not_configured"
	// InviteDeliveryFailed means email is configured but the send failed.
	InviteDeliveryFailed = "failed"
)

// InviteDelivery reports what actually happened to the invitation email, so that
// callers can stop conflating "created" with "delivered".
//
// Creating the invite and mailing it are separate outcomes: the invite row is
// written first and is valid regardless of whether any mail could be sent. URL
// is therefore always populated — it is the fallback delivery channel when
// Status is not InviteDeliverySent, and the inviter is expected to pass it on
// themselves.
type InviteDelivery struct {
	// Status is one of InviteDeliverySent, InviteDeliveryNotConfigured, InviteDeliveryFailed.
	Status string
	// URL is the invite accept link. Always set.
	URL string
	// Error carries the send failure message when Status is InviteDeliveryFailed.
	Error string
}

// Sent reports whether an invitation email actually went out.
func (d InviteDelivery) Sent() bool { return d.Status == InviteDeliverySent }

// CreateInviteResult is the outcome of creating an invite: the stored invite
// plus what became of its email.
type CreateInviteResult struct {
	Invite   *domain.WorkspaceInvite
	Delivery InviteDelivery
}

// WorkspaceInviteService provides business logic for workspace invite management.
type WorkspaceInviteService interface {
	// CreateInvite creates a pending invite and attempts to email it. A failure
	// to send is reported in the returned delivery status, not as an error: the
	// invite is created either way and the caller is handed its link.
	CreateInvite(ctx context.Context, input CreateInviteInput) (*CreateInviteResult, error)
	// ListInvites returns all pending (non-expired, unaccepted) invites for a workspace.
	ListInvites(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceInvite, error)
	// ResendInvite re-sends the invitation email for an existing pending invite,
	// reporting the outcome in the returned delivery status.
	// workspaceID is the workspace named in the route: the invite must be one of
	// its own, or a caller could re-send a stranger's invite from their own
	// workspace and mail that stranger's invitee on demand.
	ResendInvite(ctx context.Context, workspaceID, inviteID uuid.UUID) (InviteDelivery, error)
	// RevokeInvite deletes a pending invite. workspaceID is the workspace named in
	// the route; see ResendInvite for why it is not optional.
	RevokeInvite(ctx context.Context, workspaceID, inviteID uuid.UUID) error
	// GetByToken returns invite info for a given token (used by the accept-invite page).
	// Returns nil when the token does not exist or the invite is expired/accepted.
	GetByToken(ctx context.Context, token string) (*domain.WorkspaceInvite, error)
	// AcceptInvite accepts the invite: creates the user if needed, adds them to the workspace,
	// marks the invite accepted, and returns both access and refresh tokens for the new/existing user.
	AcceptInvite(ctx context.Context, input AcceptInviteInput) (accessToken, refreshToken string, err error)
}

// WorkspaceMemberService provides business logic for workspace member management.
type WorkspaceMemberService interface {
	ListMembers(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceMemberWithUser, error)
	// GetMember returns one membership with its user details, or (nil, nil) when
	// the user is not a member of this workspace.
	GetMember(ctx context.Context, workspaceID, userID uuid.UUID) (*domain.WorkspaceMemberWithUser, error)
	AddMember(ctx context.Context, workspaceID uuid.UUID, email, role string, invitedBy uuid.UUID) (*domain.WorkspaceMemberWithUser, error)
	// AddMemberWithCreate adds an existing user or creates a new one (when password is provided).
	// name sets the display name of a newly created account; it falls back to the address.
	AddMemberWithCreate(ctx context.Context, workspaceID uuid.UUID, email, name, role, password string, invitedBy uuid.UUID) (*domain.WorkspaceMemberWithUser, error)
	UpdateMemberRole(ctx context.Context, workspaceID, targetUserID uuid.UUID, newRole string) error
	// SetMemberDisplayName fills in a member's display name. Refuses when that
	// member has already set their own — the name is account-wide, so overwriting
	// a chosen one from inside one workspace would change how the person appears
	// in every other workspace they belong to.
	SetMemberDisplayName(ctx context.Context, workspaceID, targetUserID uuid.UUID, name string) error
	// SetMemberEmail, SetMemberPassword and SetMemberUsername change another
	// member's sign-in identity. The actor must be a person who is an owner or
	// admin at least as senior as the target in EVERY workspace the target
	// belongs to; never on yourself, never on an agent's service account.
	// A password change ends the target's sessions and is audited without the
	// password.
	SetMemberEmail(ctx context.Context, workspaceID, targetUserID uuid.UUID, email string) error
	SetMemberPassword(ctx context.Context, workspaceID, targetUserID uuid.UUID, password string) error
	SetMemberUsername(ctx context.Context, workspaceID, targetUserID uuid.UUID, username string) error
	// UpdateMemberProfile applies a partial update of a member's team profile
	// (capabilities, responsibility zone, availability) — the human side of
	// UpdateAgentProfile, read back by the team directory.
	UpdateMemberProfile(ctx context.Context, workspaceID, targetUserID uuid.UUID, upd domain.MemberProfileUpdate) error
	RemoveMember(ctx context.Context, workspaceID, targetUserID uuid.UUID) error
	GetMyRole(ctx context.Context, workspaceID, userID uuid.UUID) (string, error)
	// SearchUsers finds accounts callerID may add to workspaceID, annotated with
	// membership status. callerID bounds what is visible — see the repository.
	SearchUsers(ctx context.Context, workspaceID, callerID uuid.UUID, query string) ([]domain.UserWithMemberStatus, error)
}

// InviteAgentResult is InviteAgent's return value — the grant plus the raw
// API key, which exists nowhere else once this call returns (task U3, spec's
// "Секрет" section: the value is returned only here, never re-derivable, and
// callers must not persist or log it themselves).
type InviteAgentResult struct {
	Grant *domain.AgentWorkspaceGrant
	// APIKey is the raw, unhashed key. Show it to the caller once; nothing
	// else in this codebase should ever hold onto it past this response.
	APIKey string
	// Reactivated is true when this call revived a previously-revoked
	// connection (AC6's "same row, new key") rather than inserting a new one
	// — the handler uses this to pick 200 vs 201.
	Reactivated bool
}

// AgentWorkspaceGrantService provides business logic for connecting an agent
// to a workspace other than its home one (task U3): invite, revoke, and the
// two listings. The workspace side always initiates (see the task
// description's "Почему приглашает принимающая сторона") — nothing here lets
// an agent request access to a workspace on its own behalf.
type AgentWorkspaceGrantService interface {
	// InviteAgent connects agentID to workspaceID with role, generating and
	// returning a fresh API key formatted for workspaceID.
	//
	// Branches on whether a connection already exists (AC6):
	//   - none at all           → INSERT, Reactivated=false (handler: 201)
	//   - exists, active        → apierror.Conflict — refuses to silently
	//     replace a working connection out from under whatever is using it
	//   - exists, revoked       → REACTIVATE the same row with a fresh key,
	//     Reactivated=true (handler: 200) — the one way back in after a
	//     revoke, mirroring re-inviting a removed human member
	InviteAgent(ctx context.Context, workspaceID, agentID uuid.UUID, role string, invitedBy uuid.UUID) (*InviteAgentResult, error)
	// RevokeGrant sets revoked_at on grantID, scoped to workspaceID so a
	// grant_id belonging to a DIFFERENT workspace 404s rather than revoking
	// (or leaking the existence of) someone else's connection. Idempotent: an
	// already-revoked grant still reports success.
	RevokeGrant(ctx context.Context, workspaceID, grantID uuid.UUID) error
	// ListWorkspaceAgents returns every agent currently connected to
	// workspaceID (active grants only), with role and agent brief info.
	ListWorkspaceAgents(ctx context.Context, workspaceID uuid.UUID) ([]domain.AgentWorkspaceGrantWithAgent, error)
	// ListAgentWorkspaces returns every workspace agentID currently holds an
	// active connection to.
	ListAgentWorkspaces(ctx context.Context, agentID uuid.UUID) ([]domain.AgentWorkspaceGrantWithWorkspace, error)
	// UpdateGrantRole changes only the role of an active grant (admin/member/
	// viewer; owner is refused) without touching its key. Revoked grants are
	// not reactivated (409). Same role is an idempotent success.
	UpdateGrantRole(ctx context.Context, workspaceID, grantID uuid.UUID, newRole string) (*domain.AgentWorkspaceGrant, error)
}

// ProjectMemberService provides business logic for project member management.
type ProjectMemberService interface {
	ListMembers(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectMemberWithUser, error)
	AddMember(ctx context.Context, projectID, userID uuid.UUID, role string) (*domain.ProjectMemberWithUser, error)
	AddAgentMember(ctx context.Context, projectID, agentID uuid.UUID, role string) (*domain.ProjectMemberWithUser, error)
	UpdateMemberRole(ctx context.Context, projectID, userID uuid.UUID, newRole string) error
	RemoveMember(ctx context.Context, projectID, userID uuid.UUID) error
	RemoveAgentMember(ctx context.Context, projectID, agentID uuid.UUID) error
}

// RuleService provides business logic for governance rule management.
type RuleService interface {
	Create(ctx context.Context, input CreateRuleInput) (*domain.Rule, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Rule, error)
	Update(ctx context.Context, id uuid.UUID, input UpdateRuleInput) (*domain.Rule, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID, includeDisabled bool) ([]domain.Rule, error)
	ListByProject(ctx context.Context, projectID uuid.UUID, includeDisabled bool) ([]domain.Rule, error)
	ListByAgent(ctx context.Context, agentID uuid.UUID, includeDisabled bool) ([]domain.Rule, error)
	// GetEffective resolves inheritance and returns the effective rules for the given context.
	GetEffective(ctx context.Context, ruleCtx RuleContext) ([]domain.Rule, error)
	// Evaluate runs effective rules through evaluators and returns violations.
	Evaluate(ctx context.Context, input EvaluateInput) ([]domain.RuleViolation, error)
}

// RulesService provides business logic for the workspace/project rules system (Sprint 20).
type RulesService interface {
	// Team Directory
	GetTeamDirectory(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectory, error)
	// GetTeamDirectoryTree returns the team directory in hierarchical (tree) format with project affiliations.
	GetTeamDirectoryTree(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectoryTree, error)
	UpdateAgentProfile(ctx context.Context, agentID uuid.UUID, profile domain.AgentProfileUpdate) error

	// Assignment Rules
	GetWorkspaceAssignmentRules(ctx context.Context, workspaceID uuid.UUID) (*domain.AssignmentRulesConfig, error)
	SetWorkspaceAssignmentRules(ctx context.Context, workspaceID uuid.UUID, config domain.AssignmentRulesConfig) error
	GetEffectiveAssignmentRules(ctx context.Context, projectID uuid.UUID) (*domain.EffectiveAssignmentRules, error)
	SetProjectAssignmentRules(ctx context.Context, projectID uuid.UUID, config domain.AssignmentRulesConfig) error

	// Workflow Rules
	GetProjectWorkflowRules(ctx context.Context, projectID uuid.UUID, callerAgentID *uuid.UUID) (*domain.WorkflowRulesResponse, error)
	SetProjectWorkflowRules(ctx context.Context, projectID uuid.UUID, config domain.WorkflowRulesConfig) error

	// Violations
	ListViolations(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.RuleViolationLog, error)
	LogViolation(ctx context.Context, v *domain.RuleViolationLog) error

	// Config Import/Export (Sprint 21)
	ImportConfig(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.ImportResult, error)
	ExportConfig(ctx context.Context, workspaceID uuid.UUID) ([]byte, error)
	ImportTeam(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.TeamImportResult, error)

	// Workflow Templates (Sprint 21)
	GetWorkflowTemplates(ctx context.Context, workspaceID uuid.UUID) (map[string]domain.WorkflowRulesConfig, error)
	SetWorkflowTemplates(ctx context.Context, workspaceID uuid.UUID, templates map[string]domain.WorkflowRulesConfig) error
}

// CreateRecurringInput holds parameters for creating a recurring schedule.
type CreateRecurringInput struct {
	WorkspaceID         uuid.UUID
	ProjectID           uuid.UUID
	TitleTemplate       string
	DescriptionTemplate string
	Frequency           domain.RecurringFrequency
	CronExpr            string
	Timezone            string
	AssigneeID          *uuid.UUID
	AssigneeType        domain.AssigneeType
	Priority            domain.Priority
	Labels              []string
	StatusID            *uuid.UUID
	IsActive            bool
	StartsAt            time.Time
	EndsAt              *time.Time
	MaxInstances        *int
	CreatedBy           uuid.UUID
	CreatedByType       domain.ActorType
}

// UpdateRecurringInput holds parameters for updating a recurring schedule.
// All fields are optional (pointer = nil means "don't change").
type UpdateRecurringInput struct {
	TitleTemplate       *string
	DescriptionTemplate *string
	Frequency           *domain.RecurringFrequency
	CronExpr            *string
	Timezone            *string
	AssigneeID          *uuid.UUID
	AssigneeType        *domain.AssigneeType
	Priority            *domain.Priority
	Labels              *[]string
	StatusID            *uuid.UUID
	IsActive            *bool
	EndsAt              *time.Time
	MaxInstances        *int
}

// RecurringService provides business logic for recurring task schedules.
type RecurringService interface {
	Create(ctx context.Context, input CreateRecurringInput) (*domain.RecurringSchedule, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.RecurringSchedule, error)
	Update(ctx context.Context, id uuid.UUID, input UpdateRecurringInput) (*domain.RecurringSchedule, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByProject(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.RecurringSchedule], error)

	// TriggerNow creates the next instance immediately, ignoring next_run_at.
	// Returns the created task instance.
	TriggerNow(ctx context.Context, id uuid.UUID) (*domain.Task, error)

	// GetHistory returns all task instances for a recurring schedule, newest first.
	GetHistory(ctx context.Context, id uuid.UUID, pg pagination.Params) (*pagination.Page[domain.RecurringInstanceSummary], error)

	// RunDue is called by the scheduler goroutine. It finds all active schedules
	// where next_run_at <= now and creates task instances for each.
	// Returns the number of instances created.
	RunDue(ctx context.Context) (int, error)
}

// TaskTemplateService provides business logic for reusable task templates.
type TaskTemplateService interface {
	Create(ctx context.Context, input domain.CreateTemplateInput) (*domain.TaskTemplate, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.TaskTemplate, error)
	List(ctx context.Context, projectID uuid.UUID) ([]domain.TaskTemplate, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateTemplateInput) (*domain.TaskTemplate, error)
	Delete(ctx context.Context, id uuid.UUID) error
	// CreateTaskFromTemplate instantiates a new task from the given template, applying
	// any caller-supplied field overrides (title, description, priority, labels,
	// assignee_id, assignee_type, status_id, estimated_hours).
	CreateTaskFromTemplate(ctx context.Context, templateID, createdBy uuid.UUID, createdByType domain.ActorType, overrides map[string]any) (*domain.Task, error)
}

// AnalyticsMetrics holds aggregated workspace/project metrics.
type AnalyticsMetrics struct {
	TaskMetrics  TaskMetrics  `json:"task_metrics"`
	AgentMetrics AgentMetrics `json:"agent_metrics"`
	EventMetrics EventMetrics `json:"event_metrics"`
	CostMetrics  CostMetrics  `json:"cost_metrics"`
	Timeline     []DayMetric  `json:"timeline"`
}

// TaskMetrics holds task-level aggregated data.
type TaskMetrics struct {
	Total int `json:"total"`
	// Overdue is the tasks in scope past their due date and not done or
	// cancelled, now (a snapshot, like Total).
	Overdue             int            `json:"overdue"`
	ByStatusCategory    map[string]int `json:"by_status_category"`
	ByPriority          map[string]int `json:"by_priority"`
	CreatedThisPeriod   int            `json:"created_this_period"`
	CompletedThisPeriod int            `json:"completed_this_period"`
	// ByAssignee and ByProject are the same snapshot as ByStatusCategory (all
	// tasks in scope, not the period), largest first.
	ByAssignee []AssigneeCountRow `json:"by_assignee"`
	ByProject  []ProjectCountRow  `json:"by_project"`
}

// AssigneeCountRow is the number of tasks held by one assignee. AssigneeID is nil
// and AssigneeType "unassigned" for tasks nobody holds.
type AssigneeCountRow struct {
	AssigneeID   *uuid.UUID `json:"assignee_id"`
	AssigneeType string     `json:"assignee_type"`
	Name         string     `json:"name"`
	Count        int        `json:"count"`
}

// ProjectCountRow is the number of tasks in one project.
type ProjectCountRow struct {
	ProjectID   uuid.UUID `json:"project_id"`
	ProjectName string    `json:"project_name"`
	Count       int       `json:"count"`
}

// AgentMetrics holds agent-level aggregated data.
type AgentMetrics struct {
	TotalAgents  int            `json:"total_agents"`
	ActiveAgents int            `json:"active_agents"`
	TasksByAgent []AgentTaskRow `json:"tasks_by_agent"`
}

// AgentTaskRow holds per-agent task completion stats.
type AgentTaskRow struct {
	AgentID   uuid.UUID `json:"agent_id"`
	AgentName string    `json:"agent_name"`
	Completed int       `json:"completed"`
}

// EventMetrics holds event bus aggregated data.
type EventMetrics struct {
	TotalEvents int            `json:"total_events"`
	ByType      map[string]int `json:"by_type"`
	// RetainedSince is the created_at of the oldest row currently alive in the
	// short-lived event_bus_messages queue for this scope (nil if the queue
	// holds nothing for it right now). It is NOT the start of the requested
	// period — it reflects what the TTL-bounded queue still physically has.
	RetainedSince *time.Time `json:"retained_since"`
	// PeriodFullyCovered is true only when the requested period's start is
	// not before RetainedSince, i.e. the queue's current contents actually
	// span the whole requested window. False (including when RetainedSince
	// is nil) means TotalEvents/ByType cannot be trusted as a historical
	// count for this period — the queue's TTL may have already dropped rows.
	PeriodFullyCovered bool `json:"period_fully_covered"`
}

// DayMetric holds the daily task creation/completion counts.
type DayMetric struct {
	Date      string `json:"date"`
	Created   int    `json:"created"`
	Completed int    `json:"completed"`
}

// CostMetrics holds aggregated agent-session cost/token data for a workspace/period,
// sourced from agent_sessions (populated by the fiddler session_report MCP tool).
type CostMetrics struct {
	TotalCost            float64 `json:"total_cost"`
	TotalTokensIn        int64   `json:"total_tokens_in"`
	TotalTokensOut       int64   `json:"total_tokens_out"`
	SessionCount         int     `json:"session_count"`
	ReportedSessionCount int     `json:"reported_session_count"`
	// A reporter said the figure is unknown for at least one session in the period: the
	// totals are the known sum. Per measure.
	CostIncomplete      bool             `json:"cost_incomplete"`
	TokensInIncomplete  bool             `json:"tokens_in_incomplete"`
	TokensOutIncomplete bool             `json:"tokens_out_incomplete"`
	ByAgent             []AgentCostRow   `json:"by_agent"`
	ByProject           []ProjectCostRow `json:"by_project"`
	ByDay               []DayCostMetric  `json:"by_day"`
	TopTasks            []TaskCostRow    `json:"top_tasks"`
}

// AgentCostRow holds per-agent spend/token stats for the period.
type AgentCostRow struct {
	AgentID   uuid.UUID `json:"agent_id"`
	AgentName string    `json:"agent_name"`
	Cost      float64   `json:"cost"`
	TokensIn  int64     `json:"tokens_in"`
	TokensOut int64     `json:"tokens_out"`
}

// ProjectCostRow holds per-project spend/token stats for the period.
type ProjectCostRow struct {
	ProjectID   uuid.UUID `json:"project_id"`
	ProjectName string    `json:"project_name"`
	Cost        float64   `json:"cost"`
	TokensIn    int64     `json:"tokens_in"`
	TokensOut   int64     `json:"tokens_out"`
}

// DayCostMetric holds the daily spend/token totals.
type DayCostMetric struct {
	Date      string  `json:"date"`
	Cost      float64 `json:"cost"`
	TokensIn  int64   `json:"tokens_in"`
	TokensOut int64   `json:"tokens_out"`
}

// TaskCostRow holds spend/token stats for a single task (used for the top-N leaderboard).
type TaskCostRow struct {
	TaskID       uuid.UUID `json:"task_id"`
	TaskTitle    string    `json:"task_title"`
	Cost         float64   `json:"cost"`
	TokensIn     int64     `json:"tokens_in"`
	TokensOut    int64     `json:"tokens_out"`
	SessionCount int       `json:"session_count"`
}

// AnalyticsFilter defines the filtering parameters for analytics queries.
type AnalyticsFilter struct {
	WorkspaceID uuid.UUID
	ProjectID   *uuid.UUID
	From        time.Time
	To          time.Time
	// TopTasksSort selects the ordering of cost_metrics.top_tasks before LIMIT 10.
	// Empty means TopTasksSortCost. Only the values below are valid.
	TopTasksSort string
	// Viewer is whose project access bounds every aggregate. The zero value sees
	// no project at all (fail closed).
	Viewer AnalyticsViewer
}

// AnalyticsViewer is the caller the aggregates are computed for: the same rule as
// RequireProjectMember. A user sees the projects they are a member of, owner and
// admin see every project (AllProjects); an agent sees only its own memberships.
// Rows that belong to no project (an agent session without a task) are counted
// only for AllProjects: they cannot be shown not to come from a hidden project.
type AnalyticsViewer struct {
	ActorID     uuid.UUID
	Agent       bool
	AllProjects bool
}

// Allowed AnalyticsFilter.TopTasksSort values.
const (
	// TopTasksSortCost orders by SUM(estimated_cost) DESC (default).
	TopTasksSortCost = "cost"
	// TopTasksSortTokens orders by SUM(tokens_in)+SUM(tokens_out) DESC.
	TopTasksSortTokens = "tokens"
)

// AnalyticsService provides business logic for analytics queries.
type AnalyticsService interface {
	GetMetrics(ctx context.Context, filter AnalyticsFilter) (*AnalyticsMetrics, error)
	// GetUsage answers the agent usage analytics (turns, tokens, ≈ $ by API
	// price, duration, cards done) cut by one dimension over time.
	GetUsage(ctx context.Context, q UsageQuery) (*UsageResult, error)
}

// SetProjectKnowledgeInput holds parameters for writing a project knowledge entry.
type SetProjectKnowledgeInput struct {
	WorkspaceID uuid.UUID
	ProjectID   uuid.UUID
	AgentID     *uuid.UUID
	Key         string
	Value       string   // stored as Content
	Category    string   // optional, stored as "category:{value}" tag
	Tags        []string // additional tags
	SourceType  string   // "agent" | "human"
	SourceURL   *string
}

// WSPublisher publishes JSON-encoded events to a Redis pub/sub channel
// for delivery to connected WebSocket clients.
type WSPublisher interface {
	Publish(ctx context.Context, channel string, event any) error
}

// MentionService provides business logic for comment @-mentions.
type MentionService interface {
	List(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, filter repository.MentionFilter) ([]domain.CommentMentionView, error)
	MarkSeen(ctx context.Context, commentID, mentionedID uuid.UUID) error
	CountUnseen(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, workspaceID uuid.UUID, viewer domain.ProjectViewer) (int64, error)
}

// DocumentMentionService is MentionService for @-mentions inside document
// comments.
//
// Separate from MentionService rather than a widened version of it: the view it
// returns names a document and no task, and merging the two would mean a
// nullable task id on a shared view that every consumer has to branch on anyway
// — the same branch, minus the compiler checking that it happened.
type DocumentMentionService interface {
	List(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, filter repository.MentionFilter) ([]domain.DocumentCommentMentionView, error)
	MarkSeen(ctx context.Context, commentID, mentionedID uuid.UUID) error
	CountUnseen(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, workspaceID uuid.UUID) (int64, error)
}

// RelayPublisher is the optional interface for publishing artifacts to Team Relay.
// Publish returns the artifact's public (browser-renderable) URL only when publication
// is confirmed — the relay accepted the upload and the URL serves to an anonymous
// browser; it returns "" for private/unpublished shares and when confirmation fails,
// so a non-empty URL is safe to advertise as publicly openable. The agent key that
// authenticated the upload (empty string for public shares) is returned alongside;
// errors carry transport-level failures.
type RelayPublisher interface {
	Publish(ctx context.Context, taskID uuid.UUID, artifactName string, content []byte, contentType string) (publicURL, agentKey string, err error)
}

// ArtifactServiceConfigurable allows optional relay publisher to be injected after construction.
type ArtifactServiceConfigurable interface {
	SetRelayPublisher(p RelayPublisher)
}

// UpsertProjectIntegrationInput holds data for creating/updating a project integration.
type UpsertProjectIntegrationInput struct {
	Enabled            bool
	ShareID            string // relay share UUID (preferred; works for private sync folders)
	ShareSlug          string
	AgentKey           string // empty = keep existing
	Subfolder          string
	IncludeProjectSlug bool
	// DocsMountPath is the mount-point switch from R3/R5-A (domain.TeamRelaySettings.
	// DocsMountPath) — where the share's subtree is grafted into the project's Docs
	// tree. Empty means the project root. Threading it through here is what makes
	// PATCH able to change it at all: before this field existed, UpsertTeamRelay
	// rebuilt TeamRelaySettings from only the 4 fields above and wrote the result
	// as a full settings replace, which would have silently wiped any
	// DocsMountPath a caller had set — the only prior writer of that column was a
	// hand-run migration/SQL statement, never this API.
	DocsMountPath string
	// ExcludedPaths and SyncIntervalMinutes are the mount-side settings from
	// domain.TeamRelaySettings, threaded here for the same reason
	// DocsMountPath is: the upsert rebuilds settings as a full replace, so a
	// field without a presence here is a field every PATCH silently wipes.
	//
	// ExcludedPaths nil = "not sent" (read-side default ["artifacts"] applies);
	// an empty non-nil slice = the deliberate "mount everything" state.
	// SyncIntervalMinutes nil = default cadence; explicit 0 = scheduled sync
	// off. Refused below MinTeamRelaySyncInterval in UpsertTeamRelay.
	ExcludedPaths       []string
	SyncIntervalMinutes *int
	CreatedBy           *uuid.UUID
}

// ProjectIntegrationService manages project-level integrations.
type ProjectIntegrationService interface {
	GetTeamRelay(ctx context.Context, projectID uuid.UUID) (*domain.ProjectIntegration, error)
	UpsertTeamRelay(ctx context.Context, projectID uuid.UUID, input UpsertProjectIntegrationInput) (*domain.ProjectIntegration, error)
	DeleteTeamRelay(ctx context.Context, projectID uuid.UUID) error
	List(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectIntegration, error)
	// GetBinding, UpsertBinding and DeleteBinding are the project level of any
	// extension, keyed by its manifest id (docs/extensions/api.md, "Project
	// routes"). Settings are stored as given: the caller has already checked them
	// against the manifest. GetBinding returns apierror.NotFound when none is set.
	GetBinding(ctx context.Context, projectID uuid.UUID, extensionID string) (*domain.ProjectIntegration, error)
	UpsertBinding(ctx context.Context, projectID uuid.UUID, extensionID string, input UpsertProjectBindingInput) (*domain.ProjectIntegration, error)
	DeleteBinding(ctx context.Context, projectID uuid.UUID, extensionID string) error
	// SearchTR looks up the TR integration by share_slug, calls the relay file-list API,
	// filters in-memory by q (case-insensitive contains on name+path), and returns up to limit results.
	// Returns apierror.NotFound when the share_slug is not configured in any project.
	SearchTR(ctx context.Context, shareSlug, q string, limit int) ([]domain.RelayFileItem, error)
}

// MentionablesService searches for @-mentionable workspace members (agents and users).
type MentionablesService interface {
	Search(ctx context.Context, workspaceID uuid.UUID, query string, limit int) ([]domain.Mentionable, error)
}

// RememberResult is returned by MemoryService.Remember.
type RememberResult struct {
	// Outcome is "created" or "updated".
	Outcome string
	// Version is the version this write produced: 1 for a create, previous+1 for
	// an update. A caller that wants its next write to be conditional passes this
	// value back as expected_version.
	Version int
	// EmbeddingPending is true when Remember fired an async embedding goroutine
	// (embedAndStore) that has not necessarily completed by the time this result
	// is returned. While pending, the row is invisible to the dense/vector recall
	// arm (it fails vectorCandidateIDs's predicate) even though Recall's
	// search_mode still reports "hybrid" — nothing errored, the write just hasn't
	// landed yet. A caller that recalls immediately after remembering should treat
	// EmbeddingPending=true as "expect BM25-only results for this row for a short
	// window", not as a signal to retry or wait. Always false when no embedder is
	// configured (embedding.IsNoop) — there is nothing pending in that case.
	EmbeddingPending bool
	// Warning is set when the write succeeded but something about it is worth
	// flagging to the caller without failing the request — currently only a
	// missing reason under MESH_MEMORY_REQUIRE_REASON=warn (see
	// requireMemoryReasonMode). Empty when there is nothing to warn about.
	Warning string
	// Archived is true when the write landed on a hand-archived memory: the
	// content was updated, the archive flag was kept. Hint then
	// tells the caller how to bring the memory back into recall.
	Archived bool
	Hint     string
}

// MemoryService provides business logic for agent persistent memory.
// MemoryProjectWriteCheck authorizes a resolved destination before a memory write.
type MemoryProjectWriteCheck func(projectID uuid.UUID) error

type MemoryService interface {
	// Remember writes a memory. intent carries the reason for the write and,
	// optionally, the version the caller expects to be overwriting — a mismatch
	// returns *domain.MemoryVersionConflictError instead of overwriting.
	Remember(ctx context.Context, mem *domain.Memory, intent domain.MemoryWriteIntent, checks ...MemoryProjectWriteCheck) (RememberResult, error)
	// ListRevisions returns one memory's recorded history, newest version first.
	ListRevisions(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error)
	// Recall runs a hybrid (BM25 + vector) search. It FAILS OPEN when the embedder
	// is down: results are still returned, served by the BM25 arm alone. The
	// returned domain.SearchMode says which mode the call was actually served in
	// ("hybrid" | "bm25-only") so that degradation is visible to callers instead
	// of hiding in a log line.
	Recall(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.SearchMode, error)
	// RecallWithStats is Recall plus the per-arm row counts (domain.RecallStats).
	// Additive on purpose: SearchMode says the dense arm RAN, not that it
	// returned anything, so "hybrid" is compatible with a vector arm that matched
	// zero rows corpus-wide. Callers that need to tell those apart — the REST
	// envelope, and through it the CI recall gate — use this one.
	RecallWithStats(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.RecallStats, error)
	// ListMemories executes a richly-filtered, paginated list query backed by the repository.
	ListMemories(ctx context.Context, filter domain.MemoryListFilter) (*RecallResult, error)
	// GetProjectKnowledge returns memories for a project (project-scoped) or workspace tier.
	// filter.Limit/Offset/MinImportance/TagsAny apply to the workspace-tier (projectID=nil).
	// Returns memories and the total count before pagination.
	GetProjectKnowledge(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error)
	// SetProjectKnowledge upserts a project-scoped knowledge entry. Returns "created" or "updated".
	SetProjectKnowledge(ctx context.Context, input SetProjectKnowledgeInput) (*domain.Memory, string, error)
	// Forget removes a memory, first recording what it said and why it is being
	// removed, so that a deletion does not erase the fact that it happened.
	Forget(ctx context.Context, id uuid.UUID, actorAgentID *uuid.UUID, isAdmin bool, reason string) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Memory, error)
	// ExportMemories returns YAML-encoded memories for the given workspace (optionally filtered by project).
	ExportMemories(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]byte, error)
	// ImportMemories parses a YAML export and upserts each memory. Returns the count imported.
	ImportMemories(ctx context.Context, workspaceID uuid.UUID, data []byte, checks ...MemoryProjectWriteCheck) (int, error)
	// BatchEmbed finds all memories without an embedding and embeds them using the configured embedder.
	// Returns the count of memories that were successfully embedded.
	BatchEmbed(ctx context.Context, workspaceID uuid.UUID) (int, error)
	// BackfillChunks finds up to limit memories in workspaceID with no memory_chunks rows yet
	// and embeds them through the chunked path (ADR-0002). Unlike BatchEmbed, selection is NOT
	// based on embedding_model — a memory already carrying the current model's watermark from
	// before chunking existed would be invisible to that filter, which is exactly why this is a
	// separate method rather than a BatchEmbed variant. Idempotent and resumable by construction:
	// call repeatedly (limit<=0 defaults to 100) until it returns 0 — a memory that got chunks
	// this call is excluded from the next call's selection automatically, no cursor needed.
	// Returns 0, nil (not an error) when chunked embedding is not configured, matching BatchEmbed's
	// no-op-on-noop-embedder convention.
	BackfillChunks(ctx context.Context, workspaceID uuid.UUID, limit int) (int, error)
	// RechunkStale re-embeds up to limit memories whose chunk offsets no longer index their
	// content — the corpus still chunked as the composite `key + " " + content + " " + tags`
	// before #494 moved chunking onto content alone with key+tags prefixed per chunk.
	//
	// Returns (processed, remaining): how many this call re-embedded, and how many still match
	// the predicate afterwards. `remaining` is a direct count of the damaged population, not a
	// derivative of `processed`, so the two disagreeing is the signal that the selector and the
	// damage have come apart. Drive it from `remaining == 0`; a repair job's own processed-count
	// cannot distinguish "healed everything" from "never selected the sick rows".
	//
	// Idempotent and resumable with no cursor: a repaired row's offsets index content and it
	// leaves the population. Preserves updated_at on every row it touches (see
	// UpdateEmbeddingKeepUpdatedAt) — nobody edited these memories, and the column drives
	// staleness and relevance decay. Returns (0, remaining, nil) when chunked embedding is not
	// configured or the embedder is a noop, matching BackfillChunks' convention.
	RechunkStale(ctx context.Context, workspaceID uuid.UUID, limit int) (processed, remaining int, err error)
	// FindRelated returns memories related to the given memory ID via full-text search on its key+tags.
	// The source memory itself is excluded from results.
	FindRelated(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.ScoredMemory, error)
	ExtractFromEvent(ctx context.Context, event *domain.EventBusMessage, hint *domain.MemoryHint) error
	// Supersede creates a 'supersedes' edge from newID → oldID and marks oldID as archived.
	// Both memories must exist in the same workspace. Returns NotFound if either is missing.
	Supersede(ctx context.Context, oldID, newID uuid.UUID) error
	// RecallGraph performs a multi-hop knowledge-graph traversal starting from hybrid recall seeds.
	// Seeds are the top-k memories from hybrid recall; BFS then expands along memory_edges with
	// weight >= opts.WeightThreshold for up to opts.Hops levels. Results are ranked by composite
	// score (seed_score × product of edge weights along the chain). Graph-expanded memories with
	// importance_score < 0.4 are dropped. Results are cached in-process for 5 minutes keyed by
	// (TaskID, queryHash).
	RecallGraph(ctx context.Context, opts domain.RecallGraphOpts) ([]domain.RecallGraphResult, error)
}

// SecretService is the write-only secrets API. Every method
// takes or returns domain.Secret, which has no field that can carry a value
// — there is no method on this interface a handler could wire to a GET route
// and accidentally leak plaintext through. Value-bearing operations live on
// SecretMaterializationService instead, a deliberately separate interface.
type SecretService interface {
	// Create validates and stores a new secret. Returns apierror.Conflict if
	// a current secret already exists for the same workspace/scope/name.
	Create(ctx context.Context, input domain.CreateSecretInput) (domain.Secret, error)
	// Rotate replaces the current value for (workspaceID, scope, name) with
	// a new one, in one transaction — the old row is stamped rotated_at and
	// kept, never edited or removed. Returns apierror.NotFound if there is
	// no current secret to rotate.
	Rotate(ctx context.Context, workspaceID uuid.UUID, scope domain.SecretScope, projectID, agentID *uuid.UUID, name string, input domain.CreateSecretInput) (domain.Secret, error)
	// Delete ends materialization for (workspaceID, scope, name) — the
	// current row is stamped rotated_at with no replacement. History stays
	// queryable.
	Delete(ctx context.Context, workspaceID uuid.UUID, scope domain.SecretScope, projectID, agentID *uuid.UUID, name string, deletedBy uuid.UUID, deletedByType domain.ActorType) error
	// List returns masked metadata for every current secret reachable from
	// the given resolution (workspace scope always, plus project/agent
	// scope when the corresponding ID is non-nil).
	List(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID) ([]domain.Secret, error)
	// GetByID returns masked metadata for one secret by id within a
	// workspace, so a caller holding an id from the list view can resolve it
	// to the (scope, name) identity Rotate and Delete operate on. Like every
	// other method here it returns domain.Secret, which has no value field.
	GetByID(ctx context.Context, workspaceID, id uuid.UUID) (domain.Secret, error)
}

// SecretMaterializationService reads current secret values from Keep for
// spawn-time env-file materialization (S4). Wire it into exactly one
// handler — the internal spawn-hook endpoint dispatcher/fiddler call — and
// nowhere a browser session or a general agent tool can reach.
type SecretMaterializationService interface {
	// ResolveForSpawn reads every current secret in scope for the given
	// resolution. An expired secret is returned with Expired=true and an
	// empty Value rather than omitted, so the caller can name it in a loud
	// spawn error instead of writing a silently empty variable.
	ResolveForSpawn(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID) ([]domain.MaterializedSecret, error)
}

// --- OAuth 2.0 Authorization Server (task MCP-OAuth 1/5) ---

// DCRRegisterInput is the RFC 7591 Dynamic Client Registration request body
// (POST /oauth/register). TokenEndpointAuthMethod, if given at all, must be
// "none" — this AS never issues a client_secret.
type DCRRegisterInput struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
}

// AuthorizeParams is the RFC 6749 §4.1.1 authorization request, shared by
// GET /oauth/authorize, the consent-info API, and the consent-decision API —
// all three validate the exact same fields.
type AuthorizeParams struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	State               string
	// Nonce is the OpenID Connect nonce; only the identity flow reads it.
	Nonce string
}

// AuthorizeValidation is ValidateAuthorize's result. The split between
// ClientErr and RequestErr is the RFC 6749 §4.1.2.1 security rule that a
// handler MUST follow: an invalid/unregistered redirect_uri (or unknown
// client) can NEVER be redirected to — render an error directly — while
// every other validation failure, once redirect_uri is trusted, DOES get
// redirected back to it with ?error=...&state=....
type AuthorizeValidation struct {
	Client      *domain.OAuthClient
	RedirectURI string
	ClientErr   *oautherror.Error
	RequestErr  *oautherror.Error
	// Identity is true for the OpenID Connect identity flow (scope openid
	// without mesh, static client, OIDC on): no workspace, grant or agent.
	Identity bool
}

// ConsentInfo is what the frontend consent screen (task MCP-OAuth 2/5) needs
// to render — GET /api/v1/oauth/consent's response.
type ConsentInfo struct {
	ClientName      string             `json:"client_name"`
	RedirectURI     string             `json:"redirect_uri"`
	RedirectHost    string             `json:"redirect_host"`
	LoopbackWarning bool               `json:"loopback_warning"`
	Scope           string             `json:"scope"`
	Workspaces      []domain.Workspace `json:"workspaces"`
	// IdentityOnly marks the OpenID Connect identity flow: the screen asks
	// only "is this you", with no workspace to choose.
	IdentityOnly bool `json:"identity_only,omitempty"`
}

// ConsentDecisionInput is POST /api/v1/oauth/consent's body: the same
// authorize params round-tripped by the frontend, plus the user's choice.
type ConsentDecisionInput struct {
	AuthorizeParams
	UserID      uuid.UUID
	WorkspaceID uuid.UUID
	Allow       bool
}

// TokenResponse is the RFC 6749 §5.1 access token response — the body of
// POST /oauth/token on success.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope"`
	// IDToken is set only by the OpenID Connect identity flow.
	IDToken string `json:"id_token,omitempty"`
}

// OAuthService implements the OAuth 2.0 Authorization Server behavior Mesh
// exposes for MCP clients (task MCP-OAuth 1/5): CIMD/DCR client
// registration, the authorize+consent flow, and the token endpoint —
// including the mot_ access-token verification AgentKeyAuth/DualAuth use so
// existing API routes accept a Mesh-issued OAuth token exactly like an
// agk_ agent key.
type OAuthService interface {
	// RegisterClientDCR handles POST /oauth/register (RFC 7591).
	RegisterClientDCR(ctx context.Context, in DCRRegisterInput) (*domain.OAuthClient, *oautherror.Error)
	// ResolveClient looks up a previously registered client by client_id —
	// for a DCR client, a plain lookup; for a CIMD client (client_id is an
	// https:// URL), fetches (with SSRF protection) and caches the document
	// on first sight, and refetches it once cached data goes stale.
	ResolveClient(ctx context.Context, clientID string) (*domain.OAuthClient, *oautherror.Error)
	// ValidateAuthorize runs every GET /oauth/authorize check (client,
	// redirect_uri, response_type, PKCE) without any side effect — shared by
	// the authorize handler itself and ConsentInfo/Decide, which must
	// re-validate rather than trust a round-tripped client.
	ValidateAuthorize(ctx context.Context, p AuthorizeParams) *AuthorizeValidation
	// ConsentInfo is GET /api/v1/oauth/consent: re-validates p and returns
	// what the consent screen needs to render, scoped to userID's own
	// workspaces.
	ConsentInfo(ctx context.Context, userID uuid.UUID, p AuthorizeParams) (*ConsentInfo, *oautherror.Error)
	// Decide is POST /api/v1/oauth/consent: re-validates in.AuthorizeParams,
	// and on Allow, creates-or-reuses the connector agent + oauth_grants row
	// and issues a fresh authorization code. Returns the URL the frontend
	// must navigate the browser to next — either
	// "<redirect_uri>?code=...&state=..." or
	// "<redirect_uri>?error=...&state=...". The returned error, when set, is
	// this codebase's own apierror (a malformed/unauthorized REQUEST to
	// THIS API, e.g. "not a member of that workspace") — never an
	// oautherror, because unlike ValidateAuthorize's RequestErr case this
	// failure has nowhere RFC-compliant to redirect to.
	Decide(ctx context.Context, in ConsentDecisionInput) (redirectURL string, err error)
	// ExchangeCode is POST /oauth/token grant_type=authorization_code.
	ExchangeCode(ctx context.Context, clientID, redirectURI, code, codeVerifier string) (*TokenResponse, *oautherror.Error)
	// RefreshTokenGrant is POST /oauth/token grant_type=refresh_token —
	// rotates the presented refresh token, revoking it in the same call.
	RefreshTokenGrant(ctx context.Context, clientID, refreshToken string) (*TokenResponse, *oautherror.Error)
	// RevokeToken is POST /oauth/revoke (RFC 7009-shaped: unknown/already-
	// revoked token is not an error, matching the RFC's "always 200" posture).
	RevokeToken(ctx context.Context, token string) error
	// AuthenticateAccessToken verifies a raw mot_ bearer token and returns
	// the agent it authenticates as, with WorkspaceID/WorkspaceRole resolved
	// exactly the way agentService.Authenticate resolves an agk_ key — used
	// by internal/middleware/auth.go so every existing route keeps working
	// under a token unmodified.
	AuthenticateAccessToken(ctx context.Context, rawToken string) (*domain.Agent, error)
	// ListMyGrants is GET /api/v1/oauth/grants — every grant (active or
	// revoked) userID holds, across all clients/workspaces.
	ListMyGrants(ctx context.Context, userID uuid.UUID) ([]domain.OAuthGrantWithDetails, error)
	// RevokeMyGrant is DELETE /api/v1/oauth/grants/:id — revokes the grant
	// (404 if it does not belong to userID) and every live token under it,
	// so access dies immediately rather than only at next refresh.
	RevokeMyGrant(ctx context.Context, userID, grantID uuid.UUID) error
	// PurgeExpired deletes authorization codes and tokens that expired more
	// than their retention ago, returning how many of each. Periodic
	// housekeeping — nothing it removes could still be redeemed or presented.
	PurgeExpired(ctx context.Context) (codes, tokens int64, err error)
	// ResyncConnectorMemberships re-mirrors every active connector agent's
	// project memberships onto its supervisor's CURRENT ones, correcting both
	// added-after and removed-after drift (task cf226500: the one-shot mirror
	// at registration time never re-syncs on its own). Periodic housekeeping,
	// like PurgeExpired — not on the request or grant-reuse path.
	ResyncConnectorMemberships(ctx context.Context) (ResyncConnectorMembershipsResult, error)
	// OIDCKeys is the OpenID Connect signing key set; nil while OIDC is off
	// (no MESH_OIDC_SIGNING_KEY_FILE). Discovery and JWKS answer 404 then.
	OIDCKeys() *OIDCKeySet
}

// OAuthServiceConfigurable is the optional, test-only capability to replace
// the outbound CIMD-fetch HTTP client. Production code never calls this —
// ssrfSafeDialContext (the real client's transport) correctly refuses to
// dial a loopback address, which is exactly where an httptest.Server lives,
// so an end-to-end test that wants to stand in a fake CIMD host needs a way
// around that check without weakening it for real traffic. Mirrors the
// *Configurable pattern AgentServiceConfigurable already uses in this file.
type OAuthServiceConfigurable interface {
	SetHTTPClientForTesting(client *http.Client)
	// SetAuthCacheTTLForTesting replaces the mot_ authentication cache TTL
	// (zero disables the cache).
	SetAuthCacheTTLForTesting(ttl time.Duration)
}
