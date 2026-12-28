package postgres

import (
	"context"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestInviteRepo_Accept_ConditionalAndRowsAffected(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := NewInviteRepo(sqlx.NewDb(db, "postgres"))
	wsID := uuid.New()
	id := uuid.New()

	mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(id, nil).WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(wsID))
	expectWorkspaceTx(mock, wsID)
	mock.ExpectExec(`UPDATE user_invites SET accepted_at = NOW\(\) WHERE id = \$1 AND accepted_at IS NULL AND expires_at > NOW\(\)`).
		WithArgs(id).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.Accept(context.Background(), id))

	mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(id, nil).WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(wsID))
	expectWorkspaceTx(mock, wsID)
	mock.ExpectExec(`UPDATE user_invites SET accepted_at = NOW\(\) WHERE id = \$1 AND accepted_at IS NULL AND expires_at > NOW\(\)`).
		WithArgs(id).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	err = repo.Accept(context.Background(), id)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.StatusCode())
	assert.Contains(t, apiErr.Message, "invite is invalid or has expired")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserRepo_Create_UsesAmbientTx(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	xdb := sqlx.NewDb(db, "postgres")
	repo := NewUserRepo(xdb)

	now := time.Now().UTC()
	u := &domain.User{
		ID:        uuid.New(),
		Email:     "atomic@example.com",
		Name:      "Atomic",
		Username:  "atomic",
		IsActive:  true,
		CreatedAt: now,
		UpdatedAt: now,
	}

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO users`).
		WithArgs(u.ID, u.Email, u.PasswordHash, u.Name, u.Username, u.AvatarURL, u.IsActive, u.DisplayNameSelfSet, u.Locale, u.LocaleSetExplicitly, u.CreatedAt, u.UpdatedAt).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()

	tx, err := xdb.BeginTxx(context.Background(), nil)
	require.NoError(t, err)
	require.NoError(t, repo.Create(withAmbientTx(context.Background(), tx), u))
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}
