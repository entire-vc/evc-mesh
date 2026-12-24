package domain

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// AssignmentSource records who or what set the current task assignee.
// Used to enforce pin-assignee invariant (human pin cannot be overridden by rules or system).
type AssignmentSource string

const (
	AssignmentSourceHuman  AssignmentSource = "human"
	AssignmentSourceRule   AssignmentSource = "rule"
	AssignmentSourceSystem AssignmentSource = "system"
)

// AssigneeType determines whether a task is assigned to a user, agent, or nobody.
type AssigneeType string

const (
	AssigneeTypeUser       AssigneeType = "user"
	AssigneeTypeAgent      AssigneeType = "agent"
	AssigneeTypeUnassigned AssigneeType = "unassigned"
)

// Priority represents the urgency level of a task.
type Priority string

const (
	PriorityUrgent Priority = "urgent"
	PriorityHigh   Priority = "high"
	PriorityMedium Priority = "medium"
	PriorityLow    Priority = "low"
	PriorityNone   Priority = "none"
)

// DelegationLevel controls the autonomy level of an agent working on a task.
type DelegationLevel string

const (
	DelegationLevelAuto       DelegationLevel = "auto"
	DelegationLevelReview     DelegationLevel = "review"
	DelegationLevelSupervised DelegationLevel = "supervised"
)

// ActorType represents who performed an action (creating tasks, comments, etc.).
type ActorType string

const (
	ActorTypeUser   ActorType = "user"
	ActorTypeAgent  ActorType = "agent"
	ActorTypeSystem ActorType = "system"
)

// Task is the central entity -- a unit of work that can be assigned to users or agents.
type Task struct {
	Version int64 `json:"version" db:"version"`
	// InputRevision is the version of the assignment content (title, description,
	// custom_fields) only; checkout, comments, moves and reassignment leave it
	// (migration 20261113302). A fenced write may expect it.
	InputRevision int64     `json:"input_revision" db:"input_revision"`
	ID            uuid.UUID `json:"id" db:"id"`
	ProjectID     uuid.UUID `json:"project_id" db:"project_id"`
	StatusID      uuid.UUID `json:"status_id" db:"status_id"`
	Title         string    `json:"title" db:"title"`
	// Description is the heaviest field on a task by a wide margin and the board
	// does not render it: on the Mesh dev project it was 703 911 of the 916 923
	// bytes (77%) that GET /projects/:id/tasks?page_size=200 put on the wire, to
	// draw cards that show a title, an assignee, a priority and some labels.
	//
	// `omitempty` so a list asked for with include_description=false drops the key
	// outright rather than sending 200 empty strings — and so a client can tell
	// "not sent" from "sent, and empty". Same arrangement as Document.Body.
	Description string `json:"description,omitempty" db:"description"`
	// HasDescription carries the one bit of the description the board actually
	// uses — the little "has a description" glyph on a card — so dropping the text
	// removes data without removing the affordance. Always set on list responses,
	// regardless of whether Description itself was included.
	HasDescription bool `json:"has_description" db:"-"`
	// PossibleDuplicate is set on the in-memory task returned from Create when
	// its title scored ≥0.9 similar (see titleSimilarity) against an open task
	// already in the same project — the caller sees the candidate's id right in
	// the create response instead of finding out three cards later. Never
	// persisted (db:"-"): it answers "was this create suspicious", which is a
	// one-time question about the moment of creation, not a durable task fact —
	// the `dup-candidate` LABEL is what persists for anyone re-reading later.
	PossibleDuplicate *uuid.UUID   `json:"possible_duplicate,omitempty" db:"-"`
	AssigneeID        *uuid.UUID   `json:"assignee_id" db:"assignee_id"`
	AssigneeType      AssigneeType `json:"assignee_type" db:"assignee_type"`
	// AssignedBy records whether the current assignee was set by a human, a rule engine, or the system.
	// When set to AssignmentSourceHuman, only another human-source call may override the assignment.
	AssignedBy AssignmentSource `json:"assigned_by" db:"assigned_by"`
	// PreReviewAssigneeID/PreReviewAssigneeType stash the assignee that held the task
	// immediately before applyReviewAssignee reassigned it to a configured SetReviewer.
	// MoveTask restores them when the task bounces back out of review without an
	// explicit assignee_id, then clears the stash.
	PreReviewAssigneeID   *uuid.UUID    `json:"pre_review_assignee_id,omitempty" db:"pre_review_assignee_id"`
	PreReviewAssigneeType *AssigneeType `json:"pre_review_assignee_type,omitempty" db:"pre_review_assignee_type"`
	// PreReviewRestore is true only when a reviewer rotation put the stash there; the
	// bounce-out restore keys on it. The stash alone records the author on every review entry.
	PreReviewRestore bool `json:"-" db:"pre_review_restore"`
	// ReviewerID/ReviewerType hold the person or agent responsible for checking the
	// work — independent of AssigneeID, which is who does it. Nil means no reviewer
	// is set. Unlike AssigneeType, there's no "unassigned" sentinel: absence is nil.
	ReviewerID   *uuid.UUID    `json:"reviewer_id,omitempty" db:"reviewer_id"`
	ReviewerType *AssigneeType `json:"reviewer_type,omitempty" db:"reviewer_type"`
	Priority     Priority      `json:"priority" db:"priority"`
	ParentTaskID *uuid.UUID    `json:"parent_task_id" db:"parent_task_id"`
	Position     float64       `json:"position" db:"position"`
	DueDate      *time.Time    `json:"due_date" db:"due_date"`
	// StartAfter is the "not-before" counterpart to DueDate (a deadline): a
	// fiddler/dispatcher lane skips feeding this task while StartAfter is in
	// the future, on ANY status. DueDate keeps its own separate meaning
	// (a backlog wake-alarm on backlog, a deadline elsewhere) — the two used
	// to collide on one field, which froze live todo/in_progress work when a
	// due_date-based backfill ran.
	StartAfter *time.Time `json:"start_after" db:"start_after"`
	// StartAfterOrigin says who set StartAfter and on what grounds
	// (StartAfterHumanExplicit / AgentEvidence / LegacyUnknown); nil with it.
	// StartAfterReceiptID is the immutable receipt of the current date.
	StartAfterOrigin    *string    `json:"start_after_origin,omitempty" db:"start_after_origin"`
	StartAfterReceiptID *uuid.UUID `json:"start_after_receipt_id,omitempty" db:"start_after_receipt_id"`
	// StartAfterSet is the receipt a start_after write must leave next to it
	// (a new date, or a person's clear), filled by the service validator; never
	// read from or sent to a client.
	StartAfterSet *StartAfterReceipt `json:"-" db:"-"`
	// StartAfterWrite is the start_after change a request asked for (raw
	// value, claimed origin, evidence); nil when the request did not touch it.
	StartAfterWrite *StartAfterWrite `json:"-" db:"-"`
	EstimatedHours  *float64         `json:"estimated_hours" db:"estimated_hours"`
	CustomFields    json.RawMessage  `json:"custom_fields" db:"custom_fields"`
	Labels          pq.StringArray   `json:"labels" db:"labels"`
	ThreadID        *string          `json:"thread_id,omitempty" db:"thread_id"`
	CreatedBy       uuid.UUID        `json:"created_by" db:"created_by"`
	CreatedByType   ActorType        `json:"created_by_type" db:"created_by_type"`
	CreatedAt       time.Time        `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at" db:"updated_at"`
	CompletedAt     *time.Time       `json:"completed_at" db:"completed_at"`

	// Recurring series fields — populated when the task is an instance of a recurring schedule.
	RecurringScheduleID     *uuid.UUID `json:"recurring_schedule_id,omitempty" db:"recurring_schedule_id"`
	RecurringInstanceNumber *int       `json:"recurring_instance_number,omitempty" db:"recurring_instance_number"`

	DelegationLevel DelegationLevel `json:"delegation_level" db:"delegation_level"`
	// HumanGate is a sticky flag set when human sign-off is required.
	// Once set, only a human actor may move the task to backlog/done/cancelled.
	HumanGate bool `json:"human_gate" db:"human_gate"`
	// HumanGateClass classifies the current (or most recently armed) human_gate as
	// hard (never timed out) or soft (timeout-eligible). Read-only here — written only
	// through TaskRepository.SetHumanGate/.SetHumanGateClass, never through Update().
	// See domain.HumanGateClass.
	HumanGateClass HumanGateClass `json:"human_gate_class" db:"human_gate_class"`
	// HumanGateArmedAt is when human_gate was last flipped false->true, or nil if never
	// armed. Read-only here for the same reason as HumanGateClass above.
	HumanGateArmedAt *time.Time `json:"human_gate_armed_at,omitempty" db:"human_gate_armed_at"`
	// GateAuthor / GateAuthorType / GateReason / RecommendedDefault / GateDeadline
	// carry the rest of the "waiting on a human" answer on the TASK, so a client's
	// is_human_gated collapses to reading HumanGate instead of re-deriving it from
	// comment text (the fleet had 21 such re-derivations, and the
	// phantom-gate class an internal ticket came from one driver reading another's boilerplate).
	//
	// All five are read-only here for the same reason as HumanGateClass: they are
	// written only through TaskRepository.ArmHumanGate/.SetHumanGate, never Update().
	// GateAuthor is nil only for a gate raw-armed via PATCH/UI; ArmHumanGate rejects a
	// nil author with 422.
	GateAuthor     *uuid.UUID `json:"gate_author,omitempty" db:"gate_author"`
	GateAuthorType *ActorType `json:"gate_author_type,omitempty" db:"gate_author_type"`
	GateReason     *string    `json:"gate_reason,omitempty" db:"gate_reason"`
	// RecommendedDefault is what the gate's author will do if nobody answers. Consumed
	// by the default-on-timeout sweep; nil means the gate can only
	// ever be resolved by a human answering it.
	RecommendedDefault *string `json:"recommended_default,omitempty" db:"recommended_default"`
	// GateDeadline is when RecommendedDefault applies. Nil means no deadline — which
	// the sweep must read as "out of scope", never as "already expired".
	GateDeadline *time.Time `json:"gate_deadline,omitempty" db:"gate_deadline"`
	// IsShipped marks the task as terminally shipped. Once set, MoveTask to any
	// non-done category returns 422. Cleared only by an explicit PATCH /tasks/:id/unship.
	IsShipped bool `json:"is_shipped" db:"is_shipped"`
	// CompletionSignal is set by an agent to indicate "agent-side work is done"
	// without changing the task status. For supervised/review tasks this surfaces
	// to the owner (via review-verify-driver) as "ready to close"; owner still moves to done.
	CompletionSignal bool `json:"completion_signal" db:"completion_signal"`
	// StatusChangedAt records when the task last changed status. Used to measure
	// time-in-status for Prometheus histograms. Not exposed in the JSON API.
	StatusChangedAt *time.Time `json:"-" db:"status_changed_at"`

	// DodChecks holds the per-gate check state reported by external callers via PATCH /dod-check.
	// Keys are gate names matching the project's dod_gates config.
	DodChecks DodChecks `json:"dod_checks" db:"dod_checks"`

	// Checkout fields — set when an agent has an exclusive application-level lock on the task.
	CheckedOutBy       *uuid.UUID `json:"checked_out_by,omitempty" db:"checked_out_by"`
	CheckoutToken      *uuid.UUID `json:"checkout_token,omitempty" db:"checkout_token"`
	CheckoutExpires    *time.Time `json:"checkout_expires,omitempty" db:"checkout_expires"`
	CheckoutAcquiredAt *time.Time `json:"checkout_acquired_at,omitempty" db:"checkout_acquired_at"`
	CheckoutSessionID  *uuid.UUID `json:"checkout_session_id,omitempty" db:"checkout_session_id"`
	CheckoutRequestID  *uuid.UUID `json:"checkout_request_id,omitempty" db:"checkout_request_id"`
	CheckoutGeneration int64      `json:"checkout_generation" db:"checkout_generation"`

	// Computed fields — populated by enriched list/get queries, not stored columns.
	SubtaskCount int `json:"subtask_count"`
	// OpenSubtaskCount counts subtasks whose status category is not done/cancelled.
	OpenSubtaskCount int `json:"open_subtask_count"`
	// DependencyCount counts `blocks` edges this task waits on (it is the dependent
	// side); OpenDependencyCount those whose blocker is not done/cancelled.
	DependencyCount     int     `json:"dependency_count"`
	OpenDependencyCount int     `json:"open_dependency_count"`
	AssigneeName        *string `json:"assignee_name,omitempty"`
	ReviewerName        *string `json:"reviewer_name,omitempty"`
	CreatedByName       *string `json:"created_by_name,omitempty"`
	ArtifactCount       int     `json:"artifact_count"`
	VCSLinkCount        int     `json:"vcs_link_count"`
	// AcceptanceMissing is true when the task has subtasks, all of them are
	// done or cancelled, and some pr link (own or a child's) has no recorded
	// acceptance. Links recorded as the subject of a review (role=review) are
	// not counted: they are not the task's own deliverable. A signal only: nothing moves on it.
	AcceptanceMissing bool `json:"acceptance_missing"`
	// VCSPipelineStatus is the latest GitLab pipeline state across the task's
	// links (nil when none reported) — the board card badge reads it.
	VCSPipelineStatus *string `json:"vcs_pipeline_status"`
	// VCSProviders: distinct providers of the task's VCS links (github, gitlab).
	VCSProviders []string `json:"vcs_providers,omitempty"`
	// URL is the canonical short deep-link, e.g. https://mesh.example.invalid/t/<id>.
	// Populated by HTTP handlers from request scheme+host. Empty in non-HTTP contexts.
	URL string `json:"url,omitempty"`
	// HumanGateInfo surfaces WHO currently owns a live human_gate ask and
	// whether they can clear it themselves — never
	// persisted, populated only by GET handlers when HumanGate is true, same
	// pattern as URL above.
	HumanGateInfo *HumanGateInfo `json:"human_gate_info,omitempty"`
	// StatusCategory is the category of StatusID, resolved by the single-task
	// GET handlers (by UUID and by short ID) — never persisted, same pattern as
	// HumanGateInfo. Without it a client that walks a dependency/WAIT chain over
	// REST sees only an opaque status_id and cannot tell a live blocker from a
	// closed one (the runner's blocking-path diagnostic reported
	// "status unknown" for every live card). Empty (omitted) when the lookup fails.
	StatusCategory StatusCategory `json:"status_category,omitempty" db:"-"`
	// FalseOpen surfaces the "false-open" graph signal (sibling
	// of an internal ticket which sat 80 days in urgent although every subtask had been
	// closed since June): priority and created_at describe the CARD, not
	// whether the WORK under it is still moving, and Mesh already has the
	// graph data to say so. Populated only for parent tasks (SubtaskCount > 0)
	// whose own status is still open, on every enriched list/get query — same
	// computed-field mechanism as SubtaskCount itself, not a separate fetch.
	FalseOpen *FalseOpenSignal `json:"false_open,omitempty"`
	// RuntimeState is the card's operational state (working/waiting/queued/stopped),
	// orthogonal to the Mesh status. Effective value: the stored one, else `working`
	// derived from a live checkout (see ResolveRuntimeState). Never written through
	// Update() — only PUT/DELETE /tasks/:id/runtime-state.
	RuntimeState *RuntimeState `json:"runtime_state,omitempty" db:"-"`
	// HasActiveWait is true while the assignee has a declared wait in force on
	// this card (an unresolved task_waits row; see activeTaskWaitSQL in the
	// postgres repo). Filled only by queries that select the computed columns.
	HasActiveWait bool `json:"-" db:"-"`
}

// FalseOpenSignal reports whether an open umbrella's own content is stale
// relative to its subtasks. Two mutually exclusive flags on purpose, not one
// merged bool: an internal ticket's review found that a single "false-open" flag
// built to also catch an internal ticket (which has one still-open BACKLOG child,
// c0afa1c5) would equally catch umbrellas that are correctly blocked on a
// parked dependency — the exact opposite failure the fleet had already
// separately catalogued ("correctly-blocked-not-neglected").
// Blending the two populations would make the signal as untrustworthy as the
// priority field it's meant to replace.
type FalseOpenSignal struct {
	// AllChildrenClosed: every subtask is done/cancelled (StaleDays >=
	// FalseOpenStaleDays). Content is provably finished — the strong signal,
	// safe to show as "this umbrella can probably be re-triaged".
	AllChildrenClosed bool `json:"all_children_closed"`
	// OnlyParkedChildrenLeft: at least one subtask is still open, and every
	// open subtask sits in backlog — none todo/in_progress/review/triage
	// (StaleDays >= FalseOpenStaleDays). Weaker: content exists, it just
	// isn't moving. This is the bucket an internal ticket belongs to (blocked on
	// backlog child c0afa1c5), never AllChildrenClosed.
	OnlyParkedChildrenLeft bool `json:"only_parked_children_left"`
	// OpenChildrenCount is how many subtasks are still in a non-terminal
	// status right now (any category other than done/cancelled).
	OpenChildrenCount int `json:"open_children_count"`
	// StaleDays is days since the umbrella's own last activity: the newer of
	// its updated_at and its most recent comment's created_at. Both flags
	// above require StaleDays >= FalseOpenStaleDays to fire — a parent whose
	// children just closed minutes ago is not yet a signal, it's a card that
	// hasn't caught up.
	StaleDays int `json:"stale_days"`
}

// HumanGateInfo exposes, read-only, the ownership service.commentService
// already computes internally to decide whether a human_gate withdrawal
// comment may clear the flag
// found that this was never surfaced anywhere: a live measurement showed 46
// of 47 gated tasks HAD a clearable owner, but nothing ever told them so.
//
// This does not change who CAN clear a gate — it only reports what the
// existing rule already decides. ClearableByOwner/ReasonIfNot mirror what
// would happen if OwnerAgentID posted a withdrawal negator RIGHT NOW:
//   - no live marker at all           → gated but no owner, ReasonIfNot="no_live_marker"
//   - owner exists, can clear instantly → ClearableByOwner=true, ReasonIfNot=""
//   - owner exists, but the 30-minute reaffirm-gap (minReaffirmToWithdrawalGap)
//     hasn't elapsed yet — either because ownership transferred to a
//     different agent (ReasonIfNot="reaffirm_pending") or because the gate
//     was raw-armed via PATCH/UI before this marker existed
//     (ReasonIfNot="raw_armed") — → ClearableByOwner=false; it becomes true
//     once real time passes, with no further action needed.
//   - no live marker, but the task row records a gate_author that is an AGENT
//     (an API arm) → that agent owns it, ClearableByOwner=true,
//     and ClearPath="clear_endpoint" because the withdrawal-comment door does
//     not open for this shape — see ClearPath.
type HumanGateInfo struct {
	Gated            bool       `json:"gated"`
	OwnerAgentID     *uuid.UUID `json:"owner_agent_id,omitempty"`
	OwnerName        string     `json:"owner_name,omitempty"`
	MarkerCommentID  *uuid.UUID `json:"marker_comment_id,omitempty"`
	MarkerCreatedAt  *time.Time `json:"marker_created_at,omitempty"`
	ClearableByOwner bool       `json:"clearable_by_owner"`
	ReasonIfNot      string     `json:"reason_if_not,omitempty"`
	// ClearPath names WHICH door opens for OwnerAgentID, and exists because
	// there are now two of them that are not interchangeable.
	// Empty whenever ClearableByOwner is false — there is no door to name.
	//
	// Reporting ClearableByOwner=true without saying which path applies would
	// re-create, for a new shape, the exact failure this whole area keeps
	// producing: the owner of an API-armed gate would follow the refusal
	// message's advice, post a negator comment, get NO error and NO release
	// (releaseHumanGateOnWithdrawal returns early unless the comment scan
	// found a marker), and conclude the gate is unclearable — the silent
	// no-op that has cost the fleet a gate at least five times.
	ClearPath HumanGateClearPath `json:"clear_path,omitempty"`

	// DecisionPending is true when the ask's ADDRESSEE (a human user, or the agent
	// named by the live marker itself) has answered after the live marker and the
	// owner has not yet acted on it. It is the one fact that admits a gated owner
	// to a single bounded turn: read the answer, then withdraw (or continue).
	// It never clears anything and never widens who may clear: a non-addressee
	// comment, a quote, a service comment or a comment older than the live marker
	// leaves it false.
	DecisionPending bool `json:"decision_pending"`
	// DecisionCommentID identifies the answer DecisionPending refers to. A caller
	// that has already acted on this id must not act on it again (repeat event).
	DecisionCommentID *uuid.UUID `json:"decision_comment_id,omitempty"`
	// DecisionAuthorName names who answered.
	DecisionAuthorName string `json:"decision_author_name,omitempty"`
	// NextAction is the one verifiable step for the caller, in words a receipt can
	// show: it differs for owner / non-owner / stale so "gate cleared" is never
	// claimed from a comment alone.
	NextAction string `json:"next_action,omitempty"`
}

// HumanGateClearPath is the door open to a gate's owner. The two values are not
// alternatives to choose between: each shape of gate has exactly one.
type HumanGateClearPath string

const (
	// HumanGateClearPathWithdrawMarker — the gate was armed by a "❓ Blocking @user"
	// comment. Its author releases it by posting a NEW comment whose last paragraph
	// withdraws the ask. DELETE /tasks/:id/human-gate stays user-only for this shape:
	// an ask a human can see in the thread is withdrawn where it was raised.
	HumanGateClearPathWithdrawMarker HumanGateClearPath = "withdraw_marker"
	// HumanGateClearPathClearEndpoint — the gate was armed through the API by an agent
	// and carries no marker comment, so there is no ask in the thread TO withdraw and
	// the negator path is structurally unreachable. Its recorded gate_author releases it
	// with DELETE /tasks/:id/human-gate (MCP: clear_human_gate).
	HumanGateClearPathClearEndpoint HumanGateClearPath = "clear_endpoint"
)

// CheckoutInfo carries checkout state for API responses on GET task endpoints.
// If the task has no active checkout, the field is omitted (nil pointer in the response struct).
type CheckoutInfo struct {
	CheckedOutBy uuid.UUID `json:"checked_out_by"`
	AgentName    string    `json:"agent_name,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	IsExpired    bool      `json:"is_expired"`
}

// DependencyType represents the relationship between two tasks.
type DependencyType string

const (
	DependencyTypeBlocks    DependencyType = "blocks"
	DependencyTypeRelatesTo DependencyType = "relates_to"
	DependencyTypeIsChildOf DependencyType = "is_child_of"
)

// DodCheckStatus is the state of a single Definition-of-Done gate check.
type DodCheckStatus string

const (
	DodCheckPending DodCheckStatus = "pending"
	DodCheckPass    DodCheckStatus = "pass"
	DodCheckFail    DodCheckStatus = "fail"
)

// DodCheck holds the current state of a single named DoD gate as reported by an external caller.
type DodCheck struct {
	Status    DodCheckStatus `json:"status"`
	UpdatedAt time.Time      `json:"updated_at"`
	Reporter  string         `json:"reporter,omitempty"`
}

// DodChecks is a map from gate name to its current check state.
// Serialised as a JSONB column on the task; empty map = no checks reported.
type DodChecks map[string]DodCheck

// Scan implements sql.Scanner so sqlx can read a JSONB column directly into DodChecks.
func (d *DodChecks) Scan(src interface{}) error {
	if src == nil {
		*d = DodChecks{}
		return nil
	}
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		*d = DodChecks{}
		return nil
	}
	if err := json.Unmarshal(raw, d); err != nil {
		*d = DodChecks{}
	}
	return nil
}

// TaskDependency represents a dependency relationship between two tasks.
type TaskDependency struct {
	ID              uuid.UUID      `json:"id" db:"id"`
	TaskID          uuid.UUID      `json:"task_id" db:"task_id"`
	DependsOnTaskID uuid.UUID      `json:"depends_on_task_id" db:"depends_on_task_id"`
	DependencyType  DependencyType `json:"dependency_type" db:"dependency_type"`
	CreatedAt       time.Time      `json:"created_at" db:"created_at"`
	// Condition is what the edge waits for. task_done (the default) releases it
	// when the blocker is done/cancelled; any other condition is released by
	// evidence instead — see ConditionSatisfied.
	Condition      DependencyCondition `json:"condition" db:"condition"`
	EvidenceURL    *string             `json:"evidence_url,omitempty" db:"evidence_url"`
	ConditionMetAt *time.Time          `json:"condition_met_at,omitempty" db:"condition_met_at"`
	// Criterion is the text of what this edge waits for ("" = the condition
	// name). Evidence must name it. Generation counts changes of condition or
	// criterion: evidence is bound to the generation it was recorded for.
	Criterion  string `json:"criterion,omitempty" db:"criterion"`
	Generation int64  `json:"generation" db:"generation"`
	// EvidenceStatus separates trusted evidence (the only one that releases the
	// edge) from a bare link (unverified), a receipt the blocker does not show
	// yet (pending), a contradicting one (invalid) and a trusted one whose
	// subject moved on (revoked).
	EvidenceStatus      EvidenceStatus `json:"evidence_status" db:"evidence_status"`
	EvidenceReason      *string        `json:"evidence_reason,omitempty" db:"evidence_reason"`
	EvidenceHeadSHA     *string        `json:"evidence_head_sha,omitempty" db:"evidence_head_sha"`
	EvidenceEnvironment *string        `json:"evidence_environment,omitempty" db:"evidence_environment"`
	EvidenceLinkID      *uuid.UUID     `json:"evidence_link_id,omitempty" db:"evidence_link_id"`
	EvidenceActorID     *uuid.UUID     `json:"evidence_actor_id,omitempty" db:"evidence_actor_id"`
	// ConditionSatisfied is the full verdict "this edge no longer holds the
	// dependent", computed on read by DependencyReleasedSQL (the Go twin is
	// TaskDependency.Released): the evidence half OR the blocker's own state
	// for the condition. Always true for a non-blocks edge.
	ConditionSatisfied bool `json:"condition_satisfied" db:"condition_satisfied"`
	// ReleasedBy says what released a released blocks edge, computed on read
	// by DependencyReleasedBySQL (Go twin: TaskDependency.ReleasedByOf):
	// evidence, closure_without_evidence (an evidence-only condition released
	// only because the blocker closed) or target_state; "" while it holds.
	ReleasedBy string `json:"released_by,omitempty" db:"released_by"`
	// OwnerWaitID is the typed card wait that owns this edge (NULL: a person,
	// a lead or an older edge; nobody's to remove by owner). OwnerAgentID is
	// that wait's agent. Any change of the edge outside a typed wait clears it.
	OwnerWaitID  *uuid.UUID `json:"owner_wait_id,omitempty" db:"owner_wait_id"`
	OwnerAgentID *uuid.UUID `json:"owner_agent_id,omitempty" db:"owner_agent_id"`
	// Warning is set on the create response only (never stored): the blocker is
	// a monitor/umbrella/recurring card that normally never reaches done.
	Warning string `json:"warning,omitempty" db:"-"`
}

// DependencyCondition names what a `blocks` edge is waiting for.
type DependencyCondition string

const (
	DependencyConditionTaskDone          DependencyCondition = "task_done"
	DependencyConditionAccessReady       DependencyCondition = "access_ready"
	DependencyConditionContractReady     DependencyCondition = "contract_ready"
	DependencyConditionArtifactPublished DependencyCondition = "artifact_published"
	DependencyConditionShipped           DependencyCondition = "shipped"
	DependencyConditionDeployed          DependencyCondition = "deployed"
	DependencyConditionAccepted          DependencyCondition = "accepted"
)

// What released a blocks edge (TaskDependency.ReleasedBy, TaskWait.ReleasedBy).
const (
	// ReleasedByEvidence: trusted evidence on the edge released it.
	ReleasedByEvidence = "evidence"
	// ReleasedByClosureWithoutEvidence: an evidence-only condition
	// (access_ready, contract_ready, artifact_published) released only
	// because the blocker reached done or cancelled; the named result was
	// never recorded.
	ReleasedByClosureWithoutEvidence = "closure_without_evidence"
	// ReleasedByTargetState: the blocker's own state meets the condition
	// (task_done, shipped, deployed, accepted).
	ReleasedByTargetState = "target_state"
)

// Valid reports whether c is a known condition.
func (c DependencyCondition) Valid() bool {
	switch c {
	case DependencyConditionTaskDone, DependencyConditionAccessReady, DependencyConditionContractReady,
		DependencyConditionArtifactPublished, DependencyConditionShipped, DependencyConditionDeployed,
		DependencyConditionAccepted:
		return true
	}
	return false
}

// EvidenceSatisfied is the edge-level half of the satisfaction rule: a
// non-task_done condition, marked met, with evidence. It never looks at the
// blocker. SQL readers use DependencySatisfiedSQL, which must stay equivalent.
// Readers that decide "does this edge still hold the dependent" use Released.
func (d TaskDependency) EvidenceSatisfied() bool {
	return d.Condition != "" && d.Condition != DependencyConditionTaskDone &&
		d.EvidenceStatus == EvidenceTrusted &&
		d.ConditionMetAt != nil && d.EvidenceURL != nil && strings.TrimSpace(*d.EvidenceURL) != ""
}

// DependencySatisfiedSQL returns the SQL predicate equivalent to
// EvidenceSatisfied for the task_dependencies row aliased as alias. It is the
// evidence half only; DependencyReleasedSQL adds the blocker's own state.
func DependencySatisfiedSQL(alias string) string {
	return "(" + alias + ".condition <> 'task_done' AND " + alias + ".evidence_status = 'trusted' AND " + alias + ".condition_met_at IS NOT NULL AND COALESCE(btrim(" + alias + ".evidence_url), '') <> '')"
}

// BlockerState is what Released reads off the blocker task. Category is the
// category of the blocker's status ("" when unknown); IsShipped is tasks.is_shipped;
// HasDeployment is true when the blocker's change is on prod as a whole: at
// least one of its pr links records a deploy to the canonical prod environment
// (metadata.deployed with sha, at and environment "prod") and none of its other
// pr links is still on the way there (open or merged without a prod deploy).
// A closed (abandoned) link does not hold; neither does a review-subject or a
// relates_to link, which are not the card's work. A deploy to staging, an empty
// or an unknown environment does not count. "production" is stored as "prod"
// (NormalizeVCSEnvironment on write, migration 20261113100 for older rows), so
// it counts as prod. DeploymentReleasesSQL is the SQL form.
type BlockerState struct {
	Category      StatusCategory
	IsShipped     bool
	HasDeployment bool
}

// NeedsDeploymentLookup reports whether Released would read HasDeployment for
// this edge, so a caller can skip the vcs_links query for every other edge.
func (d TaskDependency) NeedsDeploymentLookup() bool {
	return d.DependencyType == DependencyTypeBlocks && d.Condition == DependencyConditionDeployed && !d.EvidenceSatisfied()
}

// Released is the single Go definition of "this edge no longer holds the
// dependent". DependencyReleasedSQL must stay equivalent.
//
//   - not a blocks edge: always released (it never holds anything);
//   - evidence (EvidenceSatisfied): released whatever the blocker is;
//   - shipped:  blocker is_shipped OR in done. Cancelled never.
//   - deployed: blocker is_shipped OR HasDeployment (a prod deploy recorded
//     and no other pr link of the blocker still open or merged-not-deployed).
//     Merged/done alone is not enough: that is the point of the condition.
//   - accepted: blocker in done. Cancelled never.
//   - task_done and the evidence-only conditions (access_ready, contract_ready,
//     artifact_published): blocker in done OR cancelled, the rule every edge
//     had before conditions existed.
func (d TaskDependency) Released(b BlockerState) bool {
	if d.DependencyType != DependencyTypeBlocks {
		return true
	}
	if d.EvidenceSatisfied() {
		return true
	}
	done := b.Category == StatusCategoryDone
	switch d.Condition {
	case DependencyConditionShipped:
		return b.IsShipped || done
	case DependencyConditionDeployed:
		return b.IsShipped || b.HasDeployment
	case DependencyConditionAccepted:
		return done
	default:
		return done || b.Category == StatusCategoryCancelled
	}
}

// ReleasedByOf says what released the edge for blocker state b
// (ReleasedBy* constants), "" while the edge still holds.
// DependencyReleasedBySQL must stay equivalent.
func (d TaskDependency) ReleasedByOf(b BlockerState) string {
	if d.DependencyType != DependencyTypeBlocks || !d.Released(b) {
		return ""
	}
	if d.EvidenceSatisfied() {
		return ReleasedByEvidence
	}
	if d.Condition.EvidenceOnly() {
		return ReleasedByClosureWithoutEvidence
	}
	return ReleasedByTargetState
}

// EvidenceOnly reports a condition only evidence meets by itself; the
// blocker's closure releases it as a fallback (access_ready, contract_ready,
// artifact_published).
func (c DependencyCondition) EvidenceOnly() bool {
	return c == DependencyConditionAccessReady || c == DependencyConditionContractReady ||
		c == DependencyConditionArtifactPublished
}

// DependencyReleasedSQL is the SQL twin of TaskDependency.Released for the
// task_dependencies row aliased edge, whose blocker is the tasks row aliased
// blocker with status category expression category (for example "bts.category").
// A NULL category (blocker or status missing) reads as not done.
// Every SQL reader that asks "is this blocker still holding" uses it instead of
// writing its own copy.
func DependencyReleasedSQL(edge, blocker, category string) string {
	deployed := DeploymentReleasesSQL(blocker + ".id")
	return "COALESCE(" + edge + ".dependency_type <> 'blocks' OR " + DependencySatisfiedSQL(edge) + " OR (CASE " + edge + ".condition" +
		" WHEN 'shipped' THEN (" + blocker + ".is_shipped OR " + category + " = 'done')" +
		" WHEN 'deployed' THEN (" + blocker + ".is_shipped OR " + deployed + ")" +
		" WHEN 'accepted' THEN " + category + " = 'done'" +
		" ELSE " + category + " IN ('done', 'cancelled') END), false)"
}

// DependencyReleasedBySQL is the SQL twin of TaskDependency.ReleasedByOf over
// the same aliases as DependencyReleasedSQL: an empty string while the edge holds.
func DependencyReleasedBySQL(edge, blocker, category string) string {
	return "(CASE WHEN " + edge + ".dependency_type <> 'blocks' OR NOT " + DependencyReleasedSQL(edge, blocker, category) + " THEN ''" +
		" WHEN COALESCE(" + DependencySatisfiedSQL(edge) + ", false) THEN '" + ReleasedByEvidence + "'" +
		" WHEN " + edge + ".condition IN ('" + string(DependencyConditionAccessReady) + "', '" + string(DependencyConditionContractReady) +
		"', '" + string(DependencyConditionArtifactPublished) + "') THEN '" + ReleasedByClosureWithoutEvidence + "'" +
		" ELSE '" + ReleasedByTargetState + "' END)"
}

// DeploymentReleasesSQL is the SQL form of BlockerState.HasDeployment for the
// blocker task whose id is the SQL expression taskID: a pr link of it records a
// prod deploy, and no other pr link of it is still open or merged without one.
// Only the card's own work counts: review-subject and relates_to links neither
// release nor hold, and a closed (abandoned) link does not hold. A link with no
// recorded status reads as open. DependencyReleasedSQL and the batch Go reader
// TaskDependencyRepo.DeployedTasks both use it.
func DeploymentReleasesSQL(taskID string) string {
	own := func(a string) string {
		return a + ".task_id = " + taskID + " AND " + a + ".link_type = 'pr'" +
			" AND COALESCE(" + a + ".metadata->>'role', '') <> '" + VCSLinkRoleReview + "'" +
			" AND COALESCE(" + a + ".metadata->>'relation', '') <> '" + VCSLinkRelationRelatesTo + "'"
	}
	onProd := func(a string) string {
		return "(COALESCE(" + a + ".metadata->'deployed'->>'sha', '') <> '' AND " + a + ".metadata->'deployed'->>'at' IS NOT NULL" +
			" AND " + a + ".metadata->'deployed'->>'environment' = '" + VCSEnvProd + "')"
	}
	return "(EXISTS (SELECT 1 FROM vcs_links dv WHERE " + own("dv") + " AND " + onProd("dv") + ")" +
		" AND NOT EXISTS (SELECT 1 FROM vcs_links dh WHERE " + own("dh") +
		" AND COALESCE(dh.status, '') <> '" + string(VCSLinkStatusClosed) + "' AND NOT " + onProd("dh") + "))"
}

// EnrichedTaskDependency is a TaskDependency joined with the OTHER task in the
// edge (title + status), so a client can render a name instead of the bare
// UUID that used to be all the Dependencies tab had to show. RelatedTask* are
// nil when that task no longer exists (e.g. hard-deleted) — the edge itself is
// still returned rather than silently dropped.
type EnrichedTaskDependency struct {
	TaskDependency
	RelatedTaskTitle    *string    `json:"related_task_title,omitempty"`
	RelatedTaskStatusID *uuid.UUID `json:"related_task_status_id,omitempty"`
}
