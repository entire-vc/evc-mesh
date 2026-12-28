package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// TaskConflict reports the current state after a conditional write lost.
type TaskConflict struct {
	CurrentVersion   int64     `json:"current_version"`
	CurrentStatusID  uuid.UUID `json:"current_status_id"`
	CurrentUpdatedAt time.Time `json:"current_updated_at"`
	// CurrentAssigneeID is nil for an unassigned task.
	CurrentAssigneeID *uuid.UUID `json:"current_assignee_id"`
}

func (e *TaskConflict) Error() string {
	return fmt.Sprintf("cas_conflict: current task version %d", e.CurrentVersion)
}

// ReaperExpectation is internal, never accepted from a request body.
type ReaperExpectation struct {
	Mode       string
	Generation int64
	Token      *uuid.UUID
	ExpiresAt  *time.Time
	QuietGrace time.Duration
}

var (
	ErrAssignmentBlocked = errors.New("assignment_blocked")
	ErrAssignmentExpired = errors.New("assignment_expired")
)

// RuleAssignmentGuard requires clear dependencies, no blocking wait and a live deadline
// even on a retry that would leave the assignee unchanged.
type RuleAssignmentGuard struct {
	Deadline  time.Time
	CheckOnly bool
}

// TaskTransition updates only transition-owned fields. A reaper alarm and lease
// release, when requested, are committed with the status and assignment.
type TaskTransition struct {
	RuleAssignment  *RuleAssignmentGuard
	Audit           *TransitionAudit
	AssignedBy      *AssignmentSource
	ReleaseCheckout bool
	// CheckoutStage marks the new status as set by checkout auto-progression:
	// the only stage the lease reaper may later take back (see
	// tasks.checkout_stage_status_id).
	CheckoutStage     bool
	ExpectedVersion   int64
	ExpectedStatusID  *uuid.UUID
	ExpectedUpdatedAt *time.Time
	// ExpectedAssigneeID: uuid.Nil expects an unassigned task.
	ExpectedAssigneeID *uuid.UUID
	Reaper             *ReaperExpectation
	AlarmDue           *time.Time
	AlarmLabels        []string
	// Automatic moves must leave registered WAITs to their atomic consumer.
	DisallowParkedWait bool
	// Finish carries finish_task's writes into this transition's transaction:
	// labels and result_kind on the row, refused when another agent holds the
	// checkout, then the closing comment, the cancelled wait and the outcome.
	Finish *TaskFinish
	// Fence is the caller's checkout/input_revision precondition, checked
	// under the row lock before the UPDATE; refused, nothing is written.
	Fence *ResultFence
}
