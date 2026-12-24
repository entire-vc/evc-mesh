package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// UserAPITokenRepo stores scoped personal API tokens (mpat_).
//
// Lookups run before WorkspaceRLS sets app.current_workspace_id (the digest
// lookup happens in the auth middleware), the same as agent_api_keys: the API
// connects as the table owner, so the policy is the second line, not the gate.
// Every query here therefore names its owner explicitly (user_id) instead of
// relying on RLS.
type UserAPITokenRepo struct {
	db *sqlx.DB
}

// NewUserAPITokenRepo creates a new UserAPITokenRepo.
func NewUserAPITokenRepo(db *sqlx.DB) *UserAPITokenRepo {
	return &UserAPITokenRepo{db: db}
}

const userAPITokenSelect = `SELECT t.id, t.user_id, t.workspace_id, COALESCE(w.name, '') AS workspace_name,
	t.token_prefix, t.token_sha256, t.label, t.scopes,
	t.expires_at, t.last_used_at, t.revoked_at, t.created_at
	FROM user_api_tokens t
	LEFT JOIN workspaces w ON w.id = t.workspace_id`

// Create inserts a token row; t.ID and t.CreatedAt are filled by the caller.
func (r *UserAPITokenRepo) Create(ctx context.Context, t *domain.UserAPIToken) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO user_api_tokens (id, user_id, workspace_id, token_prefix, token_sha256, label, scopes, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		t.ID, t.UserID, t.WorkspaceID, t.TokenPrefix, t.TokenSHA256, t.Label, t.Scopes, t.ExpiresAt, t.CreatedAt)
	return err
}

// GetByDigest returns the token with the given digest, or (nil, nil).
func (r *UserAPITokenRepo) GetByDigest(ctx context.Context, digest string) (*domain.UserAPIToken, error) {
	var out domain.UserAPIToken
	err := r.db.GetContext(ctx, &out, userAPITokenSelect+` WHERE t.token_sha256 = $1`, digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetForUser returns the user's token by id, or (nil, nil).
func (r *UserAPITokenRepo) GetForUser(ctx context.Context, userID, tokenID uuid.UUID) (*domain.UserAPIToken, error) {
	var out domain.UserAPIToken
	err := r.db.GetContext(ctx, &out, userAPITokenSelect+` WHERE t.id = $1 AND t.user_id = $2`, tokenID, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListByUser returns every token of the user, newest first, revoked included.
func (r *UserAPITokenRepo) ListByUser(ctx context.Context, userID uuid.UUID) ([]domain.UserAPIToken, error) {
	out := []domain.UserAPIToken{}
	err := r.db.SelectContext(ctx, &out, userAPITokenSelect+` WHERE t.user_id = $1 ORDER BY t.created_at DESC`, userID)
	return out, err
}

// Revoke sets revoked_at on the user's live token. False when there was no
// such live token (unknown id, someone else's, or already revoked).
func (r *UserAPITokenRepo) Revoke(ctx context.Context, userID, tokenID uuid.UUID) (bool, error) {
	res, err := r.db.ExecContext(ctx, `UPDATE user_api_tokens SET revoked_at = now() WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, tokenID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// TouchLastUsed records a use, at most once per interval per token: the
// WHERE clause makes the write a no-op inside the interval, so a busy token
// does not rewrite its row on every request.
func (r *UserAPITokenRepo) TouchLastUsed(ctx context.Context, tokenID uuid.UUID, at time.Time, interval time.Duration) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE user_api_tokens SET last_used_at = $2
		 WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < $3)`,
		tokenID, at, at.Add(-interval))
	return err
}
