package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

func TestUserIdentityRepo_CRUD(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

	now := time.Now().UTC().Truncate(time.Second)
	email := "alice@example.com"
	id := uuid.New()
	userID := uuid.New()
	ident := &domain.UserIdentity{
		ID:           id,
		UserID:       userID,
		Issuer:       "https://idp.example.invalid",
		Subject:      "sub-123",
		EmailAtLogin: &email,
		CreatedAt:    now,
		LastLoginAt:  now,
	}

	mock.ExpectExec(`INSERT INTO user_identities`).
		WithArgs(id, userID, ident.Issuer, ident.Subject, ident.EmailAtLogin, now, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	require.NoError(t, repo.Create(context.Background(), ident))

	mock.ExpectQuery(`SELECT id, user_id, issuer, subject, email_at_login, created_at, last_login_at FROM user_identities WHERE issuer = \$1 AND subject = \$2`).
		WithArgs(ident.Issuer, ident.Subject).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "issuer", "subject", "email_at_login", "created_at", "last_login_at"}).
			AddRow(id, userID, ident.Issuer, ident.Subject, email, now, now))
	got, err := repo.GetByIssuerSubject(context.Background(), ident.Issuer, ident.Subject)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, userID, got.UserID)

	mock.ExpectExec(`UPDATE user_identities`).
		WithArgs(id, now.Add(time.Minute), "alice@example.com").
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, repo.TouchLastLogin(context.Background(), id, "alice@example.com", now.Add(time.Minute)))

	mock.ExpectQuery(`SELECT id, user_id, issuer, subject, email_at_login, created_at, last_login_at FROM user_identities WHERE user_id = \$1`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "issuer", "subject", "email_at_login", "created_at", "last_login_at"}).
			AddRow(id, userID, ident.Issuer, ident.Subject, email, now, now))
	list, err := repo.ListByUserID(context.Background(), userID)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIdentityRepo_ProvisionOIDCUser_NewUserWithWorkspace(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

	now := time.Now().UTC().Truncate(time.Second)
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).
		WithArgs("https://idp.example.invalid", "sub-new").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
		WithArgs("https://idp.example.invalid", "sub-new").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
		WithArgs("new@example.com").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
		WithArgs("new").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectExec(`SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT INTO users`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`RELEASE SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT INTO user_identities`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`SELECT set_config`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO workspaces`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`INSERT INTO workspace_members`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	res, err := repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
		Issuer:                  "https://idp.example.invalid",
		Subject:                 "sub-new",
		Email:                   "New@Example.com",
		EmailVerified:           true,
		Name:                    "New User",
		CreatePersonalWorkspace: true,
		Now:                     now,
		GeneratePasswordHash:    func() (string, error) { return "$2a$10$hash", nil },
		UsernameCandidate:       func(int) string { return "new" },
	})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, "new@example.com", res.User.Email)
	assert.Equal(t, "new", res.User.Username)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIdentityRepo_ProvisionOIDCUser_NewUserInviteSkipsWorkspace(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).
		WithArgs("https://idp.example.invalid", "sub-inv").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectExec(`SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT INTO users`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`RELEASE SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT INTO user_identities`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	res, err := repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
		Issuer:                  "https://idp.example.invalid",
		Subject:                 "sub-inv",
		Email:                   "invitee@example.com",
		EmailVerified:           true,
		Name:                    "Invitee",
		CreatePersonalWorkspace: false,
		GeneratePasswordHash:    func() (string, error) { return "$2a$10$hash", nil },
		UsernameCandidate:       func(int) string { return "invitee" },
	})
	require.NoError(t, err)
	assert.True(t, res.Created)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIdentityRepo_ProvisionOIDCUser_RefusesUnverifiedEmailLink(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

	existingID := uuid.New()
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT id\s+FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
		WithArgs("existing@example.com").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existingID))
	mock.ExpectRollback()

	_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
		Issuer:        "https://idp.example.invalid",
		Subject:       "sub-unverified",
		Email:         "existing@example.com",
		EmailVerified: false,
	})
	require.ErrorIs(t, err, repository.ErrOIDCEmailConflict)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIdentityRepo_ProvisionOIDCUser_RefusesConflictingIssuerIdentity(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

	existingID := uuid.New()
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT id\s+FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existingID))
	mock.ExpectRollback()

	_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
		Issuer:        "https://idp.example.invalid",
		Subject:       "sub-second",
		Email:         "existing@example.com",
		EmailVerified: true,
	})
	require.ErrorIs(t, err, repository.ErrOIDCEmailConflict)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIdentityRepo_ProvisionOIDCUser_RefusesVerifiedEmailAutoLinkWithoutExistingIssuer(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

	existingID := uuid.New()
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT id\s+FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
		WithArgs("existing@example.com").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existingID))
	mock.ExpectRollback()

	_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
		Issuer:                  "https://idp.example.invalid",
		Subject:                 "sub-link",
		Email:                   "existing@example.com",
		EmailVerified:           true,
		CreatePersonalWorkspace: true,
	})
	require.ErrorIs(t, err, repository.ErrOIDCEmailConflict)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIdentityRepo_ProvisionOIDCUser_InsertUniqueConstraintHandling(t *testing.T) {
	t.Run("email constraint maps to conflict", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT id\s+FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
			WithArgs("alice").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec(`SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO users`).
			WillReturnError(&pq.Error{Code: "23505", Constraint: "ix_users_email_lower"})
		mock.ExpectExec(`ROLLBACK TO SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer:               "https://idp.example.invalid",
			Subject:              "sub-race-email",
			Email:                "alice@example.com",
			EmailVerified:        true,
			Name:                 "Alice",
			GeneratePasswordHash: func() (string, error) { return "$2a$10$hash", nil },
			UsernameCandidate:    func(int) string { return "alice" },
		})
		require.ErrorIs(t, err, repository.ErrOIDCEmailConflict)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("username collision retries next candidate", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT id\s+FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
			WithArgs("alice-0").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec(`SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO users`).
			WillReturnError(&pq.Error{Code: "23505", Constraint: "ix_users_username"})
		mock.ExpectExec(`ROLLBACK TO SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
			WithArgs("alice-1").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec(`SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO users`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec(`RELEASE SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO user_identities`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		res, err := repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer:               "https://idp.example.invalid",
			Subject:              "sub-race-uname",
			Email:                "alice@example.com",
			EmailVerified:        true,
			Name:                 "Alice",
			GeneratePasswordHash: func() (string, error) { return "$2a$10$hash", nil },
			UsernameCandidate: func(attempt int) string {
				if attempt == 0 {
					return "alice-0"
				}
				return "alice-1"
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "alice-1", res.User.Username)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestUserIdentityRepo_ExistingIdentityAndErrorBranches(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	userCols := []string{
		"id", "email", "password_hash", "display_name", "username", "avatar_url",
		"is_active", "display_name_self_set", "locale", "locale_set_explicitly",
		"service_agent_id", "created_at", "updated_at",
	}
	identCols := []string{"id", "user_id", "issuer", "subject", "email_at_login", "created_at", "last_login_at"}

	t.Run("GetByIssuerSubject not found and error, ListByUserID error", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2`).
			WillReturnError(sql.ErrNoRows)
		got, err := repo.GetByIssuerSubject(context.Background(), "iss", "sub")
		require.NoError(t, err)
		assert.Nil(t, got)

		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2`).
			WillReturnError(errors.New("boom"))
		_, err = repo.GetByIssuerSubject(context.Background(), "iss", "sub")
		require.Error(t, err)

		mock.ExpectQuery(`FROM user_identities WHERE user_id = \$1`).
			WillReturnError(errors.New("boom"))
		_, err = repo.ListByUserID(context.Background(), uuid.New())
		require.Error(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("existing identity active user updates last_login_at", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))
		identID := uuid.New()
		userID := uuid.New()

		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
			WillReturnRows(sqlmock.NewRows(identCols).AddRow(identID, userID, "https://idp.example.invalid", "sub-1", "a@example.com", now, now))
		mock.ExpectQuery(`FROM users\s+WHERE id = \$1`).
			WithArgs(userID).
			WillReturnRows(sqlmock.NewRows(userCols).AddRow(userID, "a@example.com", "h", "Alice", "alice", "", true, false, "en", false, nil, now, now))
		mock.ExpectExec(`UPDATE user_identities`).
			WithArgs(identID, now, "a@example.com").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		res, err := repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer:  "https://idp.example.invalid",
			Subject: "sub-1",
			Email:   "a@example.com",
			Now:     now,
		})
		require.NoError(t, err)
		assert.False(t, res.Created)
		assert.Equal(t, userID, res.User.ID)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("existing identity inactive or missing user returns ErrOIDCUserInactive", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			missing bool
		}{
			{name: "inactive", missing: false},
			{name: "missing", missing: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rawDB, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer rawDB.Close()
				repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))
				identID := uuid.New()
				userID := uuid.New()

				mock.ExpectBegin()
				mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).
					WillReturnRows(sqlmock.NewRows(identCols).AddRow(identID, userID, "https://idp.example.invalid", "sub-1", "a@example.com", now, now))
				q := mock.ExpectQuery(`FROM users\s+WHERE id = \$1`).WithArgs(userID)
				if tc.missing {
					q.WillReturnError(sql.ErrNoRows)
				} else {
					q.WillReturnRows(sqlmock.NewRows(userCols).AddRow(userID, "a@example.com", "h", "Alice", "alice", "", false, false, "en", false, nil, now, now))
				}
				mock.ExpectRollback()

				_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
					Issuer:  "https://idp.example.invalid",
					Subject: "sub-1",
					Email:   "a@example.com",
					Now:     now,
				})
				require.ErrorIs(t, err, repository.ErrOIDCUserInactive)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	})

	t.Run("new user long name truncation, nil/failing hash, username collision, identity 23505", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewUserIdentityRepo(sqlx.NewDb(rawDB, "postgres"))

		// Nil hash generator.
		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer: "https://idp.example.invalid", Subject: "s1", Email: "a@example.com",
		})
		require.Error(t, err)

		// Failing hash generator.
		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer: "https://idp.example.invalid", Subject: "s1", Email: "a@example.com",
			GeneratePasswordHash: func() (string, error) { return "", errors.New("bcrypt fail") },
		})
		require.Error(t, err)

		// Truncated name + existing username skipped + identity insert 23505 -> ErrOIDCEmailConflict.
		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
			WithArgs("u-0").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM users WHERE lower\(username\) = lower\(\$1\)\)`).
			WithArgs("u-1").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectExec(`SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO users`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec(`RELEASE SAVEPOINT oidc_user_insert`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO user_identities`).WillReturnError(&pq.Error{Code: "23505"})
		mock.ExpectRollback()
		_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer: "https://idp.example.invalid", Subject: "s2", Email: "a@example.com",
			Name:                 strings.Repeat("x", 120),
			GeneratePasswordHash: func() (string, error) { return "$2a$10$hash", nil },
			UsernameCandidate: func(attempt int) string {
				if attempt == 0 {
					return "u-0"
				}
				return "u-1"
			},
		})
		require.ErrorIs(t, err, repository.ErrOIDCEmailConflict)

		// Empty name defaults to email, nil UsernameCandidate returns error.
		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM user_identities WHERE issuer = \$1 AND subject = \$2 FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`FROM users\s+WHERE lower\(email\) = lower\(\$1\)\s+FOR UPDATE`).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		_, err = repo.ProvisionOIDCUser(context.Background(), repository.OIDCProvisionInput{
			Issuer: "https://idp.example.invalid", Subject: "s3", Email: "a@example.com",
			GeneratePasswordHash: func() (string, error) { return "$2a$10$hash", nil },
		})
		require.Error(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
