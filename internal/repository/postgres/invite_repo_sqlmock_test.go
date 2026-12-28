package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestUserIdentityRepo_InviteAcceptConditionalAndAtomic(t *testing.T) {
	t.Run("Accept succeeds when one row updated", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
		wsID := uuid.New()
		inviteID := uuid.New()

		mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(inviteID, nil).WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(wsID))
		expectWorkspaceTx(mock, wsID)
		mock.ExpectExec(`UPDATE user_invites SET accepted_at = NOW\(\) WHERE id = \$1 AND accepted_at IS NULL AND expires_at > NOW\(\)`).
			WithArgs(inviteID).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		require.NoError(t, repo.Accept(context.Background(), inviteID))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("Accept rejects zero rows affected", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
		wsID := uuid.New()
		inviteID := uuid.New()

		mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(inviteID, nil).WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(wsID))
		expectWorkspaceTx(mock, wsID)
		mock.ExpectExec(`UPDATE user_invites SET accepted_at = NOW\(\) WHERE id = \$1 AND accepted_at IS NULL AND expires_at > NOW\(\)`).
			WithArgs(inviteID).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()
		err = repo.Accept(context.Background(), inviteID)
		var apiErr *apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("AcceptWithMembership leaves the quota transaction open", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		db := sqlx.NewDb(rawDB, "postgres")
		repo := NewInviteRepo(db)
		inv := &domain.WorkspaceInvite{ID: uuid.New(), WorkspaceID: uuid.New(), Role: domain.RoleMember}
		userID := uuid.New()
		ctx := context.Background()
		mock.ExpectBegin()
		tx, err := db.BeginTxx(ctx, nil)
		require.NoError(t, err)
		mock.ExpectExec(`SELECT set_config`).WithArgs(inv.WorkspaceID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("UPDATE user_invites").WithArgs(inv.ID).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("SELECT id FROM workspace_members").WithArgs(inv.WorkspaceID, userID).WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("INSERT INTO workspace_members").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectRollback()
		require.NoError(t, repo.AcceptWithMembership(withAmbientTx(ctx, tx), inv, userID))
		require.NoError(t, tx.Rollback())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("AcceptWithMembership rolls back on lost race", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
		inv := &domain.WorkspaceInvite{ID: uuid.New(), WorkspaceID: uuid.New(), Role: domain.RoleMember}

		expectWorkspaceTx(mock, inv.WorkspaceID)
		mock.ExpectExec(`UPDATE user_invites SET accepted_at = NOW\(\) WHERE id = \$1 AND accepted_at IS NULL AND expires_at > NOW\(\)`).
			WithArgs(inv.ID).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		err = repo.AcceptWithMembership(context.Background(), inv, uuid.New())
		var apiErr *apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("AcceptWithMembership inserts membership atomically", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
		inv := &domain.WorkspaceInvite{ID: uuid.New(), WorkspaceID: uuid.New(), Role: domain.RoleMember}
		userID := uuid.New()

		expectWorkspaceTx(mock, inv.WorkspaceID)
		mock.ExpectExec(`UPDATE user_invites SET accepted_at = NOW\(\) WHERE id = \$1 AND accepted_at IS NULL AND expires_at > NOW\(\)`).
			WithArgs(inv.ID).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`SELECT id FROM workspace_members WHERE workspace_id = \$1 AND user_id = \$2`).
			WithArgs(inv.WorkspaceID, userID).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`INSERT INTO workspace_members`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		require.NoError(t, repo.AcceptWithMembership(context.Background(), inv, userID))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("AcceptWithMembership skips insert when already member and surfaces DB errors", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer rawDB.Close()
		repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
		inv := &domain.WorkspaceInvite{ID: uuid.New(), WorkspaceID: uuid.New(), Role: domain.RoleMember}
		userID := uuid.New()

		expectWorkspaceTx(mock, inv.WorkspaceID)
		mock.ExpectExec(`UPDATE user_invites`).WithArgs(inv.ID).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`SELECT id FROM workspace_members WHERE workspace_id = \$1 AND user_id = \$2`).
			WithArgs(inv.WorkspaceID, userID).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uuid.New()))
		mock.ExpectCommit()
		require.NoError(t, repo.AcceptWithMembership(context.Background(), inv, userID))

		expectWorkspaceTx(mock, inv.WorkspaceID)
		mock.ExpectExec(`UPDATE user_invites`).WithArgs(inv.ID).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`SELECT id FROM workspace_members`).WillReturnError(errors.New("query fail"))
		mock.ExpectRollback()
		require.Error(t, repo.AcceptWithMembership(context.Background(), inv, userID))

		wsID := uuid.New()
		mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(inv.ID, nil).WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(wsID))
		expectWorkspaceTx(mock, wsID)
		mock.ExpectExec(`UPDATE user_invites`).WithArgs(inv.ID).WillReturnError(errors.New("exec fail"))
		mock.ExpectRollback()
		require.Error(t, repo.Accept(context.Background(), inv.ID))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestInviteRepoScopedLookupAndRevoke(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
	ctx := context.Background()
	ws, id := uuid.New(), uuid.New()
	now := time.Now()
	invite := &domain.WorkspaceInvite{
		ID: id, WorkspaceID: ws, Email: "invitee@example.org", Role: domain.RoleMember,
		Token: uuid.NewString(), CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	begin := func() {
		mock.ExpectBegin()
		mock.ExpectExec("SELECT set_config").WithArgs(ws.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "workspace_id", "email", "role", "token", "expires_at", "created_at"}).
			AddRow(id, ws, invite.Email, invite.Role, invite.Token, invite.ExpiresAt, now)
	}
	begin()
	mock.ExpectExec("INSERT INTO user_invites").WithArgs(id, ws, invite.Email, invite.Role, invite.Token, nil, invite.ExpiresAt, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.Create(ctx, invite))

	begin()
	mock.ExpectQuery("FROM user_invites WHERE workspace_id").WithArgs(ws).WillReturnRows(rows())
	mock.ExpectCommit()
	pending, err := repo.ListByWorkspace(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, []domain.WorkspaceInvite{*invite}, pending)

	mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(nil, invite.Token).
		WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(ws))
	begin()
	mock.ExpectQuery("FROM user_invites WHERE workspace_id").WithArgs(ws, nil, invite.Token).WillReturnRows(rows())
	mock.ExpectCommit()
	got, err := repo.GetByToken(ctx, invite.Token)
	require.NoError(t, err)
	require.Equal(t, invite, got)

	mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(id, nil).
		WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(ws))
	begin()
	mock.ExpectExec("DELETE FROM user_invites WHERE workspace_id").WithArgs(ws, id).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.Delete(ctx, id))

	mock.ExpectQuery("SELECT mesh_invite_workspace").WithArgs(id, nil).
		WillReturnRows(sqlmock.NewRows([]string{"ws"}).AddRow(uuid.Nil))
	got, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Nil(t, got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInviteRepoDeleteExpiredAcrossWorkspaces(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer rawDB.Close()
	repo := NewInviteRepo(sqlx.NewDb(rawDB, "postgres"))
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	start := func() {
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT id FROM workspaces ORDER BY id").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(a).AddRow(b))
		mock.ExpectExec("SELECT set_config").WithArgs(a.String()).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("DELETE FROM user_invites WHERE workspace_id").WithArgs(a).WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectExec("SELECT set_config").WithArgs(b.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	start()
	mock.ExpectExec("DELETE FROM user_invites WHERE workspace_id").WithArgs(b).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	count, err := repo.DeleteExpired(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(3), count)

	start()
	failure := errors.New("delete failed")
	mock.ExpectExec("DELETE FROM user_invites WHERE workspace_id").WithArgs(b).WillReturnError(failure)
	mock.ExpectRollback()
	count, err = repo.DeleteExpired(ctx)
	require.ErrorIs(t, err, failure)
	require.Zero(t, count)
	require.NoError(t, mock.ExpectationsWereMet())
}
