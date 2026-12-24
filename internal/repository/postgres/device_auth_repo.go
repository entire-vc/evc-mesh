package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// DeviceAuthRepo stores RFC 8628 device authorization codes in PostgreSQL.
type DeviceAuthRepo struct {
	db *sqlx.DB
}

// NewDeviceAuthRepo builds a DeviceAuthRepo.
func NewDeviceAuthRepo(db *sqlx.DB) *DeviceAuthRepo {
	return &DeviceAuthRepo{db: db}
}

const deviceAuthCols = `id, device_code_sha256, user_code, client_name, device_label,
	requested_scopes, status, interval_seconds, last_polled_at, user_id, workspace_id,
	workspace_name, user_email, approved_scopes, token_id, encrypted_token,
	expires_at, approved_at, consumed_at, created_at`

// ErrDeviceAuthUserCodeCollision signals a unique constraint violation on
// user_code during Create so the service can retry with a fresh code.
var ErrDeviceAuthUserCodeCollision = errors.New("device auth user_code collision")

// Create inserts a pending device authorization code.
func (r *DeviceAuthRepo) Create(ctx context.Context, code *domain.DeviceAuthCode) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO device_auth_codes (
			id, device_code_sha256, user_code, client_name, device_label,
			requested_scopes, status, interval_seconds, expires_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		code.ID, code.DeviceCodeSHA256, code.UserCode, code.ClientName, code.DeviceLabel,
		code.RequestedScopes, code.Status, code.IntervalSeconds, code.ExpiresAt, code.CreatedAt,
	)
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.Constraint == "uq_device_auth_codes_user_code" {
		return ErrDeviceAuthUserCodeCollision
	}
	return err
}

// GetByUserCode returns the device auth row for a normalized user_code, or (nil, nil).
func (r *DeviceAuthRepo) GetByUserCode(ctx context.Context, userCode string) (*domain.DeviceAuthCode, error) {
	var out domain.DeviceAuthCode
	err := r.db.GetContext(ctx, &out, `SELECT `+deviceAuthCols+` FROM device_auth_codes WHERE user_code = $1`, userCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Approve atomically transitions a pending, unexpired code to approved and
// stores the AES-256-GCM encrypted token while tightening expires_at to at
// most approvedExpiry. Returns false when the code is no longer pending or
// already expired.
func (r *DeviceAuthRepo) Approve(
	ctx context.Context,
	id uuid.UUID,
	userID, workspaceID uuid.UUID,
	workspaceName, userEmail string,
	approvedScopes []string,
	tokenID uuid.UUID,
	encryptedToken string,
	now, approvedExpiry time.Time,
) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE device_auth_codes
		   SET status = 'approved',
		       user_id = $2,
		       workspace_id = $3,
		       workspace_name = $4,
		       user_email = $5,
		       approved_scopes = $6,
		       token_id = $7,
		       encrypted_token = $8,
		       approved_at = $9,
		       expires_at = LEAST(expires_at, $10)
		 WHERE id = $1
		   AND status = 'pending'
		   AND expires_at > $9`,
		id, userID, workspaceID, workspaceName, userEmail,
		pq.StringArray(approvedScopes), tokenID, encryptedToken, now, approvedExpiry,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Deny atomically transitions a pending, unexpired code to denied.
func (r *DeviceAuthRepo) Deny(ctx context.Context, id, userID uuid.UUID, now time.Time) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE device_auth_codes
		   SET status = 'denied',
		       user_id = $2,
		       encrypted_token = NULL
		 WHERE id = $1
		   AND status = 'pending'
		   AND expires_at > $3`,
		id, userID, now,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Poll inspects and atomically updates a device code row under FOR UPDATE.
//   - Unknown / expired / consumed → expired_token
//   - Denied → access_denied
//   - Pending within interval → bumps interval_seconds (capped at maxInterval) and returns slow_down
//   - Pending past interval (or first poll) → updates last_polled_at and returns authorization_pending
//   - Approved & unexpired → atomically transitions to consumed, clears encrypted_token to NULL,
//     and returns the pre-update ciphertext exactly once.
func (r *DeviceAuthRepo) Poll(ctx context.Context, digest string, now time.Time, slowDownStep, maxInterval int) (*domain.DeviceAuthPollOutcome, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var row domain.DeviceAuthCode
	err = tx.GetContext(ctx, &row, `SELECT `+deviceAuthCols+` FROM device_auth_codes WHERE device_code_sha256 = $1 FOR UPDATE`, digest)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.DeviceAuthPollOutcome{State: "expired_token"}, nil
	}
	if err != nil {
		return nil, err
	}

	// Expired or already consumed: also scrub any lingering ciphertext.
	if !now.Before(row.ExpiresAt) || row.Status == domain.DeviceAuthStatusConsumed {
		if row.EncryptedToken != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE device_auth_codes SET encrypted_token = NULL WHERE id = $1`, row.ID); err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
		}
		return &domain.DeviceAuthPollOutcome{State: "expired_token"}, nil
	}

	switch row.Status {
	case domain.DeviceAuthStatusDenied:
		return &domain.DeviceAuthPollOutcome{State: "access_denied"}, nil

	case domain.DeviceAuthStatusPending:
		interval := row.IntervalSeconds
		if interval < 1 {
			interval = 5
		}
		if row.LastPolledAt != nil && now.Sub(*row.LastPolledAt) < time.Duration(interval)*time.Second {
			nextInterval := interval + slowDownStep
			if nextInterval > maxInterval {
				nextInterval = maxInterval
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE device_auth_codes
				   SET interval_seconds = $2, last_polled_at = $3
				 WHERE id = $1`,
				row.ID, nextInterval, now,
			); err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return &domain.DeviceAuthPollOutcome{State: "slow_down", NextInterval: nextInterval}, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE device_auth_codes SET last_polled_at = $2 WHERE id = $1`, row.ID, now); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &domain.DeviceAuthPollOutcome{State: "authorization_pending"}, nil

	case domain.DeviceAuthStatusApproved:
		if row.EncryptedToken == nil || *row.EncryptedToken == "" || row.WorkspaceID == nil {
			return &domain.DeviceAuthPollOutcome{State: "expired_token"}, nil
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE device_auth_codes
			   SET status = 'consumed',
			       encrypted_token = NULL,
			       consumed_at = $2,
			       last_polled_at = $2
			 WHERE id = $1
			   AND status = 'approved'
			   AND expires_at > $2
			   AND encrypted_token IS NOT NULL`,
			row.ID, now,
		)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return &domain.DeviceAuthPollOutcome{State: "expired_token"}, nil
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		scopes := make([]string, len(row.ApprovedScopes))
		copy(scopes, row.ApprovedScopes)
		return &domain.DeviceAuthPollOutcome{
			State:          "approved",
			ID:             row.ID,
			EncryptedToken: *row.EncryptedToken,
			WorkspaceID:    *row.WorkspaceID,
			WorkspaceName:  row.WorkspaceName,
			UserEmail:      row.UserEmail,
			ApprovedScopes: scopes,
		}, nil

	default:
		return &domain.DeviceAuthPollOutcome{State: "expired_token"}, nil
	}
}

// ListUserWorkspaces returns every live workspace the user owns or is a member
// of, together with their effective role (owner beats workspace_members.role).
func (r *DeviceAuthRepo) ListUserWorkspaces(ctx context.Context, userID uuid.UUID) ([]domain.DeviceAuthWorkspace, error) {
	out := []domain.DeviceAuthWorkspace{}
	err := r.db.SelectContext(ctx, &out, `
		SELECT w.id, w.name, w.slug,
		       CASE
		           WHEN w.owner_id = $1 THEN 'owner'
		           ELSE wm.role
		       END AS role
		  FROM workspaces w
		  LEFT JOIN workspace_members wm
		    ON wm.workspace_id = w.id AND wm.user_id = $1
		 WHERE w.deleted_at IS NULL
		   AND (w.owner_id = $1 OR (wm.user_id IS NOT NULL AND wm.role IS NOT NULL))
		 ORDER BY w.created_at ASC, w.id ASC`,
		userID,
	)
	return out, err
}

// CleanupExpired scrubs encrypted_token on any row past expires_at and deletes
// rows that have been expired longer than retention.
func (r *DeviceAuthRepo) CleanupExpired(ctx context.Context, now time.Time, retention time.Duration) (int64, error) {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE device_auth_codes
		   SET encrypted_token = NULL
		 WHERE encrypted_token IS NOT NULL
		   AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	res, err := r.db.ExecContext(ctx, `
		DELETE FROM device_auth_codes
		 WHERE expires_at <= $1`, now.Add(-retention))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
