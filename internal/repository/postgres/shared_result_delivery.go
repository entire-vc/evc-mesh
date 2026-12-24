package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Deliver authorizes every attempt under the same locks as revoke. The ledger
// records a logical release, not an HTTP response cache: a retry must still
// pass current authority, receiver, session, generation and epoch checks.
func (r *SharedResultRepo) Deliver(ctx context.Context, actor, ws, task, wait, key uuid.UUID, req domain.SharedResultDeliveryRequest) (any, error) {
	if err := req.Validate(); err != nil {
		return nil, apierror.BadRequest("Invalid shared result delivery")
	}
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, "delivery:"+wait.String(), req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, w, err := sharedResultWaitContext(ctx, tx, actor, ws, task, wait)
	if err != nil {
		return nil, err
	}
	if req.ReceiverSessionID != w.Session || req.CheckoutGeneration != w.Generation {
		return nil, sharedResultDenied()
	}
	// Even a suppressed seal retains its exact immutable intent and event.
	if w.Intent == nil || w.Event == nil || req.IntentID != *w.Intent || req.OutboxEventID != *w.Event {
		return nil, sharedResultDenied()
	}
	projection, err := r.waitProjection(ctx, tx, c, w)
	if err != nil {
		return nil, err
	}
	if sharedResultTerminal(w.State) {
		return projection, tx.Commit()
	}
	if req.ExpectedAuthorizationEpoch != c.grant.Epoch {
		return nil, apierror.Conflict("Shared result authorization changed")
	}
	receipt, ok := projection.(*domain.SharedResultReceipt)
	if !ok || receipt.Manifest == nil || c.grant.State != "active" {
		return nil, sharedResultDenied()
	}
	var suppressed bool
	err = tx.GetContext(ctx, &suppressed, `SELECT suppressed_at IS NOT NULL FROM shared_result_outbox WHERE event_id=$1 AND wait_id=$2 AND disclosure_id=$3 FOR UPDATE`, *w.Event, wait, c.grant.ID)
	if err != nil {
		return nil, err
	}
	if suppressed {
		return nil, sharedResultDenied()
	}
	replay, err := idem.replay(ctx, tx)
	if err != nil {
		return nil, err
	}
	var released struct {
		Event  uuid.UUID `db:"delivery_event_id"`
		Wait   uuid.UUID `db:"wait_id"`
		Grant  uuid.UUID `db:"disclosure_id"`
		Outbox uuid.UUID `db:"outbox_event_id"`
		Epoch  int64     `db:"authorization_epoch"`
	}
	err = tx.GetContext(ctx, &released, `SELECT delivery_event_id,wait_id,disclosure_id,outbox_event_id,authorization_epoch
 FROM shared_result_release_ledger WHERE receiver_task_id=$1 AND receiver_id=$2 AND export_id=$3`, task, actor, c.export.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	newRelease := errors.Is(err, sql.ErrNoRows)
	if newRelease {
		released.Event = uuid.New()
	} else if released.Wait != wait || released.Grant != c.grant.ID || released.Outbox != *w.Event || released.Epoch != c.grant.Epoch {
		return nil, apierror.Conflict("already_delivered")
	}
	e, err := c.export.envelope()
	if err != nil {
		return nil, err
	}
	files, err := sharedResultFiles(ctx, tx, e)
	if err != nil {
		return nil, err
	}
	result := &domain.SharedResultDelivery{Version: 1, State: "released", DeliveryEventID: released.Event, Manifest: *receipt.Manifest,
		Envelope: *e, Artifacts: make([]domain.SharedResultReleasedArtifact, 0, len(files))}
	for _, f := range files {
		result.Artifacts = append(result.Artifacts, domain.SharedResultReleasedArtifact{ArtifactID: f.ExportArtifactID, ContentBase64: f.Content})
	}
	if checkErr := result.Validate(); checkErr != nil {
		return nil, apierror.InternalError("Shared result seal is invalid")
	}
	if newRelease {
		_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_release_ledger(receiver_task_id,receiver_id,export_id,wait_id,disclosure_id,
  outbox_event_id,delivery_event_id,authorization_epoch) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, task, actor, c.export.ID, wait, c.grant.ID, *w.Event, released.Event, c.grant.Epoch)
		if err != nil {
			return nil, err
		}
	}
	if !replay {
		// Deliberately exclude envelope, manifest and content from retry storage.
		if checkErr := idem.save(ctx, tx, map[string]any{"delivery_event_id": released.Event}); checkErr != nil {
			return nil, checkErr
		}
	}
	// Committing here is the release linearization point. Revoke after this
	// point may allow this in-flight response; every subsequent attempt is fenced.
	return result, tx.Commit()
}
