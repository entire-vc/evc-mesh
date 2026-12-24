package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// WithOpsPrechangeCompletionWriter configures the exact receiving-workspace
// grant held by the protected native worker. Missing policy leaves writes off.
func (r *RuntimeRepo) WithOpsPrechangeCompletionWriter(grant string) *RuntimeRepo {
	r.opsPrechangeCompletionWriter, _ = uuid.Parse(grant)
	return r
}

func runtimeOpsPrechangeCompletionReservation(ctx context.Context, tx *sqlx.Tx, owner, receiver uuid.UUID, ref string, id uuid.UUID) (*runtimeReservationRow, error) {
	connection, err := runtimeConnection(ctx, tx, owner, false)
	if err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, apierror.NotFound("Runtime reservation")
	}
	return runtimeLockedReservation(ctx, tx, id, connection.ID, receiver, ref)
}

func verifyOpsPrechangeReservationPins(row *runtimeReservationRow, pins domain.RuntimeOpsPrechangeReviewPins) error {
	switch {
	case !row.OpsPrechangeOwnerID.Valid || !row.CheckoutRequestID.Valid:
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_not_native")
	case pins.TaskID != row.TaskID:
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_task_mismatch")
	case pins.PermitRequestID != row.CheckoutRequestID.UUID:
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_request_mismatch")
	case pins.ReviewerID != row.AgentID:
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_reviewer_mismatch")
	default:
		return nil
	}
}

func opsPrechangeCompletionMismatch(expected, stored domain.RuntimeOpsPrechangeCompletionPins) error {
	var reason string
	switch {
	case expected.TaskID != stored.TaskID:
		reason = "ops_prechange_completion_task_mismatch"
	case expected.PermitRequestID != stored.PermitRequestID || expected.RequestID != stored.RequestID:
		reason = "ops_prechange_completion_request_mismatch"
	case !expected.Subject.Equal(stored.Subject):
		reason = "ops_prechange_completion_subject_mismatch"
	case expected.CriteriaSHA256 != stored.CriteriaSHA256:
		reason = "ops_prechange_completion_criteria_mismatch"
	case expected.ReviewerID != stored.ReviewerID:
		reason = "ops_prechange_completion_reviewer_mismatch"
	case expected.NativeSessionID != stored.NativeSessionID:
		reason = "ops_prechange_completion_session_mismatch"
	case expected.ShipCommentID != stored.ShipCommentID:
		reason = "ops_prechange_completion_ship_mismatch"
	default:
		return nil
	}
	return runtimeReservationErr(http.StatusConflict, reason)
}

func verifyOpsPrechangeCompletionRelease(row *runtimeReservationRow, releaseID uuid.UUID) error {
	if row.State != domain.RuntimeReservationReleased || !row.ReceiptID.Valid || !row.ConsumedAt.Valid ||
		!row.ReleaseID.Valid || !row.ReleasedAt.Valid ||
		(row.ReleaseProofKind.String != domain.RuntimeProofStoppedBirthProof && row.ReleaseProofKind.String != domain.RuntimeProofNoChild) {
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_terminal_release_required")
	}
	if releaseID != uuid.Nil && releaseID != row.ReleaseID.UUID {
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_release_mismatch")
	}
	return nil
}

func verifyOpsPrechangeCompletionSHIP(ctx context.Context, tx *sqlx.Tx, row *runtimeReservationRow, in domain.RuntimeOpsPrechangeCompletionInput, atomic bool) error {
	query := `SELECT c.body FROM comments c
 JOIN tasks t ON t.id=c.task_id JOIN projects p ON p.id=t.project_id
 WHERE c.id=$1 AND c.task_id=$2 AND p.workspace_id=$3 AND t.deleted_at IS NULL
 AND c.author_type='agent' AND c.author_id=$4 AND NOT c.is_internal AND c.system_code IS NULL
 AND c.created_at >= $5`
	args := []any{in.ShipCommentID, row.TaskID, row.WorkspaceID, row.AgentID, row.ReleasedAt.Time}
	if atomic {
		pins, err := json.Marshal(domain.RuntimeOpsPrechangeSHIPPins{
			RuntimeOpsPrechangeReviewPins: in.RuntimeOpsPrechangeReviewPins,
			ReleaseID:                     in.ReleaseID,
		})
		if err != nil {
			return err
		}
		query += ` AND c.parent_comment_id IS NULL AND EXISTS (SELECT 1 FROM runtime_ops_prechange_ship_publications s
 WHERE s.reservation_id=$6 AND s.workspace_id=$3 AND s.task_id=$2 AND s.reviewer_id=$4
 AND s.comment_id=c.id AND s.pins=$7::jsonb AND s.body COLLATE "C"=c.body)`
		args = append(args, row.ID, string(pins))
	}
	var body string
	err := tx.GetContext(ctx, &body, query+` FOR SHARE OF c`, args...)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !in.MatchesPublishedSHIP(body)) {
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	}
	return err
}

type opsPrechangeCompletionRow struct {
	Claim      []byte    `db:"claim"`
	RecordedAt time.Time `db:"recorded_at"`
	AtomicSHIP bool      `db:"atomic_ship"`
}

func readOpsPrechangeCompletion(ctx context.Context, tx *sqlx.Tx, row *runtimeReservationRow) (opsPrechangeCompletionRow, error) {
	var completion opsPrechangeCompletionRow
	err := tx.GetContext(ctx, &completion, `SELECT claim,recorded_at,atomic_ship FROM runtime_ops_prechange_completions
 WHERE reservation_id=$1 AND workspace_id=$2`, row.ID, row.WorkspaceID)
	return completion, err
}

func (c opsPrechangeCompletionRow) receipt(row *runtimeReservationRow, claim domain.RuntimeOpsPrechangeCompletionInput) *domain.RuntimeOpsPrechangeCompletion {
	return &domain.RuntimeOpsPrechangeCompletion{
		Schema: domain.RuntimeOpsPrechangeCompletionV1, RuntimeOpsPrechangeCompletionInput: claim,
		ReservationID: row.ID, CheckoutGeneration: row.CheckoutGeneration,
		ConsumeReceiptID: row.ReceiptID.UUID, ReleasedAt: row.ReleasedAt.Time, RecordedAt: c.RecordedAt,
	}
}

// RecordOpsPrechangeCompletion anchors the protected worker's successful end
// observation to the exact released reservation and the reviewer's published
// SHIP. Neither releasing a reservation nor publishing a comment writes here.
func (r *RuntimeRepo) RecordOpsPrechangeCompletion(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeOpsPrechangeCompletionInput) (*domain.RuntimeOpsPrechangeCompletion, error) {
	if !in.Valid() {
		return nil, apierror.BadRequest("invalid ops-prechange completion")
	}
	if err := runtimeReservationWriter(actor, receiver); err != nil {
		return nil, err
	}
	grant := r.opsPrechangeCompletionWriter
	if grant == uuid.Nil || actor.AuthGrantID != grant {
		return nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_completion_writer_required")
	}
	tx, beginErr := r.db.BeginTxx(ctx, nil)
	if beginErr != nil {
		return nil, beginErr
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := runtimeGrantFingerprint(ctx, tx, domain.RuntimeIdentity{AgentID: actor.AgentID, WorkspaceID: receiver, GrantID: grant}, true); err != nil {
		return nil, err
	}
	row, reservationErr := runtimeOpsPrechangeCompletionReservation(ctx, tx, owner, receiver, ref, id)
	if reservationErr != nil {
		return nil, reservationErr
	}
	if actor.AgentID == row.AgentID || actor.AgentID == row.OpsPrechangeOwnerID.UUID {
		return nil, runtimeReservationErr(http.StatusForbidden, "ops_prechange_completion_writer_required")
	}
	if err := verifyOpsPrechangeReservationPins(row, in.RuntimeOpsPrechangeReviewPins); err != nil {
		return nil, err
	}
	if err := verifyOpsPrechangeCompletionRelease(row, in.ReleaseID); err != nil {
		return nil, err
	}
	if err := verifyOpsPrechangeCompletionSHIP(ctx, tx, row, in, true); err != nil {
		return nil, err
	}
	wire, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var completion opsPrechangeCompletionRow
	err = tx.GetContext(ctx, &completion, `INSERT INTO runtime_ops_prechange_completions
 (reservation_id,workspace_id,claim,recorded_by,recorded_by_grant_id,atomic_ship) VALUES ($1,$2,$3::jsonb,$4,$5,TRUE)
 ON CONFLICT DO NOTHING RETURNING claim,recorded_at,atomic_ship`, id, receiver, string(wire), actor.AgentID, grant)
	if errors.Is(err, sql.ErrNoRows) {
		// JSONB comparison treats file maps with different member order as the
		// same pins. Every other change (including another reservation) fails.
		err = tx.GetContext(ctx, &completion, `SELECT claim,recorded_at,atomic_ship FROM runtime_ops_prechange_completions
 WHERE reservation_id=$1 AND workspace_id=$2 AND claim=$3::jsonb AND atomic_ship`, id, receiver, string(wire))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_conflict")
		}
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return completion.receipt(row, in), nil
}

// VerifyOpsPrechangeCompletion compares the consumer's independently supplied
// pins and rechecks the linked Mesh records before returning the stored receipt.
func (r *RuntimeRepo) VerifyOpsPrechangeCompletion(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, expected domain.RuntimeOpsPrechangeCompletionPins) (*domain.RuntimeOpsPrechangeCompletion, error) {
	if !expected.Valid() {
		return nil, apierror.BadRequest("invalid ops-prechange completion pins")
	}
	if err := runtimeReservationWriter(actor, receiver); err != nil {
		return nil, err
	}
	tx, beginErr := r.db.BeginTxx(ctx, nil)
	if beginErr != nil {
		return nil, beginErr
	}
	defer func() { _ = tx.Rollback() }()
	row, reservationErr := runtimeOpsPrechangeCompletionReservation(ctx, tx, owner, receiver, ref, id)
	if reservationErr != nil {
		return nil, reservationErr
	}
	if !row.OpsPrechangeOwnerID.Valid ||
		(actor.AgentID != row.OpsPrechangeOwnerID.UUID && (actor.AgentID != row.AgentID || actor.AuthGrantID != row.GrantID)) {
		return nil, apierror.NotFound("Runtime reservation")
	}
	if err := verifyOpsPrechangeCompletionRelease(row, uuid.Nil); err != nil {
		return nil, err
	}
	completion, err := readOpsPrechangeCompletion(ctx, tx, row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_missing")
	}
	if err != nil {
		return nil, err
	}
	var claim domain.RuntimeOpsPrechangeCompletionInput
	if err := json.Unmarshal(completion.Claim, &claim); err != nil {
		return nil, err
	}
	if !claim.Valid() {
		return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_completion_invalid")
	}
	if err := opsPrechangeCompletionMismatch(expected, claim.RuntimeOpsPrechangeCompletionPins); err != nil {
		return nil, err
	}
	if err := verifyOpsPrechangeReservationPins(row, expected.RuntimeOpsPrechangeReviewPins); err != nil {
		return nil, err
	}
	if err := verifyOpsPrechangeCompletionRelease(row, claim.ReleaseID); err != nil {
		return nil, err
	}
	if err := verifyOpsPrechangeCompletionSHIP(ctx, tx, row, claim, completion.AtomicSHIP); err != nil {
		return nil, err
	}
	return completion.receipt(row, claim), nil
}
