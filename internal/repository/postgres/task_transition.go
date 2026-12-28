package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func (r *TaskRepo) taskConflict(ctx context.Context, id uuid.UUID) error {
	current, err := r.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if current == nil {
		return apierror.NotFound("Task")
	}
	return &domain.TaskConflict{CurrentVersion: current.Version, CurrentStatusID: current.StatusID, CurrentUpdatedAt: current.UpdatedAt, CurrentAssigneeID: current.AssigneeID}
}

// alarmLabelsSet is UpdateTransition's labels assignment; finish_task swaps it
// for its own value.
const alarmLabelsSet = `labels=CASE WHEN $14::timestamptz IS NULL THEN labels ELSE $15 END`

// UpdateTransition performs the decision and its assignment/alarm/lease effects
// at one SQL linearization point. It never copies title, gates or other fields
// from the caller's snapshot. All legacy writes also invalidate task.version.
func (r *TaskRepo) UpdateTransition(ctx context.Context, task *domain.Task, input domain.TaskTransition) error {
	var requiresMeshArtifact bool
	if input.Finish != nil && input.Finish.Prechange != nil {
		var err error
		requiresMeshArtifact, err = r.prechangeManifestRequired(ctx, task.ID, input.Finish.Prechange.PrechangeProof)
		if err != nil {
			return err
		}
	}
	var queryer sqlx.QueryerContext = r.db
	var tx *sqlx.Tx
	var lockedConflict *domain.TaskConflict
	if input.Finish != nil && input.AlarmDue != nil {
		return fmt.Errorf("a finish cannot also arm a park alarm")
	}
	if input.DisallowParkedWait || input.Audit != nil || input.Finish != nil || input.Fence != nil || input.RuleAssignment != nil {
		var err error
		tx, err = r.db.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := checkResultFenceTx(ctx, tx, input.Fence); err != nil {
			return err
		}
		if guard := input.RuleAssignment; guard != nil {
			if err := checkRuleAssignment(ctx, tx, task.ID, input); err != nil || guard.CheckOnly {
				return err
			}
		}
		if input.DisallowParkedWait {
			// Registration holds this same row lock but does not advance task.version.
			// Read the registration only AFTER locking: an UPDATE NOT EXISTS alone
			// can retain a snapshot from before a concurrent registration committed.
			current, lockErr := lockParkedTask(ctx, tx, task.ID)
			if lockErr != nil {
				return lockErr
			}
			lockedConflict = &domain.TaskConflict{CurrentVersion: current.Version, CurrentStatusID: current.StatusID, CurrentUpdatedAt: current.UpdatedAt, CurrentAssigneeID: current.AssigneeID}
			var registered bool
			if err := tx.GetContext(ctx, &registered, `SELECT EXISTS(SELECT 1 FROM parked_waits WHERE task_id=$1 AND release_id IS NULL)`, task.ID); err != nil {
				return err
			}
			if registered {
				return lockedConflict
			}
		}

		queryer = tx
	}
	q := `UPDATE tasks t SET status_id=$2, position=$3, completed_at=$4,
 status_changed_at=$5, assignee_id=$6, assignee_type=$7,
 pre_review_assignee_id=$8, pre_review_assignee_type=$9, pre_review_restore=` + strconv.FormatBool(task.PreReviewRestore) + `, updated_at=$10,
 due_date=CASE WHEN $14::timestamptz IS NULL THEN due_date ELSE $14 END,
 ` + alarmLabelsSet
	args := []any{task.ID, task.StatusID, task.Position, task.CompletedAt, task.StatusChangedAt,
		task.AssigneeID, task.AssigneeType, task.PreReviewAssigneeID, task.PreReviewAssigneeType,
		task.UpdatedAt, input.ExpectedVersion, input.ExpectedStatusID, input.ExpectedUpdatedAt, input.AlarmDue, pq.Array(input.AlarmLabels)}
	if input.ReleaseCheckout || (input.Reaper != nil && input.Reaper.Mode == "expired") {
		q += `, checked_out_by=NULL,checkout_token=NULL,checkout_expires=NULL,checkout_acquired_at=NULL`
		// Terminal release retains the session/request replay tombstone owned by
		// checkout API A; the established expired-reaper path clears its old scope.
		if !input.ReleaseCheckout {
			q += `,checkout_session_id=NULL,checkout_request_id=NULL`
		}
	}
	// The checkout stage marker follows the status: set to the new status by
	// checkout auto-progression, otherwise left on the old one, which the
	// tasks_checkout_stage_guard trigger then clears on any status change.
	if input.CheckoutStage {
		q += `, checkout_stage_status_id=$2`
	}
	q += ` WHERE t.id=$1 AND t.deleted_at IS NULL AND t.version=$11
 AND ($12::uuid IS NULL OR t.status_id=$12)
 AND ($13::timestamptz IS NULL OR t.updated_at=$13)`
	if g := input.Reaper; g != nil {
		// Only a stage the checkout itself set is the reaper's to take back; a
		// manual or business stage keeps its status whatever the lease does.
		q += ` AND NOT t.human_gate AND NOT t.is_shipped AND t.checkout_stage_status_id=t.status_id
 AND t.status_id IN (SELECT id FROM task_statuses WHERE category='in_progress')`
		switch g.Mode {
		case "expired":
			q += ` AND t.checkout_generation=$16 AND t.checkout_token IS NOT DISTINCT FROM $17::uuid
 AND t.checkout_expires=$18 AND t.checkout_expires<clock_timestamp()`
			args = append(args, g.Generation, g.Token, g.ExpiresAt)
		case "unleased":
			if g.QuietGrace <= 0 {
				return fmt.Errorf("reaper quiet grace must be positive")
			}
			q += ` AND t.checked_out_by IS NULL AND t.checkout_token IS NULL AND t.checkout_expires IS NULL
 AND GREATEST(t.updated_at,
 COALESCE((SELECT max(created_at) FROM comments WHERE task_id=t.id),t.updated_at),
 COALESCE((SELECT max(created_at) FROM artifacts WHERE task_id=t.id),t.updated_at),
 COALESCE((SELECT max(created_at) FROM vcs_links WHERE task_id=t.id),t.updated_at)) < clock_timestamp()-$16::interval`
			args = append(args, fmt.Sprintf("%f seconds", g.QuietGrace.Seconds()))
		default:
			return fmt.Errorf("unknown reaper mode %q", g.Mode)
		}
	}
	if input.ExpectedAssigneeID != nil {
		// Appended after the reaper predicates, which use fixed placeholders.
		// Redundant with t.version for a fresh read, but keeps the caller's
		// expectation in the statement itself; uuid.Nil expects unassigned.
		args = append(args, *input.ExpectedAssigneeID)
		q += fmt.Sprintf(` AND t.assignee_id IS NOT DISTINCT FROM NULLIF($%d::uuid,'00000000-0000-0000-0000-000000000000'::uuid)`, len(args))
	}
	if input.AssignedBy != nil {
		args = append(args, *input.AssignedBy)
		// This SET clause is appended before WHERE, including reaper predicates.
		where := strings.Index(q, " WHERE t.id=")
		q = q[:where] + fmt.Sprintf(", assigned_by=$%d", len(args)) + q[where:]
	}
	if f := input.Finish; f != nil {
		// The base statement already assigns labels from $15 (the alarm CASE,
		// refused together with Finish above): $15 carries the finish labels
		// instead, since a second SET of one column is an error.
		args[14] = pq.Array(f.Labels)
		q = strings.Replace(q, alarmLabelsSet, "labels=$15::text[]", 1)
		args = append(args, f.ResultKind)
		where := strings.Index(q, " WHERE t.id=")
		q = q[:where] + fmt.Sprintf(", result_kind=$%d", len(args)) + q[where:]
		args = append(args, f.Caller)
		q += fmt.Sprintf(` AND (t.checked_out_by IS NULL OR t.checked_out_by=$%d OR t.checkout_expires<clock_timestamp())`, len(args))
	}
	if guard := input.RuleAssignment; guard != nil {
		args = append(args, guard.Deadline)
		q += fmt.Sprintf(` AND clock_timestamp() < $%d::timestamptz`, len(args))
	}
	q += ` RETURNING version,checked_out_by,checkout_token,checkout_expires,checkout_acquired_at,checkout_session_id,checkout_request_id,checkout_generation,false AS changed`
	var result struct {
		domain.CheckoutLease
		Version int64 `db:"version"`
	}
	if err := sqlx.GetContext(ctx, queryer, &result, q, args...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// checkRuleAssignment already matched the CAS under the row lock.
			if input.RuleAssignment != nil {
				return domain.ErrAssignmentExpired
			}
			// The locked row is authoritative and cannot change until rollback.
			// Do not request another pool connection while holding this one.
			if lockedConflict != nil {
				return lockedConflict
			}
			if tx != nil {
				var current struct {
					Version    int64      `db:"version"`
					StatusID   uuid.UUID  `db:"status_id"`
					UpdatedAt  time.Time  `db:"updated_at"`
					AssigneeID *uuid.UUID `db:"assignee_id"`
				}
				if readErr := tx.GetContext(ctx, &current, `SELECT version,status_id,updated_at,assignee_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`, task.ID); errors.Is(readErr, sql.ErrNoRows) {
					return apierror.NotFound("Task")
				} else if readErr != nil {
					return readErr
				}
				return &domain.TaskConflict{CurrentVersion: current.Version, CurrentStatusID: current.StatusID, CurrentUpdatedAt: current.UpdatedAt, CurrentAssigneeID: current.AssigneeID}
			}
			return r.taskConflict(ctx, task.ID)
		}
		return err
	}
	if input.Finish != nil {
		if input.Finish.Prechange != nil {
			if err := validatePrechangeReview(ctx, tx, task, input.Finish.Prechange, requiresMeshArtifact); err != nil {
				return err
			}
		}
		if err := writeTaskFinish(ctx, tx, task.ID, input.Finish); err != nil {
			return err
		}
	}
	if input.Audit != nil {
		if err := writeTransitionAudit(ctx, tx, task, input.ExpectedVersion, result.Version, input.Audit); err != nil {
			return err
		}
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	task.Version = result.Version
	if input.Finish != nil {
		task.Labels = input.Finish.Labels
	}
	if input.AlarmDue != nil {
		task.DueDate, task.Labels = input.AlarmDue, input.AlarmLabels
	}
	lease := result.CheckoutLease
	task.CheckedOutBy, task.CheckoutToken, task.CheckoutExpires, task.CheckoutAcquiredAt = lease.Holder, lease.Token, lease.ExpiresAt, lease.AcquiredAt
	task.CheckoutSessionID, task.CheckoutRequestID, task.CheckoutGeneration = lease.SessionID, lease.RequestID, lease.Generation
	return nil
}

// Lock in graph-writer order. A separate statement after both waits sees
// committed edges, and the UPDATE cannot evaluate its clock before a row wait.
func checkRuleAssignment(ctx context.Context, tx *sqlx.Tx, id uuid.UUID, input domain.TaskTransition) error {
	if _, err := tx.ExecContext(ctx, `SELECT completion_graph_lock(p.workspace_id)
		FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1`, id); err != nil {
		return err
	}
	current, err := lockParkedTask(ctx, tx, id)
	if err != nil {
		return err
	}
	if current.Version != input.ExpectedVersion || (input.ExpectedUpdatedAt != nil && !current.UpdatedAt.Equal(*input.ExpectedUpdatedAt)) {
		return &domain.TaskConflict{CurrentVersion: current.Version, CurrentStatusID: current.StatusID,
			CurrentUpdatedAt: current.UpdatedAt, CurrentAssigneeID: current.AssigneeID}
	}
	// PUT runtime-state leaves both CAS fields intact. Use the state read
	// under FOR UPDATE, including on retries that would skip the UPDATE.
	if state := current.RuntimeState; state != nil && state.Kind == domain.RuntimeKindWaiting {
		// Match review_router.awaiting_reviewer. Only the router's own
		// handoff marker can be cleared by assigning a reviewer.
		if state.Ref != nil || state.Until != nil || state.Reason == nil ||
			*state.Reason != "Ожидает назначения независимого ревьюера" {
			return domain.ErrAssignmentBlocked
		}
		var review bool
		if err := tx.GetContext(ctx, &review, `SELECT category='review' FROM task_statuses WHERE id=$1`, current.StatusID); err != nil {
			return err
		}
		if !review {
			return domain.ErrAssignmentBlocked
		}
	}
	var blocked bool
	q := `SELECT EXISTS (SELECT 1 FROM ` + taskDependencyFrom +
		` WHERE d.task_id=$1 AND d.dependency_type='blocks' AND NOT ` + domain.DependencyReleasedSQL("d", "bt", "bts.category") + `) `
	if err := tx.GetContext(ctx, &blocked, q, id); err != nil {
		return err
	}
	if blocked {
		return domain.ErrAssignmentBlocked
	}
	if input.RuleAssignment.CheckOnly {
		var valid bool
		if err := tx.GetContext(ctx, &valid, `SELECT clock_timestamp() < $1::timestamptz`, input.RuleAssignment.Deadline); err != nil {
			return err
		}
		if !valid {
			return domain.ErrAssignmentExpired
		}
	}
	return nil
}
