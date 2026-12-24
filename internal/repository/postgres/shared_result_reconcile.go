package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// ReconcileSharedResults visits a bounded page of registrations, never a scan
// of receiver-inaccessible source tasks. Its cursor wraps at the end so a
// permanently pending registration cannot starve newer registrations. Each
// replica may keep its own cursor; task/authority/grant/registration locks and
// durable outbox actions serialize duplicate work, including after a restart.
//
// The worker can only fence waits, suppress unreleased outboxes, clear the
// matching runtime marker and emit an opaque inspection hint. It cannot issue
// consent, activate, claim, release bytes or manufacture receiver credentials.
func (r *SharedResultRepo) ReconcileSharedResults(ctx context.Context, after uuid.UUID, limit int) (uuid.UUID, error) {
	next := after
	if limit < 1 || limit > 100 {
		limit = 100
	}
	var rows []struct {
		WaitID      uuid.UUID `db:"wait_id"`
		GrantID     uuid.UUID `db:"disclosure_id"`
		WorkspaceID uuid.UUID `db:"workspace_id"`
		ReceiverID  uuid.UUID `db:"receiver_id"`
	}
	if err := r.db.SelectContext(ctx, &rows, `SELECT w.wait_id,w.disclosure_id,g.workspace_id,w.receiver_id
		FROM shared_result_registrations w JOIN shared_result_disclosures g ON g.id=w.disclosure_id
		WHERE w.wait_id>$1 ORDER BY w.wait_id LIMIT $2`, after, limit); err != nil {
		return after, err
	}
	for _, row := range rows {
		if err := r.reconcileSharedResult(ctx, row.ReceiverID, row.WorkspaceID, row.GrantID); err != nil {
			// Return the last committed cursor; the failed row is retried.
			return next, err
		}
		next = row.WaitID
	}
	if len(rows) < limit {
		next = uuid.Nil
	}
	return next, nil
}

func (r *SharedResultRepo) reconcileSharedResult(ctx context.Context, receiver, workspace, grant uuid.UUID) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// This is an internal cleanup operation, not a receiver read: even an
	// ownership change or withdrawn key must still clear its old waiting marker.
	c, err := lockSharedResultGrant(ctx, tx, receiver, workspace, grant)
	if err != nil {
		return err
	}
	w, err := readSharedResultRegistration(ctx, tx, grant)
	if err != nil {
		return err
	}
	if w == nil {
		return tx.Commit()
	}
	if checkErr := r.reconcileWait(ctx, tx, c, w); checkErr != nil {
		return checkErr
	}
	state := w.State
	if !sharedResultTerminal(state) {
		if c.grant.State != "active" {
			return tx.Commit() // pending never wakes
		}
		// Verify the immutable envelope/seal before suggesting an inspection.
		// Schema/digest errors become nonapproval; DB/transport errors above
		// propagate without committing a terminal business outcome.
		e, verifyErr := c.export.envelope()
		if verifyErr == nil {
			_, verifyErr = w.receipt(c.grant, e)
		}
		if verifyErr != nil {
			if fenceErr := sharedResultFence(ctx, tx, w, "error"); fenceErr != nil {
				return fenceErr
			}
			state = "error"
		} else {
			state = e.Outcome
		}
	}
	if checkErr := sharedResultHint(ctx, tx, c.grant, fmt.Sprintf("shared_result.wait.%s.%s", w.WaitID, state)); checkErr != nil {
		return checkErr
	}
	return tx.Commit()
}
