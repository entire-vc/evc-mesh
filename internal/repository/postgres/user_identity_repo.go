package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

// UserIdentityRepo implements repository.UserIdentityRepository and
// repository.OIDCProvisioner with PostgreSQL.
type UserIdentityRepo struct {
	db *sqlx.DB
}

// NewUserIdentityRepo creates a new UserIdentityRepo.
func NewUserIdentityRepo(db *sqlx.DB) *UserIdentityRepo {
	return &UserIdentityRepo{db: db}
}

const userIdentityCols = `id, user_id, issuer, subject, email_at_login, created_at, last_login_at`

func (r *UserIdentityRepo) GetByIssuerSubject(ctx context.Context, issuer, subject string) (*domain.UserIdentity, error) {
	const q = `SELECT ` + userIdentityCols + ` FROM user_identities WHERE issuer = $1 AND subject = $2`
	var identity domain.UserIdentity
	if err := r.db.GetContext(ctx, &identity, q, issuer, subject); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &identity, nil
}

func (r *UserIdentityRepo) Create(ctx context.Context, identity *domain.UserIdentity) error {
	const q = `
		INSERT INTO user_identities (id, user_id, issuer, subject, email_at_login, created_at, last_login_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`
	_, err := r.db.ExecContext(ctx, q,
		identity.ID, identity.UserID, identity.Issuer, identity.Subject,
		identity.EmailAtLogin, identity.CreatedAt, identity.LastLoginAt,
	)
	return err
}

func (r *UserIdentityRepo) TouchLastLogin(ctx context.Context, id uuid.UUID, emailAtLogin string, at time.Time) error {
	const q = `
		UPDATE user_identities
		   SET last_login_at = $2,
		       email_at_login = COALESCE(NULLIF($3, ''), email_at_login)
		 WHERE id = $1
	`
	_, err := r.db.ExecContext(ctx, q, id, at, emailAtLogin)
	return err
}

func (r *UserIdentityRepo) ListByUserID(ctx context.Context, userID uuid.UUID) ([]domain.UserIdentity, error) {
	const q = `SELECT ` + userIdentityCols + ` FROM user_identities WHERE user_id = $1 ORDER BY created_at ASC, id ASC`
	var identities []domain.UserIdentity
	if err := r.db.SelectContext(ctx, &identities, q, userID); err != nil {
		return nil, err
	}
	return identities, nil
}

// ProvisionOIDCUser resolves an OIDC (issuer, subject) inside a single
// transaction serialized by an advisory lock on (issuer, subject):
//   - Existing identity: updates last_login_at and returns the linked active user.
//   - No identity, email already exists: refuses with ErrOIDCEmailConflict (no
//     default email auto-linking, even when email_verified is true).
//   - New user: creates the user with an unusable password hash, links the
//     identity, and when CreatePersonalWorkspace is true creates exactly one
//     personal workspace with RoleOwner membership.
func (r *UserIdentityRepo) ProvisionOIDCUser(ctx context.Context, in repository.OIDCProvisionInput) (*repository.OIDCProvisionResult, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// JSON preserves the pair boundaries without putting a NUL in PostgreSQL text.
	if _, err = tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended(
			'oidc_sub:' || jsonb_build_array($1::text, $2::text)::text, 0))`,
		in.Issuer, in.Subject,
	); err != nil {
		return nil, err
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	var emailPtr *string
	if email != "" {
		emailPtr = &email
	}

	displayName := strings.TrimSpace(in.Name)
	hasName := displayName != "" && !strings.EqualFold(displayName, email)
	if displayName == "" {
		displayName = email
	}
	if runes := []rune(displayName); len(runes) > 100 {
		displayName = string(runes[:100])
	}

	// 1. Existing (issuer, subject) identity.
	var identity domain.UserIdentity
	err = tx.GetContext(ctx, &identity,
		`SELECT `+userIdentityCols+` FROM user_identities WHERE issuer = $1 AND subject = $2 FOR UPDATE`,
		in.Issuer, in.Subject,
	)
	if err == nil {
		user, uerr := getUserForOIDCUpdate(ctx, tx, identity.UserID)
		if uerr != nil {
			return nil, uerr
		}
		if user == nil || !user.IsActive {
			return nil, repository.ErrOIDCUserInactive
		}
		if !user.DisplayNameSelfSet && hasName && displayName != user.Name {
			if _, err = tx.ExecContext(ctx, `
				UPDATE users SET display_name = $2, updated_at = $3 WHERE id = $1`,
				user.ID, displayName, now,
			); err != nil {
				return nil, err
			}
			user.Name = displayName
			user.UpdatedAt = now
		}
		if _, err = tx.ExecContext(ctx, `
			UPDATE user_identities
			   SET last_login_at = $2,
			       email_at_login = COALESCE(NULLIF($3, ''), email_at_login)
			 WHERE id = $1`,
			identity.ID, now, email,
		); err != nil {
			return nil, err
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return nil, commitErr
		}
		return &repository.OIDCProvisionResult{User: user, Created: false}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// 2. Strict (issuer, subject) binding: never auto-link to a pre-existing
	// account by email (even when email_verified is true), closing the
	// pre-account takeover and cross-issuer account-merging vectors.
	var existingID uuid.UUID
	err = tx.GetContext(ctx, &existingID, `
		SELECT id
		  FROM users
		 WHERE lower(email) = lower($1)
		 FOR UPDATE`,
		email,
	)
	if err == nil {
		return nil, repository.ErrOIDCEmailConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// 3. Provision a new user, its identity link, and optionally one personal workspace.
	if in.GeneratePasswordHash == nil {
		return nil, fmt.Errorf("missing password hash generator for OIDC user provisioning")
	}
	passwordHash, err := in.GeneratePasswordHash()
	if err != nil {
		return nil, fmt.Errorf("generate unusable password hash: %w", err)
	}
	locale := in.DefaultLocale
	if locale == "" {
		locale = domain.DefaultLocale
	}
	var user *domain.User
	nextAttempt := 0
	for retry := 0; retry < 10; retry++ {
		username, attemptUsed, uerr := pickUniqueUsernameTx(ctx, tx, in.UsernameCandidate, nextAttempt)
		if uerr != nil {
			return nil, uerr
		}
		nextAttempt = attemptUsed + 1

		candidate := &domain.User{
			ID:                  uuid.New(),
			Email:               email,
			PasswordHash:        passwordHash,
			Name:                displayName,
			Username:            username,
			IsActive:            true,
			DisplayNameSelfSet:  false,
			Locale:              locale,
			LocaleSetExplicitly: false,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if _, err = tx.ExecContext(ctx, `SAVEPOINT oidc_user_insert`); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO users (id, email, password_hash, display_name, username, avatar_url, is_active, display_name_self_set, locale, locale_set_explicitly, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			candidate.ID, candidate.Email, candidate.PasswordHash, candidate.Name, candidate.Username,
			candidate.AvatarURL, candidate.IsActive, candidate.DisplayNameSelfSet, candidate.Locale,
			candidate.LocaleSetExplicitly, candidate.CreatedAt, candidate.UpdatedAt,
		); err != nil {
			if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT oidc_user_insert`); rbErr != nil {
				return nil, rbErr
			}
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				switch pqErr.Constraint {
				case "ix_users_email_lower", "users_email_key":
					return nil, repository.ErrOIDCEmailConflict
				case "ix_users_username", "users_username_key":
					continue
				}
			}
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `RELEASE SAVEPOINT oidc_user_insert`); err != nil {
			return nil, err
		}
		user = candidate
		break
	}
	if user == nil {
		return nil, fmt.Errorf("could not allocate unique username")
	}

	if _, err = tx.ExecContext(ctx, `
		INSERT INTO user_identities (id, user_id, issuer, subject, email_at_login, created_at, last_login_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		uuid.New(), user.ID, in.Issuer, in.Subject, emailPtr, now, now,
	); err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, repository.ErrOIDCEmailConflict
		}
		return nil, err
	}

	if in.CreatePersonalWorkspace {
		wsName := domain.PersonalWorkspaceName(in.Name, email, locale)
		wsID := uuid.New()
		if scopeErr := setWorkspaceScope(ctx, tx, wsID); scopeErr != nil {
			return nil, scopeErr
		}
		wsSlug := fmt.Sprintf("ws-%s", user.ID.String()[:8])
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO workspaces (id, name, slug, owner_id, settings, created_at, updated_at)
			VALUES ($1, $2, $3, $4, '{}'::jsonb, $5, $6)`,
			wsID, wsName, wsSlug, user.ID, now, now,
		); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			uuid.New(), wsID, user.ID, domain.RoleOwner, now, now,
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &repository.OIDCProvisionResult{User: user, Created: true}, nil
}

func getUserForOIDCUpdate(ctx context.Context, tx *sqlx.Tx, userID uuid.UUID) (*domain.User, error) {
	var user domain.User
	err := tx.GetContext(ctx, &user, `
		SELECT id, email, password_hash, display_name, COALESCE(username, '') AS username,
		       COALESCE(avatar_url, '') AS avatar_url, is_active, display_name_self_set,
		       locale, locale_set_explicitly, service_agent_id, created_at, updated_at
		  FROM users
		 WHERE id = $1 FOR UPDATE`,
		userID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func pickUniqueUsernameTx(ctx context.Context, tx *sqlx.Tx, candidateFn func(attempt int) string, startAttempt int) (username string, nextAttempt int, err error) {
	if candidateFn == nil {
		return "", 0, fmt.Errorf("missing username candidate generator")
	}
	for attempt := startAttempt; attempt < startAttempt+1000; attempt++ {
		candidate := candidateFn(attempt)
		var exists bool
		if err := tx.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(username) = lower($1))`, candidate); err != nil {
			return "", 0, err
		}
		if !exists {
			return candidate, attempt, nil
		}
	}
	return "", 0, fmt.Errorf("could not allocate unique username")
}
