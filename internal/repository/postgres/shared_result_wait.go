package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type sharedResultRegistration struct {
	WaitID       uuid.UUID  `db:"wait_id"`
	DisclosureID uuid.UUID  `db:"disclosure_id"`
	Session      string     `db:"receiver_session_id"`
	Generation   int64      `db:"checkout_generation"`
	BindingBytes []byte     `db:"canonical_binding"`
	State        string     `db:"state"`
	Intent       *uuid.UUID `db:"intent_id"`
	Seal         []byte     `db:"seal_manifest"`
	Event        *uuid.UUID `db:"outbox_event_id"`
}

func readSharedResultRegistration(ctx context.Context, tx *sqlx.Tx, grant uuid.UUID) (*sharedResultRegistration, error) {
	var w sharedResultRegistration
	err := tx.GetContext(ctx, &w, `SELECT wait_id,disclosure_id,receiver_session_id,checkout_generation,canonical_binding,
 state,intent_id,seal_manifest,outbox_event_id FROM shared_result_registrations WHERE disclosure_id=$1 FOR UPDATE`, grant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &w, err
}

func sharedResultBinding(g *sharedResultGrantRow, e *domain.SharedResultEnvelope) domain.SharedResultBinding {
	return domain.SharedResultBinding{Version: 1, SourceTaskID: e.SourceTaskID, ExportID: e.ExportID, ResultName: e.ResultName,
		ResultRevision: e.ResultRevision, HeadSHA: e.HeadSHA, PreviewRef: e.PreviewRef, ScopeSHA256: g.ScopeSHA256,
		PublisherID: e.PublisherID, ReceiverID: g.ReceiverID, EnvelopeSHA256: g.EnvelopeSHA256}
}

func sharedResultTerminal(state string) bool {
	switch state {
	case "revoked", "cancelled", "superseded", "conflict", "error":
		return true
	}
	return false
}

func (w *sharedResultRegistration) receipt(g *sharedResultGrantRow, e *domain.SharedResultEnvelope) (*domain.SharedResultReceipt, error) {
	var binding domain.SharedResultBinding
	if err := domain.DecodeSharedResultJSON(w.BindingBytes, &binding); err != nil {
		return nil, err
	}
	if binding != sharedResultBinding(g, e) {
		return nil, apierror.InternalError("Shared result binding is invalid")
	}
	state, revision := w.State, g.Revision
	if state == "pending" && g.State == "active" {
		state = e.Outcome
	}
	if sharedResultTerminal(state) {
		revision++
	}
	result := &domain.SharedResultReceipt{ID: w.WaitID, TaskID: g.ReceiverTaskID, AgentID: g.ReceiverID, Kind: "shared_result",
		DisclosureID: g.ID, ReceiverSessionID: w.Session, CheckoutGeneration: w.Generation, Binding: binding,
		Snapshot: domain.SharedResultSnapshot{Version: 1, Revision: revision, State: state, EnvelopeSHA256: g.EnvelopeSHA256, AuthorizationEpoch: g.Epoch}}
	if len(w.Seal) > 0 && !sharedResultTerminal(state) {
		var m domain.SharedResultManifest
		if err := domain.DecodeSharedResultJSON(w.Seal, &m); err != nil {
			return nil, err
		}
		if w.Intent == nil || w.Event == nil || m.IntentID != *w.Intent || m.OutboxEventID != *w.Event ||
			m.AuthorityGeneration != g.AuthorityGeneration || m.OwnerConsentReceiptID != g.ConsentID ||
			m.AuthorizationEpoch != g.Epoch || m.Revision != g.Revision || m.Outcome != e.Outcome {
			return nil, apierror.InternalError("Shared result seal is invalid")
		}
		result.Manifest = &m
	}
	return result, result.Validate()
}

func sharedResultFence(ctx context.Context, tx *sqlx.Tx, w *sharedResultRegistration, state string) error {
	if sharedResultTerminal(w.State) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE shared_result_registrations SET state=$2 WHERE wait_id=$1`, w.WaitID, state); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_waits SET resolved_at=now(),resolution=CASE $2 WHEN 'cancelled' THEN 'cancelled'
 WHEN 'superseded' THEN 'superseded' ELSE 'invalid' END WHERE id=$1 AND resolved_at IS NULL`, w.WaitID, state); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE shared_result_outbox SET suppressed_at=coalesce(suppressed_at,now()) WHERE wait_id=$1`, w.WaitID); err != nil {
		return err
	}
	w.State = state
	return sharedResultClearRuntime(ctx, tx, w.WaitID)
}

// Callers already hold the receiver task lock. Avoid changing a runtime ref
// written by a later turn while clearing this wait's own waiting marker.
func sharedResultClearRuntime(ctx context.Context, tx *sqlx.Tx, wait uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET runtime_state=NULL,updated_at=now()
	WHERE id=(SELECT receiver_task_id FROM shared_result_registrations WHERE wait_id=$1)
	AND runtime_state->>'ref'=$2`, wait, domain.WaitRuntimeRefPrefix+wait.String())
	return err
}

// Arm is the only shared-result operation that records a turn and releases a
// checkout. A repeated registration returns its original outcome without
// changing a checkout acquired by a later turn.
func (r *SharedResultRepo) Arm(ctx context.Context, actor, ws, task, key uuid.UUID, req domain.SharedResultWaitRequest, fence *domain.ResultFence) (*domain.SharedResultAcceptedWait, error) {
	if !r.Enabled() {
		return nil, sharedResultDenied()
	}
	if err := req.Validate(); err != nil {
		return nil, apierror.BadRequest("Invalid shared result wait")
	}
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, "arm:"+task.String(), req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := lockSharedResultGrant(ctx, tx, actor, ws, req.DisclosureID)
	if err != nil {
		return nil, err
	}
	if task != c.grant.ReceiverTaskID {
		return nil, sharedResultDenied()
	}
	if checkErr := c.receiver(ctx, tx, actor, false); checkErr != nil {
		return nil, checkErr
	}
	e, err := c.export.envelope()
	if err != nil {
		return nil, err
	}
	if req.SharedResultBinding != sharedResultBinding(c.grant, e) {
		return nil, sharedResultDenied()
	}
	w, err := readSharedResultRegistration(ctx, tx, c.grant.ID)
	if err != nil {
		return nil, err
	}
	var replay bool
	var replayErr error
	if fence != nil {
		replay, replayErr = idem.replay(ctx, tx)
		// The receiver task is already locked by lockSharedResultGrant.
		if !replay && replayErr == nil {
			if fenceErr := checkResultFence(ctx, tx, fence, ""); fenceErr != nil {
				return nil, fenceErr
			}
		}
	}
	if w != nil && (w.Session != req.SessionID || sharedResultTerminal(w.State)) {
		return nil, apierror.Conflict("reconsent_required")
	}
	if checkErr := c.receiver(ctx, tx, actor, true); checkErr != nil {
		var denied *apierror.Error
		if !errors.As(checkErr, &denied) || denied.Code != 404 {
			return nil, checkErr
		}
		return nil, apierror.Conflict("reconsent_required")
	}
	if checkErr := c.validAuthority(ctx, tx); checkErr != nil {
		return nil, checkErr
	}
	if c.grant.State == "revoked" {
		return nil, sharedResultDenied()
	}
	if fence == nil {
		replay, replayErr = idem.replay(ctx, tx)
	}
	if replayErr != nil {
		return nil, replayErr
	}
	if w != nil {
		if w.Generation != c.grant.ReceiverGeneration {
			return nil, apierror.Conflict("reconsent_required")
		}
		result, readErr := sharedResultAccepted(ctx, tx, c.grant, w, e)
		if readErr != nil {
			return nil, readErr
		}
		if !replay {
			if checkErr := idem.save(ctx, tx, result); checkErr != nil {
				return nil, checkErr
			}
		}
		return result, tx.Commit()
	}
	if replay {
		return nil, apierror.InternalError("Shared result registration unavailable")
	}
	var live, delivered bool
	err = tx.GetContext(ctx, &live, `SELECT coalesce(checked_out_by=$2 AND checkout_expires>now(),false) FROM tasks WHERE id=$1`, task, actor)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, apierror.Conflict("A live receiver checkout is required")
	}
	err = tx.GetContext(ctx, &delivered, `SELECT EXISTS(SELECT 1 FROM shared_result_release_ledger WHERE receiver_task_id=$1 AND receiver_id=$2 AND export_id=$3)`, task, actor, c.grant.ExportID)
	if err != nil {
		return nil, err
	}
	if delivered {
		return nil, apierror.Conflict("already_delivered")
	}
	common := &domain.TaskWait{ID: uuid.New(), TaskID: task, AgentID: actor, SessionID: &req.SessionID, Kind: "shared_result", ServerObserved: true, Note: req.Note}
	if checkErr := declareWaitWithIDTx(ctx, tx, common); checkErr != nil {
		return nil, checkErr
	}
	binding, digest, err := domain.SharedResultJSONDigest(req.SharedResultBinding)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_registrations(wait_id,disclosure_id,export_id,receiver_task_id,receiver_id,
 receiver_session_id,checkout_generation,canonical_binding,binding_sha256) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		common.ID, c.grant.ID, c.grant.ExportID, task, actor, req.SessionID, c.grant.ReceiverGeneration, binding, digest)
	if err != nil {
		return nil, err
	}
	var outcome domain.TurnOutcome
	err = tx.QueryRowxContext(ctx, `INSERT INTO turn_outcomes(task_id,agent_id,session_id,turn_id,kind,wait_id,note)
 VALUES($1,$2,$3,$4,'wait',$5,$6) RETURNING id,created_at`, task, actor, req.SessionID, req.TurnID, common.ID, req.Note).Scan(&outcome.ID, &outcome.CreatedAt)
	if err != nil {
		return nil, err
	}
	_, err = insertComment(ctx, tx, task, actor, domain.ActorTypeAgent, "Shared result wait registered.", map[string]any{"typed_outcome": map[string]any{"kind": "wait", "outcome_id": outcome.ID, "wait_id": common.ID}})
	if err != nil {
		return nil, err
	}
	runtime, err := waitRuntimeState(ctx, tx, common, &domain.TurnCommand{AgentID: actor})
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET checked_out_by=NULL,checkout_token=NULL,checkout_expires=NULL,checkout_acquired_at=NULL,
 runtime_state=$2::jsonb,updated_at=now() WHERE id=$1`, task, runtime)
	if err != nil {
		return nil, err
	}
	w, err = readSharedResultRegistration(ctx, tx, c.grant.ID)
	if err != nil {
		return nil, err
	}
	result, err := sharedResultAccepted(ctx, tx, c.grant, w, e)
	if err != nil {
		return nil, err
	}
	if checkErr := idem.save(ctx, tx, result); checkErr != nil {
		return nil, checkErr
	}
	return result, tx.Commit()
}

func sharedResultAccepted(ctx context.Context, tx *sqlx.Tx, g *sharedResultGrantRow, w *sharedResultRegistration, e *domain.SharedResultEnvelope) (*domain.SharedResultAcceptedWait, error) {
	receipt, err := w.receipt(g, e)
	if err != nil {
		return nil, err
	}
	result := &domain.SharedResultAcceptedWait{Wait: *receipt, Released: true}
	err = tx.GetContext(ctx, &result.Outcome, `SELECT id,task_id,agent_id,session_id,turn_id,kind,wait_id,result_kind,note,created_at,
 true AS wait_server_observed FROM turn_outcomes WHERE wait_id=$1 ORDER BY created_at LIMIT 1`, w.WaitID)
	if err != nil {
		return nil, err
	}
	err = tx.GetContext(ctx, &result.CommentID, `SELECT id FROM comments WHERE task_id=$1 AND metadata->'typed_outcome'->>'outcome_id'=$2 ORDER BY created_at LIMIT 1`, g.ReceiverTaskID, result.Outcome.ID.String())
	if err != nil {
		return nil, err
	}
	err = tx.GetContext(ctx, &result.Task, `SELECT t.id,s.slug AS status,t.assignee_id FROM tasks t JOIN task_statuses s ON s.id=t.status_id WHERE t.id=$1`, g.ReceiverTaskID)
	return result, err
}

// waitContext uses the caller's own task and the immutable registration to
// locate a grant. A foreign wait never becomes a grant-existence oracle.
func sharedResultWaitContext(ctx context.Context, tx *sqlx.Tx, actor, ws, task, wait uuid.UUID) (*sharedResultGrantContext, *sharedResultRegistration, error) {
	var id uuid.UUID
	err := tx.GetContext(ctx, &id, `SELECT disclosure_id FROM shared_result_registrations WHERE wait_id=$1 AND receiver_task_id=$2 AND receiver_id=$3`, wait, task, actor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, sharedResultDenied()
	}
	if err != nil {
		return nil, nil, err
	}
	c, err := lockSharedResultGrant(ctx, tx, actor, ws, id)
	if err != nil {
		return nil, nil, err
	}
	if checkErr := c.receiver(ctx, tx, actor, false); checkErr != nil {
		return nil, nil, checkErr
	}
	w, err := readSharedResultRegistration(ctx, tx, id)
	return c, w, err
}

// Reconciliation shares the HTTP fencing boundary but never returns content.
// A transient database failure propagates and leaves durable state retryable.
func (r *SharedResultRepo) reconcileWait(ctx context.Context, tx *sqlx.Tx, c *sharedResultGrantContext, w *sharedResultRegistration) error {
	if !sharedResultTerminal(w.State) {
		state := ""
		if c.grant.State == "revoked" {
			state = "revoked"
		} else if !r.Enabled() {
			state = "cancelled"
		} else if err := c.receiver(ctx, tx, c.grant.ReceiverID, true); err != nil {
			var denied *apierror.Error
			if !errors.As(err, &denied) || denied.Code != 404 {
				return err
			}
			state = "superseded"
		} else if err := c.validAuthority(ctx, tx); err != nil {
			var denied *apierror.Error
			if !errors.As(err, &denied) || denied.Code != 404 {
				return err
			}
			state = "error"
		}
		if state != "" {
			if err := sharedResultFence(ctx, tx, w, state); err != nil {
				return err
			}
		}
	}
	if sharedResultTerminal(w.State) {
		return sharedResultClearRuntime(ctx, tx, w.WaitID)
	}
	return nil
}

func (r *SharedResultRepo) waitProjection(ctx context.Context, tx *sqlx.Tx, c *sharedResultGrantContext, w *sharedResultRegistration) (any, error) {
	if err := r.reconcileWait(ctx, tx, c, w); err != nil {
		return nil, err
	}
	if sharedResultTerminal(w.State) {
		return &domain.SharedResultTombstone{WaitID: w.WaitID, DisclosureID: c.grant.ID, State: w.State}, nil
	}
	e, err := c.export.envelope()
	if err != nil {
		return nil, err
	}
	return w.receipt(c.grant, e)
}

func (r *SharedResultRepo) WaitReceipt(ctx context.Context, actor, ws, task, wait uuid.UUID) (any, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, w, err := sharedResultWaitContext(ctx, tx, actor, ws, task, wait)
	if err != nil {
		return nil, err
	}
	result, err := r.waitProjection(ctx, tx, c, w)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

func sharedResultClaimBinding(w *sharedResultRegistration, c *sharedResultGrantContext, req domain.SharedResultClaim) error {
	var b domain.SharedResultBinding
	if err := domain.DecodeSharedResultJSON(w.BindingBytes, &b); err != nil {
		return err
	}
	if req.DisclosureID != c.grant.ID || req.ReceiverSessionID != w.Session || req.CheckoutGeneration != w.Generation || req.Binding != b {
		return sharedResultDenied()
	}
	return nil
}

func (r *SharedResultRepo) Claim(ctx context.Context, actor, ws, task, wait, key uuid.UUID, req domain.SharedResultClaim) (any, error) {
	if err := req.Validate(); err != nil {
		return nil, apierror.BadRequest("Invalid shared result claim")
	}
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, "claim:"+wait.String(), req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, w, err := sharedResultWaitContext(ctx, tx, actor, ws, task, wait)
	if err != nil {
		return nil, err
	}
	if checkErr := sharedResultClaimBinding(w, c, req); checkErr != nil {
		return nil, checkErr
	}
	projection, err := r.waitProjection(ctx, tx, c, w)
	if err != nil {
		return nil, err
	}
	if sharedResultTerminal(w.State) {
		return projection, tx.Commit()
	}
	receipt, ok := projection.(*domain.SharedResultReceipt)
	if !ok {
		return nil, errors.New("invalid shared result projection")
	}
	if req.ExpectedRevision != receipt.Snapshot.Revision || req.ExpectedAuthorizationEpoch != c.grant.Epoch {
		return nil, apierror.Conflict("Shared result snapshot changed")
	}
	replay, err := idem.replay(ctx, tx)
	if err != nil {
		return nil, err
	}
	if w.Intent != nil && *w.Intent != req.IntentID {
		return nil, apierror.Conflict("Shared result intent already sealed")
	}
	if w.Intent == nil {
		if c.grant.State != "active" {
			return nil, apierror.Conflict("Shared result is pending")
		}
		e, readErr := c.export.envelope()
		if readErr != nil {
			return nil, readErr
		}
		m := domain.SharedResultManifest{Version: 1, WaitID: wait, ReceiverTaskID: task, ReceiverID: actor, DisclosureID: c.grant.ID, ExportID: c.export.ID,
			IntentID: req.IntentID, ReceiverSessionID: w.Session, CheckoutGeneration: w.Generation, AuthorizationEpoch: c.grant.Epoch,
			AuthorityGeneration: c.grant.AuthorityGeneration, OwnerConsentReceiptID: c.grant.ConsentID, Revision: receipt.Snapshot.Revision,
			OutboxEventID: uuid.New(), Binding: receipt.Binding, Outcome: e.Outcome, Artifacts: make([]domain.SharedResultArtifactDigest, 0, len(e.Manifest))}
		for _, f := range e.Manifest {
			m.Artifacts = append(m.Artifacts, domain.SharedResultArtifactDigest{ArtifactID: f.ExportArtifactID, SHA256: f.ContentSHA256, SizeBytes: f.Size})
		}
		if checkErr := m.Validate(); checkErr != nil {
			return nil, checkErr
		}
		seal, digest, encodeErr := domain.SharedResultJSONDigest(m)
		if encodeErr != nil {
			return nil, encodeErr
		}
		_, err = tx.ExecContext(ctx, `UPDATE shared_result_registrations SET state=$2,intent_id=$3,seal_manifest=$4,seal_sha256=$5,outbox_event_id=$6 WHERE wait_id=$1`, wait, e.Outcome, req.IntentID, seal, digest, m.OutboxEventID)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_outbox(event_id,wait_id,disclosure_id) VALUES($1,$2,$3)`, m.OutboxEventID, wait, c.grant.ID)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE task_waits SET resolved_at=now(),resolution='met' WHERE id=$1 AND resolved_at IS NULL`, wait)
		if err != nil {
			return nil, err
		}
		if checkErr := sharedResultClearRuntime(ctx, tx, wait); checkErr != nil {
			return nil, checkErr
		}
		w.State, w.Intent, w.Seal, w.Event = e.Outcome, &req.IntentID, seal, &m.OutboxEventID
		receipt, err = w.receipt(c.grant, e)
		if err != nil {
			return nil, err
		}
	}
	if !replay {
		if checkErr := idem.save(ctx, tx, receipt); checkErr != nil {
			return nil, checkErr
		}
	}
	return receipt, tx.Commit()
}

func (r *SharedResultRepo) Cancel(ctx context.Context, actor, ws, task, wait, key uuid.UUID) (any, error) {
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, "cancel:"+wait.String(), domain.SharedResultResolveRequest{Resolution: "cancelled"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, w, err := sharedResultWaitContext(ctx, tx, actor, ws, task, wait)
	if err != nil {
		return nil, err
	}
	if w.Intent != nil {
		return nil, apierror.Conflict("Shared result intent already sealed")
	}
	replay, err := idem.replay(ctx, tx)
	if err != nil {
		return nil, err
	}
	if checkErr := sharedResultFence(ctx, tx, w, "cancelled"); checkErr != nil {
		return nil, checkErr
	}
	result := &domain.SharedResultTombstone{WaitID: wait, DisclosureID: c.grant.ID, State: w.State}
	if !replay {
		if checkErr := idem.save(ctx, tx, result); checkErr != nil {
			return nil, checkErr
		}
	}
	return result, tx.Commit()
}
