package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstanceExtensionSettingRepo_StrictInstanceAdminWorkspaceID(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()

	adminWS := uuid.New()
	userID := uuid.New()
	repo := NewInstanceExtensionSettingRepo(sqlx.NewDb(rawDB, "postgres")).
		WithInstanceAdminWorkspaceID(adminWS)

	expectWorkspaceTx(mock, adminWS)
	mock.ExpectQuery(`SELECT EXISTS \([\s\S]*WHERE w\.id = \$2 AND w\.deleted_at IS NULL`).
		WithArgs(userID, adminWS).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectCommit()

	ok, err := repo.IsInstanceAdmin(context.Background(), userID)
	require.NoError(t, err)
	assert.False(t, ok)

	mock.ExpectQuery(`SELECT w\.id, w\.owner_id FROM workspaces w\s+WHERE w\.id = \$1 AND w\.deleted_at IS NULL`).
		WithArgs(adminWS).
		WillReturnError(sql.ErrNoRows)

	wsID, admins, err := repo.InstanceAdminTargets(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uuid.Nil, wsID)
	assert.Nil(t, admins)

	ownerID := uuid.New()
	adminID := uuid.New()
	mock.ExpectQuery(`SELECT w\.id, w\.owner_id FROM workspaces w\s+WHERE w\.id = \$1 AND w\.deleted_at IS NULL`).
		WithArgs(adminWS).
		WillReturnRows(sqlmock.NewRows([]string{"id", "owner_id"}).AddRow(adminWS, ownerID))
	expectWorkspaceTx(mock, adminWS)
	mock.ExpectQuery(`SELECT user_id FROM workspace_members\s+WHERE workspace_id = \$1`).
		WithArgs(adminWS).
		WillReturnRows(sqlmock.NewRows([]string{"user_id"}).AddRow(adminID))
	mock.ExpectCommit()

	wsID, admins, err = repo.InstanceAdminTargets(context.Background())
	require.NoError(t, err)
	assert.Equal(t, adminWS, wsID)
	assert.ElementsMatch(t, []uuid.UUID{ownerID, adminID}, admins)

	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInstanceExtensionSettingRepo_LegacyNilUsesOldestWorkspace(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()

	userID := uuid.New()
	repo := NewInstanceExtensionSettingRepo(sqlx.NewDb(rawDB, "postgres"))

	mock.ExpectQuery(`ORDER BY w\.created_at ASC, w\.id ASC LIMIT 1`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))

	ok, err := repo.IsInstanceAdmin(context.Background(), userID)
	require.NoError(t, err)
	assert.True(t, ok)

	oldestWS := uuid.New()
	ownerID := uuid.New()
	mock.ExpectQuery(`ORDER BY w\.created_at ASC, w\.id ASC LIMIT 1`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "owner_id"}).AddRow(oldestWS, ownerID))
	expectWorkspaceTx(mock, oldestWS)
	mock.ExpectQuery(`SELECT user_id FROM workspace_members\s+WHERE workspace_id = \$1`).
		WithArgs(oldestWS).
		WillReturnRows(sqlmock.NewRows([]string{"user_id"}))
	mock.ExpectCommit()

	wsID, admins, err := repo.InstanceAdminTargets(context.Background())
	require.NoError(t, err)
	assert.Equal(t, oldestWS, wsID)
	assert.Equal(t, []uuid.UUID{ownerID}, admins)

	require.NoError(t, mock.ExpectationsWereMet())
}
