package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// CheckW3Capacity observes a single committed snapshot without running the
// acquire sweep, allocating a fence, or writing to any reservation table.
func (r *RuntimeRepo) CheckW3Capacity(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, input domain.RuntimeW3CapacityInput) (*domain.RuntimeW3CapacityObservation, error) {
	in, valid := input.AcquirePins()
	if !valid {
		return nil, apierror.BadRequest("invalid W3 capacity request")
	}
	if err := runtimeReservationWriter(actor, receiver); err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var observedAt time.Time
	if observeErr := tx.GetContext(ctx, &observedAt, `SELECT now()`); observeErr != nil {
		return nil, observeErr
	}
	connection, err := runtimeReservationConnection(ctx, tx, owner, false)
	if err != nil {
		return nil, err
	}
	target, err := runtimeTargetFromConnection(ctx, tx, connection, receiver, ref, actor)
	if err != nil {
		return nil, err
	}
	if scopeErr := target.checkW3Scope(in.TaskID, true); scopeErr != nil {
		return nil, scopeErr
	}
	if profileErr := target.checkProfile(in.ProfileID); profileErr != nil {
		return nil, profileErr
	}
	pools, err := target.reservationPools(ctx, tx, owner, ref, in, target.admission.Revision)
	if err != nil {
		return nil, err
	}
	if reviewErr := r.checkUnscopedOrdinaryReview(ctx, tx, target, actor, in.TaskID, false); reviewErr != nil {
		return nil, reviewErr
	}
	candidate := target.acquireCandidate(receiver, ref, in)
	if authorityErr := target.w3Authority(ctx, tx, candidate, false); authorityErr != nil {
		return nil, authorityErr
	}
	if _, capacityErr := target.checkReservationCapacity(ctx, tx, owner, candidate, pools, false); capacityErr != nil {
		return nil, capacityErr
	}
	return &domain.RuntimeW3CapacityObservation{Available: true, CheckedAt: observedAt.UTC()}, nil
}

func (t *runtimeAdmissionTarget) checkW3Scope(task uuid.UUID, inference bool) error {
	scope := t.binding.W3Inference
	if (scope != nil) != inference {
		return runtimeReservationErr(http.StatusForbidden, "w3_inference_binding_required")
	}
	if scope != nil && scope.TaskID != task {
		return runtimeReservationErr(http.StatusForbidden, "w3_inference_task_mismatch")
	}
	return nil
}

func (t *runtimeAdmissionTarget) w3Authority(ctx context.Context, tx *sqlx.Tx, row *runtimeReservationRow, lock bool) error {
	if err := t.checkW3Scope(row.TaskID, true); err != nil {
		return err
	}
	writer := t.binding.W3Inference.WriterAgentID
	if err := runtimeTaskWriter(ctx, tx, row.TaskID, row.WorkspaceID, writer, row.CheckoutGeneration, nullUUIDPtr(row.CheckoutRequestID), lock); err != nil {
		return err
	}
	// Lock the live writer through the worker's start CAS. A release ordered
	// before this check denies start. A later release still leaves the worker's
	// own pool claims intact until there is proof it stopped.
	var found uuid.UUID
	query := `SELECT id FROM runtime_reservations
 WHERE id=$1 AND integration_id=$2 AND workspace_id=$3 AND task_id=$4 AND agent_id=$5 AND grant_id<>$6
 AND checkout_request_id=$7 AND checkout_generation=$8 AND state='consumed' AND expires_at>clock_timestamp()
 AND ops_prechange_owner_id IS NULL AND w3_writer_reservation_id IS NULL`
	if lock {
		query += " FOR SHARE"
	}
	err := tx.GetContext(ctx, &found, query,
		row.W3WriterReservationID, row.IntegrationID, row.WorkspaceID, row.TaskID, writer, row.GrantID,
		row.CheckoutRequestID, row.CheckoutGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return runtimeReservationErr(http.StatusConflict, "w3_inference_writer_unavailable")
	}
	return err
}

func (t *runtimeAdmissionTarget) reservationAuthority(ctx context.Context, tx *sqlx.Tx, row *runtimeReservationRow, starting bool) error {
	if row.W3WriterReservationID.Valid {
		return t.w3Authority(ctx, tx, row, true)
	}
	if row.OpsPrechangeOwnerID.Valid {
		_, err := runtimeOpsPrechangeAuthority(ctx, tx, row, starting)
		return err
	}
	return runtimeTaskWriter(ctx, tx, row.TaskID, row.WorkspaceID, row.AgentID, row.CheckoutGeneration, nullUUIDPtr(row.CheckoutRequestID), true)
}

func (t *runtimeAdmissionTarget) checkReservationController(ctx context.Context, tx *sqlx.Tx, profile string) error {
	liveness, err := runtimeControllerLiveness(ctx, tx, t.connection, t.catalog, t.catalog.Profiles[profile].ControllerRef, t.revision, t.digest)
	if err != nil {
		return err
	}
	switch liveness {
	case domain.RuntimeControllerCurrent:
		return nil
	case domain.RuntimeControllerPaused:
		return runtimeReservationErr(http.StatusLocked, "controller_paused")
	default:
		return runtimeReservationErr(http.StatusLocked, "controller_unavailable")
	}
}
