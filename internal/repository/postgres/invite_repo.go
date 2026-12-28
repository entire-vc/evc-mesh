package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// InviteRepo implements repository.WorkspaceInviteRepository with PostgreSQL.
type InviteRepo struct {
	db *sqlx.DB
}

// NewInviteRepo creates a new InviteRepo.
func NewInviteRepo(db *sqlx.DB) *InviteRepo {
	return &InviteRepo{db: db}
}

func (r *InviteRepo) Create(ctx context.Context, invite *domain.WorkspaceInvite) error {
	const q = `
		INSERT INTO user_invites (id, workspace_id, email, role, token, invited_by, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`
	_, err := workspaceExec(ctx, r.db, invite.WorkspaceID, q,
		invite.ID, invite.WorkspaceID, invite.Email, invite.Role,
		invite.Token, invite.InvitedBy, invite.ExpiresAt, invite.CreatedAt,
	)
	return err
}

func (r *InviteRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.WorkspaceInvite, error) {
	return r.lookup(ctx, id, nil)
}

func (r *InviteRepo) GetByToken(ctx context.Context, token string) (*domain.WorkspaceInvite, error) {
	return r.lookup(ctx, nil, token)
}

func (r *InviteRepo) inviteWorkspace(ctx context.Context, id, token any) (uuid.UUID, error) {
	var ws uuid.UUID
	err := dbOrAmbientTx(ctx, r.db).GetContext(ctx, &ws, `SELECT mesh_invite_workspace($1,$2)`, id, token)
	return ws, err
}

func (r *InviteRepo) lookup(ctx context.Context, id, token any) (*domain.WorkspaceInvite, error) {
	ws, err := r.inviteWorkspace(ctx, id, token)
	if err != nil || ws == uuid.Nil {
		return nil, err
	}
	const q = `SELECT id, workspace_id, email, role, token, invited_by, expires_at, accepted_at, created_at
 FROM user_invites WHERE workspace_id=$1 AND (id=$2 OR token=$3)`
	var inv domain.WorkspaceInvite
	err = workspaceGet(ctx, r.db, ws, &inv, q, ws, id, token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &inv, nil
}

func (r *InviteRepo) ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceInvite, error) {
	const q = `
		SELECT id, workspace_id, email, role, token, invited_by, expires_at, accepted_at, created_at
		FROM user_invites
		WHERE workspace_id = $1 AND accepted_at IS NULL AND expires_at > NOW()
		ORDER BY created_at DESC
	`
	var invites []domain.WorkspaceInvite
	if err := workspaceSelect(ctx, r.db, workspaceID, &invites, q, workspaceID); err != nil {
		return nil, err
	}
	return invites, nil
}

func (r *InviteRepo) Accept(ctx context.Context, id uuid.UUID) error {
	ws, err := r.inviteWorkspace(ctx, id, nil)
	if err != nil {
		return err
	}
	if ws == uuid.Nil {
		return apierror.BadRequest("invite is invalid or has expired")
	}
	return withMembershipTx(ctx, r.db, ws, func(ctx context.Context, tx *sqlx.Tx) error {
		return acceptInviteExec(ctx, tx, id)
	})
}

func acceptInviteExec(ctx context.Context, exec dbQueryer, id uuid.UUID) error {
	const q = `UPDATE user_invites SET accepted_at = NOW() WHERE id = $1 AND accepted_at IS NULL AND expires_at > NOW()`
	res, err := exec.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return apierror.BadRequest("invite is invalid or has expired")
	}
	return nil
}

// AcceptWithMembership atomically marks the invite accepted (only if still
// unaccepted and unexpired) and ensures the user is a member of the target
// workspace inside one database transaction.
func (r *InviteRepo) AcceptWithMembership(ctx context.Context, invite *domain.WorkspaceInvite, userID uuid.UUID) error {
	return withMembershipTx(ctx, r.db, invite.WorkspaceID, func(ctx context.Context, tx *sqlx.Tx) error {
		return acceptWithMembership(ctx, tx, invite, userID)
	})
}

func acceptWithMembership(ctx context.Context, tx *sqlx.Tx, invite *domain.WorkspaceInvite, userID uuid.UUID) error {
	// Claim the invite row first so concurrent accepts/revokes serialize on the row lock.
	if acceptErr := acceptInviteExec(ctx, tx, invite.ID); acceptErr != nil {
		return acceptErr
	}

	var existingID uuid.UUID
	err := tx.GetContext(ctx, &existingID,
		`SELECT id FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
		invite.WorkspaceID, userID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		now := time.Now()
		const insertQ = `
			INSERT INTO workspace_members (id, workspace_id, user_id, role, invited_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (workspace_id, user_id) DO NOTHING
		`
		if _, err = tx.ExecContext(ctx, insertQ,
			uuid.New(), invite.WorkspaceID, userID, invite.Role, invite.InvitedBy, now, now,
		); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	return nil
}

func (r *InviteRepo) Delete(ctx context.Context, id uuid.UUID) error {
	ws, err := r.inviteWorkspace(ctx, id, nil)
	if err != nil || ws == uuid.Nil {
		return err
	}
	_, err = workspaceExec(ctx, r.db, ws, `DELETE FROM user_invites WHERE workspace_id=$1 AND id=$2`, ws, id)
	return err
}

func (r *InviteRepo) DeleteExpired(ctx context.Context) (int64, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var ids []uuid.UUID
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM workspaces ORDER BY id`); err != nil {
		return 0, err
	}
	var total int64
	for _, ws := range ids {
		if err := setWorkspaceScope(ctx, tx, ws); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM user_invites WHERE workspace_id=$1 AND expires_at < NOW() AND accepted_at IS NULL`, ws)
		if err != nil {
			return 0, err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += count
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}
