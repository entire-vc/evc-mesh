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

type sharedResultGrantContext struct {
	grant     *sharedResultGrantRow
	export    *sharedResultExportRow
	rows      []observerTask
	authority *sharedResultAuthorityRow
}

// Every operation locks membership gates, tasks, authority, then grant, in that
// order. Authority withdrawal locks its row before updating grants; checkout
// changes lock their task before fencing registrations. All paths serialize at
// those same boundaries, including a retry after process restart.
func lockSharedResultGrant(ctx context.Context, tx *sqlx.Tx, actor, ws, id uuid.UUID) (*sharedResultGrantContext, error) {
	g, err := readSharedResultGrant(ctx, tx, id, ws, false)
	if err != nil {
		return nil, err
	}
	e, err := readSharedResultExport(ctx, tx, g.ExportID, ws)
	if err != nil {
		return nil, err
	}
	if checkErr := lockObserverMemberships(ctx, tx, ws, actor, g.ReceiverID, g.IssuerID, e.PublisherID); checkErr != nil {
		return nil, checkErr
	}
	rows, err := lockObserverTasks(ctx, tx, e.SourceTaskID, g.ReceiverTaskID)
	if err != nil {
		return nil, err
	}
	a, err := currentSharedResultAuthority(ctx, tx, e.SourceProjectID, g.IssuerID)
	if err != nil {
		return nil, err
	}
	g, err = readSharedResultGrant(ctx, tx, id, ws, true)
	if err != nil {
		return nil, err
	}
	return &sharedResultGrantContext{grant: g, export: e, rows: rows, authority: a}, nil
}

func (c *sharedResultGrantContext) validAuthority(ctx context.Context, tx *sqlx.Tx) error {
	if c.authority == nil || c.authority.Generation != c.grant.AuthorityGeneration || c.authority.DecisionID != c.grant.DecisionID {
		return sharedResultDenied()
	}
	ok, err := sharedResultNativeIdentity(ctx, tx, c.grant.IssuerID, c.grant.WorkspaceID)
	if err != nil {
		return err
	}
	if !ok {
		return sharedResultDenied()
	}
	return nil
}

func (c *sharedResultGrantContext) publisher(ctx context.Context, tx *sqlx.Tx, actor uuid.UUID, current bool) error {
	if actor != c.export.PublisherID {
		return sharedResultDenied()
	}
	a, err := sharedResultTask(c.rows, c.export.SourceTaskID, c.export.WorkspaceID)
	if err != nil || a.ProjectID != c.export.SourceProjectID || (current && !sharedResultAssignee(a, actor)) {
		return sharedResultDenied()
	}
	ok, err := observerNativeMember(ctx, tx, actor, c.export.WorkspaceID, a.ProjectID)
	if err != nil {
		return err
	}
	if !ok {
		return sharedResultDenied()
	}
	if current {
		var generation int64
		if checkErr := tx.GetContext(ctx, &generation, `SELECT result_assignee_generation FROM tasks WHERE id=$1`, a.ID); checkErr != nil {
			return checkErr
		}
		if generation != c.export.SourceGeneration {
			return sharedResultDenied()
		}
	}
	return nil
}

func (c *sharedResultGrantContext) issuer(ctx context.Context, tx *sqlx.Tx, actor uuid.UUID) error {
	// An issuer may revoke an old grant using a newly provisioned current
	// authority. It does not thereby reactivate that grant's withdrawn generation.
	if actor != c.grant.IssuerID || c.authority == nil {
		return sharedResultDenied()
	}
	ok, err := sharedResultNativeIdentity(ctx, tx, actor, c.export.WorkspaceID)
	if err != nil {
		return err
	}
	if !ok {
		return sharedResultDenied()
	}
	return nil
}

func (c *sharedResultGrantContext) receiver(ctx context.Context, tx *sqlx.Tx, actor uuid.UUID, generation bool) error {
	if actor != c.grant.ReceiverID {
		return sharedResultDenied()
	}
	actual, err := sharedResultReceiver(ctx, tx, c.rows, actor, c.export.WorkspaceID, c.grant.ReceiverTaskID)
	if err != nil {
		return err
	}
	if generation && actual != c.grant.ReceiverGeneration {
		return sharedResultDenied()
	}
	return nil
}

func (c *sharedResultGrantContext) digest(req domain.SharedResultGrantMutation) error {
	if req.EnvelopeSHA256 != c.grant.EnvelopeSHA256 || req.ScopeSHA256 != c.grant.ScopeSHA256 {
		return sharedResultDenied()
	}
	return nil
}

func (r *SharedResultRepo) Activate(ctx context.Context, actor, ws, id, key uuid.UUID, req domain.SharedResultGrantMutation) (*domain.SharedResultDisclosure, error) {
	return r.mutateGrant(ctx, actor, ws, id, key, req, false)
}

func (r *SharedResultRepo) Revoke(ctx context.Context, actor, ws, id, key uuid.UUID, req domain.SharedResultGrantMutation) (*domain.SharedResultDisclosure, error) {
	return r.mutateGrant(ctx, actor, ws, id, key, req, true)
}

func (r *SharedResultRepo) mutateGrant(ctx context.Context, actor, ws, id, key uuid.UUID, req domain.SharedResultGrantMutation, revoke bool) (*domain.SharedResultDisclosure, error) {
	if !revoke && !r.Enabled() {
		return nil, sharedResultDenied()
	}
	if err := req.Validate(); err != nil {
		return nil, apierror.BadRequest("Invalid shared result mutation")
	}
	op := "activate:"
	if revoke {
		op = "revoke:"
	}
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, op+id.String(), req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := lockSharedResultGrant(ctx, tx, actor, ws, id)
	if err != nil {
		return nil, err
	}
	if revoke {
		err = c.issuer(ctx, tx, actor)
	} else {
		err = c.publisher(ctx, tx, actor, true)
		if err == nil {
			err = c.validAuthority(ctx, tx)
		}
		if err == nil {
			err = c.receiver(ctx, tx, c.grant.ReceiverID, true)
		}
	}
	if err != nil {
		return nil, err
	}
	if checkErr := c.digest(req); checkErr != nil {
		return nil, checkErr
	}
	envelope, err := c.export.envelope()
	if err != nil {
		return nil, err
	}
	replay, err := idem.replay(ctx, tx)
	if err != nil {
		return nil, err
	}
	if replay {
		// Return the current projection, never saved active metadata after revoke.
		return c.grant.disclosure(envelope), tx.Commit()
	}
	if c.grant.Epoch != req.ExpectedAuthorizationEpoch {
		return nil, apierror.Conflict("stale_authorization_epoch")
	}
	changed := false
	if revoke && c.grant.State != "revoked" {
		_, err = tx.ExecContext(ctx, `UPDATE shared_result_disclosures SET state='revoked',authorization_epoch=authorization_epoch+1,
			revision=revision+1,revoked_at=now() WHERE id=$1`, id)
		c.grant.State, c.grant.Epoch, c.grant.Revision = "revoked", c.grant.Epoch+1, c.grant.Revision+1
		changed = true
	} else if !revoke {
		if c.grant.State == "revoked" {
			return nil, sharedResultDenied()
		}
		if c.grant.State == "authorized" {
			_, err = tx.ExecContext(ctx, `UPDATE shared_result_disclosures SET state='active',revision=revision+1 WHERE id=$1`, id)
			c.grant.State, c.grant.Revision = "active", c.grant.Revision+1
			changed = true
		}
	}
	if err != nil {
		return nil, err
	}
	if changed {
		if checkErr := sharedResultChanged(ctx, tx, c.grant); checkErr != nil {
			return nil, checkErr
		}
	}
	result := c.grant.disclosure(envelope)
	if checkErr := idem.save(ctx, tx, result); checkErr != nil {
		return nil, checkErr
	}
	return result, tx.Commit()
}

// Inspect returns the closed receiver projection. A revoked receiver receives
// only its existing W/G tombstone, without saved seal, envelope or provenance.
func (r *SharedResultRepo) Inspect(ctx context.Context, actor, ws, id uuid.UUID) (any, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := lockSharedResultGrant(ctx, tx, actor, ws, id)
	if err != nil {
		return nil, err
	}
	switch actor {
	case c.grant.ReceiverID:
		if checkErr := c.receiver(ctx, tx, actor, false); checkErr != nil {
			return nil, checkErr
		}
		if c.grant.State == "revoked" {
			var w uuid.UUID
			err = tx.GetContext(ctx, &w, `SELECT wait_id FROM shared_result_registrations WHERE disclosure_id=$1`, id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, sharedResultDenied()
			}
			if err != nil {
				return nil, err
			}
			return &domain.SharedResultTombstone{WaitID: w, DisclosureID: id, State: "revoked"}, tx.Commit()
		}
		if checkErr := c.validAuthority(ctx, tx); checkErr != nil {
			return nil, checkErr
		}
		if checkErr := c.receiver(ctx, tx, actor, true); checkErr != nil {
			return nil, checkErr
		}
	case c.grant.IssuerID:
		if checkErr := c.issuer(ctx, tx, actor); checkErr != nil {
			return nil, checkErr
		}
	default:
		if checkErr := c.publisher(ctx, tx, actor, false); checkErr != nil {
			return nil, checkErr
		}
	}
	e, err := c.export.envelope()
	if err != nil {
		return nil, err
	}
	return c.grant.disclosure(e), tx.Commit()
}

func (r *SharedResultRepo) Content(ctx context.Context, actor, ws, id, artifact uuid.UUID) (*domain.SharedResultContentPreview, error) {
	if !r.Enabled() {
		return nil, sharedResultDenied()
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := lockSharedResultGrant(ctx, tx, actor, ws, id)
	if err != nil {
		return nil, err
	}
	if checkErr := c.receiver(ctx, tx, actor, true); checkErr != nil {
		return nil, checkErr
	}
	if checkErr := c.validAuthority(ctx, tx); checkErr != nil {
		return nil, checkErr
	}
	if c.grant.State != "active" {
		return nil, sharedResultDenied()
	}
	e, err := c.export.envelope()
	if err != nil {
		return nil, err
	}
	result, err := sharedResultFile(ctx, tx, e, artifact)
	if err != nil {
		return nil, err
	}
	// Commit is the authorization point for this in-flight response. Revoke
	// first denies the response; revoke afterwards cannot unlearn these bytes.
	return result, tx.Commit()
}
