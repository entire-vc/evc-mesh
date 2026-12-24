package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const opsPrechangeAssignmentCols = "task_id,owner_id,reviewer_id,profile_ref,request_id,generation,expires_at"

type runtimeOpsPrechangeSource struct {
	OwnerID       uuid.NullUUID `db:"assignee_id"`
	StatusID      uuid.UUID     `db:"status_id"`
	HumanGate     bool          `db:"human_gate"`
	InputRevision int64         `db:"input_revision"`
}

// runtimeOpsPrechangeTask locks the source facts for admission without taking
// its checkout. The request namespace is separate from task checkout requests.
func runtimeOpsPrechangeTask(ctx context.Context, tx *sqlx.Tx, receiver, task, request uuid.UUID) (runtimeOpsPrechangeSource, error) {
	var source runtimeOpsPrechangeSource
	err := tx.GetContext(ctx, &source, `SELECT t.assignee_id,t.status_id,t.human_gate,t.input_revision
 FROM tasks t JOIN projects p ON p.id=t.project_id
 JOIN task_statuses s ON s.id=t.status_id AND s.project_id=t.project_id
 WHERE t.id=$1 AND p.workspace_id=$2 AND t.deleted_at IS NULL
 AND t.assignee_type='agent' AND t.completed_at IS NULL AND NOT t.completion_signal
 AND s.category IN ('todo','in_progress') AND 'kind:ops'=ANY(t.labels) AND NOT 'hold'=ANY(t.labels)
 AND t.checkout_request_id IS DISTINCT FROM $3
 FOR SHARE OF t,s`, task, receiver, request)
	if errors.Is(err, sql.ErrNoRows) {
		err = runtimeReservationErr(http.StatusConflict, "ops_prechange_source_unavailable")
	}
	return source, err
}

// AssignOpsPrechange authorizes one reviewer attempt on behalf of the current
// source owner. No checkout or runtime capacity is allocated in this operation.
func (r *RuntimeRepo) AssignOpsPrechange(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, in domain.RuntimeOpsPrechangeInput) (*domain.RuntimeOpsPrechangeAssignment, error) {
	if !in.Valid() {
		return nil, apierror.BadRequest("invalid ops-prechange assignment")
	}
	if err := runtimeReservationWriter(actor, receiver); err != nil {
		return nil, err
	}
	if actor.AgentID == in.ReviewerID {
		return nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_requires_independent_reviewer")
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	connection, err := runtimeReservationConnection(ctx, tx, owner, true)
	if err != nil {
		return nil, err
	}
	source, err := runtimeOpsPrechangeTask(ctx, tx, receiver, in.TaskID, in.RequestID)
	if err != nil {
		return nil, err
	}
	if !source.OwnerID.Valid || source.OwnerID.UUID != actor.AgentID {
		return nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_source_owner_required")
	}
	// Check the selected reviewer's configuration. Acquire independently
	// authenticates that reviewer and rechecks the grant and capacity.
	selected := RuntimeActor{AgentID: in.ReviewerID, AuthWorkspaceID: receiver}
	target, err := runtimeTargetFromConnection(ctx, tx, connection, receiver, ref, selected)
	if err != nil {
		return nil, err
	}
	if _, _, err = target.reservationAdmission(ctx, tx, ref, in.ProfileID, in.TaskID, uuid.Nil); err != nil {
		return nil, err
	}
	var assignment domain.RuntimeOpsPrechangeAssignment
	err = tx.GetContext(ctx, &assignment, `INSERT INTO runtime_ops_prechange_assignments
 (request_id, workspace_id, integration_id, binding_ref, task_id, owner_id, reviewer_id, profile_ref,
  status_id, human_gate, input_revision, catalog_revision, catalog_digest, expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,clock_timestamp()+interval '15 minutes')
 ON CONFLICT (request_id) DO NOTHING RETURNING `+opsPrechangeAssignmentCols,
		in.RequestID, receiver, connection.ID, ref, in.TaskID, actor.AgentID, in.ReviewerID, in.ProfileID,
		source.StatusID, source.HumanGate, source.InputRevision, target.revision, target.digest)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.GetContext(ctx, &assignment, `SELECT `+opsPrechangeAssignmentCols+` FROM runtime_ops_prechange_assignments
 WHERE request_id=$1 AND workspace_id=$2 AND integration_id=$3 AND binding_ref=$4 AND task_id=$5 AND owner_id=$6
 AND reviewer_id=$7 AND profile_ref=$8 AND status_id=$9 AND human_gate=$10 AND input_revision=$11
 AND catalog_revision=$12 AND catalog_digest=$13`,
			in.RequestID, receiver, connection.ID, ref, in.TaskID, actor.AgentID, in.ReviewerID, in.ProfileID,
			source.StatusID, source.HumanGate, source.InputRevision, target.revision, target.digest)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_assignment_scope_mismatch")
		}
	}
	if err != nil {
		return nil, err
	}
	return &assignment, tx.Commit()
}

type runtimeOpsPrechangePin struct {
	OwnerID       uuid.UUID `db:"owner_id"`
	StatusID      uuid.UUID `db:"status_id"`
	HumanGate     bool      `db:"human_gate"`
	InputRevision int64     `db:"input_revision"`
	Fresh         bool      `db:"fresh"`
}

func runtimeOpsPrechangeAuthority(ctx context.Context, tx *sqlx.Tx, scope *runtimeReservationRow, starting bool) (uuid.UUID, error) {
	var pin runtimeOpsPrechangePin
	err := tx.GetContext(ctx, &pin, `SELECT owner_id,status_id,human_gate,input_revision,expires_at>clock_timestamp() AS fresh
 FROM runtime_ops_prechange_assignments
 WHERE request_id=$1 AND generation=$2 AND workspace_id=$3 AND integration_id=$4 AND binding_ref=$5
 AND task_id=$6 AND reviewer_id=$7 AND profile_ref=$8 AND catalog_revision=$9 AND catalog_digest=$10`,
		scope.CheckoutRequestID, scope.CheckoutGeneration, scope.WorkspaceID, scope.IntegrationID, scope.BindingRef,
		scope.TaskID, scope.AgentID, scope.ProfileRef, scope.CatalogRevision, scope.CatalogDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_assignment_mismatch")
	}
	if err != nil {
		return uuid.Nil, err
	}
	if starting && !pin.Fresh {
		return uuid.Nil, runtimeReservationErr(http.StatusGone, "ops_prechange_assignment_expired")
	}
	source, err := runtimeOpsPrechangeTask(ctx, tx, scope.WorkspaceID, scope.TaskID, scope.CheckoutRequestID.UUID)
	if err != nil {
		return uuid.Nil, err
	}
	if !source.OwnerID.Valid || source.OwnerID.UUID != pin.OwnerID || source.StatusID != pin.StatusID ||
		source.HumanGate != pin.HumanGate || source.InputRevision != pin.InputRevision {
		return uuid.Nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_source_changed")
	}
	return pin.OwnerID, nil
}
