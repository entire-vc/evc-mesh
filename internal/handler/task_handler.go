package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/mdoc"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// computeTaskURL builds a canonical short URL for the given task ID.
// It respects X-Forwarded-Proto and X-Forwarded-Host headers set by reverse proxies (Caddy).
func computeTaskURL(r *http.Request, taskID uuid.UUID) string {
	scheme, host := requestOrigin(r)
	return fmt.Sprintf("%s://%s/t/%s", scheme, host, taskID.String())
}

// validSlugRe allows only safe identifiers for custom field slugs (prevents SQL injection).
var validSlugRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// TaskHandler handles HTTP requests for task management.
type TaskHandler struct {
	taskService    service.TaskService
	sessionRepo    repository.AgentSessionRepository
	commentService service.CommentService
	depReader      repository.TaskDependencyRepository
}

// NewTaskHandler creates a new TaskHandler with the given service.
func NewTaskHandler(ts service.TaskService) *TaskHandler {
	return &TaskHandler{taskService: ts}
}

// NewTaskHandlerWithSessions creates a TaskHandler that can serve the cost-summary endpoint.
func NewTaskHandlerWithSessions(ts service.TaskService, sr repository.AgentSessionRepository) *TaskHandler {
	return &TaskHandler{taskService: ts, sessionRepo: sr}
}

// WithCommentService attaches a comment service used to write audit comments on gate changes.
func (h *TaskHandler) WithCommentService(cs service.CommentService) *TaskHandler {
	h.commentService = cs
	return h
}

// createTaskRequest represents the JSON body for creating a task.
type createTaskRequest struct {
	Title           string                 `json:"title"`
	Description     string                 `json:"description"`
	Priority        domain.Priority        `json:"priority"`
	StatusID        string                 `json:"status_id"`
	ParentTaskID    *uuid.UUID             `json:"parent_task_id"`
	AssigneeID      *uuid.UUID             `json:"assignee_id"`
	AssigneeType    domain.AssigneeType    `json:"assignee_type"`
	ReviewerID      *uuid.UUID             `json:"reviewer_id"`
	ReviewerType    *domain.AssigneeType   `json:"reviewer_type"`
	DueDate         *time.Time             `json:"due_date"`
	StartAfter      startAfterField        `json:"start_after"`
	EstimatedHours  *float64               `json:"estimated_hours"`
	Labels          []string               `json:"labels"`
	CustomFields    json.RawMessage        `json:"custom_fields"`
	DelegationLevel domain.DelegationLevel `json:"delegation_level"`
	ThreadID        *string                `json:"thread_id"`
	// Provenance of start_after: an agent's date needs evidence and cannot
	// claim a human origin (see service.prepareStartAfter).
	StartAfterOrigin   string                     `json:"start_after_origin"`
	StartAfterEvidence *domain.StartAfterEvidence `json:"start_after_evidence"`
}

// flexTime is a *time.Time that also accepts date-only strings ("2026-03-20")
// in addition to the standard RFC3339 format. A JSON null sets the pointer to nil
// while still marking the field as "present" via the wasSet flag.
type flexTime struct {
	Time   *time.Time
	wasSet bool // true when the JSON key was present (even if null)
}

func (f *flexTime) UnmarshalJSON(b []byte) error {
	f.wasSet = true
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		f.Time = nil
		return nil
	}
	// Try RFC3339 first.
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		f.Time = &t
		return nil
	}
	// Fall back to date-only (YYYY-MM-DD).
	if t, err := time.Parse("2006-01-02", s); err == nil {
		f.Time = &t
		return nil
	}
	return errors.New("due_date must be RFC3339 or YYYY-MM-DD")
}

// startAfterField keeps start_after as sent: the validator needs the offset
// it was given in, and refuses a naive or relative value with a reason instead
// of a generic bind error.
type startAfterField struct {
	raw    string
	null   bool
	wasSet bool
}

func (f *startAfterField) UnmarshalJSON(b []byte) error {
	f.wasSet = true
	if string(b) == "null" {
		f.null = true
		return nil
	}
	return json.Unmarshal(b, &f.raw)
}

// write is the request's start_after change, nil when the key was absent.
// A create treats an explicit null as absent: there is nothing to clear.
func (f startAfterField) write(origin string, ev *domain.StartAfterEvidence) *domain.StartAfterWrite {
	if !f.wasSet {
		return nil
	}
	return &domain.StartAfterWrite{Raw: f.raw, Null: f.null || f.raw == "", Origin: origin, Evidence: ev}
}

// flexUUID is a *uuid.UUID that also tracks whether the JSON key was present
// at all — the same "wasSet" contract as flexTime above. A plain *uuid.UUID
// field cannot distinguish "field omitted" from "field explicitly set to
// null" (both unmarshal to a nil pointer), which matters here: omitted means
// "leave parent_task_id alone", explicit null means "detach this task from
// its parent" (detaching a subtask was the only workaround for a
// parent stuck behind a broken governance rule, and the PATCH silently
// no-op'd instead of detaching).
type flexUUID struct {
	ID     *uuid.UUID
	wasSet bool
}

func (f *flexUUID) UnmarshalJSON(b []byte) error {
	f.wasSet = true
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		f.ID = nil
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return errors.New("parent_task_id must be a valid UUID or null")
	}
	f.ID = &id
	return nil
}

// updateTaskRequest represents the JSON body for partially updating a task.
type updateTaskRequest struct {
	Title            *string                 `json:"title"`
	Description      *string                 `json:"description"`
	Priority         *domain.Priority        `json:"priority"`
	ParentTaskID     flexUUID                `json:"parent_task_id"`
	AssigneeID       *uuid.UUID              `json:"assignee_id"`
	AssigneeType     *domain.AssigneeType    `json:"assignee_type"`
	ReviewerID       *uuid.UUID              `json:"reviewer_id"`
	ReviewerType     *domain.AssigneeType    `json:"reviewer_type"`
	ClearReviewer    bool                    `json:"clear_reviewer"`
	DueDate          flexTime                `json:"due_date"`
	StartAfter       startAfterField         `json:"start_after"`
	EstimatedHours   *float64                `json:"estimated_hours"`
	Labels           *[]string               `json:"labels"`
	CustomFields     json.RawMessage         `json:"custom_fields"`
	DelegationLevel  *domain.DelegationLevel `json:"delegation_level"`
	ThreadID         *string                 `json:"thread_id"`
	HumanGate        *bool                   `json:"human_gate"`
	CompletionSignal *bool                   `json:"completion_signal"`
	// See createTaskRequest.
	StartAfterOrigin   string                     `json:"start_after_origin"`
	StartAfterEvidence *domain.StartAfterEvidence `json:"start_after_evidence"`

	// Optional write preconditions, same contract as /move: 409 cas_conflict and
	// no write when the task changed since the caller read it. Both given must
	// both match; neither given leaves PATCH as it was.
	ExpectedUpdatedAt *time.Time `json:"expected_updated_at,omitempty"`
	ExpectedVersion   *int64     `json:"expected_version,omitempty"`

	// NOT applied to task.Status anywhere below — their only job is
	// to be seen. Before these fields existed, encoding/json's default
	// unknown-field tolerance meant Bind() silently dropped status_id/
	// status_slug/status here and Update still answered 200: a caller asking
	// to change status via the wrong endpoint got a success code and no
	// change, discoverable only by re-reading the task afterward (which the
	// 200 exists precisely to make unnecessary). See the reject block in
	// Update() below — presence of any of these is a 422, not a silent no-op.
	StatusID   *uuid.UUID `json:"status_id"`
	StatusSlug *string    `json:"status_slug"`
	Status     *string    `json:"status"`
}

// moveTaskRequest represents the JSON body for moving a task.
type moveTaskRequest struct {
	StatusID          *uuid.UUID          `json:"status_id"`
	Position          *float64            `json:"position"`
	AssigneeID        *uuid.UUID          `json:"assignee_id,omitempty"`
	AssigneeType      domain.AssigneeType `json:"assignee_type,omitempty"`
	ExpectedVersion   *int64              `json:"expected_version,omitempty"`
	ExpectedStatusID  *uuid.UUID          `json:"expected_status_id,omitempty"`
	ExpectedUpdatedAt *time.Time          `json:"expected_updated_at,omitempty"`
	// ExpectedAssigneeID: the all-zero UUID expects an unassigned task.
	ExpectedAssigneeID *uuid.UUID `json:"expected_assignee_id,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	SessionID          *uuid.UUID `json:"session_id,omitempty"`
	CorrelationID      *uuid.UUID `json:"correlation_id,omitempty"`
	Source             string     `json:"source,omitempty"` // producer: "mcp", "api", "ui", "mesh-runner", ...; server-reserved values are refused
}

// bindStrictJSON decodes the JSON request body into out, refusing any field
// name out does not declare instead of the silent-drop encoding/json (and
// therefore c.Bind()) does by default. Without this, a typo'd or invented
// field name is a 200/201 that changed nothing it claimed to — the exact
// shape an internal ticket hand-patched for status_id/status_slug/status on this same
// endpoint; this generalizes that fix to every field instead of
// requiring a new named reject block per incident.
//
// Mirrors echo's own DefaultBinder.BindBody Content-Length==0 special case
// (a body-less request leaves the destination zero-valued, not an error) so
// this isn't a second behavior change riding on the one requested.
func bindStrictJSON(c echo.Context, out any) *apierror.Error {
	if c.Request().ContentLength == 0 {
		return nil
	}
	dec := json.NewDecoder(c.Request().Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		if field, ok := unknownJSONField(err); ok {
			return apierror.BadRequestWithDetails("unknown field in request body", field)
		}
		return apierror.BadRequest("invalid request body")
	}
	return nil
}

// unknownJSONField extracts the offending field name from the error
// DisallowUnknownFields produces. encoding/json exposes no typed error for
// this — the message text (`json: unknown field "foo"`) is the only
// machine-readable form there is.
func unknownJSONField(err error) (string, bool) {
	const marker = "unknown field "
	msg := err.Error()
	idx := strings.Index(msg, marker)
	if idx == -1 {
		return "", false
	}
	return strings.Trim(msg[idx+len(marker):], `"`), true
}

// Create handles POST /projects/:proj_id/tasks
func (h *TaskHandler) Create(c echo.Context) error {
	projectIDStr := c.Param("proj_id")
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid proj_id"))
	}

	var req createTaskRequest
	if apiErr := bindStrictJSON(c, &req); apiErr != nil {
		return c.JSON(apiErr.StatusCode(), apiErr)
	}
	// A parent named in the body is out of the route guard's sight.
	if req.ParentTaskID != nil {
		if denied := mw.CheckTaskWrite(c, *req.ParentTaskID, apierror.NotFound("Task")); denied != nil {
			return c.JSON(denied.Code, denied)
		}
	}

	if req.Title == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"title": "title is required",
		}))
	}

	// Resolve status: use provided status_id or fall back to the project's default.
	var statusID uuid.UUID
	if req.StatusID != "" {
		statusID, err = uuid.Parse(req.StatusID)
		if err != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid status_id"))
		}
	} else {
		defaultStatus, err := h.taskService.GetDefaultStatus(c.Request().Context(), projectID)
		if err != nil || defaultStatus == nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("project has no default status; provide status_id"))
		}
		statusID = defaultStatus.ID
	}

	// Guard: creating tasks directly in review status is a workflow error.
	// MESH_ALLOW_REVIEW_AT_CREATE=true bypasses this for import/migration use cases.
	if os.Getenv("MESH_ALLOW_REVIEW_AT_CREATE") != "true" {
		if st, lookupErr := h.taskService.GetStatusByID(c.Request().Context(), statusID); lookupErr == nil && st != nil && st.Category == domain.StatusCategoryReview {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest(
				"Cannot create task in review status. Use 'todo' or 'in_progress'. Review is for tasks with completed work awaiting check.",
			))
		}
	}

	// Resolve assignee type. When assignee_id is supplied without a type,
	// infer "agent" so the explicit assignee_id is not silently clobbered
	// by applyAutoAssign (which fires on "unassigned").
	assigneeType := req.AssigneeType
	if assigneeType == "" {
		if req.AssigneeID != nil {
			assigneeType = domain.AssigneeTypeAgent
		} else {
			assigneeType = domain.AssigneeTypeUnassigned
		}
	}

	// Resolve priority (default to "medium").
	priority := req.Priority
	if priority == "" {
		priority = domain.PriorityMedium
	}

	// Resolve creator from auth context.
	var createdBy uuid.UUID
	var createdByType domain.ActorType
	if p := mw.GetExtensionPrincipal(c); p != nil {
		// An extension actor has neither a user_id nor an agent_id in the echo
		// context; without this branch its cards were signed by uuid.Nil/user.
		createdBy, createdByType = p.ActorID, domain.ActorTypeExtension
	} else if mw.IsAgent(c) {
		createdBy, _ = mw.GetAgentID(c)
		createdByType = domain.ActorTypeAgent
	} else {
		createdBy, _ = mw.GetUserID(c)
		createdByType = domain.ActorTypeUser
	}

	delegationLevel := req.DelegationLevel
	if delegationLevel == "" {
		delegationLevel = domain.DelegationLevelAuto
	}
	switch delegationLevel {
	case domain.DelegationLevelAuto, domain.DelegationLevelReview, domain.DelegationLevelSupervised:
	default:
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("delegation_level must be auto, review, or supervised"))
	}

	task := &domain.Task{
		ID:              uuid.New(),
		ProjectID:       projectID,
		StatusID:        statusID,
		Title:           req.Title,
		Description:     req.Description,
		Priority:        priority,
		ParentTaskID:    req.ParentTaskID,
		AssigneeID:      req.AssigneeID,
		AssigneeType:    assigneeType,
		ReviewerID:      req.ReviewerID,
		ReviewerType:    req.ReviewerType,
		DueDate:         req.DueDate,
		StartAfterWrite: req.StartAfter.write(req.StartAfterOrigin, req.StartAfterEvidence),
		EstimatedHours:  req.EstimatedHours,
		Labels:          pq.StringArray(req.Labels),
		CustomFields:    req.CustomFields,
		CreatedBy:       createdBy,
		CreatedByType:   createdByType,
		DelegationLevel: delegationLevel,
		ThreadID:        req.ThreadID,
	}

	if err := h.taskService.Create(c.Request().Context(), task); err != nil {
		return handleError(c, err)
	}

	// Re-fetch from DB to get enriched fields (assignee_name, subtask_count, etc.)
	// that are populated via SQL JOINs but not available on the in-memory object.
	if enriched, err := h.taskService.GetByID(c.Request().Context(), task.ID); err == nil && enriched != nil {
		decorateTask(c, enriched)
		// PossibleDuplicate is db:"-" (never persisted) — Create computed it on
		// the in-memory task above, but this fresh GetByID knows nothing about
		// it, so it must be carried over explicitly or the response silently
		// loses the one thing this whole check exists to surface.
		enriched.PossibleDuplicate = task.PossibleDuplicate
		return c.JSON(http.StatusCreated, enriched)
	}

	decorateTask(c, task)
	return c.JSON(http.StatusCreated, task)
}

// isHexPrefix returns true when s looks like a valid UUID short-ID (6–12 hex chars).
func isHexPrefix(s string) bool {
	if len(s) < 6 || len(s) > 12 {
		return false
	}
	for _, ch := range s {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

// taskIDResolver is the minimal interface needed to resolve a short-ID prefix to a UUID.
// Implemented by service.TaskService.
type taskIDResolver interface {
	GetByShortID(ctx context.Context, prefix string) (*domain.Task, error)
}

// resolveTaskID parses a task ID string as a full UUID or a 6–12 hex short-ID prefix.
// If svc is non-nil and the string is a valid hex prefix, it looks up the full UUID via GetByShortID.
// Returns apierror.BadRequest("invalid task_id") when the string is neither.
func resolveTaskID(ctx context.Context, s string, svc taskIDResolver) (uuid.UUID, error) {
	if id, err := uuid.Parse(s); err == nil {
		return id, nil
	}
	if svc != nil && isHexPrefix(s) {
		task, err := svc.GetByShortID(ctx, strings.ToLower(s))
		if err != nil {
			return uuid.Nil, err
		}
		return task.ID, nil
	}
	return uuid.Nil, apierror.BadRequest("invalid task_id")
}

// attachHumanGateInfo populates task.HumanGateInfo — a
// read-only exposure of the ownership commentService already computes
// internally to gate withdrawal, via GetHumanGateOwner. No-op when the task
// isn't gated or commentService isn't wired; failures are logged, never
// surfaced as an error, so a lookup hiccup can't turn a GET into a 500.
func (h *TaskHandler) attachHumanGateInfo(ctx context.Context, task *domain.Task) {
	if task == nil || !task.HumanGate || h.commentService == nil {
		return
	}
	info, err := h.commentService.GetHumanGateOwner(ctx, task.ID)
	if err != nil {
		slog.Warn("GetHumanGateOwner failed", "task_id", task.ID, "error", err)
		return
	}
	task.HumanGateInfo = info
}

// attachStatusCategory resolves task.StatusCategory from task.StatusID for the
// single-task GET responses. A failed lookup leaves it empty, so a
// client reads "unknown", never a guessed category.
func (h *TaskHandler) attachStatusCategory(ctx context.Context, task *domain.Task) {
	if task == nil {
		return
	}
	st, err := h.taskService.GetStatusByID(ctx, task.StatusID)
	if err != nil || st == nil {
		slog.Warn("task status lookup failed", "task_id", task.ID, "status_id", task.StatusID, "error", err)
		return
	}
	task.StatusCategory = st.Category
}

// gateClearRefusal builds the message for the 403 an agent gets when it PATCHes
// human_gate true→false. It NEVER changes the outcome — the refusal stands
// either way; it only decides what the refusal SAYS.
//
// Why this exists (P1). The refusal used to be the bare string
// "clearing human_gate requires user authentication", which names no
// alternative. An agent that reads human_gate_info.clearable_by_owner=true,
// tries the obvious endpoint, and is told only that it needs to be a user
// concludes — reasonably, and wrongly — that the gate has no agent-reachable
// exit at all. That conclusion was reached and acted on repeatedly: Bill twice
// told Wade to "clear it yourself" on an internal ticket (17 days stalled), a third
// agent repeated the same instruction, and the escalation that finally landed
// reported to the workspace owner as fact that "an agent cannot clear the gate
// under any circumstances". The audit trail says otherwise: withdrawal
// released 66 gates and human-comment 57, i.e. the agent-reachable exit is the
// BUSIER of the two. Every one of those wrong conclusions is consistent with a
// refusal that names no door.
//
// So the fix is not to widen the permission (the wall is correct — see
// TestGateRefusal_AgentCanNeverActuallyClearTheGate) and not to report
// clearable_by_owner=false to agents (that would hide the one exit that
// works). It is to make the refusal self-explanatory.
//
// Fail-safe: any lookup failure falls back to the generic form. A hint is a
// nicety; it must never turn a 403 into a 500.
func (h *TaskHandler) gateClearRefusal(ctx context.Context, task *domain.Task, actorID uuid.UUID) string {
	const base = "clearing human_gate requires user authentication"
	// Named once so the two branches that point at it cannot drift apart.
	const recordDecision = "if a human has ALREADY decided this out of band (chat, TG, voice), " +
		"record that decision instead: POST /api/v1/tasks/{task_id}/human-gate-decisions " +
		"— that clears the gate and preserves the answer"

	generic := base + ". This PATCH is reserved for users, but the gate has two agent-reachable exits: " +
		"withdraw the ask if you own it (see human_gate_info.owner_name), or " + recordDecision + "."

	if h.commentService == nil {
		return generic
	}
	info, err := h.commentService.GetHumanGateOwner(ctx, task.ID)
	if err != nil || info == nil {
		slog.Warn("human gate refusal hint fell back to generic", "task_id", task.ID, "error", err)
		return generic
	}

	switch {
	case info.OwnerAgentID != nil && *info.OwnerAgentID == actorID && info.ClearableByOwner &&
		info.ClearPath == domain.HumanGateClearPathClearEndpoint:
		// An API-armed gate has no marker comment, so the negator
		// advice below would send its owner to a door that does not open — and
		// fails silently when they try it. Name the one that does.
		return base + ". You armed this gate through the API and you still own it, so you " +
			"can clear it yourself right now: DELETE /api/v1/tasks/{task_id}/human-gate " +
			"(MCP: clear_human_gate). Do NOT post a withdrawal negator — this gate has no " +
			"marker comment to withdraw, so that path is a silent no-op. Then re-read " +
			"human_gate to confirm."

	case info.OwnerAgentID != nil && *info.OwnerAgentID == actorID && info.ClearableByOwner:
		return base + ". You own this ask, so you can clear it yourself right now — but by " +
			"WITHDRAWING it, not by this PATCH. Post a NEW comment whose LAST PARAGRAPH withdraws " +
			"the ask, using one of the negator words the server matches: " +
			service.WithdrawalNegatorExamples() + ". " +
			"Keep it to one short line, and do NOT re-quote the \"Blocking @\" marker — a quoted " +
			"marker re-arms the gate instead of clearing it. Then re-read human_gate to confirm. " +
			"Alternatively, " + recordDecision + "."

	case info.OwnerAgentID != nil && *info.OwnerAgentID == actorID && !info.ClearableByOwner:
		return base + ". You own this ask but cannot withdraw it yet (reason_if_not=" +
			info.ReasonIfNot + "): " + withdrawalBlockedAdvice(info.ReasonIfNot) +
			" Meanwhile, " + recordDecision + "."

	case info.OwnerAgentID != nil:
		return base + ". The live ask on this task is owned by " + info.OwnerName +
			", and only its author can withdraw it — asking them via a comment will NOT wake them " +
			"(a gated task is not fed to any lane), so reach them with a separate, ungated task. " +
			"Otherwise, " + recordDecision + "."

	case info.ReasonIfNot == "marker_scan_truncated":
		// Not "there is no owner", but "this thread is longer than
		// the one page the marker scan reads, so no-marker cannot be trusted".
		// Saying "no withdrawal path by construction" here would be a false
		// statement about the world dressed as a statement about the caller.
		return base + ". The ownership scan could not see this whole comment thread " +
			"(reason_if_not=marker_scan_truncated), so the server cannot tell whether a live " +
			"\"Blocking @\" ask exists further down it — and it will not grant a clearing right " +
			"on a maybe. If you raised an ask here, withdraw it with a negator comment; " +
			"otherwise, " + recordDecision + "."

	default:
		// no_live_marker: armed by raw PATCH or by the UI, so there is no author
		// to withdraw it. This is the one shape with genuinely no withdrawal path.
		return base + ". This gate has no live marker (reason_if_not=" + info.ReasonIfNot +
			"), so it was armed without an ask an author could withdraw — there is no withdrawal " +
			"path here by construction. " + strings.ToUpper(recordDecision[:1]) + recordDecision[1:] + "."
	}
}

// withdrawalBlockedAdvice turns a reason_if_not into the thing to actually do.
// Both non-empty reasons are TIME-based: the withdrawal becomes available on its
// own, so the advice is to wait, not to act.
func withdrawalBlockedAdvice(reason string) string {
	switch reason {
	case "reaffirm_pending":
		return "another agent reaffirmed the ask more recently than you raised it, so withdrawal " +
			"unlocks once 30 minutes have passed since that marker — no action needed, just retry later."
	case "raw_armed":
		return "the gate was raw-armed (PATCH/UI) before your marker existed, so withdrawal unlocks " +
			"30 minutes after your marker — no action needed, just retry later."
	default:
		return "retry once the reaffirm gap has elapsed."
	}
}

// GetByID handles GET /tasks/:task_id
// Falls back to short-ID lookup when task_id is a 6–12 char hex prefix rather than a full UUID.
func (h *TaskHandler) GetByID(c echo.Context) error {
	taskIDStr := c.Param("task_id")
	taskID, err := uuid.Parse(taskIDStr)
	if err != nil {
		if isHexPrefix(taskIDStr) {
			task, err2 := h.taskService.GetByShortID(c.Request().Context(), strings.ToLower(taskIDStr))
			if err2 != nil {
				return handleError(c, err2)
			}
			h.attachHumanGateInfo(c.Request().Context(), task)
			h.attachStatusCategory(c.Request().Context(), task)
			h.attachTaskConstraints(c, []*domain.Task{task})
			decorateTask(c, task)
			return c.JSON(http.StatusOK, task)
		}
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}

	task, err := h.taskService.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return handleError(c, err)
	}

	h.attachHumanGateInfo(c.Request().Context(), task)
	h.attachStatusCategory(c.Request().Context(), task)
	h.attachTaskConstraints(c, []*domain.Task{task})
	decorateTask(c, task)
	return c.JSON(http.StatusOK, task)
}

// GetByShortID handles GET /tasks/by-short-id/:short
func (h *TaskHandler) GetByShortID(c echo.Context) error {
	short := c.Param("short")
	if !isHexPrefix(short) {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("short must be 6–12 hex chars"))
	}

	task, err := h.taskService.GetByShortID(c.Request().Context(), strings.ToLower(short))
	if err != nil {
		return handleError(c, err)
	}

	h.attachHumanGateInfo(c.Request().Context(), task)
	h.attachStatusCategory(c.Request().Context(), task)
	h.attachTaskConstraints(c, []*domain.Task{task})
	decorateTask(c, task)
	return c.JSON(http.StatusOK, task)
}

// SearchGlobal handles GET /workspaces/:ws_id/tasks?search=...
func (h *TaskHandler) SearchGlobal(c echo.Context) error {
	wsIDStr := c.Param("ws_id")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid ws_id"))
	}

	var q listTasksQuery
	if err = c.Bind(&q); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid query parameters"))
	}

	if q.Search == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("search parameter required"))
	}

	var pg pagination.Params
	if err = c.Bind(&pg); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid pagination parameters"))
	}
	if refused, jsonErr := rejectBadSortDir(c, pg); refused {
		return jsonErr
	}
	pg.NormalizeWithDefaultSort("updated_at", "desc")

	filter, filterErr := q.taskFilter()
	if filterErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(filterErr.Error()))
	}

	page, err := h.taskService.Search(c.Request().Context(), wsID, filter, pg)
	if err != nil {
		return handleError(c, err)
	}

	h.attachTaskConstraints(c, taskPtrs(page.Items))
	decorateTaskList(c, page.Items)
	enforceListSizeCeiling(page)

	return c.JSON(http.StatusOK, page)
}

// decorateTask fills in the computed per-response fields of ONE task: the URL
// and the has_description flag. It is the single-object counterpart of
// decorateTaskList and never touches the description text itself.
//
// has_description must mean TrimSpace(description) != "" on every path that
// returns a task DTO. The flag used to be computed only by the list decorator,
// so the one-object endpoints (get_task by UUID and by short ID, create,
// update, the my-tasks feeds) serialized it at its Go zero value and reported
// has_description:false for tasks that visibly had a description.
func decorateTask(c echo.Context, task *domain.Task) {
	task.URL = computeTaskURL(c.Request(), task.ID)
	task.HasDescription = strings.TrimSpace(task.Description) != ""
}

// decorateTaskList fills in the per-response fields of a list of tasks: the
// computed URL, the has_description flag, and — if the caller asked for it — the
// removal of the description bodies themselves.
//
// Both list-shaped endpoints go through here on purpose. has_description must
// mean the same thing everywhere it appears, and the version of this change that
// touched only one of them left the other reporting has_description:false for
// every task that had one.
func decorateTaskList(c echo.Context, items []domain.Task) {
	includeDesc := includeDescriptionRequested(c)
	for i := range items {
		// Computed BEFORE any blanking below, so has_description describes the
		// task and not the projection the caller happened to ask for.
		decorateTask(c, &items[i])
		if !includeDesc {
			items[i].Description = ""
		}
	}
}

// maxListDescriptionBytes bounds how many bytes of description content a
// single list-shaped response may carry before the handler starts dropping
// descriptions from the tail of the page. Measured live (Robin, 2026-08-20):
// a full 200-item project list with descriptions serialized to 494,772 bytes
// in one line and blew the caller's tool-output limit; the same shape hit a
// workspace-wide search response at 124,847 bytes the same day. Description
// bytes dominate a list response (~77% of payload — see
// includeDescriptionRequested) so bounding them is what actually caps size.
const maxListDescriptionBytes = 200_000

// enforceListSizeCeiling drops descriptions from the tail of a task list, in
// item order, once the running total of description bytes crosses
// maxListDescriptionBytes. It never removes an item, changes item order, or
// touches count/offset/total_count — pagination stays exactly as requested —
// it only blanks the Description field on the items past the ceiling and
// flags the page as Truncated. A caller that hits this can recover a dropped
// description with get_task(task_id), or avoid it up front with a smaller
// page_size / include_description=false. A page whose descriptions were
// already excluded (include_description=false) or that never approaches the
// ceiling is completely unaffected.
func enforceListSizeCeiling(page *pagination.Page[domain.Task]) {
	total := 0
	for i := range page.Items {
		if total > maxListDescriptionBytes {
			if page.Items[i].Description != "" {
				page.Items[i].Description = ""
				page.Truncated = true
			}
			continue
		}
		total += len(page.Items[i].Description)
	}
}

// includeDescriptionRequested reports whether this list response should carry the
// full task descriptions. Default is TRUE — the caller has to ask to lose them.
//
// The default is deliberate and the opposite of what the perf ticket proposed.
// Descriptions are 77% of the board's payload and the board renders none of it,
// so "just drop it from the list" looks free. It is not: the fleet dispatcher's
// dependency-park gate (_task_prose_gated in mesh-dispatcher.py) scans the
// description of every task in a todo feed for phrases like "после merge" /
// "blocked on #". Serve that list without descriptions and the gate does not
// error — it silently matches nothing, and tasks that should park in backlog get
// auto-triaged into the workspace owner's queue instead. Opt-in keeps the byte win where it is
// worth having (one caller, the board) and keeps every reader that has been
// relying on this field for months working unchanged.
func includeDescriptionRequested(c echo.Context) bool {
	switch strings.ToLower(strings.TrimSpace(c.QueryParam("include_description"))) {
	case "false", "0", "no":
		return false
	default:
		return true
	}
}

// Update handles PATCH /tasks/:task_id
func (h *TaskHandler) Update(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req updateTaskRequest
	if apiErr := bindStrictJSON(c, &req); apiErr != nil {
		return c.JSON(apiErr.StatusCode(), apiErr)
	}

	// Status is not a PATCH field — reject before touching the
	// service at all, rather than silently dropping it and answering 200.
	if req.StatusID != nil || req.StatusSlug != nil || req.Status != nil {
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "status_change_via_patch_rejected",
			"error_code": "status_change_via_patch_rejected",
			"message": "status_id/status_slug/status cannot be changed via PATCH /tasks/:id " +
				"(this endpoint used to silently ignore them and still answer 200 — task " +
				"#64b74e58). Use POST /tasks/:id/move with status_id instead; resolve a " +
				"slug to status_id first via GET /projects/:proj_id/statuses, or use the " +
				"move_task tool, which resolves slugs for you.",
		})
	}

	// Fetch existing task first
	task, err := h.taskService.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return handleError(c, err)
	}

	// Compared against the very snapshot the write below is conditioned on
	// (WHERE version = task.Version), so a concurrent change cannot slip in
	// between this check and the write.
	if err := service.CheckTaskPreconditions(task, req.ExpectedUpdatedAt, req.ExpectedVersion); err != nil {
		return handleError(c, err)
	}

	// Apply partial updates
	if req.Title != nil {
		task.Title = *req.Title
	}
	if req.Description != nil {
		task.Description = *req.Description
	}
	if req.Priority != nil {
		task.Priority = *req.Priority
	}
	// Parent_task_id used to be silently dropped here — updateTaskRequest
	// had no field for it at all, so Bind() ignored the JSON key, task.ParentTaskID
	// kept whatever GetByID fetched, and the PATCH round-tripped it unchanged while
	// still answering 200. flexUUID's wasSet distinguishes "field omitted" (leave
	// alone) from "field present, possibly null" (apply the change, including
	// detaching via explicit null) — same contract as DueDate above.
	if req.ParentTaskID.wasSet {
		if req.ParentTaskID.ID != nil && *req.ParentTaskID.ID == task.ID {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("parent_task_id cannot be the task's own id"))
		}
		if req.ParentTaskID.ID != nil {
			if denied := mw.CheckTaskWrite(c, *req.ParentTaskID.ID, apierror.NotFound("Task")); denied != nil {
				return c.JSON(denied.Code, denied)
			}
		}
		task.ParentTaskID = req.ParentTaskID.ID
	}
	if req.AssigneeID != nil {
		task.AssigneeID = req.AssigneeID
	}
	if req.AssigneeType != nil {
		task.AssigneeType = *req.AssigneeType
	}
	if req.ClearReviewer {
		task.ReviewerID = nil
		task.ReviewerType = nil
	} else if req.ReviewerID != nil {
		task.ReviewerID = req.ReviewerID
		task.ReviewerType = req.ReviewerType
	}
	if req.DueDate.wasSet {
		task.DueDate = req.DueDate.Time // nil clears, non-nil sets
	}
	// start_after is applied by the service validator, which also decides
	// whether an explicit null may clear it.
	task.StartAfterWrite = req.StartAfter.write(req.StartAfterOrigin, req.StartAfterEvidence)
	if req.EstimatedHours != nil {
		task.EstimatedHours = req.EstimatedHours
	}
	if req.Labels != nil {
		task.Labels = pq.StringArray(*req.Labels)
	}
	if req.CustomFields != nil {
		task.CustomFields = req.CustomFields
	}
	if req.DelegationLevel != nil {
		switch *req.DelegationLevel {
		case domain.DelegationLevelAuto, domain.DelegationLevelReview, domain.DelegationLevelSupervised:
		default:
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("delegation_level must be auto, review, or supervised"))
		}
		task.DelegationLevel = *req.DelegationLevel
	}
	if req.ThreadID != nil {
		task.ThreadID = req.ThreadID
	}
	prevHumanGate := task.HumanGate
	if req.HumanGate != nil {
		// Only a human user may clear the gate (true → false).
		// Agents clearing the gate bypass the sign-off mechanism.
		if task.HumanGate && !*req.HumanGate {
			actorID, actorType := actorctx.FromContext(c.Request().Context())
			if actorType != domain.ActorTypeUser {
				return c.JSON(http.StatusForbidden,
					apierror.Forbidden(h.gateClearRefusal(c.Request().Context(), task, actorID)))
			}
			if !actorctx.CanAnswerHumanGate(c.Request().Context()) {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("personal API token lacks the human_gate:answer scope"))
			}
		}
		// Arming is not an agent's to do here: PATCH skips the
		// answered-already and human-addressee checks the marker path runs, and an
		// agent cannot lift the gate it armed by mistake.
		if !task.HumanGate && *req.HumanGate {
			if _, actorType := actorctx.FromContext(c.Request().Context()); actorType == domain.ActorTypeAgent {
				return gateRefusal(c, service.GateRefusalMarkerRequired,
					"An agent cannot arm human_gate with PATCH. "+service.GateMarkerHint)
			}
		}
		task.HumanGate = *req.HumanGate
	}
	if req.CompletionSignal != nil {
		task.CompletionSignal = *req.CompletionSignal
	}

	if err := h.taskService.Update(c.Request().Context(), task); err != nil {
		return handleError(c, err)
	}

	if prevHumanGate && req.HumanGate != nil && !*req.HumanGate && h.commentService != nil {
		actorID, _ := actorctx.FromContext(c.Request().Context())
		_ = h.commentService.Create(c.Request().Context(), &domain.Comment{
			TaskID:       task.ID,
			AuthorID:     actorID,
			AuthorType:   domain.ActorTypeUser,
			Body:         fmt.Sprintf("🔓 human_gate cleared manually (actor: %s)", actorID),
			SystemCode:   service.SysCodePtr(service.SysCodeGateClearedManual),
			SystemParams: service.SysParamsJSON(map[string]any{"actor": actorID.String()}),
			IsInternal:   true,
		})
	}

	// A false→true PATCH (or UI, same endpoint) carries no
	// "❓ Blocking @user" comment at all — unlike enforceBlockingTriage's arm
	// path, nothing here records WHO raised this ask or WHY. Without this,
	// releaseHumanGateOnWithdrawal's soleMarkerAuthor check
	// cannot tell "this agent's marker is the one genuine ask on this thread"
	// apart from "this agent fabricated a marker onto a gate someone else (or
	// a human via UI) already armed" — the two are byte-identical in the
	// comment log otherwise. Post a system comment marking the raw arm so
	// that check has something to look for; see hasRawArmMarker in
	// comment_service.go for the matching read side.
	//
	// Fixed 2026-07-31 (found in cross-verification of #486):
	// this MUST be authored as ActorTypeSystem / systemActorID (uuid.Nil), not
	// the real actor — comment_handler.go's Create always derives AuthorType
	// from the caller's OWN authenticated identity (agent or user, NEVER
	// system) for any comment posted through the public API, so an
	// ActorTypeSystem comment is the one thing no external caller can forge.
	// Using the real actor here (as the symmetric release-comment below does,
	// safely, because ONLY users can reach that branch) would have let any
	// agent post an ordinary comment containing the same substring BEFORE a
	// real ask ever existed — pinning lastRawArmAt in the past and applying
	// the 30-minute friction to every future legitimate sole-owner withdrawal
	// on that task, forever. See hasRawArmMarker's matching AuthorType check.
	if !prevHumanGate && req.HumanGate != nil && *req.HumanGate && h.commentService != nil {
		actorID, actorType := actorctx.FromContext(c.Request().Context())
		_ = h.commentService.Create(c.Request().Context(), &domain.Comment{
			TaskID:       task.ID,
			AuthorID:     uuid.Nil,
			AuthorType:   domain.ActorTypeSystem,
			SystemCode:   service.SysCodePtr(service.SysCodeGateArmedRaw),
			SystemParams: service.SysParamsJSON(map[string]any{"actor": actorID.String(), "actor_type": string(actorType)}),
			Body:         fmt.Sprintf("🔒 Auto: human_gate armed directly (PATCH/UI), without a marker comment — actor: %s (%s)", actorID, actorType),
			IsInternal:   true,
		})
	}

	decorateTask(c, task)
	return c.JSON(http.StatusOK, task)
}

// Delete handles DELETE /tasks/:task_id
func (h *TaskHandler) Delete(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	if err := h.taskService.Delete(c.Request().Context(), taskID); err != nil {
		return handleError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// listTasksQuery represents query parameters for listing tasks.
type listTasksQuery struct {
	Status         string `query:"status"`          // comma-separated status UUIDs
	StatusID       string `query:"status_id"`       // single status UUID alias
	StatusCategory string `query:"status_category"` // triage|backlog|todo|in_progress|review|done|cancelled
	AssigneeID     string `query:"assignee_id"`
	AssigneeType   string `query:"assignee_type"`
	Priority       string `query:"priority"`
	Labels         string `query:"labels"`
	Search         string `query:"search"`
	HumanGate      string `query:"human_gate"`
	RuntimeKind    string `query:"runtime_kind"` // working|waiting|queued|stopped
}

// taskFilter shares supported list filters between project lists and workspace
// search. Invalid identity/category inputs must not silently widen a query.
func (q listTasksQuery) taskFilter() (repository.TaskFilter, error) {
	filter := repository.TaskFilter{Search: q.Search}
	if q.AssigneeID != "" {
		id, err := uuid.Parse(q.AssigneeID)
		if err != nil {
			return filter, fmt.Errorf("assignee_id must be a UUID")
		}
		filter.AssigneeID = &id
	}
	if q.StatusCategory != "" {
		cat := domain.StatusCategory(q.StatusCategory)
		switch cat {
		case domain.StatusCategoryTriage, domain.StatusCategoryBacklog, domain.StatusCategoryTodo, domain.StatusCategoryInProgress, domain.StatusCategoryReview, domain.StatusCategoryDone, domain.StatusCategoryCancelled:
			filter.StatusCategory = &cat
		default:
			return filter, fmt.Errorf("invalid status_category; allowed values: triage, backlog, todo, in_progress, review, done, cancelled")
		}
	}
	if q.AssigneeType != "" {
		at := domain.AssigneeType(q.AssigneeType)
		filter.AssigneeType = &at
	}
	if q.Priority != "" {
		p := domain.Priority(q.Priority)
		filter.Priority = &p
	}
	if q.Labels != "" {
		filter.Labels = []string{q.Labels}
	}
	if q.HumanGate != "" {
		if hg, err := strconv.ParseBool(q.HumanGate); err == nil {
			filter.HumanGate = &hg
		}
	}
	if q.RuntimeKind != "" {
		k := domain.RuntimeKind(q.RuntimeKind)
		if !domain.ValidRuntimeKind(k) {
			return filter, fmt.Errorf("invalid runtime_kind; allowed values: working, waiting, queued, stopped")
		}
		filter.RuntimeKind = &k
	}
	for _, raw := range strings.Split(q.Status+","+q.StatusID, ",") {
		if id, err := uuid.Parse(strings.TrimSpace(raw)); err == nil {
			filter.StatusIDs = append(filter.StatusIDs, id)
		}
	}
	return filter, nil
}

// List handles GET /projects/:proj_id/tasks
func (h *TaskHandler) List(c echo.Context) error {
	projectIDStr := c.Param("proj_id")
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid proj_id"))
	}

	var q listTasksQuery
	if err = c.Bind(&q); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid query parameters"))
	}

	var pg pagination.Params
	if err = c.Bind(&pg); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid pagination parameters"))
	}
	// Support limit= as an alias for page_size= (page_size wins if both are set).
	if rawLimit := c.QueryParam("limit"); rawLimit != "" && pg.PageSize < 1 {
		if n, atoiErr := strconv.Atoi(rawLimit); atoiErr == nil && n > 0 {
			pg.PageSize = n
		}
	}
	// Support offset= as an alias for page-based pagination.
	if rawOffset := c.QueryParam("offset"); rawOffset != "" && pg.Page <= 1 {
		if n, atoiErr := strconv.Atoi(rawOffset); atoiErr == nil && n > 0 {
			ps := pg.PageSize
			if ps < 1 {
				ps = pagination.DefaultPageSize
			}
			if ps > pagination.MaxPageSize {
				ps = pagination.MaxPageSize
			}
			pg.Page = n/ps + 1
		}
	}
	// A direction this endpoint cannot honour must be refused, not quietly
	// rewritten to "asc" by Normalize. Silently defaulting is what made a
	// "newest first" walk return the OLDEST tasks inside a well-formed page,
	// so the caller read "nothing changed" and had no signal anything was off.
	if refused, jsonErr := rejectBadSortDir(c, pg); refused {
		return jsonErr
	}
	pg.NormalizeWithDefaultSort("updated_at", "desc")

	filter, filterErr := q.taskFilter()
	if filterErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(filterErr.Error()))
	}

	// Parse custom field filters from query params with "custom." prefix.
	// Supported: custom.{slug}=value, custom.{slug}_gte=5, custom.{slug}_lte=10
	cfFilters := parseCustomFieldFilters(c)
	if len(cfFilters) > 0 {
		filter.CustomFields = cfFilters
	}

	page, err := h.taskService.List(c.Request().Context(), projectID, filter, pg)
	if err != nil {
		return handleError(c, err)
	}

	h.attachTaskConstraints(c, taskPtrs(page.Items))
	decorateTaskList(c, page.Items)
	enforceListSizeCeiling(page)

	return c.JSON(http.StatusOK, page)
}

// parseCustomFieldFilters extracts custom field filter parameters from query string.
// Supports: custom.{slug}=value, custom.{slug}_gte=N, custom.{slug}_lte=N
func parseCustomFieldFilters(c echo.Context) map[string]repository.CustomFieldFilter {
	result := make(map[string]repository.CustomFieldFilter)

	for key, values := range c.QueryParams() {
		if !strings.HasPrefix(key, "custom.") || len(values) == 0 {
			continue
		}
		val := values[0]
		fieldKey := strings.TrimPrefix(key, "custom.")

		switch {
		case strings.HasSuffix(fieldKey, "_gte"):
			slug := strings.TrimSuffix(fieldKey, "_gte")
			if !validSlugRe.MatchString(slug) {
				continue
			}
			f, err := strconv.ParseFloat(val, 64)
			if err != nil {
				continue
			}
			cf := result[slug]
			cf.Gte = &f
			result[slug] = cf
		case strings.HasSuffix(fieldKey, "_lte"):
			slug := strings.TrimSuffix(fieldKey, "_lte")
			if !validSlugRe.MatchString(slug) {
				continue
			}
			f, err := strconv.ParseFloat(val, 64)
			if err != nil {
				continue
			}
			cf := result[slug]
			cf.Lte = &f
			result[slug] = cf
		default:
			// Exact equality.
			if !validSlugRe.MatchString(fieldKey) {
				continue
			}
			cf := result[fieldKey]
			cf.Eq = val
			result[fieldKey] = cf
		}
	}

	return result
}

// MoveTask handles POST /tasks/:task_id/move
func (h *TaskHandler) MoveTask(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req moveTaskRequest
	if bindErr := c.Bind(&req); bindErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if req.StatusID == nil && req.Position == nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("status_id or position is required"))
	}

	fence, err := resultFenceFromRequest(c, taskID)
	if err != nil {
		return handleError(c, err)
	}
	input := service.MoveTaskInput{
		Fence:              fence,
		StatusID:           req.StatusID,
		Position:           req.Position,
		AssigneeID:         req.AssigneeID,
		AssigneeType:       req.AssigneeType,
		ExpectedStatusID:   req.ExpectedStatusID,
		ExpectedUpdatedAt:  req.ExpectedUpdatedAt,
		ExpectedVersion:    req.ExpectedVersion,
		ExpectedAssigneeID: req.ExpectedAssigneeID,
		Source:             req.Source, Reason: req.Reason, SessionID: req.SessionID, CorrelationID: req.CorrelationID,
	}
	if input.Source == "" {
		input.Source = "api"
	} else if !service.ValidClientMoveSource(input.Source) {
		// Server-written sources (auto_transition, checkout, lease_reaper.*, ...)
		// would forge the audit trail and, for auto_transition, change the move.
		return c.JSON(http.StatusBadRequest, apierror.BadRequestWithDetails(
			"invalid source: must match ^[a-z0-9][a-z0-9._/-]{0,63}$ and not be a server-reserved value", input.Source))
	}

	moveCtx, moveWarnings := service.ContextWithMoveWarnings(c.Request().Context())
	if err := h.taskService.MoveTask(moveCtx, taskID, input); err != nil {
		return handleError(c, err)
	}

	// "warnings" appears only when the move succeeded with something worth
	// saying (e.g. a parent closed over open children); it never blocks.
	if warnings := moveWarnings.Items(); len(warnings) > 0 {
		return c.JSON(http.StatusOK, map[string]any{"status": "ok", "warnings": warnings})
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// ListSubtasks handles GET /tasks/:task_id/subtasks
func (h *TaskHandler) ListSubtasks(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	subtasks, err := h.taskService.ListSubtasks(c.Request().Context(), taskID)
	if err != nil {
		return handleError(c, err)
	}

	// Third list-shaped endpoint through the shared decorator (an internal ticket follow-up).
	// ListSubtasks never truncates description text — no caller asked it to, and
	// this handler does not read include_description — but without this call
	// HasDescription is left at its Go zero value (false) for every item, because
	// it is computed here rather than carried by the repository row. A subtask
	// with a real description would report has_description:false, and the list
	// view's card (which trusts has_description over a live text check, see
	// EnhancedTitleCell) would hide the glyph despite the text being right there
	// in the same payload. decorateTaskList also fills in URL, which this
	// endpoint never set.
	h.attachTaskConstraints(c, taskPtrs(subtasks))
	decorateTaskList(c, subtasks)

	return c.JSON(http.StatusOK, map[string]any{"items": subtasks})
}

// assignTaskRequest represents the JSON body for assigning a task.
type assignTaskRequest struct {
	// Keep omission distinct from null, which must not disable the guard.
	AssignmentDeadline json.RawMessage     `json:"assignment_deadline"`
	AssigneeID         *uuid.UUID          `json:"assignee_id"`
	AssigneeType       domain.AssigneeType `json:"assignee_type"`
	// Source defaults to "system" when omitted. Pass "human" to set a human pin.
	// Rule/system sources are rejected if the task is already pinned by a human.
	Source domain.AssignmentSource `json:"source"`
	// ExpectedUpdatedAt makes the assignment conditional: 409 cas_conflict if the
	// task changed (e.g. was checked out) since the caller read it.
	ExpectedUpdatedAt *time.Time `json:"expected_updated_at,omitempty"`
	// ExpectedVersion is the same precondition on the task version; both given
	// must both match.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

var utcAssignmentDeadline = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?(Z|\+00:00)$`)

// AssignTask handles POST /tasks/:task_id/assign
func (h *TaskHandler) AssignTask(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req assignTaskRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	assigneeType := req.AssigneeType
	if assigneeType == "" {
		if req.AssigneeID == nil {
			assigneeType = domain.AssigneeTypeUnassigned
		} else {
			assigneeType = domain.AssigneeTypeAgent
		}
	}

	input := service.AssignTaskInput{
		AssigneeID:   req.AssigneeID,
		AssigneeType: assigneeType,
		Source:       req.Source,

		ExpectedUpdatedAt: req.ExpectedUpdatedAt,
		ExpectedVersion:   req.ExpectedVersion,
	}

	if req.AssignmentDeadline != nil {
		var raw string
		if decodeErr := json.Unmarshal(req.AssignmentDeadline, &raw); decodeErr != nil || !utcAssignmentDeadline.MatchString(raw) {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("assignment_deadline must be an RFC3339 UTC timestamp with at most six fractional digits"))
		}
		deadline, parseErr := time.Parse(time.RFC3339, raw)
		if parseErr != nil || deadline.IsZero() || deadline.Year() == 0 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid assignment_deadline"))
		}
		input.AssignmentDeadline = &deadline
	}

	if err = h.taskService.AssignTask(c.Request().Context(), taskID, input); err != nil {
		if errors.Is(err, domain.ErrAssignmentBlocked) || errors.Is(err, domain.ErrAssignmentExpired) {
			return c.JSON(http.StatusConflict, map[string]string{
				"code": err.Error(), "error_code": err.Error(),
			})
		}
		var pinnedErr *service.AssignmentPinnedError
		if errors.As(err, &pinnedErr) {
			return c.JSON(http.StatusUnprocessableEntity, map[string]any{
				"code":       "assignment_pinned",
				"error_code": "assignment_pinned",
				"message":    "Task assignee is pinned by a human and cannot be overridden by rule or system sources. Pass source=human to override.",
			})
		}
		return handleError(c, err)
	}

	// Return the updated task.
	task, err := h.taskService.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return handleError(c, err)
	}

	decorateTask(c, task)
	return c.JSON(http.StatusOK, task)
}

// createSubtaskRequest represents the JSON body for creating a subtask.
type createSubtaskRequest struct {
	Title          string              `json:"title"`
	Description    string              `json:"description"`
	Priority       domain.Priority     `json:"priority"`
	StatusID       string              `json:"status_id"`
	AssigneeID     *uuid.UUID          `json:"assignee_id"`
	AssigneeType   domain.AssigneeType `json:"assignee_type"`
	Labels         []string            `json:"labels"`
	CustomFields   json.RawMessage     `json:"custom_fields"`
	DueDate        *time.Time          `json:"due_date"`
	StartAfter     startAfterField     `json:"start_after"`
	EstimatedHours *float64            `json:"estimated_hours"`
	// See createTaskRequest.
	StartAfterOrigin   string                     `json:"start_after_origin"`
	StartAfterEvidence *domain.StartAfterEvidence `json:"start_after_evidence"`
}

// CreateSubtask handles POST /tasks/:task_id/subtasks
func (h *TaskHandler) CreateSubtask(c echo.Context) error {
	parentTaskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req createSubtaskRequest
	if apiErr := bindStrictJSON(c, &req); apiErr != nil {
		return c.JSON(apiErr.StatusCode(), apiErr)
	}

	if req.Title == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"title": "title is required",
		}))
	}

	priority := req.Priority
	if priority == "" {
		priority = domain.PriorityMedium
	}

	// Resolve assignee type. When assignee_id is supplied without a type,
	// infer "agent" so the explicit assignee_id is not silently clobbered
	// by applyAutoAssign (which fires on "unassigned") — same rule as Create.
	assigneeType := req.AssigneeType
	if assigneeType == "" && req.AssigneeID != nil {
		assigneeType = domain.AssigneeTypeAgent
	}

	input := service.CreateSubtaskInput{
		Title:           req.Title,
		Description:     req.Description,
		Priority:        priority,
		AssigneeID:      req.AssigneeID,
		AssigneeType:    assigneeType,
		Labels:          req.Labels,
		CustomFields:    req.CustomFields,
		DueDate:         req.DueDate,
		StartAfterWrite: req.StartAfter.write(req.StartAfterOrigin, req.StartAfterEvidence),
		EstimatedHours:  req.EstimatedHours,
	}

	// Omitted status_id means "project default" — resolved by the service.
	if req.StatusID != "" {
		statusID, parseErr := uuid.Parse(req.StatusID)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid status_id"))
		}
		input.StatusID = &statusID
	}

	subtask, err := h.taskService.CreateSubtask(c.Request().Context(), parentTaskID, input)
	if err != nil {
		return handleError(c, err)
	}

	// Re-fetch from DB to get enriched fields (assignee_name, etc.)
	if enriched, err := h.taskService.GetByID(c.Request().Context(), subtask.ID); err == nil && enriched != nil {
		decorateTask(c, enriched)
		return c.JSON(http.StatusCreated, enriched)
	}

	decorateTask(c, subtask)
	return c.JSON(http.StatusCreated, subtask)
}

// bulkUpdateRequest represents the JSON body for bulk-updating multiple tasks.
type bulkUpdateRequest struct {
	TaskIDs []uuid.UUID      `json:"task_ids"`
	Updates bulkUpdateFields `json:"updates"`
}

// bulkUpdateFields holds the optional fields that can be changed in a bulk update.
type bulkUpdateFields struct {
	StatusID     *uuid.UUID           `json:"status_id,omitempty"`
	Priority     *domain.Priority     `json:"priority,omitempty"`
	AssigneeID   *uuid.UUID           `json:"assignee_id,omitempty"`
	AssigneeType *domain.AssigneeType `json:"assignee_type,omitempty"`
	Labels       *[]string            `json:"labels,omitempty"`
}

// bulkUpdateResponse is returned after a bulk update operation.
type bulkUpdateResponse struct {
	Updated int      `json:"updated"`
	Errors  []string `json:"errors,omitempty"`
}

// BulkUpdate handles POST /projects/:proj_id/tasks/bulk-update
func (h *TaskHandler) BulkUpdate(c echo.Context) error {
	projectIDStr := c.Param("proj_id")
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid proj_id"))
	}

	var req bulkUpdateRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if len(req.TaskIDs) == 0 {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("task_ids must not be empty"))
	}
	if len(req.TaskIDs) > 100 {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("max 100 tasks per bulk update"))
	}

	// Require at least one field to update.
	u := req.Updates
	if u.StatusID == nil && u.Priority == nil && u.AssigneeID == nil && u.AssigneeType == nil && u.Labels == nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("at least one field in updates is required"))
	}

	input := service.BulkUpdateTasksInput{
		TaskIDs:      req.TaskIDs,
		StatusID:     u.StatusID,
		Priority:     u.Priority,
		AssigneeID:   u.AssigneeID,
		AssigneeType: u.AssigneeType,
		Labels:       u.Labels,
	}

	result := h.taskService.BulkUpdate(c.Request().Context(), projectID, input)

	return c.JSON(http.StatusOK, bulkUpdateResponse{
		Updated: result.Updated,
		Errors:  result.Errors,
	})
}

// checkoutRequest represents the JSON body for POST /tasks/:task_id/checkout.
// SessionMetadata is optional forensic context (hostname, pid, branch, etc.)
// that is recorded into the activity log entry only — never persisted on
// the task row. SessionID/RequestID form the persisted retry scope.
type checkoutRequest struct {
	TTLMinutes      int                    `json:"ttl_minutes"`
	SessionMetadata map[string]interface{} `json:"session_metadata,omitempty"`
	SessionID       *uuid.UUID             `json:"session_id,omitempty"`
	RequestID       *uuid.UUID             `json:"request_id,omitempty"`
}

// releaseCheckoutRequest represents the JSON body for DELETE /tasks/:task_id/checkout.
type releaseCheckoutRequest struct {
	CheckoutToken  string     `json:"checkout_token"`
	SessionID      *uuid.UUID `json:"session_id,omitempty"`
	Generation     int64      `json:"generation,omitempty"`
	PreviousHolder *uuid.UUID `json:"previous_holder,omitempty"`
	Reason         string     `json:"reason,omitempty"`
}

// extendCheckoutRequest represents the JSON body for PATCH /tasks/:task_id/checkout.
type extendCheckoutRequest struct {
	CheckoutToken string     `json:"checkout_token"`
	TTLMinutes    int        `json:"ttl_minutes"`
	SessionID     *uuid.UUID `json:"session_id,omitempty"`
	Generation    int64      `json:"generation,omitempty"`
}

// Checkout handles POST /tasks/:task_id/checkout
func (h *TaskHandler) Checkout(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req checkoutRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	result, err := h.taskService.CheckoutTask(c.Request().Context(), taskID, req.TTLMinutes, req.SessionMetadata, domain.CheckoutScope{SessionID: req.SessionID, RequestID: req.RequestID})
	if err != nil {
		var conflict *service.CheckoutConflictError
		if errors.As(err, &conflict) {
			holderName := conflict.CheckedOutByName
			if holderName == "" {
				holderName = conflict.CheckedOutBy.String()
			}
			remaining := time.Until(conflict.ExpiresAt)
			slog.Warn("checkout 409",
				"task_id", taskID,
				"holder", conflict.CheckedOutBy,
				"holder_name", holderName,
				"expires_at", conflict.ExpiresAt.Format(time.RFC3339))
			expiresInSeconds := int(remaining.Seconds())
			if expiresInSeconds < 0 {
				expiresInSeconds = 0
			}
			details := map[string]interface{}{
				"checked_out_by":      conflict.CheckedOutBy,
				"checked_out_by_name": holderName,
				"checked_out_by_kind": "agent",
				"expires_at":          conflict.ExpiresAt,
				"expires_in_seconds":  expiresInSeconds,
			}
			if conflict.AcquiredAt != nil {
				details["acquired_at"] = conflict.AcquiredAt
			}
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"code":       409,
				"error_code": "task_already_checked_out",
				"message":    "Task is already checked out",
				"details":    details,
			})
		}
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, result)
}

// ReleaseCheckout handles owner cleanup or generation-scoped admin recovery.
// The route enforces owner/admin permissions for force=true before this handler.
func (h *TaskHandler) ReleaseCheckout(c echo.Context) error {
	id, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}
	var req releaseCheckoutRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	switch {
	case c.QueryParam("force") == "true":
		err = h.taskService.ForceReleaseCheckout(c.Request().Context(), id, domain.CheckoutExpectation{Holder: req.PreviousHolder, Generation: req.Generation, SessionID: req.SessionID, Reason: req.Reason})
	case req.CheckoutToken != "":
		token, parseErr := uuid.Parse(req.CheckoutToken)
		if parseErr != nil || token == uuid.Nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid checkout_token"))
		}
		err = h.taskService.ReleaseCheckout(c.Request().Context(), id, token)
	case req.SessionID != nil || req.Generation != 0:
		err = h.taskService.SelfReleaseCheckout(c.Request().Context(), id, domain.CheckoutExpectation{SessionID: req.SessionID, Generation: req.Generation})
	default:
		err = h.taskService.SelfReleaseCheckout(c.Request().Context(), id)
	}
	if err != nil {
		return handleError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// ExtendCheckout handles PATCH /tasks/:task_id/checkout
func (h *TaskHandler) ExtendCheckout(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req extendCheckoutRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	token := uuid.Nil
	if req.CheckoutToken != "" {
		token, err = uuid.Parse(req.CheckoutToken)
		if err != nil || token == uuid.Nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid checkout_token"))
		}
	} else if req.Generation <= 0 || req.SessionID == nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("checkout_token or session_id+generation is required"))
	}
	result, err := h.taskService.ExtendCheckout(c.Request().Context(), taskID, token, req.TTLMinutes, domain.CheckoutExpectation{SessionID: req.SessionID, Generation: req.Generation})
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, result)
}

// moveToProjectRequest represents the JSON body for moving a task to another project.
type moveToProjectRequest struct {
	ProjectID string `json:"project_id"`
}

// MoveToProject handles POST /tasks/:task_id/move-to-project
func (h *TaskHandler) MoveToProject(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req moveToProjectRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if req.ProjectID == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"project_id": "project_id is required",
		}))
	}

	projectID, err := uuid.Parse(req.ProjectID)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid project_id"))
	}
	// The target project comes from the body; the guard only saw the source task.
	if denied := mw.CheckProjectWrite(c, projectID, apierror.Forbidden("not a member of this project")); denied != nil {
		return c.JSON(denied.Code, denied)
	}

	task, err := h.taskService.MoveToProject(c.Request().Context(), taskID, projectID)
	if err != nil {
		return handleError(c, err)
	}

	decorateTask(c, task)
	return c.JSON(http.StatusOK, task)
}

// moveToProjectBatchRequest is the body of POST /tasks/move-to-project-batch.
type moveToProjectBatchRequest struct {
	ProjectID     string            `json:"project_id"`
	TaskIDs       []string          `json:"task_ids"`
	StatusMapping map[string]string `json:"status_mapping"`
	LeafMode      string            `json:"leaf_mode"`
	DryRun        bool              `json:"dry_run"`
}

// MoveToProjectBatch handles POST /tasks/move-to-project-batch: an all-or-nothing
// move of connected tasks into one project of the caller's workspace.
func (h *TaskHandler) MoveToProjectBatch(c echo.Context) error {
	var req moveToProjectBatchRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	wsID, err := mw.GetWorkspaceID(c)
	if err != nil {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
	}
	projectID, err := uuid.Parse(req.ProjectID)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{"project_id": "required UUID"}))
	}
	in := domain.MoveBatchInput{
		WorkspaceID: wsID, ProjectID: projectID, LeafMode: req.LeafMode, DryRun: req.DryRun,
		StatusMapping: make(map[uuid.UUID]uuid.UUID, len(req.StatusMapping)),
	}
	for _, raw := range req.TaskIDs {
		id, perr := uuid.Parse(raw)
		if perr != nil {
			return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{"task_ids": "full UUIDs required: " + raw}))
		}
		in.TaskIDs = append(in.TaskIDs, id)
	}
	for k, v := range req.StatusMapping {
		src, e1 := uuid.Parse(k)
		dst, e2 := uuid.Parse(v)
		if e1 != nil || e2 != nil {
			return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{"status_mapping": "keys and values must be status UUIDs"}))
		}
		in.StatusMapping[src] = dst
	}
	// The route names no task, so the project guard on task paths never saw
	// these: a task the caller may not reach answers like a missing one.
	if denied := mw.CheckProjectWrite(c, projectID, apierror.Forbidden("not a member of this project")); denied != nil {
		return c.JSON(denied.Code, denied)
	}
	for _, id := range in.TaskIDs {
		if denied := mw.CheckTaskWrite(c, id, apierror.NotFound("Task")); denied != nil {
			return c.JSON(denied.Code, denied)
		}
	}
	res, err := h.taskService.MoveToProjectBatch(c.Request().Context(), in)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// GetCurrentUserTasks handles GET /me/tasks
// Returns paginated active (non-done, non-cancelled) tasks assigned to the authenticated user.
// Query params: per_page (1-50, default 20), workspace_id (required UUID).
func (h *TaskHandler) GetCurrentUserTasks(c echo.Context) error {
	actorID, actorType := actorctx.FromContext(c.Request().Context())
	if actorID == uuid.Nil || actorType != "user" {
		return apierror.Unauthorized("authentication required")
	}

	wsIDStr := c.QueryParam("workspace_id")
	workspaceID, err := uuid.Parse(wsIDStr)
	if err != nil {
		return apierror.ValidationError(map[string]string{"workspace_id": "required UUID"})
	}

	perPage := 20
	if v := c.QueryParam("per_page"); v != "" {
		n, parseErr := strconv.Atoi(v)
		if parseErr != nil || n < 1 || n > 50 {
			return apierror.ValidationError(map[string]string{"per_page": "must be 1-50"})
		}
		perPage = n
	}
	pg := pagination.Params{Page: 1, PageSize: perPage}

	page, err := h.taskService.GetUserActiveTasks(c.Request().Context(), workspaceID, actorID, pg)
	if err != nil {
		return handleError(c, err)
	}
	// /me/tasks has no include_description contract, so only the computed
	// fields are added here — the description text always travels in full.
	if page != nil {
		for i := range page.Items {
			decorateTask(c, &page.Items[i])
		}
	}
	return c.JSON(http.StatusOK, page)
}

// GetCostSummary handles GET /tasks/:task_id/cost-summary
// Returns aggregated cost, token, session, and quality metrics for the given task.
// Requires workspace membership (same auth level as GET /tasks/:task_id).
func (h *TaskHandler) GetCostSummary(c echo.Context) error {
	if h.sessionRepo == nil {
		return c.JSON(http.StatusNotImplemented, apierror.InternalError("session tracking not configured"))
	}

	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	ctx := c.Request().Context()

	task, err := h.taskService.GetByID(ctx, taskID)
	if err != nil {
		return handleError(c, err)
	}
	if task == nil {
		return c.JSON(http.StatusNotFound, apierror.NotFound("Task"))
	}

	summary, err := h.sessionRepo.GetTaskCostSummary(ctx, taskID)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, summary)
}

// ShipTask handles PATCH /tasks/:task_id/ship.
// Body: {"shipped": true|false}
// Sets or clears the is_shipped terminal flag. Once shipped, MoveTask to non-done returns 422.
func (h *TaskHandler) ShipTask(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req struct {
		Shipped bool `json:"shipped"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if err := h.taskService.ShipTask(c.Request().Context(), taskID, req.Shipped); err != nil {
		return handleError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// SetDodCheck handles PATCH /tasks/:task_id/dod-check.
// Accepts a JSON body {"gate": "name", "status": "pending|pass|fail", "reporter": "..."}
// and updates the named gate entry in the task's dod_checks map.
func (h *TaskHandler) SetDodCheck(c echo.Context) error {
	taskID, err := resolveTaskID(c.Request().Context(), c.Param("task_id"), h.taskService)
	if err != nil {
		return handleError(c, err)
	}

	var req struct {
		Gate     string `json:"gate"`
		Status   string `json:"status"`
		Reporter string `json:"reporter"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	if req.Gate == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("gate is required"))
	}
	switch req.Status {
	case "pending", "pass", "fail":
	default:
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("status must be pending, pass, or fail"))
	}

	if err := h.taskService.SetDodCheck(c.Request().Context(), taskID, req.Gate, req.Status, req.Reporter); err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true})
}

// ruleViolationAPIResponse is the JSON shape for 422 rule violation responses.
type ruleViolationAPIResponse struct {
	Error      string                 `json:"error"`
	ErrorCode  string                 `json:"error_code"`
	Message    string                 `json:"message"`
	Violations []domain.RuleViolation `json:"violations"`
}

// statusClientClosedRequest is nginx's 499: the client closed the request
// before the response was written.
const statusClientClosedRequest = 499

// handleError inspects the error type and returns appropriate JSON response.
func handleError(c echo.Context, err error) error {
	if errors.Is(c.Request().Context().Err(), context.Canceled) {
		// The client gave up (closed the tab, navigated away): whatever failed
		// failed because of that, not because of us. 499 keeps it out of the
		// 5xx alerts and the ERROR log.
		return c.NoContent(statusClientClosedRequest)
	}
	var doneGuardErr *pq.Error
	if errors.As(err, &doneGuardErr) && strings.HasPrefix(doneGuardErr.Message, "product_done_receipt_required") {
		// The database guard of an enforce_done project refused a direct write to done.
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "product_done_receipt_required",
			"error_code": "product_done_receipt_required",
			"message":    "this project only accepts done through POST /tasks/:id/transitions/product-done with an acceptance intent",
		})
	}
	var evidenceErr *service.ReviewEvidenceError
	if errors.As(err, &evidenceErr) {
		msg := "Task cannot be moved to review without evidence. Add at least one of: a PR/VCS link (use add_dependency or the vcs field), an artifact upload, or a comment with command output/proof (per workspace workflow policy). To flag a human blocker, add a ❓ Blocking @<owner> comment first, then retry move→review."
		if evidenceErr.Strict {
			// Under strict mode the loose message is actively misleading: it
			// says "a comment with proof" while the gate is counting URLs, so a
			// caller who follows it gets refused a second time for the same
			// reason. Name the four things that actually pass.
			msg = "Task cannot be moved to review without evidence (this project runs mid_pipeline.review_evidence_strict). " +
				"A comment on its own is no longer enough. Add at least one of: a PR/VCS link (add_dependency or the vcs field); " +
				"an artifact upload; a passing dod_check (PATCH /tasks/:id/dod-check); or a comment containing a URL to the proof " +
				"— the pipeline, MR, deployed page or log a reviewer can open (per workspace workflow policy). " +
				"To flag a human blocker, add a ❓ Blocking @<owner> comment first, then retry move→review."
		}
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "review_evidence_required",
			"error_code": "review_evidence_required",
			"strict":     evidenceErr.Strict,
			"message":    msg,
		})
	}

	var foreignAssigneeErr *service.AssigneeNotInWorkspaceError
	if errors.As(err, &foreignAssigneeErr) {
		// 422, not 403: the caller is normally a legitimate member of this
		// workspace and it is the principal they named that is invalid here.
		// Answering "forbidden" would send them to audit their own permissions.
		// The message never reveals which workspace the principal does belong to.
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "assignee_not_in_workspace",
			"error_code": "assignee_not_in_workspace",
			"message": "Assignee does not belong to this task's workspace. Tasks can only be assigned to " +
				"agents and users of the workspace that owns the project. Pick an assignee from " +
				"GET /workspaces/:ws_id/team.",
		})
	}

	var mentionHandoffErr *service.MentionHandoffRequiredError
	if errors.As(err, &mentionHandoffErr) {
		// 422: the comment body itself is well-formed, but what it asks for —
		// handing work to a fiddler-driven lane via a bare @-mention — has no
		// path to happen (CLAUDE-communication.md "How @-mentions wake";
		// measured audit §3.1: 606 mentions/week, 72% unanswered, 3.8%
		// delivered). Name the fix, don't just refuse.
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "mention_handoff_required",
			"error_code": "mention_handoff_required",
			"message": fmt.Sprintf(
				"A mention does not wake an agent: @%s has no delivery path. "+
					"Use assign_task + move_task(\"todo\"), or create_subtask — "+
					"or, if this is just FYI with no handoff, repeat it with the prefix %s.",
				strings.Join(mentionHandoffErr.Slugs, ", @"), strconv.Quote("fyi: @"+mentionHandoffErr.Slugs[0])),
			"slugs": mentionHandoffErr.Slugs,
		})
	}

	var unresolvedAssigneeErr *service.AssigneeUnresolvedError
	if errors.As(err, &unresolvedAssigneeErr) {
		// 422 for the same reason as the sibling above, but a distinct code and a
		// message naming the mistake that actually produces this: an 8-hex short id
		// padded out into a full UUID. Only the first 8 hex of a task/agent id are
		// visible in short form; the other 24 are not guessable, so a reconstructed
		// UUID names nobody. Resolve short ids by lookup instead of arithmetic.
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "assignee_unresolved",
			"error_code": "assignee_unresolved",
			"message": "assignee_id does not match any agent or user. If you built this id from an " +
				"8-character short id, it is not recoverable that way — only the first 8 hex " +
				"digits are shared. Look the principal up in GET /workspaces/:ws_id/team and " +
				"use the full id it returns, or omit assignee_id to create the task unassigned.",
		})
	}

	var refusesAssignmentsErr *service.AssigneeRefusesAssignmentsError
	if errors.As(err, &refusesAssignmentsErr) {
		lane := refusesAssignmentsErr.PrincipalID.String()
		if refusesAssignmentsErr.AgentSlug != "" {
			lane = refusesAssignmentsErr.AgentSlug
		}
		// 422, matching the tenancy refusal above: the caller is a legitimate
		// member acting on a real, native agent, and it is that agent's own
		// accepts_from=[] declaration that refuses the request — not a 500, and
		// not a silent no-op that leaves the caller thinking the assignment
		// went through.
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "assignee_refuses_assignments",
			"error_code": "assignee_refuses_assignments",
			"message": fmt.Sprintf(
				"agent %q has accepts_from=[] — it has declared it accepts no assignments at all. "+
					"Assign this task to a different, active agent instead.", lane),
		})
	}

	var doneEvidenceErr *service.DoneEvidenceError
	if errors.As(err, &doneEvidenceErr) {
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "done_evidence_required",
			"error_code": "done_evidence_required",
			"message":    doneEvidenceErr.Error(),
		})
	}

	var dodGateErr *service.DodGateBlockedError
	if errors.As(err, &dodGateErr) {
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":           "dod_gate_blocked",
			"error_code":     "dod_gate_blocked",
			"message":        dodGateErr.Error(),
			"blocking_gates": dodGateErr.BlockingGates,
		})
	}

	var triageEntryErr *service.TriageEntryError
	if errors.As(err, &triageEntryErr) {
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "triage_entry_requires_human_gate",
			"error_code": "triage_entry_requires_human_gate",
			"message":    triageEntryErr.Error(),
		})
	}

	var parkAlarmErr *service.ParkAlarmError
	if errors.As(err, &parkAlarmErr) {
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "park_requires_wakeup",
			"error_code": "park_requires_wakeup",
			"message":    parkAlarmErr.Error(),
			"label":      parkAlarmErr.Label,
		})
	}

	var humanGateErr *service.HumanGateFrozenError
	if errors.As(err, &humanGateErr) {
		message := "Task is awaiting human sign-off (human_gate=true). Only a user may move it to done/cancelled. To clear the gate, a human must either move the task manually or call PATCH /tasks/:id with human_gate=false."
		if humanGateErr.TargetCategory == domain.StatusCategoryBacklog {
			message = "Task is awaiting human sign-off (human_gate=true). Only the gate's own author may park it in backlog while the ask is still open, and you are not that author. To close the task (done/cancelled), a human must either move it manually or call PATCH /tasks/:id with human_gate=false."
		}
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "human_gate_frozen",
			"error_code": "human_gate_frozen",
			"message":    message,
		})
	}

	var shippedErr *service.TaskShippedError
	if errors.As(err, &shippedErr) {
		return c.JSON(http.StatusUnprocessableEntity, map[string]any{
			"code":       "task_shipped",
			"error_code": "task_shipped",
			"message":    "Task is marked as shipped and cannot be moved to a non-done status. To reopen it, call PATCH /tasks/:id/ship with {\"shipped\": false} first.",
		})
	}

	var ruleErr *service.RuleViolationError
	if errors.As(err, &ruleErr) {
		msg := "Action blocked by governance rules"
		if len(ruleErr.Violations) > 0 {
			v := ruleErr.Violations[0]
			msg = fmt.Sprintf("Blocked by rule «%s»: %s", v.RuleName, v.Message)
			if len(ruleErr.Violations) > 1 {
				msg += fmt.Sprintf(" (and %d more rule(s))", len(ruleErr.Violations)-1)
			}
		}
		return c.JSON(http.StatusUnprocessableEntity, ruleViolationAPIResponse{
			Error:      "rule_violation",
			ErrorCode:  "rule_violation",
			Message:    msg,
			Violations: ruleErr.Violations,
		})
	}

	var ambiguousQuoteErr *mdoc.AmbiguousQuoteError
	if errors.As(err, &ambiguousQuoteErr) {
		// The match count is the whole content of this answer: it is what tells the
		// caller whether to add a few words of context or to quote something else
		// entirely. Flattening it into prose would make it unreadable by the agent
		// that has to act on it.
		return c.JSON(http.StatusBadRequest, map[string]any{
			"code":       "ambiguous_quote",
			"error_code": "ambiguous_quote",
			"message":    ambiguousQuoteErr.Error(),
			"matches":    ambiguousQuoteErr.Matches,
		})
	}

	var docVersionErr *service.DocumentVersionConflictError
	if errors.As(err, &docVersionErr) {
		// 409 carrying the version the document is actually at, so the caller can
		// re-read that revision and retry instead of guessing at a number. Nothing
		// was written — not the row, not the markdown in object storage — which is
		// the part worth being able to rely on.
		return c.JSON(http.StatusConflict, map[string]any{
			"code":       "document_version_conflict",
			"error_code": "document_version_conflict",
			"message": "Document was modified since you read it — re-read it, re-apply your change and " +
				"retry with the new base_version. To add to the end of a document without reading it " +
				"first, send append_body instead, which needs no base_version.",
			"current_version": docVersionErr.CurrentVersion,
		})
	}

	var extConflictErr *service.ExternalSourceConflictError
	if errors.As(err, &extConflictErr) {
		// A separate code from document_version_conflict because the recovery is
		// different: this document lives in Team Relay, and re-reading the copy
		// does not by itself show the new original — the copy is refreshed from
		// its source when it is opened. Telling the caller to "retry with the
		// new base_version" here would send them at a version Mesh has not
		// fetched yet.
		//
		// Nothing was written on either side, which is the part worth relying on.
		return c.JSON(http.StatusConflict, map[string]any{
			"code":       "external_source_conflict",
			"error_code": "external_source_conflict",
			"message": "This document is a copy of a Team Relay document, and the original changed since you opened it. " +
				"Nothing was written — your text is unsaved and the original is untouched. Re-open the document to load " +
				"the current original, re-apply your change, and save again.",
			"source_path": extConflictErr.SourcePath,
			"base_sha256": extConflictErr.BaseSHA256,
		})
	}

	var extLandedErr *service.ExternalSourceWriteLandedError
	if errors.As(err, &extLandedErr) {
		// Deliberately NOT external_source_conflict. The edit reached Team Relay;
		// only our copy is behind, and it heals itself on the next open. Reusing
		// the conflict message here would tell the author their text was lost
		// while it sits safely on the source.
		return c.JSON(http.StatusConflict, map[string]any{
			"code":       "external_source_write_landed",
			"error_code": "external_source_write_landed",
			// The wording is deliberately "within the sync interval", not "on the
			// next open". RefreshIfStale is TTL-gated, and this path does NOT
			// advance synced_at (the stamp only runs after a local write wins,
			// which is what just failed) — so a re-open inside the window makes
			// no network call and shows the copy unchanged. Promising an instant
			// refresh would send the author looking for text that is not there
			// yet and invite them to paste it again, which is the same misreport
			// this error exists to remove, one step further along.
			"message": "Your change was saved to Team Relay, but another edit to this document in Mesh won the local update, " +
				"so this copy is behind. Do not re-apply your change — it is already on the source. The copy catches up on its " +
				"next open once the project's sync interval has elapsed (5 minutes by default).",
			"source_path":     extLandedErr.SourcePath,
			"sha256":          extLandedErr.SHA256,
			"current_version": extLandedErr.CurrentVersion,
		})
	}

	// A refused start_after write (and other typed-outcome refusals reaching
	// a task route): 422 with the machine code.
	var outcomeErr *domain.OutcomeError
	if errors.As(err, &outcomeErr) {
		return c.JSON(http.StatusUnprocessableEntity, &apierror.Error{
			Code: http.StatusUnprocessableEntity, ErrorCode: outcomeErr.Code, Message: outcomeErr.Message,
		})
	}
	var startAfterConflict *domain.StartAfterConflict
	if errors.As(err, &startAfterConflict) {
		return c.JSON(http.StatusConflict, map[string]interface{}{
			"code":                "cas_conflict",
			"error_code":          "cas_conflict",
			"message":             "start_after changed since it was read — re-read the task; nothing was cleared",
			"current_version":     startAfterConflict.CurrentVersion,
			"current_start_after": startAfterConflict.CurrentStartAfter,
			"current_origin":      startAfterConflict.CurrentOrigin,
			"current_receipt":     startAfterConflict.CurrentReceipt,
		})
	}

	var casErr *service.CASConflictError
	if errors.As(err, &casErr) {
		return c.JSON(http.StatusConflict, map[string]interface{}{
			"code":                "cas_conflict",
			"error_code":          "cas_conflict",
			"message":             "Task was modified concurrently — re-read the task and retry",
			"current_status_id":   casErr.CurrentStatusID,
			"current_version":     casErr.CurrentVersion,
			"current_updated_at":  casErr.CurrentUpdatedAt,
			"current_assignee_id": casErr.CurrentAssigneeID,
		})
	}

	// ADR-0004 Decision 4: 410, not a silent fallback to page 1 or to the
	// requested offset against the new state — a plausible-looking 200 here
	// is exactly the defect class ad22bfda exists to close.
	var listRevErr *service.ListRevisionStaleError
	if errors.As(err, &listRevErr) {
		return c.JSON(http.StatusGone, map[string]interface{}{
			"error":      "list_revision_stale",
			"error_code": "list_revision_stale",
			"code":       "list_revision_stale",
			"message": fmt.Sprintf(
				"task_list_revision changed since this cursor was issued (had %d, now %d); retry from page=1 without list_revision",
				listRevErr.Requested, listRevErr.Current),
			"requested_revision": listRevErr.Requested,
			"current_revision":   listRevErr.Current,
		})
	}

	var tooLargeErr *service.ExportTreeTooLargeError
	if errors.As(err, &tooLargeErr) {
		// 413, not 400: the request itself is well-formed, the thing it asks
		// for is too big to hand back — the same distinction the HTTP spec
		// draws between a bad request and an entity too large to represent.
		return c.JSON(http.StatusRequestEntityTooLarge, map[string]any{
			"code":       "export_tree_too_large",
			"error_code": "export_tree_too_large",
			"message":    fmt.Sprintf("export exceeds the %s limit: %d > %d", tooLargeErr.Kind, tooLargeErr.Actual, tooLargeErr.Limit),
			"kind":       tooLargeErr.Kind,
			"actual":     tooLargeErr.Actual,
			"limit":      tooLargeErr.Limit,
		})
	}

	var apiErr *apierror.Error
	if errors.As(err, &apiErr) {
		return c.JSON(apiErr.StatusCode(), apiErr)
	}

	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		switch pqErr.Code {
		case "23505": // unique_violation
			return c.JSON(http.StatusConflict, apierror.Conflict("already exists"))
		case "23503": // foreign_key_violation
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("referenced entity not found"))
		case "23514": // check_violation
			if pqErr.Constraint == "completion_cycle" {
				return c.JSON(http.StatusBadRequest, apierror.BadRequestWithDetails("operation would create a completion cycle", pqErr.Detail))
			}
			if pqErr.Constraint == "completion_scope" {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest(pqErr.Message))
			}
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("value violates constraint"))
		case "22P02": // invalid_text_representation (bad enum)
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid value for field"))
		}
	}

	slog.Error("request failed", "method", c.Request().Method, "path", c.Request().URL.Path, "error", err)
	return c.JSON(http.StatusInternalServerError, apierror.InternalError(""))
}

// taskPtrs addresses every element of a page so the union can set its state in place.
func taskPtrs(items []domain.Task) []*domain.Task {
	out := make([]*domain.Task, len(items))
	for i := range items {
		out[i] = &items[i]
	}
	return out
}
