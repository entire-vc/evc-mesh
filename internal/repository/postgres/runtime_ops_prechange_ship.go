package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func (r *RuntimeRepo) PublishOpsPrechangeSHIP(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeOpsPrechangeSHIPInput) (*domain.RuntimeOpsPrechangeSHIP, error) {
	if !in.Valid() {
		return nil, apierror.BadRequest("invalid ops-prechange SHIP")
	}
	if err := runtimeReservationWriter(actor, receiver); err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row, err := runtimeOpsPrechangeCompletionReservation(ctx, tx, owner, receiver, ref, id)
	if err != nil {
		return nil, err
	}
	if actor.AgentID != row.AgentID || actor.AuthGrantID != row.GrantID {
		return nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_ship_reviewer_required")
	}
	fingerprint, err := runtimeGrantFingerprint(ctx, tx, domain.RuntimeIdentity{
		AgentID: actor.AgentID, WorkspaceID: receiver, GrantID: actor.AuthGrantID,
	}, true)
	if err != nil {
		return nil, err
	}
	if fingerprint != row.GrantFingerprint {
		return nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_ship_reviewer_required")
	}
	if pinsErr := verifyOpsPrechangeReservationPins(row, in.RuntimeOpsPrechangeReviewPins); pinsErr != nil {
		return nil, pinsErr
	}
	if releaseErr := verifyOpsPrechangeCompletionRelease(row, in.ReleaseID); releaseErr != nil {
		return nil, releaseErr
	}
	var taskID uuid.UUID
	err = tx.GetContext(ctx, &taskID, `SELECT t.id FROM tasks t JOIN projects p ON p.id=t.project_id
 WHERE t.id=$1 AND p.workspace_id=$2 AND t.deleted_at IS NULL AND p.deleted_at IS NULL FOR SHARE OF t,p`, row.TaskID, receiver)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apierror.NotFound("Source task")
	}
	if err != nil {
		return nil, err
	}
	receipt, err := persistOpsPrechangeSHIP(ctx, tx, row, in)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return receipt, nil
}

func persistOpsPrechangeSHIP(ctx context.Context, tx *sqlx.Tx, row *runtimeReservationRow, in domain.RuntimeOpsPrechangeSHIPInput) (*domain.RuntimeOpsPrechangeSHIP, error) {
	pins, err := json.Marshal(in.RuntimeOpsPrechangeSHIPPins)
	if err != nil {
		return nil, err
	}
	// Lock before reading comments. The trigger takes the same lock for
	// ordinary writes of this SHIP format, with or without a receipt key.
	if _, err = tx.ExecContext(ctx, `SELECT lock_runtime_ops_prechange_ship($1,$2)`, row.TaskID, row.AgentID); err != nil {
		return nil, err
	}
	var prior struct {
		ID   uuid.UUID `db:"comment_id"`
		Same bool      `db:"same"`
	}
	err = tx.GetContext(ctx, &prior, `SELECT comment_id, (pins=$2::jsonb AND body COLLATE "C"=$3) AS same
 FROM runtime_ops_prechange_ship_publications WHERE reservation_id=$1`, row.ID, string(pins), in.Body)
	receipt := &domain.RuntimeOpsPrechangeSHIP{Schema: domain.RuntimeOpsPrechangeSHIPV1, ReservationID: row.ID}
	if err == nil {
		if !prior.Same {
			return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_ship_conflict")
		}
		receipt.ShipCommentID, receipt.Replayed = prior.ID, true
		return receipt, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var exists bool
	if existsErr := tx.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM comments
 WHERE task_id=$1 AND author_id=$2 AND author_type='agent' AND body COLLATE "C"=$3)`, row.TaskID, row.AgentID, in.Body); existsErr != nil {
		return nil, existsErr
	}
	if exists {
		return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_ship_duplicate")
	}
	err = tx.GetContext(ctx, &receipt.ShipCommentID, `INSERT INTO runtime_ops_prechange_ship_publications
 (reservation_id,workspace_id,task_id,reviewer_id,pins,body,comment_id)
 VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7) ON CONFLICT DO NOTHING RETURNING comment_id`,
		row.ID, row.WorkspaceID, row.TaskID, row.AgentID, string(pins), in.Body, uuid.New())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_ship_conflict")
	}
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO comments (id,task_id,author_id,author_type,body,created_at,updated_at)
 VALUES ($1,$2,$3,'agent',$4,statement_timestamp(),statement_timestamp())`,
		receipt.ShipCommentID, row.TaskID, row.AgentID, in.Body)
	return receipt, err
}
