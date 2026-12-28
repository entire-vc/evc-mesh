package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// safeSlugRe validates that a custom field slug is a safe SQL identifier.
var safeSlugRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

var (
	hexPrefixRe = regexp.MustCompile(`^[0-9a-fA-F]{6,}$`)
	uuidRe      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// searchMode returns the detection mode for a search query: "uuid" for a full
// UUID, "prefix" for a hex-prefix short ID (≥6 hex chars, with optional leading
// #), or "text" for a plain text query. cleanInput has the leading # stripped
// and is lowercased for hex modes so it matches Postgres UUID::text output.
func searchMode(raw string) (mode, cleanInput string) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if uuidRe.MatchString(s) {
		return "uuid", strings.ToLower(s)
	}
	if hexPrefixRe.MatchString(s) {
		return "prefix", strings.ToLower(s)
	}
	return "text", raw
}

// ErrCheckoutConflict is returned when AtomicCheckout finds the task is already
// checked out by a different agent and the lock has not yet expired.
var ErrCheckoutConflict = repository.ErrCheckoutConflict

// ErrInvalidCheckoutToken is returned when ReleaseCheckout or ExtendCheckout
// is called with a token that does not match the stored checkout_token.
var ErrInvalidCheckoutToken = repository.ErrInvalidCheckoutToken

// FalseOpenStaleDays is how many days an umbrella's own content (its
// updated_at, its newest comment) must have sat untouched before the
// false-open signal (domain.FalseOpenSignal) is allowed to
// fire. Chosen at 14 days: long enough that a parent which simply hasn't
// caught up with subtasks closed minutes/hours ago never lights up, short
// enough to still catch the class of problem the signal exists for
// sat 80 days, and an internal ticket's own live measurement found false-open
// umbrellas averaging 38-52 days idle (max 72) even without any staleness
// gate applied. 14 days is two work-weeks of margin under that curve.
const FalseOpenStaleDays = 14

// timeNow is overridable in tests so false-open staleness math is
// deterministic instead of racing wall-clock time.
var timeNow = time.Now

// taskEnrichedSelect is the SELECT clause used for all task queries that need
// computed fields. It appends 4 correlated subqueries to the base columns so
// that callers always receive subtask_count, assignee_name, artifact_count,
// and vcs_link_count without extra round-trips.
//
// The alias "t" must exist in the surrounding FROM clause (e.g. FROM tasks t
// or when tasks is the only table and no alias is used, replace "t." with "").
// We provide two variants below: one without a table alias (for plain
// FROM tasks queries) and one with "t." (for joined queries).
const taskBaseColsNoAlias = `
	id, version, input_revision, project_id, status_id, title, description,
	assignee_id, assignee_type, priority, parent_task_id, position,
	due_date, start_after, start_after_origin, start_after_receipt_id, estimated_hours, custom_fields, labels,
	task_number, created_by, created_by_type, created_at, updated_at,
	completed_at, deleted_at,
	recurring_schedule_id, recurring_instance_number,
	checked_out_by, checkout_token, checkout_expires, checkout_acquired_at, checkout_session_id, checkout_request_id, checkout_generation,
	delegation_level, thread_id, human_gate, is_shipped, assigned_by, dod_checks,
	completion_signal, status_changed_at, pre_review_assignee_id, pre_review_assignee_type, pre_review_restore,
	reviewer_id, reviewer_type, human_gate_class, human_gate_armed_at,
	gate_author, gate_author_type, gate_reason, recommended_default, gate_deadline,
	runtime_state`

var taskComputedCols = `
	(SELECT COUNT(*) FROM tasks st WHERE st.parent_task_id = tasks.id AND st.deleted_at IS NULL) AS subtask_count,
	(SELECT COUNT(*) FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
		WHERE st.parent_task_id = tasks.id AND st.deleted_at IS NULL
		AND sts.category NOT IN ('done', 'cancelled')) AS open_subtask_count,
	(SELECT COUNT(*) FROM task_dependencies td JOIN tasks bt ON bt.id = td.depends_on_task_id
		WHERE td.task_id = tasks.id AND td.dependency_type = 'blocks'
		AND bt.deleted_at IS NULL) AS dependency_count,
	(SELECT COUNT(*) FROM task_dependencies td JOIN tasks bt ON bt.id = td.depends_on_task_id
		JOIN task_statuses bts ON bts.id = bt.status_id
		WHERE td.task_id = tasks.id AND td.dependency_type = 'blocks'
		AND bt.deleted_at IS NULL
		AND NOT ` + domain.DependencyReleasedSQL("td", "bt", "bts.category") + `) AS open_dependency_count,
	(SELECT COUNT(*) FROM artifacts a WHERE a.task_id = tasks.id) AS artifact_count,
	(SELECT COUNT(*) FROM vcs_links v WHERE v.task_id = tasks.id) AS vcs_link_count,
	(SELECT COUNT(*) FROM tasks st WHERE st.parent_task_id = tasks.id AND st.deleted_at IS NULL) > 0
		AND NOT EXISTS (SELECT 1 FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
			WHERE st.parent_task_id = tasks.id AND st.deleted_at IS NULL AND sts.category NOT IN ('done', 'cancelled'))
		-- role=review links name someone else's MR, never this task's deliverable, so no acceptance is owed on them (same rule as the done-evidence gate)
		AND EXISTS (SELECT 1 FROM vcs_links v JOIN tasks vt ON vt.id = v.task_id
			WHERE (vt.id = tasks.id OR vt.parent_task_id = tasks.id) AND vt.deleted_at IS NULL
			AND v.link_type = 'pr' AND COALESCE(v.metadata->>'role', '') <> 'review'
			AND COALESCE(v.metadata->'acceptance'->>'result', '') = '') AS acceptance_missing,
	(SELECT v.pipeline_status FROM vcs_links v WHERE v.task_id = tasks.id AND v.pipeline_status IS NOT NULL ORDER BY v.pipeline_updated_at DESC LIMIT 1) AS vcs_pipeline_status,
	ARRAY(SELECT DISTINCT v.provider FROM vcs_links v WHERE v.task_id = tasks.id ORDER BY 1) AS vcs_providers,
	` + activeTaskWaitSQL("tasks") + ` AS has_active_wait,
	` + falseOpenComputedColsNoAlias + `,
	CASE
		WHEN tasks.assignee_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = tasks.assignee_id AND deleted_at IS NULL)
		WHEN tasks.assignee_type = 'user' THEN
			(SELECT display_name FROM users WHERE id = tasks.assignee_id)
		ELSE NULL
	END AS assignee_name,
	CASE
		WHEN tasks.reviewer_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = tasks.reviewer_id AND deleted_at IS NULL)
		WHEN tasks.reviewer_type = 'user' THEN
			(SELECT display_name FROM users WHERE id = tasks.reviewer_id)
		ELSE NULL
	END AS reviewer_name,
	CASE
		WHEN tasks.created_by_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = tasks.created_by AND deleted_at IS NULL)
		WHEN tasks.created_by_type = 'user' THEN
			(SELECT COALESCE(NULLIF(display_name,''), SPLIT_PART(email,'@',1)) FROM users WHERE id = tasks.created_by)
		WHEN tasks.created_by_type = 'extension' THEN
			(SELECT COALESCE(NULLIF(ea.display_name, ''), ea.extension_id) FROM extension_actors ea WHERE ea.actor_id = tasks.created_by)
		ELSE NULL
	END AS created_by_name`

// falseOpenComputedColsNoAlias/falseOpenComputedColsAliased expose the raw
// per-row stats domain.FalseOpenSignal is built from — the
// AllChildrenClosed/OnlyParkedChildrenLeft threshold logic itself lives in Go
// (taskRow.toDomain, alongside the FalseOpenStaleDays constant) rather than
// duplicated across these two SQL variants, so there is exactly one place
// that decides what "false-open" means.
const falseOpenComputedColsNoAlias = `
	(SELECT COUNT(*) FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
		WHERE st.parent_task_id = tasks.id AND st.deleted_at IS NULL
		AND sts.category NOT IN ('done', 'cancelled')) AS false_open_children_count,
	(SELECT COUNT(*) FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
		WHERE st.parent_task_id = tasks.id AND st.deleted_at IS NULL
		AND sts.category NOT IN ('done', 'cancelled', 'backlog')) AS false_open_nonparked_children_count,
	(SELECT category FROM task_statuses WHERE id = tasks.status_id) AS false_open_own_category,
	GREATEST(
		tasks.updated_at,
		COALESCE((SELECT MAX(c.created_at) FROM comments c WHERE c.task_id = tasks.id), tasks.updated_at)
	) AS false_open_last_activity_at`

const falseOpenComputedColsAliased = `
	(SELECT COUNT(*) FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
		WHERE st.parent_task_id = t.id AND st.deleted_at IS NULL
		AND sts.category NOT IN ('done', 'cancelled')) AS false_open_children_count,
	(SELECT COUNT(*) FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
		WHERE st.parent_task_id = t.id AND st.deleted_at IS NULL
		AND sts.category NOT IN ('done', 'cancelled', 'backlog')) AS false_open_nonparked_children_count,
	(SELECT category FROM task_statuses WHERE id = t.status_id) AS false_open_own_category,
	GREATEST(
		t.updated_at,
		COALESCE((SELECT MAX(c.created_at) FROM comments c WHERE c.task_id = t.id), t.updated_at)
	) AS false_open_last_activity_at`

var taskComputedColsAliased = `
	(SELECT COUNT(*) FROM tasks st WHERE st.parent_task_id = t.id AND st.deleted_at IS NULL) AS subtask_count,
	(SELECT COUNT(*) FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
		WHERE st.parent_task_id = t.id AND st.deleted_at IS NULL
		AND sts.category NOT IN ('done', 'cancelled')) AS open_subtask_count,
	(SELECT COUNT(*) FROM task_dependencies td JOIN tasks bt ON bt.id = td.depends_on_task_id
		WHERE td.task_id = t.id AND td.dependency_type = 'blocks'
		AND bt.deleted_at IS NULL) AS dependency_count,
	(SELECT COUNT(*) FROM task_dependencies td JOIN tasks bt ON bt.id = td.depends_on_task_id
		JOIN task_statuses bts ON bts.id = bt.status_id
		WHERE td.task_id = t.id AND td.dependency_type = 'blocks'
		AND bt.deleted_at IS NULL
		AND NOT ` + domain.DependencyReleasedSQL("td", "bt", "bts.category") + `) AS open_dependency_count,
	(SELECT COUNT(*) FROM artifacts a WHERE a.task_id = t.id) AS artifact_count,
	(SELECT COUNT(*) FROM vcs_links v WHERE v.task_id = t.id) AS vcs_link_count,
	(SELECT COUNT(*) FROM tasks st WHERE st.parent_task_id = t.id AND st.deleted_at IS NULL) > 0
		AND NOT EXISTS (SELECT 1 FROM tasks st JOIN task_statuses sts ON sts.id = st.status_id
			WHERE st.parent_task_id = t.id AND st.deleted_at IS NULL AND sts.category NOT IN ('done', 'cancelled'))
		-- role=review links name someone else's MR, never this task's deliverable, so no acceptance is owed on them (same rule as the done-evidence gate)
		AND EXISTS (SELECT 1 FROM vcs_links v JOIN tasks vt ON vt.id = v.task_id
			WHERE (vt.id = t.id OR vt.parent_task_id = t.id) AND vt.deleted_at IS NULL
			AND v.link_type = 'pr' AND COALESCE(v.metadata->>'role', '') <> 'review'
			AND COALESCE(v.metadata->'acceptance'->>'result', '') = '') AS acceptance_missing,
	(SELECT v.pipeline_status FROM vcs_links v WHERE v.task_id = t.id AND v.pipeline_status IS NOT NULL ORDER BY v.pipeline_updated_at DESC LIMIT 1) AS vcs_pipeline_status,
	ARRAY(SELECT DISTINCT v.provider FROM vcs_links v WHERE v.task_id = t.id ORDER BY 1) AS vcs_providers,
	` + activeTaskWaitSQL("t") + ` AS has_active_wait,
	` + falseOpenComputedColsAliased + `,
	CASE
		WHEN t.assignee_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = t.assignee_id AND deleted_at IS NULL)
		WHEN t.assignee_type = 'user' THEN
			(SELECT display_name FROM users WHERE id = t.assignee_id)
		ELSE NULL
	END AS assignee_name,
	CASE
		WHEN t.reviewer_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = t.reviewer_id AND deleted_at IS NULL)
		WHEN t.reviewer_type = 'user' THEN
			(SELECT display_name FROM users WHERE id = t.reviewer_id)
		ELSE NULL
	END AS reviewer_name,
	CASE
		WHEN t.created_by_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = t.created_by AND deleted_at IS NULL)
		WHEN t.created_by_type = 'user' THEN
			(SELECT COALESCE(NULLIF(display_name,''), SPLIT_PART(email,'@',1)) FROM users WHERE id = t.created_by)
		WHEN t.created_by_type = 'extension' THEN
			(SELECT COALESCE(NULLIF(ea.display_name, ''), ea.extension_id) FROM extension_actors ea WHERE ea.actor_id = t.created_by)
		ELSE NULL
	END AS created_by_name`

// taskRow is the DB row representation (includes task_number and deleted_at
// that the domain model does not have, plus 4 computed enrichment fields).
type taskRow struct {
	Version       int64               `db:"version"`
	InputRevision int64               `db:"input_revision"`
	ID            uuid.UUID           `db:"id"`
	ProjectID     uuid.UUID           `db:"project_id"`
	StatusID      uuid.UUID           `db:"status_id"`
	Title         string              `db:"title"`
	Description   string              `db:"description"`
	AssigneeID    *uuid.UUID          `db:"assignee_id"`
	AssigneeType  domain.AssigneeType `db:"assignee_type"`
	Priority      domain.Priority     `db:"priority"`
	ParentTaskID  *uuid.UUID          `db:"parent_task_id"`
	Position      float64             `db:"position"`
	DueDate       *time.Time          `db:"due_date"`
	StartAfter    *time.Time          `db:"start_after"`
	// Read only where the query selects them (taskBaseColsNoAlias); other
	// lists leave them nil and TaskRepo.Update keeps the stored values.
	StartAfterOrigin    *string          `db:"start_after_origin"`
	StartAfterReceiptID *uuid.UUID       `db:"start_after_receipt_id"`
	EstimatedHours      *float64         `db:"estimated_hours"`
	CustomFields        json.RawMessage  `db:"custom_fields"`
	Labels              pq.StringArray   `db:"labels"`
	TaskNumber          int              `db:"task_number"`
	CreatedBy           uuid.UUID        `db:"created_by"`
	CreatedByType       domain.ActorType `db:"created_by_type"`
	CreatedAt           time.Time        `db:"created_at"`
	UpdatedAt           time.Time        `db:"updated_at"`
	CompletedAt         *time.Time       `db:"completed_at"`
	DeletedAt           *time.Time       `db:"deleted_at"`

	// Recurring series fields.
	RecurringScheduleID     *uuid.UUID `db:"recurring_schedule_id"`
	RecurringInstanceNumber *int       `db:"recurring_instance_number"`

	DelegationLevel  domain.DelegationLevel `db:"delegation_level"`
	ThreadID         *string                `db:"thread_id"`
	HumanGate        bool                   `db:"human_gate"`
	HumanGateClass   domain.HumanGateClass  `db:"human_gate_class"`
	HumanGateArmedAt *time.Time             `db:"human_gate_armed_at"`

	// Gate authorship + default — see domain.Task doc comment.
	GateAuthor         *uuid.UUID        `db:"gate_author"`
	GateAuthorType     *domain.ActorType `db:"gate_author_type"`
	GateReason         *string           `db:"gate_reason"`
	RecommendedDefault *string           `db:"recommended_default"`
	GateDeadline       *time.Time        `db:"gate_deadline"`

	IsShipped        bool                    `db:"is_shipped"`
	AssignedBy       domain.AssignmentSource `db:"assigned_by"`
	DodChecks        domain.DodChecks        `db:"dod_checks"`
	CompletionSignal bool                    `db:"completion_signal"`
	StatusChangedAt  *time.Time              `db:"status_changed_at"`

	// Pre-review assignee stash — see domain.Task doc comment.
	PreReviewAssigneeID   *uuid.UUID           `db:"pre_review_assignee_id"`
	PreReviewAssigneeType *domain.AssigneeType `db:"pre_review_assignee_type"`
	PreReviewRestore      bool                 `db:"pre_review_restore"`

	// Reviewer — see domain.Task doc comment.
	ReviewerID   *uuid.UUID           `db:"reviewer_id"`
	ReviewerType *domain.AssigneeType `db:"reviewer_type"`

	// Checkout fields.
	CheckedOutBy       *uuid.UUID `db:"checked_out_by"`
	CheckoutToken      *uuid.UUID `db:"checkout_token"`
	CheckoutExpires    *time.Time `db:"checkout_expires"`
	CheckoutAcquiredAt *time.Time `db:"checkout_acquired_at"`
	CheckoutSessionID  *uuid.UUID `db:"checkout_session_id"`
	CheckoutRequestID  *uuid.UUID `db:"checkout_request_id"`
	CheckoutGeneration int64      `db:"checkout_generation"`

	// RuntimeState is the raw tasks.runtime_state JSONB; toDomain resolves it.
	RuntimeState []byte `db:"runtime_state"`

	// Computed enrichment fields populated by enriched queries.
	SubtaskCount        int     `db:"subtask_count"`
	OpenSubtaskCount    int     `db:"open_subtask_count"`
	DependencyCount     int     `db:"dependency_count"`
	OpenDependencyCount int     `db:"open_dependency_count"`
	AssigneeName        *string `db:"assignee_name"`
	ReviewerName        *string `db:"reviewer_name"`
	CreatedByName       *string `db:"created_by_name"`
	ArtifactCount       int     `db:"artifact_count"`
	VCSLinkCount        int     `db:"vcs_link_count"`
	AcceptanceMissing   bool    `db:"acceptance_missing"`
	VCSPipelineStatus   *string `db:"vcs_pipeline_status"`
	// VCSProviders is the distinct providers of the task's links, so a card can
	// draw a per-provider badge (extension slot task.badge) without a fetch.
	VCSProviders pq.StringArray `db:"vcs_providers"`
	// HasActiveWait is true while the task has a task_waits row not yet resolved
	// (activeTaskWaitSQL). Only queries that select the computed columns fill it.
	HasActiveWait bool `db:"has_active_wait"`

	// False-open raw stats — see falseOpenComputedCols*
	// and toDomain's threshold logic below.
	FalseOpenChildrenCount          int                   `db:"false_open_children_count"`
	FalseOpenNonparkedChildrenCount int                   `db:"false_open_nonparked_children_count"`
	FalseOpenOwnCategory            domain.StatusCategory `db:"false_open_own_category"`
	FalseOpenLastActivityAt         time.Time             `db:"false_open_last_activity_at"`
}

func (r *taskRow) toDomain() domain.Task {
	t := r.toDomainBase()
	t.HasActiveWait = r.HasActiveWait
	t.RuntimeState = domain.ResolveRuntimeStateWithWait(r.RuntimeState, &t, time.Now().UTC(), r.HasActiveWait)
	return t
}

func (r *taskRow) toDomainBase() domain.Task {
	return domain.Task{
		ID:                      r.ID,
		Version:                 r.Version,
		InputRevision:           r.InputRevision,
		ProjectID:               r.ProjectID,
		StatusID:                r.StatusID,
		Title:                   r.Title,
		Description:             r.Description,
		AssigneeID:              r.AssigneeID,
		AssigneeType:            r.AssigneeType,
		Priority:                r.Priority,
		ParentTaskID:            r.ParentTaskID,
		Position:                r.Position,
		DueDate:                 r.DueDate,
		StartAfter:              r.StartAfter,
		StartAfterOrigin:        r.StartAfterOrigin,
		StartAfterReceiptID:     r.StartAfterReceiptID,
		EstimatedHours:          r.EstimatedHours,
		CustomFields:            r.CustomFields,
		Labels:                  r.Labels,
		CreatedBy:               r.CreatedBy,
		CreatedByType:           r.CreatedByType,
		CreatedAt:               r.CreatedAt,
		UpdatedAt:               r.UpdatedAt,
		CompletedAt:             r.CompletedAt,
		RecurringScheduleID:     r.RecurringScheduleID,
		RecurringInstanceNumber: r.RecurringInstanceNumber,
		DelegationLevel:         r.DelegationLevel,
		ThreadID:                r.ThreadID,
		HumanGate:               r.HumanGate,
		HumanGateClass:          r.HumanGateClass,
		HumanGateArmedAt:        r.HumanGateArmedAt,
		GateAuthor:              r.GateAuthor,
		GateAuthorType:          r.GateAuthorType,
		GateReason:              r.GateReason,
		RecommendedDefault:      r.RecommendedDefault,
		GateDeadline:            r.GateDeadline,
		IsShipped:               r.IsShipped,
		AssignedBy:              r.AssignedBy,
		DodChecks:               r.DodChecks,
		CompletionSignal:        r.CompletionSignal,
		StatusChangedAt:         r.StatusChangedAt,
		PreReviewAssigneeID:     r.PreReviewAssigneeID,
		PreReviewAssigneeType:   r.PreReviewAssigneeType,
		PreReviewRestore:        r.PreReviewRestore,
		ReviewerID:              r.ReviewerID,
		ReviewerType:            r.ReviewerType,
		CheckedOutBy:            r.CheckedOutBy,
		CheckoutToken:           r.CheckoutToken,
		CheckoutExpires:         r.CheckoutExpires,
		CheckoutAcquiredAt:      r.CheckoutAcquiredAt,
		CheckoutSessionID:       r.CheckoutSessionID,
		CheckoutRequestID:       r.CheckoutRequestID,
		CheckoutGeneration:      r.CheckoutGeneration,
		SubtaskCount:            r.SubtaskCount,
		OpenSubtaskCount:        r.OpenSubtaskCount,
		DependencyCount:         r.DependencyCount,
		OpenDependencyCount:     r.OpenDependencyCount,
		AssigneeName:            r.AssigneeName,
		ReviewerName:            r.ReviewerName,
		CreatedByName:           r.CreatedByName,
		ArtifactCount:           r.ArtifactCount,
		VCSLinkCount:            r.VCSLinkCount,
		AcceptanceMissing:       r.AcceptanceMissing,
		VCSPipelineStatus:       r.VCSPipelineStatus,
		VCSProviders:            []string(r.VCSProviders),
		FalseOpen:               r.falseOpenSignal(),
	}
}

// falseOpenSignal builds domain.FalseOpenSignal from the raw stats the
// false_open_* computed columns fetched, or nil if this row isn't a
// candidate at all: a leaf task (no subtasks) or one whose own status is
// already terminal has nothing to say here. AllChildrenClosed and
// OnlyParkedChildrenLeft are mutually exclusive and both gated on
// FalseOpenStaleDays — see domain.FalseOpenSignal and the const's doc for
// why (an internal ticket review comment 2026-08-20: merging the two into one
// flag would equally catch umbrellas correctly blocked on a live parked
// dependency, e.g. an internal ticket on c0afa1c5).
func (r *taskRow) falseOpenSignal() *domain.FalseOpenSignal {
	if r.SubtaskCount == 0 {
		return nil
	}
	if r.FalseOpenOwnCategory == domain.StatusCategoryDone || r.FalseOpenOwnCategory == domain.StatusCategoryCancelled {
		return nil
	}
	staleDays := int(timeNow().Sub(r.FalseOpenLastActivityAt).Hours() / 24)
	if staleDays < 0 {
		staleDays = 0
	}
	stale := staleDays >= FalseOpenStaleDays
	return &domain.FalseOpenSignal{
		AllChildrenClosed:      stale && r.FalseOpenChildrenCount == 0,
		OnlyParkedChildrenLeft: stale && r.FalseOpenChildrenCount > 0 && r.FalseOpenNonparkedChildrenCount == 0,
		OpenChildrenCount:      r.FalseOpenChildrenCount,
		StaleDays:              staleDays,
	}
}

func taskRowsToSlice(rows []taskRow) []domain.Task {
	result := make([]domain.Task, len(rows))
	for i := range rows {
		result[i] = rows[i].toDomain()
	}
	return result
}

// TaskRepo implements repository.TaskRepository with PostgreSQL.
type TaskRepo struct {
	db               *sqlx.DB
	tenantDB         *sqlx.DB
	prechangeStorage prechangeArtifactStorage
	// defaultGateTimeoutHours is ArmHumanGate's auto-deadline window.
	// Zero (the zero value, and every one of NewTaskRepo's 60+
	// existing call sites that never call SetDefaultGateTimeoutHours) means
	// "use the built-in default" — see defaultGateTimeoutHoursOrDefault.
	// Optional post-construction setter rather than a constructor parameter,
	// same reason as every other single-knob config value threaded into an
	// existing wide-fanout constructor in this codebase (e.g.
	// AgentServiceConfigurable): changing NewTaskRepo's signature would touch
	// every call site instead of just cmd/api/main.go.
	defaultGateTimeoutHours    int
	backlogPromotionHoldLabels map[string]struct{}
}

// NewTaskRepo creates a new TaskRepo.
func NewTaskRepo(db *sqlx.DB) *TaskRepo {
	return &TaskRepo{db: db}
}

// WithTenantDB configures the non-owner tenant database pool for workspace-scoped
// queries. When nil or equal to the primary pool, queries execute on db.
func (r *TaskRepo) WithTenantDB(tenantDB *sqlx.DB) *TaskRepo {
	if r == nil {
		return nil
	}
	r.tenantDB = tenantDB
	return r
}

// DefaultGateTimeoutHours is the auto-deadline window used when nobody has
// configured HUMAN_GATE_DEFAULT_TIMEOUT_H (policy decision 2026-09-06, task
// 24h, not the original 72h spec).
const DefaultGateTimeoutHours = 24

// SetDefaultGateTimeoutHours wires the configured default-on-timeout window
// (HUMAN_GATE_DEFAULT_TIMEOUT_H) into ArmHumanGate's auto-deadline
// computation. Not calling this (the case for all but one live construction
// in cmd/api/main.go, and every test) leaves the built-in default in effect.
func (r *TaskRepo) SetDefaultGateTimeoutHours(hours int) {
	r.defaultGateTimeoutHours = hours
}

// SetBacklogPromotionConfig wires deployment-specific hold labels
// (MESH_BACKLOG_PASSIVE_WAIT_LABELS, MESH_BACKLOG_HUMAN_GATE_LABELS,
// MESH_BACKLOG_NO_PROMOTE_LABELS) into parked-wait snapshot validation.
func (r *TaskRepo) SetBacklogPromotionConfig(cfg config.BacklogPromotionConfig) {
	r.backlogPromotionHoldLabels = normalizeBacklogHoldLabels(cfg)
}

// defaultGateTimeoutHoursOrDefault is nil-safe in the sense that mirrors the
// domain package's *Config accessors: an unset (zero) or invalid
// (non-positive) value reads as "use the default", never as "wait zero
// hours" — a misconfiguration must not turn every soft gate's deadline into
// NOW().
func (r *TaskRepo) defaultGateTimeoutHoursOrDefault() int {
	if r.defaultGateTimeoutHours <= 0 {
		return DefaultGateTimeoutHours
	}
	return r.defaultGateTimeoutHours
}

// isTaskNumberConflict reports whether err is a PostgreSQL unique-constraint
// violation on uq_tasks_project_number (project_id, task_number). This happens
// when two concurrent paths compute MAX(task_number)+1 simultaneously.
func isTaskNumberConflict(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == "uq_tasks_project_number"
}

func (r *TaskRepo) Create(ctx context.Context, task *domain.Task, activity *domain.ActivityLog) error {
	// Serialize task_number allocation per project using pg_advisory_xact_lock.
	//
	// IMPORTANT: the lock MUST be acquired in a separate statement (Statement 1) before
	// the INSERT (Statement 2). PostgreSQL READ COMMITTED takes the snapshot for each
	// statement at statement start — not when the lock is acquired. If the lock and the
	// MAX(task_number) read were in the same statement (single CTE approach), a goroutine
	// that started its statement before a concurrent INSERT committed would see a stale
	// snapshot and compute a duplicate task_number despite holding the lock.
	//
	// By splitting into two statements inside an explicit transaction:
	//   Stmt 1: SELECT pg_advisory_xact_lock(...)  → blocks until prior holder commits
	//   Stmt 2: INSERT ... (SELECT MAX(task_number)+1 ...)  → fresh snapshot, sees all prior commits
	// the MAX read is guaranteed to see the most recent committed task_number.
	const qLock = `SELECT pg_advisory_xact_lock(hashtext($1::text))`
	// qActivityInsert mirrors ActivityLogRepo.Create's SQL exactly (kept as a literal
	// copy, not a shared call, so this insert can run against `tx` instead of `r.db` —
	// see the atomicity comment on TaskRepository.Create).
	const qActivityInsert = `
		INSERT INTO activity_log (id, workspace_id, entity_type, entity_id, action, actor_id, actor_type, changes, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`
	const qInsert = `
		INSERT INTO tasks (
			id, project_id, status_id, title, description,
			assignee_id, assignee_type, priority, parent_task_id, position,
			due_date, estimated_hours, custom_fields, labels,
			task_number, created_by, created_by_type, created_at, updated_at, completed_at,
			recurring_schedule_id, recurring_instance_number,
			delegation_level, thread_id, human_gate, is_shipped, assigned_by, completion_signal, status_changed_at,
			reviewer_id, reviewer_type, start_after, start_after_origin, start_after_receipt_id
		) VALUES (
			$1, $2::uuid, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13, $14,
			(SELECT COALESCE(MAX(task_number), 0) + 1 FROM tasks WHERE project_id = $2::uuid),
			$15, $16, $17, $18, $19,
			$20, $21,
			$22, $23, $24, $25, $26, $27, NOW(),
			$28, $29, $30, $31, $32
		)
	`
	customFields := task.CustomFields
	if customFields == nil {
		customFields = json.RawMessage(`{}`)
	}
	labels := task.Labels
	if labels == nil {
		labels = pq.StringArray{}
	}
	delegationLevel := task.DelegationLevel
	if delegationLevel == "" {
		delegationLevel = domain.DelegationLevelAuto
	}

	ambientTx := ambientTxFromContext(ctx)
	ownsTx := ambientTx == nil
	maxRetries := 3
	if !ownsTx {
		maxRetries = 1
	}
	for attempt := range maxRetries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*50) * time.Millisecond):
			}
		}
		dbStart := time.Now()
		err := func() error {
			var tx *sql.Tx
			if ownsTx {
				var err error
				tx, err = r.db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				// Roll back on every path that does not commit (a no-op after Commit).
				// A check on err alone missed returns of other errors (a create-tx
				// hook's refusal, the start_after receipt): the transaction stayed
				// open holding the project's advisory lock, blocking later creates.
				defer func() { _ = tx.Rollback() }()
			} else {
				tx = ambientTx.Tx
			}
			// Statement 1: acquire the advisory lock; blocks until any concurrent holder
			// for this project_id commits, ensuring the next statement's snapshot is fresh.
			if _, err := tx.ExecContext(ctx, qLock, task.ProjectID); err != nil {
				return err
			}
			if task.ParentTaskID != nil {
				if _, err := tx.ExecContext(ctx, `SELECT completion_graph_lock(workspace_id) FROM projects WHERE id=$1`, task.ProjectID); err != nil {
					return err
				}
			}
			// Statement 2: INSERT with fresh READ COMMITTED snapshot (taken now, after
			// the lock was granted and all prior concurrent inserts have committed).
			_, err := tx.ExecContext(ctx, qInsert,
				task.ID, task.ProjectID, task.StatusID, task.Title, task.Description,
				task.AssigneeID, task.AssigneeType, task.Priority, task.ParentTaskID, task.Position,
				task.DueDate, task.EstimatedHours, customFields, labels,
				task.CreatedBy, task.CreatedByType, task.CreatedAt, task.UpdatedAt, task.CompletedAt,
				task.RecurringScheduleID, task.RecurringInstanceNumber,
				delegationLevel, task.ThreadID, task.HumanGate, task.IsShipped, task.AssignedBy, task.CompletionSignal,
				task.ReviewerID, task.ReviewerType, task.StartAfter, task.StartAfterOrigin, task.StartAfterReceiptID,
			)
			if err != nil {
				return err
			}
			if task.StartAfterSet != nil {
				if receiptErr := insertStartAfterReceipt(ctx, tx, task.StartAfterSet, 1); receiptErr != nil {
					return receiptErr
				}
			}
			// Statement 3: the creation audit entry, in the SAME transaction as the
			// insert above. If this fails, the whole transaction rolls back — a task
			// must never exist without the event that says it was created
			// (the prior fire-and-forget post-commit write silently dropped 8.47% of
			// system-created tasks' task.created rows under concurrent recurring-tick
			// load, with no retry and no error surfaced to the caller).
			if activity != nil {
				changes := activity.Changes
				if changes == nil {
					changes = json.RawMessage(`{}`)
				}
				changes = actorctx.AnnotateRawChanges(ctx, changes)
				_, err = tx.ExecContext(ctx, qActivityInsert,
					activity.ID, activity.WorkspaceID, activity.EntityType, activity.EntityID,
					activity.Action, activity.ActorID, activity.ActorType, changes, activity.CreatedAt,
				)
				if err != nil {
					return err
				}
			}
			// Statement 4: the caller's own rows that must commit with the task
			// (repository.WithTaskCreateTxHook), e.g. the gate-intake receipt.
			if hook := repository.TaskCreateTxHookFor(ctx, task.ID); hook != nil {
				if hookErr := hook(ctx, tx); hookErr != nil {
					return hookErr
				}
			}
			if ownsTx {
				return tx.Commit()
			}
			return nil
		}()
		pkgmetrics.RecordDBQuery("task.create", time.Since(dbStart))
		if err == nil {
			task.Version = 1
			return nil
		}
		if ownsTx && isTaskNumberConflict(err) {
			continue
		}
		return err
	}
	return fmt.Errorf("task_repo.Create: task_number conflict persisted after %d retries for project %s", maxRetries, task.ProjectID)
}

func (r *TaskRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
	q := `SELECT ` + taskBaseColsNoAlias + `, ` + taskComputedCols + `
		FROM tasks WHERE id = $1 AND deleted_at IS NULL`
	var row taskRow
	var notFound bool
	dbStart := time.Now()
	err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		if getErr := qRunner.GetContext(qCtx, &row, q, id); getErr != nil {
			if errors.Is(getErr, sql.ErrNoRows) {
				notFound = true
				return nil
			}
			return getErr
		}
		return nil
	})
	pkgmetrics.RecordDBQuery("task.get", time.Since(dbStart))
	if err != nil {
		return nil, err
	}
	if notFound {
		return nil, nil
	}
	t := row.toDomain()
	return &t, nil
}

// GetByShortID resolves a task by UUID hex prefix (6–12 chars). Returns apierror.NotFound
// if no task matches, apierror.BadRequest if multiple tasks share the prefix.
func (r *TaskRepo) GetByShortID(ctx context.Context, prefix string) (*domain.Task, error) {
	q := `SELECT ` + taskBaseColsNoAlias + `, ` + taskComputedCols + `
		FROM tasks WHERE id::text LIKE $1 AND deleted_at IS NULL LIMIT 2`
	var rows []taskRow
	if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		return qRunner.SelectContext(qCtx, &rows, q, prefix+"%")
	}); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, apierror.NotFound("Task")
	}
	if len(rows) > 1 {
		return nil, apierror.BadRequest("ambiguous short ID: multiple tasks match")
	}
	t := rows[0].toDomain()
	return &t, nil
}

// Search searches tasks across all projects in a workspace by text query and optional filters.
func (r *TaskRepo) Search(ctx context.Context, workspaceID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	pg.NormalizeWithDefaultSort("updated_at", "desc")

	args := []interface{}{workspaceID} // $1
	conditions := []string{"p.workspace_id = $1", "t.deleted_at IS NULL", "p.deleted_at IS NULL"}
	argIdx := 2

	if filter.Search != "" {
		mode, clean := searchMode(filter.Search)
		switch mode {
		case "uuid":
			parsed, err := uuid.Parse(clean)
			if err == nil {
				conditions = append(conditions, fmt.Sprintf("t.id = $%d", argIdx))
				args = append(args, parsed)
				argIdx++
			}
		case "prefix":
			conditions = append(conditions, fmt.Sprintf("t.id::text LIKE $%d", argIdx))
			args = append(args, clean+"%")
			argIdx++
		default:
			pattern := "%" + filter.Search + "%"
			conditions = append(conditions, fmt.Sprintf("(t.title ILIKE $%d OR t.description ILIKE $%d)", argIdx, argIdx))
			args = append(args, pattern)
			argIdx++
		}
	}
	if len(filter.StatusIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("t.status_id = ANY($%d)", argIdx))
		args = append(args, pq.Array(filter.StatusIDs))
		argIdx++
	}
	if filter.StatusCategory != nil {
		conditions = append(conditions, fmt.Sprintf("t.status_id IN (SELECT id FROM task_statuses WHERE category = $%d)", argIdx))
		args = append(args, *filter.StatusCategory)
		argIdx++
	}
	if filter.AssigneeID != nil {
		conditions = append(conditions, fmt.Sprintf("t.assignee_id = $%d", argIdx))
		args = append(args, *filter.AssigneeID)
		argIdx++
	}
	if filter.AssigneeType != nil {
		conditions = append(conditions, fmt.Sprintf("t.assignee_type = $%d", argIdx))
		args = append(args, *filter.AssigneeType)
		argIdx++
	}
	if filter.Priority != nil {
		conditions = append(conditions, fmt.Sprintf("t.priority = $%d", argIdx))
		args = append(args, *filter.Priority)
		argIdx++
	}

	if len(filter.Labels) > 0 {
		conditions = append(conditions, fmt.Sprintf("t.labels && $%d", argIdx))
		args = append(args, pq.Array(filter.Labels))
		argIdx++
	}
	if filter.HumanGate != nil {
		conditions = append(conditions, fmt.Sprintf("t.human_gate = $%d", argIdx))
		args = append(args, *filter.HumanGate)
		argIdx++
	}
	if filter.RuntimeKind != nil {
		conditions = append(conditions, runtimeKindCondition("t.", argIdx))
		args = append(args, string(*filter.RuntimeKind))
		argIdx++
	}
	order := orderClause(pg, allowedSortColumns{"created_at": "t.created_at", "updated_at": "t.updated_at", "priority": "t.priority", "due_date": "t.due_date"}, "t.updated_at") + ", t.id ASC"
	where := "WHERE " + joinAnd(conditions)

	countQ := fmt.Sprintf(`SELECT COUNT(t.id) FROM tasks t INNER JOIN projects p ON p.id = t.project_id %s`, where)
	dataQ := fmt.Sprintf(`SELECT t.id, t.version, t.input_revision, t.project_id, t.status_id, t.title, t.description,
		t.assignee_id, t.assignee_type, t.priority, t.parent_task_id, t.position, t.human_gate,
		t.due_date, t.start_after, t.start_after_origin, t.start_after_receipt_id, t.estimated_hours, t.custom_fields, t.labels,
		t.task_number, t.created_by, t.created_by_type, t.created_at, t.updated_at,
		t.completed_at, t.deleted_at,
		t.recurring_schedule_id, t.recurring_instance_number,
		t.runtime_state, t.checked_out_by, t.checkout_expires, t.checkout_acquired_at, `+taskComputedColsAliased+`
		FROM tasks t INNER JOIN projects p ON p.id = t.project_id
		%s %s LIMIT $%d OFFSET $%d`, where, order, argIdx, argIdx+1)
	args = append(args, pg.Limit(), pg.Offset())
	countArgs := args[:len(args)-2]
	var totalCount int
	var rows []taskRow
	if err := runExplicitWorkspaceQuery(ctx, r.db, r.tenantDB, workspaceID, func(qCtx context.Context, qRunner dbQueryer) error {
		if getErr := qRunner.GetContext(qCtx, &totalCount, countQ, countArgs...); getErr != nil {
			return getErr
		}
		return qRunner.SelectContext(qCtx, &rows, dataQ, args...)
	}); err != nil {
		return nil, err
	}

	return pagination.NewPage(taskRowsToSlice(rows), totalCount, pg), nil
}

func (r *TaskRepo) Update(ctx context.Context, task *domain.Task) error {
	const q = `
		UPDATE tasks
		SET status_id = $2, title = $3, description = $4,
		    assignee_id = $5, assignee_type = $6, priority = $7,
		    parent_task_id = $8, position = $9, due_date = $10,
		    estimated_hours = $11, custom_fields = $12, labels = $13,
		    updated_at = $14, completed_at = $15,
		    recurring_schedule_id = $16, recurring_instance_number = $17,
		    delegation_level = $18, thread_id = $19,
		    human_gate = $20, is_shipped = $21, assigned_by = $22,
		    -- A PATCH that flips human_gate arms or ends a gate no arm source describes.
		    human_gate_source = CASE WHEN human_gate = $20 THEN human_gate_source ELSE NULL END,
		    human_gate_source_comment_id = CASE WHEN human_gate = $20 THEN human_gate_source_comment_id ELSE NULL END,
		    completion_signal = $23, status_changed_at = $24,
		    pre_review_assignee_id = $25, pre_review_assignee_type = $26,
		    reviewer_id = $27, reviewer_type = $28, start_after = $29,
		    pre_review_restore = $31,
		    -- Provenance follows the date: an unchanged date keeps the stored
		    -- origin and receipt whatever the caller's struct holds (a writer that
		    -- loaded the task from a list never saw them); a changed one takes the
		    -- values the service validator set, and the table CHECKs refuse a
		    -- changed date that arrives without them.
		    start_after_origin = CASE WHEN start_after IS NOT DISTINCT FROM $29 THEN start_after_origin ELSE $32 END,
		    start_after_receipt_id = CASE WHEN start_after IS NOT DISTINCT FROM $29 THEN start_after_receipt_id ELSE $33 END
		WHERE id = $1 AND deleted_at IS NULL AND version = $30
		RETURNING version,checked_out_by,checkout_token,checkout_expires,checkout_acquired_at,checkout_session_id,checkout_request_id,checkout_generation,false AS changed
	`
	customFields := task.CustomFields
	if customFields == nil {
		customFields = json.RawMessage(`{}`)
	}
	labels := task.Labels
	if labels == nil {
		labels = pq.StringArray{}
	}
	delegationLevel := task.DelegationLevel
	if delegationLevel == "" {
		delegationLevel = domain.DelegationLevelAuto
	}
	dbStart := time.Now()
	var result struct {
		domain.CheckoutLease
		Version int64 `db:"version"`
	}
	var reader interface {
		GetContext(context.Context, interface{}, string, ...interface{}) error
	} = r.db
	var tx *sqlx.Tx
	if task.ParentTaskID != nil || task.StartAfterSet != nil {
		var err error
		tx, err = r.db.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if task.ParentTaskID != nil {
			if _, err = tx.ExecContext(ctx, `SELECT completion_graph_lock(p.workspace_id) FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1`, task.ID); err != nil {
				return err
			}
		}
		reader = tx
	}
	err := reader.GetContext(ctx, &result, q,
		task.ID, task.StatusID, task.Title, task.Description,
		task.AssigneeID, task.AssigneeType, task.Priority,
		task.ParentTaskID, task.Position, task.DueDate,
		task.EstimatedHours, customFields, labels,
		task.UpdatedAt, task.CompletedAt,
		task.RecurringScheduleID, task.RecurringInstanceNumber,
		delegationLevel, task.ThreadID,
		task.HumanGate, task.IsShipped, task.AssignedBy, task.CompletionSignal, task.StatusChangedAt,
		task.PreReviewAssigneeID, task.PreReviewAssigneeType,
		task.ReviewerID, task.ReviewerType, task.StartAfter, task.Version,
		task.PreReviewRestore, task.StartAfterOrigin, task.StartAfterReceiptID,
	)
	pkgmetrics.RecordDBQuery("task.update", time.Since(dbStart))
	if errors.Is(err, sql.ErrNoRows) {
		return r.taskConflict(ctx, task.ID)
	}
	if err != nil {
		return err
	}
	if task.StartAfterSet != nil {
		// The receipt is written after the CAS update, in its transaction: a
		// lost race leaves neither the date nor a receipt behind.
		if err := insertStartAfterReceipt(ctx, tx, task.StartAfterSet, result.Version); err != nil {
			return err
		}
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	task.Version = result.Version
	lease := result.CheckoutLease
	task.CheckedOutBy, task.CheckoutToken, task.CheckoutExpires, task.CheckoutAcquiredAt = lease.Holder, lease.Token, lease.ExpiresAt, lease.AcquiredAt
	task.CheckoutSessionID, task.CheckoutRequestID, task.CheckoutGeneration = lease.SessionID, lease.RequestID, lease.Generation
	return nil
}

// ArmHumanGate atomically arms the gate AND writes the whole "waiting on a human"
// answer in one statement: who asked, what they asked, what happens by
// default and by when. One statement rather than a SetHumanGate + SetHumanGateClass +
// three more calls, because a partially-armed gate is exactly the state every client
// used to paper over by going back to the comment text.
//
// human_gate_armed_at is stamped only on a false->true transition. Re-arming an already
// armed gate refreshes the ask (a later marker supersedes an earlier one, matching how
// SetHumanGateClass already lets a hard marker downgrade a soft one) but must NOT reset
// the age the soft-timeout sweep measures — otherwise a driver's repeat ping would keep
// a soft gate alive forever, the latch shape of an internal ticket.
//
// gate_deadline auto-defaults to armed_at + the configured default-on-timeout window
// (policy decision 2026-09-06 set this to 24h — see
// TaskRepo.defaultGateTimeoutHoursOrDefault, HUMAN_GATE_DEFAULT_TIMEOUT_H) when the
// caller left it nil — but ONLY when there is a stated recommended_default to apply at
// that deadline (an ask with no default cannot time out, matching
// ArmHumanGateInput.Validate's own reasoning for the API source). An EXPLICITLY passed
// deadline ($7 non-nil) always wins over the auto-default, on any class — the caller
// said what they meant. The armed_at half of the CASE mirrors the column's own CASE two
// lines up: a re-arm of an already-armed gate must compute the default off the ORIGINAL
// armed_at, not NOW(), for the same reason it must not reset armed_at itself.
//
// A hard-classified gate DOES get this auto-computed deadline when it has a
// recommended_default — task 1.4b deliberately removed the earlier
// `WHEN $2 = 'hard' THEN NULL` branch that forced it to NULL unconditionally. This is
// safe, not a loosening of HumanGateClassHard's contract: the deadline on a hard gate is
// for ESCALATION/VISIBILITY (sortable "how long has this been open") only, never for
// auto-release — FindExpiredDefaultGates's own `human_gate_class != 'hard'` predicate
// (fixed literal, not derived from this column) is what makes a hard gate structurally
// unreachable by the default-on-timeout sweep regardless of whether gate_deadline is
// set. See that function's doc and task_repo_default_timeout_db_test.go's
// TestTaskRepo_FindExpiredDefaultGates_ExcludesHardStructurally for the proof.
//
// The window itself ($8) is bound as an integer-hours parameter rather than baked into
// the query text as a literal INTERVAL — it is per-server config
// (HUMAN_GATE_DEFAULT_TIMEOUT_H), and a literal would mean every config change is a code
// change. `make_interval(hours => $8)` takes an int directly; no string concatenation
// into the query, so no injection surface and no need to validate $8 is numeric.
func (r *TaskRepo) ArmHumanGate(ctx context.Context, in domain.ArmHumanGateInput) error {
	const q = `
		UPDATE tasks SET
			human_gate = true,
			human_gate_class = $2,
			human_gate_armed_at = CASE WHEN human_gate THEN human_gate_armed_at ELSE NOW() END,
			gate_author = $3,
			gate_author_type = $4,
			gate_reason = NULLIF($5, ''),
			recommended_default = NULLIF($6, ''),
			gate_deadline = CASE
				WHEN $7::timestamptz IS NOT NULL THEN $7::timestamptz
				WHEN NULLIF($6, '') IS NULL THEN NULL
				ELSE (CASE WHEN human_gate THEN human_gate_armed_at ELSE NOW() END) + make_interval(hours => $8)
			END,
			human_gate_source = NULLIF($9, ''),
			human_gate_source_comment_id = $10,
			updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL`
	sourceComment := uuid.NullUUID{UUID: in.SourceCommentID, Valid: in.SourceCommentID != uuid.Nil}
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, q,
		in.TaskID, in.Class, in.Author, string(in.AuthorType),
		in.Reason, in.RecommendedDefault, in.Deadline,
		r.defaultGateTimeoutHoursOrDefault(), string(in.Source), sourceComment,
	)
	pkgmetrics.RecordDBQuery("task.arm_human_gate", time.Since(dbStart))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}

// SetHumanGate atomically sets the human_gate column without touching other task fields.
// Arming (value=true) also stamps human_gate_armed_at = NOW() and leaves
// human_gate_class as-is (default 'hard' unless SetHumanGateClass overrode it before this
// call). Clearing (value=false) resets human_gate_class back to 'hard' — fail-closed, so a
// soft classification never survives past the ask it was set for.
//
// Clearing ALSO nulls the four authorship/default columns ArmHumanGate writes. They
// describe a LIVE ask; leaving them behind on a released gate would leave a
// recommended_default sitting on a task that no longer has a question, which is exactly
// the kind of residue every reader would have to learn to ignore. History is not lost —
// it stays in the marker comment and in human_gate_decisions.
//
// NOTE this is the legacy bool-shaped entry point, kept because the release paths
// (releaseHumanGate, withdrawal, soft-timeout sweep, PATCH) only ever pass false. Arming
// through it is still possible and still leaves the gate authorless; new arm callers must
// use ArmHumanGate.
func (r *TaskRepo) SetHumanGate(ctx context.Context, taskID uuid.UUID, value bool) error {
	const q = `
		UPDATE tasks SET
			human_gate = $2,
			human_gate_class = CASE WHEN $2 THEN human_gate_class ELSE 'hard' END,
			human_gate_armed_at = CASE WHEN $2 THEN NOW() ELSE human_gate_armed_at END,
			gate_author = CASE WHEN $2 THEN gate_author ELSE NULL END,
			gate_author_type = CASE WHEN $2 THEN gate_author_type ELSE NULL END,
			gate_reason = CASE WHEN $2 THEN gate_reason ELSE NULL END,
			recommended_default = CASE WHEN $2 THEN recommended_default ELSE NULL END,
			gate_deadline = CASE WHEN $2 THEN gate_deadline ELSE NULL END,
			-- An arm through here is the raw, unattributed one; a clear ends the ask.
			-- Either way the stored arm source no longer describes the live gate.
			human_gate_source = NULL,
			human_gate_source_comment_id = NULL,
			updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL`
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, q, taskID, value)
	pkgmetrics.RecordDBQuery("task.set_human_gate", time.Since(dbStart))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}

// SetHumanGateClass atomically sets the human_gate_class column without touching other
// task fields. See domain.HumanGateClass and interfaces.go for the contract.
func (r *TaskRepo) SetHumanGateClass(ctx context.Context, taskID uuid.UUID, class domain.HumanGateClass) error {
	const q = `UPDATE tasks SET human_gate_class = $2, updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, q, taskID, string(class))
	pkgmetrics.RecordDBQuery("task.set_human_gate_class", time.Since(dbStart))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}

// ReclassifyHumanGateSoft moves a live hard gate to soft with the recommended default
// that will apply at its deadline, in one statement guarded on the gate still being the
// one the caller proved came from its marker: armed hard, recorded arm source marker,
// armed by that very marker comment, same author and reason
// (service.ReconcileMarkerGateClasses). An API arm, an unrecorded source
// and a re-arm between the caller's read and this statement (a newer re-ask by the same
// author with the same question line included) are all left alone.
//
// A gate armed with no default has no deadline; it gets the one ArmHumanGate computes
// (armed_at + the default window), so the default-on-timeout sweep can reach it. An
// existing deadline is kept. Returns that deadline; ok false: no such gate.
func (r *TaskRepo) ReclassifyHumanGateSoft(ctx context.Context, taskID, author, marker uuid.UUID, reason, recommendedDefault string) (*time.Time, bool, error) {
	const q = `UPDATE tasks SET human_gate_class = 'soft', recommended_default = $4,
			gate_deadline = COALESCE(gate_deadline, COALESCE(human_gate_armed_at, NOW()) + make_interval(hours => $5)),
			updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL AND human_gate = true AND human_gate_class = 'hard'
		  AND human_gate_source = 'marker' AND human_gate_source_comment_id = $6
		  AND gate_author = $2 AND gate_reason = $3
		RETURNING gate_deadline`
	dbStart := time.Now()
	var deadline time.Time
	err := r.db.QueryRowxContext(ctx, q, taskID, author, reason, recommendedDefault,
		r.defaultGateTimeoutHoursOrDefault(), marker).Scan(&deadline)
	pkgmetrics.RecordDBQuery("task.reclassify_human_gate_soft", time.Since(dbStart))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &deadline, true, nil
}

// ListMarkerArmedHardGateIDs returns one page of the tasks whose live human gate is
// hard-classified and was armed from a "❓ Blocking" marker (human_gate_source), the
// input of the marker-gate reclassification
// (service.ReconcileMarkerGateClasses), which re-checks every row itself. Keyset pages
// by id: rows with id > after, at most limit. The caller walks every page, so gates
// that stay ineligible never crowd out the ones behind them.
func (r *TaskRepo) ListMarkerArmedHardGateIDs(ctx context.Context, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	const q = `
		SELECT id FROM tasks
		WHERE deleted_at IS NULL AND human_gate = true AND human_gate_class = 'hard'
		  AND human_gate_source = 'marker' AND id > $1
		ORDER BY id
		LIMIT $2`
	var ids []uuid.UUID
	dbStart := time.Now()
	err := r.db.SelectContext(ctx, &ids, q, after, limit)
	pkgmetrics.RecordDBQuery("task.list_marker_armed_hard_gate_ids", time.Since(dbStart))
	return ids, err
}

// FindSoftTimedOutGates returns armed, soft-classified gates armed at or before cutoff.
//
// The `human_gate_class = 'soft'` predicate is a fixed literal in this query text, not
// derived from cutoff or any other argument — that is the structural proof required by
// contract §5.1: a hard-classified row is unreachable from this function regardless of
// what cutoff is passed, including an arbitrarily far-future one. See
// task_repo_human_gate_class_db_test.go for the live negative control (a hard fixture
// armed decades ago, queried with a decades-future cutoff, still absent from the result).
//
// `gate_deadline IS NULL` (added an internal ticket) hands a soft gate that names a real
// recommended_default off to FindExpiredDefaultGates exclusively: that gate WILL be
// resolved (default applied, decision recorded) at its 72h deadline, and this blunt
// "unfreeze but leave the question open" release at the 24h window would otherwise fire
// FIRST — wiping gate_deadline/recommended_default/gate_author via SetHumanGate(false)
// before the more useful mechanism ever got to run, silently making it dead code for
// every gate that actually has a stated default. A soft gate with NO stated default (no
// deadline was ever computed for it — see ArmHumanGate) still gets the original blunt
// release at the window below; that is the one case this sweep still owns end to end.
func (r *TaskRepo) FindSoftTimedOutGates(ctx context.Context, cutoff time.Time) ([]domain.HumanGateSoftTimeoutCandidate, error) {
	const q = `
		SELECT id, human_gate_armed_at
		FROM tasks
		WHERE deleted_at IS NULL
		  AND human_gate = true
		  AND human_gate_class = 'soft'
		  AND gate_deadline IS NULL
		  AND human_gate_armed_at IS NOT NULL
		  AND human_gate_armed_at <= $1`
	type row struct {
		ID               uuid.UUID    `db:"id"`
		HumanGateArmedAt sql.NullTime `db:"human_gate_armed_at"`
	}
	var rows []row
	dbStart := time.Now()
	err := r.db.SelectContext(ctx, &rows, q, cutoff)
	pkgmetrics.RecordDBQuery("task.find_soft_timed_out_gates", time.Since(dbStart))
	if err != nil {
		return nil, err
	}
	out := make([]domain.HumanGateSoftTimeoutCandidate, 0, len(rows))
	for _, rw := range rows {
		if !rw.HumanGateArmedAt.Valid {
			continue
		}
		out = append(out, domain.HumanGateSoftTimeoutCandidate{
			TaskID:  rw.ID,
			ArmedAt: rw.HumanGateArmedAt.Time,
		})
	}
	return out, nil
}

// FindExpiredDefaultGates returns armed gates whose gate_deadline has passed with no
// answer — the sweep this feeds applies each one's own stated
// recommended_default and records that as a decision.
//
// Three predicates are fixed literals in this query text, the same structural-proof
// style FindSoftTimedOutGates uses for its class literal — none is derived from now, so
// none can be defeated by what now happens to be:
//   - `human_gate_class != 'hard'` — a hard gate never gets an auto-computed
//     gate_deadline (see ArmHumanGate), but an operator could still PATCH one in by
//     hand; this is the second, independent line of defense, matching
//     HumanGateClassHard's own doc that no code path may release a hard gate on a
//     clock regardless of how it got the timestamp.
//   - `recommended_default IS NOT NULL AND recommended_default != ”` — mirrors
//     ArmHumanGate's own precondition for computing a deadline at all (a gate with no
//     stated default cannot time out), so a row reaching here always has something
//     real to apply. See domain.HumanGateDefaultTimeoutCandidate's doc.
func (r *TaskRepo) FindExpiredDefaultGates(ctx context.Context, now time.Time) ([]domain.HumanGateDefaultTimeoutCandidate, error) {
	const q = `
		SELECT id, recommended_default, gate_author, gate_author_type,
		       human_gate_armed_at, gate_deadline
		FROM tasks
		WHERE deleted_at IS NULL
		  AND human_gate = true
		  AND human_gate_class != 'hard'
		  AND recommended_default IS NOT NULL AND recommended_default != ''
		  AND gate_deadline IS NOT NULL
		  AND gate_deadline <= $1`
	type row struct {
		ID                 uuid.UUID      `db:"id"`
		RecommendedDefault sql.NullString `db:"recommended_default"`
		GateAuthor         uuid.NullUUID  `db:"gate_author"`
		GateAuthorType     sql.NullString `db:"gate_author_type"`
		HumanGateArmedAt   sql.NullTime   `db:"human_gate_armed_at"`
		GateDeadline       sql.NullTime   `db:"gate_deadline"`
	}
	var rows []row
	dbStart := time.Now()
	err := r.db.SelectContext(ctx, &rows, q, now)
	pkgmetrics.RecordDBQuery("task.find_expired_default_gates", time.Since(dbStart))
	if err != nil {
		return nil, err
	}
	out := make([]domain.HumanGateDefaultTimeoutCandidate, 0, len(rows))
	for _, rw := range rows {
		// Defensive, not trusting the query's own predicates blindly — same posture
		// FindSoftTimedOutGates takes for a NULL human_gate_armed_at. A row failing
		// any of these did not pass the WHERE clause above unless something changed
		// concurrently between the SELECT and this loop; skip rather than guess.
		if !rw.RecommendedDefault.Valid || rw.RecommendedDefault.String == "" ||
			!rw.GateAuthor.Valid || !rw.GateAuthorType.Valid ||
			!rw.HumanGateArmedAt.Valid || !rw.GateDeadline.Valid {
			continue
		}
		out = append(out, domain.HumanGateDefaultTimeoutCandidate{
			TaskID:             rw.ID,
			RecommendedDefault: rw.RecommendedDefault.String,
			GateAuthor:         rw.GateAuthor.UUID,
			GateAuthorType:     domain.ActorType(rw.GateAuthorType.String),
			ArmedAt:            rw.HumanGateArmedAt.Time,
			Deadline:           rw.GateDeadline.Time,
		})
	}
	return out, nil
}

// SetShipped atomically sets the is_shipped column without touching other task fields.
func (r *TaskRepo) SetShipped(ctx context.Context, taskID uuid.UUID, value bool) error {
	const q = `UPDATE tasks SET is_shipped = $2, updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, q, taskID, value)
	pkgmetrics.RecordDBQuery("task.set_shipped", time.Since(dbStart))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}

// SetDodCheck atomically upserts a single named gate entry in the dod_checks JSONB column.
// The status must be one of: pending, pass, fail.
func (r *TaskRepo) SetDodCheck(ctx context.Context, taskID uuid.UUID, gateName, status, reporter string) error {
	const q = `
		UPDATE tasks
		SET dod_checks = jsonb_set(
			COALESCE(dod_checks, '{}'),
			ARRAY[$2::text],
			jsonb_build_object(
				'status',     $3::text,
				'updated_at', NOW()::text,
				'reporter',   $4::text
			),
			true
		),
		updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL`
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, q, taskID, gateName, status, reporter)
	pkgmetrics.RecordDBQuery("task.set_dod_check", time.Since(dbStart))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}

// runtimeKindCondition is the SQL for TaskFilter.RuntimeKind. It mirrors
// domain.ResolveRuntimeState: a stored kind matches by value, and `working` also
// matches a card with nothing usable stored (NULL, or JSON without a kind, which the
// resolver also treats as absent) but a live checkout. prefix is the table alias
// ("t." or "").
func runtimeKindCondition(prefix string, argIdx int) string {
	return fmt.Sprintf(`(%[1]sruntime_state->>'kind' = $%[2]d OR ($%[2]d = 'working' AND (%[1]sruntime_state IS NULL OR %[1]sruntime_state->>'kind' IS NULL)
		AND %[1]schecked_out_by IS NOT NULL AND (%[1]scheckout_expires IS NULL OR %[1]scheckout_expires > NOW())))`, prefix, argIdx)
}

// SetRuntimeState stores the runtime state JSON, or NULL when state is nil. It
// deliberately leaves updated_at/version alone: this is a status beacon refreshed
// every few minutes, not an edit, and must not make a concurrent PATCH 409.
// The version half is enforced by advance_task_version (migration
// 20261111900), which keeps the version when runtime_state is the only change;
// a refresh with an unchanged value is skipped here so it does not reach that
// trigger as a no-op UPDATE, which would advance the version.
func (r *TaskRepo) SetRuntimeState(ctx context.Context, taskID uuid.UUID, state *domain.RuntimeState) error {
	var payload any
	if state != nil {
		raw, err := state.Marshal()
		if err != nil {
			return err
		}
		payload = string(raw)
	}
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, `UPDATE tasks SET runtime_state = $2::jsonb
		WHERE id = $1 AND deleted_at IS NULL AND runtime_state IS DISTINCT FROM $2::jsonb`, taskID, payload)
	pkgmetrics.RecordDBQuery("task.set_runtime_state", time.Since(dbStart))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	// No row changed: either the value is already stored or the task is gone.
	// A separate statement takes a fresh snapshot, so a soft delete that
	// committed while the UPDATE waited on the row lock is seen as NotFound.
	var exists bool
	err = r.db.GetContext(ctx, &exists,
		`SELECT EXISTS (SELECT 1 FROM tasks WHERE id = $1 AND deleted_at IS NULL)`, taskID)
	if err != nil {
		return err
	}
	if !exists {
		return apierror.NotFound("Task")
	}
	return nil
}

// Delete performs a soft delete by setting deleted_at.
func (r *TaskRepo) Delete(ctx context.Context, id uuid.UUID) error {
	const q = `UPDATE tasks SET deleted_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	dbStart := time.Now()
	res, err := r.db.ExecContext(ctx, q, id)
	pkgmetrics.RecordDBQuery("task.delete", time.Since(dbStart))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}

func (r *TaskRepo) List(ctx context.Context, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	pg.NormalizeWithDefaultSort("updated_at", "desc")
	if pg.Cursor != "" {
		return r.readTaskSnapshot(ctx, projectID, filter, pg)
	}
	if pg.Snapshot && pg.Page != 1 {
		return nil, apierror.BadRequest("start a task list snapshot on page 1; continue with cursor")
	}

	args := []interface{}{projectID} // $1
	conditions := []string{"project_id = $1", "deleted_at IS NULL"}
	argIdx := 2

	if len(filter.StatusIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("status_id = ANY($%d)", argIdx))
		args = append(args, pq.Array(filter.StatusIDs))
		argIdx++
	}
	if filter.StatusCategory != nil {
		// Subquery avoids a JOIN while staying composable with other conditions.
		conditions = append(conditions, fmt.Sprintf(
			"status_id IN (SELECT id FROM task_statuses WHERE project_id = $1 AND category = $%d)", argIdx))
		args = append(args, *filter.StatusCategory)
		argIdx++
	}
	if filter.AssigneeID != nil {
		conditions = append(conditions, fmt.Sprintf("assignee_id = $%d", argIdx))
		args = append(args, *filter.AssigneeID)
		argIdx++
	}
	if filter.AssigneeType != nil {
		conditions = append(conditions, fmt.Sprintf("assignee_type = $%d", argIdx))
		args = append(args, *filter.AssigneeType)
		argIdx++
	}
	if filter.Priority != nil {
		conditions = append(conditions, fmt.Sprintf("priority = $%d", argIdx))
		args = append(args, *filter.Priority)
		argIdx++
	}
	if filter.ParentTaskID != nil {
		conditions = append(conditions, fmt.Sprintf("parent_task_id = $%d", argIdx))
		args = append(args, *filter.ParentTaskID)
		argIdx++
	}
	if len(filter.Labels) > 0 {
		conditions = append(conditions, fmt.Sprintf("labels && $%d", argIdx))
		args = append(args, pq.Array(filter.Labels))
		argIdx++
	}
	if filter.RuntimeKind != nil {
		conditions = append(conditions, runtimeKindCondition("", argIdx))
		args = append(args, string(*filter.RuntimeKind))
		argIdx++
	}
	if filter.Search != "" {
		mode, clean := searchMode(filter.Search)
		switch mode {
		case "uuid":
			parsed, err := uuid.Parse(clean)
			if err == nil {
				conditions = append(conditions, fmt.Sprintf("id = $%d", argIdx))
				args = append(args, parsed)
				argIdx++
			}
		case "prefix":
			conditions = append(conditions, fmt.Sprintf("id::text LIKE $%d", argIdx))
			args = append(args, clean+"%")
			argIdx++
		default:
			pattern := "%" + filter.Search + "%"
			conditions = append(conditions, fmt.Sprintf("(title ILIKE $%d OR description ILIKE $%d)", argIdx, argIdx))
			args = append(args, pattern)
			argIdx++
		}
	}
	if filter.HasDueDate != nil {
		if *filter.HasDueDate {
			conditions = append(conditions, "due_date IS NOT NULL")
		} else {
			conditions = append(conditions, "due_date IS NULL")
		}
	}
	if filter.HumanGate != nil {
		conditions = append(conditions, fmt.Sprintf("human_gate = $%d", argIdx))
		args = append(args, *filter.HumanGate)
		argIdx++
	}

	// Custom field JSONB filters.
	for slug, cf := range filter.CustomFields {
		if !safeSlugRe.MatchString(slug) {
			continue // skip unsafe slugs — defense in depth
		}
		if cf.Eq != nil {
			conditions = append(conditions, fmt.Sprintf("custom_fields->>'%s' = $%d", slug, argIdx))
			args = append(args, fmt.Sprintf("%v", cf.Eq))
			argIdx++
		}
		if cf.Gte != nil {
			conditions = append(conditions, fmt.Sprintf("(custom_fields->>'%s')::numeric >= $%d", slug, argIdx))
			args = append(args, *cf.Gte)
			argIdx++
		}
		if cf.Lte != nil {
			conditions = append(conditions, fmt.Sprintf("(custom_fields->>'%s')::numeric <= $%d", slug, argIdx))
			args = append(args, *cf.Lte)
			argIdx++
		}
		if len(cf.In) > 0 {
			conditions = append(conditions, fmt.Sprintf("custom_fields->>'%s' = ANY($%d)", slug, argIdx))
			args = append(args, pq.Array(cf.In))
			argIdx++
		}
		if cf.IsSet != nil {
			if *cf.IsSet {
				conditions = append(conditions, fmt.Sprintf("custom_fields ? '%s'", slug))
			} else {
				conditions = append(conditions, fmt.Sprintf("NOT (custom_fields ? '%s')", slug))
			}
		}
	}

	where := "WHERE " + joinAnd(conditions)
	// Default order is updated_at ASC (orderClause picks DESC only when
	// sort_dir=desc), so the least recently touched task comes first and a
	// mutated task moves to the end. Callers may override via explicit
	// sort_by/sort_dir query params; tasks.id ASC breaks ties.
	order := orderClause(pg, allowedSortColumns{
		"title":      "title",
		"priority":   "priority",
		"position":   "position",
		"created_at": "created_at",
		"updated_at": "updated_at",
		"due_date":   "due_date",
	}, "updated_at") + ", tasks.id ASC"

	// Snapshot materialization is one SELECT, so membership, sort keys and
	// computed fields all come from the same PostgreSQL statement snapshot.
	if pg.Snapshot {
		dataQ := fmt.Sprintf(`SELECT `+taskBaseColsNoAlias+`, `+taskComputedCols+` FROM tasks %s %s LIMIT %d`, where, order, maxTaskSnapshotItems+1)
		var page *pagination.Page[domain.Task]
		if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
			var rows []taskRow
			if selErr := qRunner.SelectContext(qCtx, &rows, dataQ, args...); selErr != nil {
				return selErr
			}
			var snapErr error
			page, snapErr = r.saveTaskSnapshot(qCtx, qRunner, projectID, filter, pg, taskRowsToSlice(rows))
			return snapErr
		}); err != nil {
			return nil, err
		}
		return page, nil
	}

	// Count and data queries share a single tenant-scoped transaction when active.
	countQ := fmt.Sprintf(`SELECT COUNT(*) FROM tasks %s`, where)
	dataQ := fmt.Sprintf(`SELECT `+taskBaseColsNoAlias+`, `+taskComputedCols+` FROM tasks %s %s %s`, where, order, paginationClause(pg))
	var totalCount int
	var rows []taskRow
	if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		dbStart := time.Now()
		if getErr := qRunner.GetContext(qCtx, &totalCount, countQ, args...); getErr != nil {
			pkgmetrics.RecordDBQuery("task.list_count", time.Since(dbStart))
			return getErr
		}
		pkgmetrics.RecordDBQuery("task.list_count", time.Since(dbStart))

		dbStart = time.Now()
		if selErr := qRunner.SelectContext(qCtx, &rows, dataQ, args...); selErr != nil {
			pkgmetrics.RecordDBQuery("task.list", time.Since(dbStart))
			return selErr
		}
		pkgmetrics.RecordDBQuery("task.list", time.Since(dbStart))
		return nil
	}); err != nil {
		return nil, err
	}

	return pagination.NewPage(taskRowsToSlice(rows), totalCount, pg), nil
}

// ListByAssignee returns the principal's tasks WITHIN one workspace.
//
// The workspace predicate is not optional and not a convenience filter. This
// query backs GET /agents/me/tasks and its long-poll twin, which are how an agent
// discovers work; without it the query returned every task carrying the
// principal's id regardless of tenant, so an assignment made from another
// workspace showed up in the agent's own feed and the notify path then posted the
// task snapshot to that agent's callback_url. Scoping the write path alone would
// have left every row already written still readable.
// filter narrows the feed IN SQL. Every predicate here used to be applied in Go
// after the full row set had already been read and marshalled — see
// repository.AssigneeTaskFilter for why that is not a detail.
//
// The returned total is the count BEFORE the limit, so a caller that asked for a
// page can tell a complete answer from a truncated one. It costs one extra
// COUNT query and is therefore only run when a limit was actually requested.
func (r *TaskRepo) ListByAssignee(
	ctx context.Context,
	workspaceID, assigneeID uuid.UUID,
	assigneeType domain.AssigneeType,
	filter repository.AssigneeTaskFilter,
) ([]domain.Task, int, error) {
	conditions := []string{
		"assignee_id = $1",
		"assignee_type = $2",
		"deleted_at IS NULL",
		"project_id IN (SELECT id FROM projects WHERE workspace_id = $3)",
	}
	args := []any{assigneeID, assigneeType, workspaceID}

	if filter.ProjectID != nil {
		args = append(args, *filter.ProjectID)
		conditions = append(conditions, fmt.Sprintf("project_id = $%d", len(args)))
	}
	if filter.StatusCategory != nil {
		// status_id identifies one (project, status) row, so a global lookup by
		// category needs no project predicate of its own.
		args = append(args, string(*filter.StatusCategory))
		conditions = append(conditions,
			fmt.Sprintf("status_id IN (SELECT id FROM task_statuses WHERE category = $%d)", len(args)))
	}
	if len(filter.StatusCategories) > 0 {
		cats := make([]string, len(filter.StatusCategories))
		for i, c := range filter.StatusCategories {
			cats[i] = string(c)
		}
		args = append(args, pq.Array(cats))
		conditions = append(conditions,
			fmt.Sprintf("status_id IN (SELECT id FROM task_statuses WHERE category = ANY($%d))", len(args)))
	}

	where := "WHERE " + joinAnd(conditions)

	q := `SELECT ` + taskBaseColsNoAlias + `, ` + taskComputedCols + `
		FROM tasks ` + where + `
		ORDER BY created_at ASC`
	countArgs := args
	dataArgs := args
	if filter.Limit > 0 {
		dataArgs = append(append([]any{}, args...), filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(dataArgs))
	}

	total := 0
	var rows []taskRow
	if err := runExplicitWorkspaceQuery(ctx, r.db, r.tenantDB, workspaceID, func(qCtx context.Context, qRunner dbQueryer) error {
		if filter.Limit > 0 {
			dbStart := time.Now()
			if getErr := qRunner.GetContext(qCtx, &total, `SELECT COUNT(*) FROM tasks `+where, countArgs...); getErr != nil {
				pkgmetrics.RecordDBQuery("task.list_by_assignee_count", time.Since(dbStart))
				return getErr
			}
			pkgmetrics.RecordDBQuery("task.list_by_assignee_count", time.Since(dbStart))
		}
		dbStart := time.Now()
		if selErr := qRunner.SelectContext(qCtx, &rows, q, dataArgs...); selErr != nil {
			pkgmetrics.RecordDBQuery("task.list_by_assignee", time.Since(dbStart))
			return selErr
		}
		pkgmetrics.RecordDBQuery("task.list_by_assignee", time.Since(dbStart))
		return nil
	}); err != nil {
		return nil, 0, err
	}

	tasks := taskRowsToSlice(rows)
	if filter.Limit <= 0 {
		total = len(tasks)
	}
	return tasks, total, nil
}

func (r *TaskRepo) ListSubtasks(ctx context.Context, parentTaskID uuid.UUID) ([]domain.Task, error) {
	q := `SELECT ` + taskBaseColsNoAlias + `, ` + taskComputedCols + `
		FROM tasks
		WHERE parent_task_id = $1 AND deleted_at IS NULL
		ORDER BY position ASC, created_at ASC`
	var rows []taskRow
	if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		return qRunner.SelectContext(qCtx, &rows, q, parentTaskID)
	}); err != nil {
		return nil, err
	}
	return taskRowsToSlice(rows), nil
}

func (r *TaskRepo) CountByStatus(ctx context.Context, projectID uuid.UUID) (map[uuid.UUID]int, error) {
	const q = `
		SELECT status_id, COUNT(*) as cnt
		FROM tasks
		WHERE project_id = $1 AND deleted_at IS NULL
		GROUP BY status_id
	`
	type row struct {
		StatusID uuid.UUID `db:"status_id"`
		Cnt      int       `db:"cnt"`
	}
	var rows []row
	if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		return qRunner.SelectContext(qCtx, &rows, q, projectID)
	}); err != nil {
		return nil, err
	}
	result := make(map[uuid.UUID]int, len(rows))
	for _, rw := range rows {
		result[rw.StatusID] = rw.Cnt
	}
	return result, nil
}

// CountByStatusCategory returns task counts grouped by status category for a project.
func (r *TaskRepo) CountByStatusCategory(ctx context.Context, projectID uuid.UUID) (map[domain.StatusCategory]int, error) {
	const q = `
		SELECT ts.category, COUNT(t.id) AS cnt
		FROM tasks t
		INNER JOIN task_statuses ts ON ts.id = t.status_id
		WHERE t.project_id = $1 AND t.deleted_at IS NULL
		GROUP BY ts.category
	`
	type row struct {
		Category domain.StatusCategory `db:"category"`
		Cnt      int                   `db:"cnt"`
	}
	var rows []row
	if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		return qRunner.SelectContext(qCtx, &rows, q, projectID)
	}); err != nil {
		return nil, err
	}
	result := make(map[domain.StatusCategory]int, len(rows))
	for _, rw := range rows {
		result[rw.Category] = rw.Cnt
	}
	return result, nil
}

// ListByStatusCategory returns paginated tasks across all projects in a workspace
// that have a status matching the given category.
func (r *TaskRepo) ListByStatusCategory(ctx context.Context, workspaceID uuid.UUID, category domain.StatusCategory, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	pg.Normalize()

	const countQ = `
		SELECT COUNT(t.id)
		FROM tasks t
		INNER JOIN task_statuses ts ON ts.id = t.status_id
		INNER JOIN projects p ON p.id = t.project_id
		WHERE p.workspace_id = $1
		  AND ts.category = $2
		  AND t.deleted_at IS NULL
		  AND p.deleted_at IS NULL
	`
	dataQ := `SELECT t.id, t.version, t.input_revision, t.project_id, t.status_id, t.title, t.description,
		t.assignee_id, t.assignee_type, t.priority, t.parent_task_id, t.position,
		t.due_date, t.start_after, t.start_after_origin, t.start_after_receipt_id, t.estimated_hours, t.custom_fields, t.labels,
		t.task_number, t.created_by, t.created_by_type, t.created_at, t.updated_at,
		t.completed_at, t.deleted_at,
		t.recurring_schedule_id, t.recurring_instance_number, ` + taskComputedColsAliased + `
		FROM tasks t
		INNER JOIN task_statuses ts ON ts.id = t.status_id
		INNER JOIN projects p ON p.id = t.project_id
		WHERE p.workspace_id = $1
		  AND ts.category = $2
		  AND t.deleted_at IS NULL
		  AND p.deleted_at IS NULL
		ORDER BY t.created_at DESC
		LIMIT $3 OFFSET $4`
	var totalCount int
	var rows []taskRow
	if err := runExplicitWorkspaceQuery(ctx, r.db, r.tenantDB, workspaceID, func(qCtx context.Context, qRunner dbQueryer) error {
		if getErr := qRunner.GetContext(qCtx, &totalCount, countQ, workspaceID, category); getErr != nil {
			return getErr
		}
		return qRunner.SelectContext(qCtx, &rows, dataQ, workspaceID, category, pg.Limit(), pg.Offset())
	}); err != nil {
		return nil, err
	}

	items := taskRowsToSlice(rows)
	return pagination.NewPage(items, totalCount, pg), nil
}

// AtomicCheckout is the legacy unscoped adapter. Same-holder retries preserve
// the existing token; callers needing the actual lease use AcquireCheckout.
func (r *TaskRepo) AtomicCheckout(ctx context.Context, taskID, agentID, token uuid.UUID, expiresAt time.Time) error {
	_, err := r.AcquireCheckout(ctx, taskID, agentID, token, expiresAt, domain.CheckoutScope{})
	return err
}

func (r *TaskRepo) ReleaseCheckout(ctx context.Context, taskID, token uuid.UUID) error {
	_, err := r.CompareReleaseCheckout(ctx, taskID, domain.CheckoutExpectation{Token: &token})
	return err
}

// MoveToProject atomically moves a task to a different project by updating
// project_id, status_id, task_number (recalculated within the target project),
// and updated_at in two statements inside an explicit transaction.
// Returns apierror.NotFound("Task") when the task does not exist or is soft-deleted.
func (r *TaskRepo) MoveToProject(ctx context.Context, taskID, targetProjectID, targetStatusID uuid.UUID) error {
	// Same two-statement pattern as Create: acquire advisory lock in Stmt 1 so
	// Stmt 2's snapshot is fresh and sees all prior committed task_numbers.
	// MAX runs over every row, soft-deleted included, exactly as in Create: uq_tasks_project_number
	// covers deleted rows, so a number a deleted task holds is taken (live filter = 409 "already exists").
	const qLock = `SELECT pg_advisory_xact_lock(hashtext($1::text))`
	const qUpdate = `
		UPDATE tasks
		SET project_id  = $2::uuid,
		    status_id   = $3,
		    task_number = (SELECT COALESCE(MAX(task_number), 0) + 1 FROM tasks WHERE project_id = $2::uuid),
		    updated_at  = NOW()
		WHERE id = $1 AND deleted_at IS NULL
	`
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, qLock, targetProjectID); err != nil {
		return err
	}
	var res sql.Result
	res, err = tx.ExecContext(ctx, qUpdate, taskID, targetProjectID, targetStatusID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		err = apierror.NotFound("Task")
		return err
	}
	return tx.Commit()
}

// ForceReleaseCheckout refuses the obsolete unscoped force operation.
// Call CompareReleaseCheckout with an explicit expected generation or token.
func (r *TaskRepo) ForceReleaseCheckout(context.Context, uuid.UUID) error {
	return apierror.Forbidden("checkout generation required; unscoped force release is disabled")
}

// ReleaseExpiredCheckouts clears checkout fields on all tasks whose checkout_expires
// is in the past. This is called periodically by the background reaper goroutine so
// that orphan locks (held by dead sessions) are reclaimed without waiting for
// another agent to attempt a checkout on the same task.
//
// An in_progress task is left to phase 1 only while its stage is the one the
// checkout set (checkout_stage_status_id): phase 1 moves it and releases the
// lease in the same guarded write. On a manual or business in_progress stage
// phase 1 never moves the card, so the expired lease is released here and the
// stage stays as it is.
func (r *TaskRepo) ReleaseExpiredCheckouts(ctx context.Context) (int64, error) {
	const query = `
		UPDATE tasks
		SET checked_out_by      = NULL,
		    checkout_token       = NULL,
		    checkout_expires     = NULL,
		    checkout_acquired_at = NULL,
		    updated_at           = now()
		WHERE checkout_expires < now()
		  AND checkout_expires IS NOT NULL
		  AND deleted_at IS NULL
		  AND NOT (checkout_stage_status_id IS NOT DISTINCT FROM status_id
		       AND status_id IN (SELECT id FROM task_statuses WHERE category = 'in_progress'))`
	res, err := r.db.ExecContext(ctx, query)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// FindExpiredInProgressCheckouts returns tasks whose checkout_expires is in the past
// and whose status category is in_progress, set by the checkout itself
// (checkout_stage_status_id). Selection is only a snapshot; the transition must
// repeat lease/version/stage predicates at the conditional write.
func (r *TaskRepo) FindExpiredInProgressCheckouts(ctx context.Context) ([]domain.Task, error) {
	const q = `
		SELECT ` + taskBaseColsNoAlias + `
		FROM tasks
		WHERE checkout_expires < now()
		  AND checkout_expires IS NOT NULL
		  AND deleted_at IS NULL
		  AND checkout_stage_status_id = status_id
		  AND status_id IN (
		      SELECT id FROM task_statuses WHERE category = 'in_progress'
		  )`
	var rows []taskRow
	if err := r.db.SelectContext(ctx, &rows, q); err != nil {
		return nil, err
	}
	return taskRowsToSlice(rows), nil
}

// activeTaskWaitSQL is true for a task whose assignee has a declared wait still in
// force: a task_waits row not yet resolved, of the agent the task is assigned to and,
// for a time wait, not past its deadline by more than RuntimeStateStaleAfter. tbl is
// the outer tasks alias ("t" or "tasks"). The partial index task_waits_one_active
// (task_id, agent_id WHERE resolved_at IS NULL) serves it.
//
// This, not runtime_state, is the authority on "this card waits". wait_for writes the
// row and a runtime_state with ref "wait:<id>"; the Runner republishes runtime_state
// on every pass and rewrites that ref to its own vocabulary ("time", "card:#…",
// "mr:…"), after which the state is live only while the Runner keeps refreshing it.
// A lane tick that hung past RuntimeStateStaleAfter then let the unleased sweep park
// cards whose waits were still active, and the waits were cancelled
// (one on a time wait, one on an MR wait whose merge then woke nobody).
// On prod 14.11, 70 of 76 active waits on unleased in_progress cards carried a
// Runner ref. The row is ended only by its resolution (met, superseded, cancelled,
// the card closing), so it does not depend on any writer's refresh cadence.
//
// Only the assignee's wait counts: the wait of an agent the card was taken from
// holds nothing (2 of those 76 on prod). A time wait holds up to its deadline plus
// RuntimeStateStaleAfter, the window its controller has to act on it; past that it
// is no different from a stale state.
func activeTaskWaitSQL(tbl string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM task_waits tw
		WHERE tw.task_id = %[1]s.id AND tw.resolved_at IS NULL
		  AND %[1]s.assignee_type = 'agent' AND tw.agent_id = %[1]s.assignee_id
		  AND (tw.until_at IS NULL OR tw.until_at > now() - interval '%[2]d seconds'))`,
		tbl, int64(domain.RuntimeStateStaleAfter.Seconds()))
}

// liveRuntimeStateSQL is true for a card whose controller currently says it holds it:
// a runtime_state of kind working, waiting or queued that is live by the same rule
// ResolveRuntimeState applies on read (domain/runtime_state.go) — refreshed within
// RuntimeStateStaleAfter ($2), or written from a declared wait (ref LIKE $3, kept by the
// wait itself), and in both cases not past its own `until`.
//
// This is the only authority on "is this card waiting". Comment text is not read: the
// `⏳ WAIT` / `↻ NEXT` marker fallback that used to sit next to it read
// only the LATEST non-system comment, so any later comment by anyone — an FYI, a
// reviewer's note, another lane's answer — erased a standing wait and the card was
// parked with a due_date a day out; it expired after 48 h whatever the
// card waited for; and it kept a card whose controller was gone out of the sweep for
// up to 48 h because of a line of text. The controller's own state has none of these
// flaws: the runner republishes it on every pass for as long as its attempt holds the
// card, and stops when the attempt ends or the runner is gone, after which this
// exemption lapses on its own. Typed turn commands (wait_for) write a state with a
// wait: ref that the wait itself keeps.
//
// `stopped` is deliberately not exempt: it means nobody is going to move the card.
// A state with no updated_at (NULL in three-valued logic) claims nothing: the caller
// wraps this in COALESCE(..., false), so an incomplete record never holds a card.
const liveRuntimeStateSQL = `t.runtime_state IS NOT NULL
		      AND t.runtime_state->>'kind' IN ('working', 'waiting', 'queued')
		      AND ((t.runtime_state->>'updated_at')::timestamptz > now() - $2::interval
		           OR t.runtime_state->>'ref' LIKE $3)
		      AND (t.runtime_state->>'until' IS NULL
		           OR (t.runtime_state->>'until')::timestamptz > now())`

// FindStaleUnleasedInProgress returns in_progress tasks that hold NO checkout at
// all and have been untouched for olderThan.
//
// Deliberately the complement of FindExpiredInProgressCheckouts, not an extension
// of it. That query keys on `checkout_expires < now()`, so it can only ever see a
// task whose lease EXPIRED; a task whose lease was CLEARED — by ReleaseCheckout
// (which writes no activity_log entry at all), or by the reaper's own phase 2 on a
// tick where phase 1 did not move it — has a null expiry and is invisible to it
// forever. The agent feed cannot see it either: that polls status_category=todo.
//
// The fix keys on the resulting STATE rather than on each route into it, so a
// future route in is covered without a further change.
//
// olderThan guards against robbing an agent that released its lock and is about to
// move the card itself: any activity on the task resets updated_at. Sized at the
// default checkout TTL — the system's own limit on how long a card may be held
// without renewal, so a card with no lease AND no activity for longer than that is
// abandoned by the system's own standard. Measured on 30d of prod releases: 83%
// (669/809) see follow-up activity inside 120 min and so never reach this query.
//
// Idleness is measured against comments, artifacts and VCS links as well as
// updated_at, and NOT against updated_at alone.
//
// This is load-bearing, not belt-and-braces. `add_comment` does not touch
// tasks.updated_at — only a status change does (measured 2026-08-20 on
// Updated_at 20:47:07, last comment 21:02:32, no write in between).
// So an agent that reports progress the way the fleet workflow tells it to —
// a comment every few minutes, status unchanged because the work is unfinished —
// is, to an updated_at-only query, indistinguishable from a dead session. This
// sweep would then take the card away from a lane that is actively working it,
// which is a false positive in the expensive direction: the previous behaviour
// merely re-fed the card, the park behind mid_pipeline.auto_park_stalled hides
// it for a day.
//
// The three extra signals are exactly the three the acceptance criterion names
// as progress ("комментарий/коммит/артефакт"): a comment, a linked commit/PR, an
// uploaded artifact. GREATEST over them and updated_at gives "last sign of life
// by any route", which is the quantity the grace window was always meant to
// measure.
//
// A card with a live runtime_state of kind working/waiting/queued is NOT abandoned,
// whatever its comments say: see liveRuntimeStateSQL. That is the controller's own
// statement and is checked first.
//
// Nor is a card with an active task_waits row, however stale its runtime_state:
// see activeTaskWaitSQL. A declared wait is woken by its own observer, not by the
// lane's refresh, so a late lane tick says nothing about it.
//
// A `⏳ WAIT` / `↻ NEXT` line in a comment is NOT an exemption. It was,
// for drivers that published no runtime state (a card waiting on an open
// MR was parked ~2h after its WAIT); every lane now runs under the Runner, which
// publishes runtime_state, and the last such driver (fiddler) was retired on
// 2026-10-16. A card that only says it waits, with no live controller behind the
// words, is exactly the abandoned card this sweep exists for.
//
// Only a stage the checkout itself set is a candidate (checkout_stage_status_id
// = status_id). "No lease and quiet" says nothing about who put the card in
// in_progress: a person or a CRM/Proto agent moving a deal to In Progress or
// Proposal never takes a checkout, and this sweep returned such cards to the
// first todo status (New) two hours later (27.10: 13 resets in a
// week on Proto, CRM deals In Progress -> New). Any later status change clears
// the marker, so the stage is intentional from then on.
//
// human_gate and is_shipped are excluded because a system actor is FORBIDDEN to
// move such a task, so selecting one produces a retry loop that can never end:
// MoveTask returns HumanGateFrozenError (backlog/done/cancelled are user-only
// while a gate is armed) or TaskShippedError (no move to any non-done category),
// the sweep logs and skips, nothing about the task changes, and the next tick
// selects it again. Unlike phase 1 — which cannot loop, because phase 2 nulls the
// checkout_expires it keys on — nothing here clears the selection condition.
//
// Measured on prod 2026-09-06: an internal ticket (human_gate armed 14:45) failed to park
// 145 times, once per 60s tick across restarts, and was the reaper's ONLY
// observable output. Each attempt also rewrote due_date to now+24h, sliding the
// park alarm permanently out of reach, because parkTask arms before it moves.
//
// Excluding them is not a hole in the original defect. A gated task's wake-up
// path IS the human the gate is waiting on, and the gate already freezes the
// feed, so the card is effectively parked already; a shipped task is terminal by
// definition. Neither is abandoned, which is the only state this sweep exists to
// clear up.
func (r *TaskRepo) FindStaleUnleasedInProgress(ctx context.Context, olderThan time.Duration) ([]domain.Task, error) {
	q := `
		SELECT ` + taskBaseColsNoAlias + `
		FROM tasks t
		WHERE t.checked_out_by IS NULL
		  AND t.checkout_expires IS NULL
		  AND t.deleted_at IS NULL
		  AND t.checkout_stage_status_id = t.status_id
		  AND t.human_gate = false
		  AND t.is_shipped = false
		  AND t.status_id IN (
		      SELECT id FROM task_statuses WHERE category = 'in_progress'
		  )
		  AND GREATEST(
		        t.updated_at,
		        COALESCE((SELECT max(c.created_at)  FROM comments c  WHERE c.task_id  = t.id), t.updated_at),
		        COALESCE((SELECT max(a.created_at)  FROM artifacts a WHERE a.task_id  = t.id), t.updated_at),
		        COALESCE((SELECT max(v.created_at)  FROM vcs_links v WHERE v.task_id  = t.id), t.updated_at)
		      ) < now() - $1::interval
		  AND NOT COALESCE((` + liveRuntimeStateSQL + `), false)
		  AND NOT ` + activeTaskWaitSQL("t")
	var rows []taskRow
	iv := fmt.Sprintf("%d seconds", int64(olderThan.Seconds()))
	stale := fmt.Sprintf("%d seconds", int64(domain.RuntimeStateStaleAfter.Seconds()))
	if err := r.db.SelectContext(ctx, &rows, q, iv, stale, domain.WaitRuntimeRefPrefix+"%"); err != nil {
		return nil, err
	}
	return taskRowsToSlice(rows), nil
}

// FindDueBacklogTasks returns every task in a "backlog" category status whose
// due_date has passed, regardless of labels. Used by the promotion sweeper to
// auto-unpark a card once the wake-up time it was parked with arrives.
//
// The label filter this query used to carry (`'kind:monitor' = ANY(labels)`) was
// removed by an internal ticket. It made due_date a wake-up only for cards that had been parked
// by one specific mechanism — the lease reaper's auto-park, which is what sets that
// label — while every card a human or agent parked with a date and any other label (or
// no label) sat with an alarm that nothing was listening to. The audit measured 8 such
// cards with a due_date already in the past and no promotion path at all.
//
// Widening the SQL widens only the CANDIDATE set; which of those candidates may
// actually move is decided in Go (MonitorPromotionService.SweepDueBacklogTasks), where
// the guards are readable and testable. A candidate is not a decision.
func (r *TaskRepo) FindDueBacklogTasks(ctx context.Context) ([]domain.Task, error) {
	const q = `
		SELECT ` + taskBaseColsNoAlias + `
		FROM tasks
		WHERE deleted_at IS NULL
		  AND due_date IS NOT NULL
		  AND due_date <= now()
		  AND status_id IN (
		      SELECT id FROM task_statuses WHERE category = 'backlog'
		  )`
	var rows []taskRow
	if err := r.db.SelectContext(ctx, &rows, q); err != nil {
		return nil, err
	}
	return taskRowsToSlice(rows), nil
}

// ListAllBacklogTasks returns every non-deleted task currently in a backlog-category
// status, across all workspaces — deliberately unscoped, mirroring
// FindDueBacklogTasks above rather than the workspace-scoped ListByStatusCategory.
func (r *TaskRepo) ListAllBacklogTasks(ctx context.Context) ([]domain.Task, error) {
	const q = `
		SELECT ` + taskBaseColsNoAlias + `
		FROM tasks
		WHERE deleted_at IS NULL
		  AND status_id IN (
		      SELECT id FROM task_statuses WHERE category = 'backlog'
		  )`
	var rows []taskRow
	if err := r.db.SelectContext(ctx, &rows, q); err != nil {
		return nil, err
	}
	return taskRowsToSlice(rows), nil
}

// ExtendCheckout pushes the checkout_expires deadline forward. The token must match
// and the existing checkout must not already be expired (to prevent hijacking an
// expired slot via extend).
func (r *TaskRepo) ExtendCheckout(ctx context.Context, taskID, token uuid.UUID, newExpires time.Time) error {
	const query = `
		UPDATE tasks
		SET checkout_expires = $1,
		    updated_at       = now()
		WHERE id = $2
		  AND checkout_token   = $3
		  AND deleted_at IS NULL
		  AND checkout_expires >= now()`
	res, err := r.db.ExecContext(ctx, query, newExpires, taskID, token)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrInvalidCheckoutToken
	}
	return nil
}

// ExtendCheckoutsOnHeartbeat pushes checkout_expires forward for every live
// checkout the agent holds, in projects that have opted into
// mid_pipeline.heartbeat_extends_checkout. One statement rather than a
// list-then-loop from the service layer: the extension window itself is
// per-project config (mid_pipeline.heartbeat_checkout_extend_minutes,
// default 30), so it is computed per row here rather than passed in as a
// single bound parameter that could only be right for one project at a time.
//
// checked_out_by is the ownership check, not a checkout token — heartbeat
// authenticates the agent, not any specific checkout, and an agent may
// legitimately hold more than one.
func (r *TaskRepo) ExtendCheckoutsOnHeartbeat(ctx context.Context, agentID uuid.UUID) (int64, error) {
	const query = `
		UPDATE tasks t
		SET checkout_expires = now() + (
		      COALESCE((pr.config -> 'mid_pipeline' ->> 'heartbeat_checkout_extend_minutes')::int, 30)
		      || ' minutes'
		    )::interval,
		    updated_at = now()
		FROM project_rules pr
		WHERE t.checked_out_by = $1
		  AND t.checkout_session_id IS NULL
		  AND t.checkout_expires IS NOT NULL
		  AND t.deleted_at IS NULL
		  AND pr.project_id = t.project_id
		  AND pr.rule_type = 'workflow'
		  AND COALESCE((pr.config -> 'mid_pipeline' ->> 'heartbeat_extends_checkout')::boolean, false) = true`
	res, err := r.db.ExecContext(ctx, query, agentID)
	if err != nil {
		return 0, err
	}
	rows, _ := res.RowsAffected()
	return rows, nil
}

// ListByUserActive returns active tasks (excluding done/cancelled) assigned to the given user in a workspace.
func (r *TaskRepo) ListByUserActive(ctx context.Context, workspaceID, userID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	pg.Normalize()

	const countQ = `
		SELECT COUNT(t.id)
		FROM tasks t
		INNER JOIN task_statuses ts ON ts.id = t.status_id
		INNER JOIN projects p ON p.id = t.project_id
		WHERE p.workspace_id = $1
		  AND t.assignee_id = $2
		  AND t.assignee_type = 'user'
		  AND ts.category NOT IN ('done', 'cancelled')
		  AND t.deleted_at IS NULL
		  AND p.deleted_at IS NULL`
	dataQ := `SELECT t.id, t.version, t.input_revision, t.project_id, t.status_id, t.title, t.description,
		t.assignee_id, t.assignee_type, t.priority, t.parent_task_id, t.position,
		t.due_date, t.start_after, t.start_after_origin, t.start_after_receipt_id, t.estimated_hours, t.custom_fields, t.labels,
		t.task_number, t.created_by, t.created_by_type, t.created_at, t.updated_at,
		t.completed_at, t.deleted_at,
		t.recurring_schedule_id, t.recurring_instance_number, ` + taskComputedColsAliased + `
		FROM tasks t
		INNER JOIN task_statuses ts ON ts.id = t.status_id
		INNER JOIN projects p ON p.id = t.project_id
		WHERE p.workspace_id = $1
		  AND t.assignee_id = $2
		  AND t.assignee_type = 'user'
		  AND ts.category NOT IN ('done', 'cancelled')
		  AND t.deleted_at IS NULL
		  AND p.deleted_at IS NULL
		ORDER BY t.updated_at DESC, t.id ASC
		LIMIT $3 OFFSET $4`
	var totalCount int
	var rows []taskRow
	if err := runExplicitWorkspaceQuery(ctx, r.db, r.tenantDB, workspaceID, func(qCtx context.Context, qRunner dbQueryer) error {
		if getErr := qRunner.GetContext(qCtx, &totalCount, countQ, workspaceID, userID); getErr != nil {
			return getErr
		}
		return qRunner.SelectContext(qCtx, &rows, dataQ, workspaceID, userID, pg.Limit(), pg.Offset())
	}); err != nil {
		return nil, err
	}
	return pagination.NewPage(taskRowsToSlice(rows), totalCount, pg), nil
}

// ListOpenByRecurringScheduleID returns non-terminal tasks (not done/cancelled/deleted)
// belonging to the given recurring schedule, excluding exceptTaskID (the new instance).
func (r *TaskRepo) ListOpenByRecurringScheduleID(ctx context.Context, scheduleID, exceptTaskID uuid.UUID) ([]domain.Task, error) {
	q := `SELECT t.id, t.version, t.input_revision, t.project_id, t.status_id, t.title, t.description,
		t.assignee_id, t.assignee_type, t.priority, t.parent_task_id, t.position,
		t.due_date, t.start_after, t.start_after_origin, t.start_after_receipt_id, t.estimated_hours, t.custom_fields, t.labels,
		t.task_number, t.created_by, t.created_by_type, t.created_at, t.updated_at,
		t.completed_at, t.deleted_at,
		t.recurring_schedule_id, t.recurring_instance_number,
		t.checked_out_by, t.checkout_token, t.checkout_expires, t.checkout_acquired_at, t.checkout_session_id, t.checkout_request_id, t.checkout_generation,
		t.delegation_level, t.thread_id, ` + taskComputedColsAliased + `
		FROM tasks t
		INNER JOIN task_statuses ts ON ts.id = t.status_id
		WHERE t.recurring_schedule_id = $1
		  AND t.id != $2
		  AND t.deleted_at IS NULL
		  AND ts.category NOT IN ('done', 'cancelled')
		ORDER BY t.created_at ASC`
	var rows []taskRow
	if err := runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		return qRunner.SelectContext(qCtx, &rows, q, scheduleID, exceptTaskID)
	}); err != nil {
		return nil, err
	}
	return taskRowsToSlice(rows), nil
}

// TouchUpdatedAt bumps updated_at to now() without touching any other column.
func (r *TaskRepo) TouchUpdatedAt(ctx context.Context, id uuid.UUID) error {
	const q = `UPDATE tasks SET updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	res, err := r.db.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Task")
	}
	return nil
}
