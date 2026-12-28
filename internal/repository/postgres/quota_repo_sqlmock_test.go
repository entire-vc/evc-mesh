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
	"github.com/entire-vc/evc-mesh/internal/repository"
)

func newQuotaRepoMock(t *testing.T) (*QuotaRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewQuotaRepo(sqlx.NewDb(db, "postgres")), mock
}

func TestQuotaRepo_CanonicalQueries(t *testing.T) {
	repo, mock := newQuotaRepoMock(t)
	wsID := uuid.New()

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(wsID))
	mock.ExpectExec(`SELECT set_config\('app.current_workspace_id', \$1, true\)`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*FROM agents.*agent_workspace_grants.*revoked_at IS NULL.*deleted_at IS NULL.*reader_project_id IS NULL`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))
	mock.ExpectQuery(`(?s)SELECT COUNT\(DISTINCT wm\.user_id\).*FROM workspace_members`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery(`(?s)SELECT COUNT\(DISTINCT lower\(trim\(wi\.email\)\)\).*FROM user_invites wi.*accepted_at IS NULL.*expires_at > NOW\(\).*NOT EXISTS`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectCommit()

	err := repo.RunWithWorkspaceLock(context.Background(), wsID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		agents, err := q.CountWorkspaceAgents(txCtx, wsID)
		require.NoError(t, err)
		assert.Equal(t, 4, agents)

		active, pending, err := q.CountWorkspaceUsers(txCtx, wsID)
		require.NoError(t, err)
		assert.Equal(t, 2, active)
		assert.Equal(t, 1, pending)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotaRepo_ListAdminWorkspaces_WithoutUserIdentitiesTable(t *testing.T) {
	repo, mock := newQuotaRepoMock(t)
	wsID := uuid.New()
	ownerID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)

	mock.ExpectQuery(`SELECT COUNT\(\*\)`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`(?s)SELECT.*w\.id.*owner_casdoor_user_id.*FROM workspaces w.*LEFT JOIN workspace_quotas wq`).
		WithArgs(50, 0).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "slug", "owner_id", "billing_plan_id", "billing_customer_id",
			"created_at", "last_activity_at", "read_only_mode", "read_only_reason",
			"expires_at", "owner_casdoor_user_id", "owner_email",
		}).AddRow(
			wsID, "Acme", "acme", ownerID, "starter", "cus_123",
			now, now, false, nil,
			nil, "casdoor-sub-1", "owner@example.com",
		))
	mock.ExpectQuery(`SELECT to_regclass\('public\.user_identities'\) IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

	items, total, err := repo.ListAdminWorkspaces(context.Background(), domain.AdminWorkspaceFilter{})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, items, 1)
	assert.Equal(t, wsID, items[0].ID)
	assert.Equal(t, "starter", items[0].BillingPlanID)
	assert.Equal(t, []domain.OwnerIdentity{{
		Issuer:  "casdoor",
		Subject: "casdoor-sub-1",
		Email:   "owner@example.com",
	}}, items[0].OwnerIdentities)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotaRepo_ListAdminWorkspaces_PR1UserIdentitiesSchemaAndFilters(t *testing.T) {
	tenantDB, _, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tenantDB.Close() })

	sysDB, sysMock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sysDB.Close() })

	repo := NewQuotaRepo(sqlx.NewDb(tenantDB, "postgres")).WithSystemDB(sqlx.NewDb(sysDB, "postgres"))
	wsID := uuid.New()
	ownerID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(24 * time.Hour)
	reason := "trial_expired"
	ro := true

	sysMock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*LEFT JOIN workspace_quotas wq.*COALESCE\(wq\.read_only_mode, FALSE\) = \$1.*wq\.expires_at IS NOT NULL AND wq\.expires_at <= \$2`).
		WithArgs(true, expires).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	sysMock.ExpectQuery(`(?s)SELECT.*w\.id.*wq\.read_only_mode.*wq\.read_only_reason.*wq\.expires_at.*FROM workspaces w.*LEFT JOIN workspace_quotas wq`).
		WithArgs(true, expires, 50, 0).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "slug", "owner_id", "billing_plan_id", "billing_customer_id",
			"created_at", "last_activity_at", "read_only_mode", "read_only_reason",
			"expires_at", "owner_casdoor_user_id", "owner_email",
		}).AddRow(
			wsID, "Beta", "beta", ownerID, "trial", "cus_999",
			now, now, true, reason,
			expires, "casdoor-sub-1", "owner@example.com",
		))
	sysMock.ExpectQuery(`SELECT to_regclass\('public\.user_identities'\) IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	sysMock.ExpectQuery(`(?s)SELECT column_name.*FROM information_schema\.columns.*table_name = 'user_identities'`).
		WillReturnRows(sqlmock.NewRows([]string{"column_name"}).
			AddRow("id").
			AddRow("user_id").
			AddRow("issuer").
			AddRow("subject").
			AddRow("email_at_login").
			AddRow("created_at").
			AddRow("last_login_at"))
	sysMock.ExpectQuery(`(?s)SELECT user_id, issuer, subject, COALESCE\(email_at_login, ''\) AS email.*FROM user_identities.*WHERE user_id = ANY\(\$1\)`).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "issuer", "subject", "email"}).
			AddRow(ownerID, "casdoor", "casdoor-sub-1", "owner@example.com").
			AddRow(ownerID, "https://accounts.google.com", "google-sub-42", "owner@gmail.com"))

	items, total, err := repo.ListAdminWorkspaces(context.Background(), domain.AdminWorkspaceFilter{
		ReadOnlyMode:  &ro,
		ExpiresBefore: &expires,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, items, 1)
	assert.True(t, items[0].ReadOnlyMode)
	require.NotNil(t, items[0].ReadOnlyReason)
	assert.Equal(t, "trial_expired", *items[0].ReadOnlyReason)
	require.NotNil(t, items[0].ExpiresAt)
	assert.Equal(t, expires, *items[0].ExpiresAt)
	assert.Equal(t, []domain.OwnerIdentity{
		{Issuer: "casdoor", Subject: "casdoor-sub-1", Email: "owner@example.com"},
		{Issuer: "https://accounts.google.com", Subject: "google-sub-42", Email: "owner@gmail.com"},
	}, items[0].OwnerIdentities)
	require.NoError(t, sysMock.ExpectationsWereMet())
}

func TestQuotaRepo_SystemDBRouting_ResolveTaskCountAgentsAndUpdateLimits(t *testing.T) {
	tenantDB, tenantMock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tenantDB.Close() })

	sysDB, sysMock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sysDB.Close() })

	repo := NewQuotaRepo(sqlx.NewDb(tenantDB, "postgres")).WithSystemDB(sqlx.NewDb(sysDB, "postgres"))
	wsID := uuid.New()
	taskID := uuid.New()
	ownerID := uuid.New()

	// ResolveTaskWorkspace uses systemDB.
	sysMock.ExpectQuery(`(?s)SELECT p\.workspace_id.*FROM tasks t.*JOIN projects p`).
		WithArgs(taskID).
		WillReturnRows(sqlmock.NewRows([]string{"workspace_id"}).AddRow(wsID))
	gotWS, err := repo.ResolveTaskWorkspace(context.Background(), taskID)
	require.NoError(t, err)
	assert.Equal(t, wsID, gotWS)

	// RunWithWorkspaceLock and CountWorkspaceAgents share the tenant transaction.
	tenantMock.ExpectBegin()
	tenantMock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(wsID))
	tenantMock.ExpectExec(`SELECT set_config\('app.current_workspace_id', \$1, true\)`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	tenantMock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*FROM agents.*agent_workspace_grants.*mesh_agent_needs_slot`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(7))
	tenantMock.ExpectCommit()

	err = repo.RunWithWorkspaceLock(context.Background(), wsID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		n, cErr := q.CountWorkspaceAgents(txCtx, wsID)
		require.NoError(t, cErr)
		assert.Equal(t, 7, n)
		return nil
	})
	require.NoError(t, err)

	// UpdateWorkspaceLimits runs WithExplicitWorkspaceTx on systemDB and sets GUC.
	ro := true
	sysMock.ExpectBegin()
	sysMock.ExpectExec(`SELECT set_config\('app.current_workspace_id', \$1, true\)`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	sysMock.ExpectQuery(`SELECT owner_id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}).AddRow(ownerID))
	sysMock.ExpectExec(`(?s)INSERT INTO workspace_quotas.*ON CONFLICT`).
		WithArgs(wsID, "admin_token").
		WillReturnResult(sqlmock.NewResult(0, 1))
	sysMock.ExpectExec(`(?s)UPDATE workspace_quotas SET read_only_mode = \$1`).
		WithArgs(true, "admin_token", wsID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	sysMock.ExpectCommit()

	require.NoError(t, repo.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{ReadOnlyMode: &ro}, "admin_token"))
	require.NoError(t, tenantMock.ExpectationsWereMet())
	require.NoError(t, sysMock.ExpectationsWereMet())
}

func TestQuotaRepo_UserAndWorkspaceLocks_StandaloneAndAmbientTx(t *testing.T) {
	repo, mock := newQuotaRepoMock(t)
	userID := uuid.New()
	wsID := uuid.New()
	sentinel := assert.AnError

	// WithSystemDB(nil) keeps existing systemDB; sysDB falls back to db if nil.
	assert.Same(t, repo, repo.WithSystemDB(nil))
	assert.NotNil(t, (&QuotaRepo{db: repo.db}).sysDB())
	assert.Nil(t, ambientTxFromContext(context.Background()))
	assert.Nil(t, ambientTxFromContext(context.TODO()))

	// Standalone RunWithUserLock: happy path.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(userID))
	mock.ExpectCommit()
	require.NoError(t, repo.RunWithUserLock(context.Background(), userID, func(context.Context, repository.QuotaTxReader) error {
		return nil
	}))

	// Standalone RunWithUserLock: user not found rolls back.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()
	err := repo.RunWithUserLock(context.Background(), userID, func(context.Context, repository.QuotaTxReader) error { return nil })
	assert.ErrorContains(t, err, "User not found")

	// Standalone RunWithUserLock: query error rolls back.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnError(sentinel)
	mock.ExpectRollback()
	assert.ErrorIs(t, repo.RunWithUserLock(context.Background(), userID, func(context.Context, repository.QuotaTxReader) error { return nil }), sentinel)

	// Standalone RunWithUserLock: callback error rolls back.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(userID))
	mock.ExpectRollback()
	assert.ErrorIs(t, repo.RunWithUserLock(context.Background(), userID, func(context.Context, repository.QuotaTxReader) error { return sentinel }), sentinel)

	// Ambient tx RunWithUserLock: happy, not found, query error.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(userID))
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \$1 FOR UPDATE`).
		WithArgs(userID).
		WillReturnError(sentinel)
	mock.ExpectRollback()
	tx, err := repo.db.BeginTxx(context.Background(), nil)
	require.NoError(t, err)
	ambientCtx := withAmbientTx(context.Background(), tx)
	require.NoError(t, repo.RunWithUserLock(ambientCtx, userID, func(context.Context, repository.QuotaTxReader) error { return nil }))
	assert.ErrorContains(t, repo.RunWithUserLock(ambientCtx, userID, func(context.Context, repository.QuotaTxReader) error { return nil }), "User not found")
	assert.ErrorIs(t, repo.RunWithUserLock(ambientCtx, userID, func(context.Context, repository.QuotaTxReader) error { return nil }), sentinel)
	require.NoError(t, tx.Rollback())

	// Standalone RunWithWorkspaceLock: not found, set_config error, fn error.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()
	assert.ErrorContains(t, repo.RunWithWorkspaceLock(context.Background(), wsID, func(context.Context, repository.QuotaTxReader) error { return nil }), "Workspace not found")

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(wsID))
	mock.ExpectExec(`SELECT set_config`).
		WithArgs(wsID.String()).
		WillReturnError(sentinel)
	mock.ExpectRollback()
	assert.ErrorContains(t, repo.RunWithWorkspaceLock(context.Background(), wsID, func(context.Context, repository.QuotaTxReader) error { return nil }), "set workspace RLS context")

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(wsID))
	mock.ExpectExec(`SELECT set_config`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()
	assert.ErrorIs(t, repo.RunWithWorkspaceLock(context.Background(), wsID, func(context.Context, repository.QuotaTxReader) error { return sentinel }), sentinel)

	// Ambient tx RunWithWorkspaceLock: happy, not found, set_config error.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(wsID))
	mock.ExpectExec(`SELECT set_config`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SELECT id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(wsID))
	mock.ExpectExec(`SELECT set_config`).
		WithArgs(wsID.String()).
		WillReturnError(sentinel)
	mock.ExpectRollback()
	tx2, err := repo.db.BeginTxx(context.Background(), nil)
	require.NoError(t, err)
	ambientCtx2 := withAmbientTx(context.Background(), tx2)
	require.NoError(t, repo.RunWithWorkspaceLock(ambientCtx2, wsID, func(context.Context, repository.QuotaTxReader) error { return nil }))
	assert.ErrorContains(t, repo.RunWithWorkspaceLock(ambientCtx2, wsID, func(context.Context, repository.QuotaTxReader) error { return nil }), "Workspace not found")
	assert.ErrorContains(t, repo.RunWithWorkspaceLock(ambientCtx2, wsID, func(context.Context, repository.QuotaTxReader) error { return nil }), "set workspace RLS context")
	require.NoError(t, tx2.Rollback())

	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotaRepo_ResolveTaskWorkspace_ExplicitTxAndErrors(t *testing.T) {
	repo, mock := newQuotaRepoMock(t)
	wsID := uuid.New()
	taskID := uuid.New()
	sentinel := assert.AnError

	// With workspace context and single pool: uses WithExplicitWorkspaceTx.
	ctxWithWS := repository.WithWorkspaceID(context.Background(), wsID)
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config\('app.current_workspace_id', \$1, true\)`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)SELECT p\.workspace_id.*FROM tasks t.*JOIN projects p`).
		WithArgs(taskID).
		WillReturnRows(sqlmock.NewRows([]string{"workspace_id"}).AddRow(wsID))
	mock.ExpectCommit()
	got, err := repo.ResolveTaskWorkspace(ctxWithWS, taskID)
	require.NoError(t, err)
	assert.Equal(t, wsID, got)

	// Not found returns 404 apierror.
	mock.ExpectQuery(`(?s)SELECT p\.workspace_id.*FROM tasks t.*JOIN projects p`).
		WithArgs(taskID).
		WillReturnRows(sqlmock.NewRows([]string{"workspace_id"}))
	_, err = repo.ResolveTaskWorkspace(context.Background(), taskID)
	assert.ErrorContains(t, err, "Task not found")

	// DB error propagates.
	mock.ExpectQuery(`(?s)SELECT p\.workspace_id.*FROM tasks t.*JOIN projects p`).
		WithArgs(taskID).
		WillReturnError(sentinel)
	_, err = repo.ResolveTaskWorkspace(context.Background(), taskID)
	assert.ErrorIs(t, err, sentinel)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotaRepo_TxReadersAndGetWorkspaceSnapshot(t *testing.T) {
	repo, mock := newQuotaRepoMock(t)
	wsID := uuid.New()
	ownerID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	plan := "pro"
	cust := "cus_456"
	maxUsers := 12
	maxOwned := 5
	reason := "manual"

	// Exercise GetUserQuota (nil, found), CountOwnedWorkspaces, GetWorkspacePlanAndQuota (nil, found),
	// HasMemberOrPendingInvite, and GetWorkspaceSnapshot (full happy path).
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config\('app.current_workspace_id', \$1, true\)`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT id, owner_id, billing_plan_id, billing_customer_id, updated_at FROM workspaces`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "owner_id", "billing_plan_id", "billing_customer_id", "updated_at"}).
			AddRow(wsID, ownerID, plan, cust, now))
	mock.ExpectQuery(`SELECT billing_plan_id FROM workspaces`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_plan_id"}).AddRow(plan))
	mock.ExpectQuery(`SELECT workspace_id, max_users.*FROM workspace_quotas`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{
			"workspace_id", "max_users", "max_agents", "max_projects", "max_total_projects",
			"max_storage_bytes", "max_tasks", "max_docs", "max_memories",
			"read_only_mode", "read_only_reason", "expires_at", "last_activity_at", "updated_by", "updated_at",
		}).AddRow(wsID, maxUsers, nil, nil, nil, nil, nil, nil, nil, true, reason, now, now, "admin_token", now))
	mock.ExpectQuery(`SELECT user_id, max_owned_workspaces, updated_by, updated_at FROM user_quotas`).
		WithArgs(ownerID).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "max_owned_workspaces", "updated_by", "updated_at"}).
			AddRow(ownerID, maxOwned, "admin_token", now))
	mock.ExpectQuery(`SELECT COUNT\(DISTINCT wm\.user_id\)`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectQuery(`SELECT COUNT\(DISTINCT lower\(trim\(wi\.email\)\)\)`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*FROM agents`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery(`(?s)SELECT.*FILTER \(WHERE is_archived = FALSE\).*FROM projects`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"active", "total"}).AddRow(4, 6))
	mock.ExpectQuery(`(?s)SELECT.*COALESCE\(SUM\(a\.size_bytes\), 0\)`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(2048)))
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*FROM tasks t`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(15))
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*FROM documents d`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(8))
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*FROM memories`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(20))
	mock.ExpectCommit()

	meta, usage, err := repo.GetWorkspaceSnapshot(context.Background(), wsID)
	require.NoError(t, err)
	assert.Equal(t, wsID, meta.WorkspaceID)
	assert.Equal(t, ownerID, meta.OwnerID)
	assert.Equal(t, "pro", meta.BillingPlanID)
	assert.Equal(t, "cus_456", meta.BillingCustomerID)
	require.NotNil(t, meta.OwnerMaxWorkspaces)
	assert.Equal(t, 5, *meta.OwnerMaxWorkspaces)
	require.NotNil(t, meta.Quota)
	assert.True(t, meta.Quota.ReadOnlyMode)
	assert.Equal(t, 3, usage.Users)
	assert.Equal(t, 1, usage.PendingInvites)
	assert.Equal(t, 2, usage.Agents)
	assert.Equal(t, 4, usage.ActiveProjects)
	assert.Equal(t, 6, usage.TotalProjects)
	assert.Equal(t, int64(2048), usage.StorageBytes)
	assert.Equal(t, 15, usage.Tasks)
	assert.Equal(t, 8, usage.Docs)
	assert.Equal(t, 20, usage.Memories)

	// GetWorkspaceSnapshot: workspace not found returns 404.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT id, owner_id, billing_plan_id, billing_customer_id, updated_at FROM workspaces`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "owner_id", "billing_plan_id", "billing_customer_id", "updated_at"}))
	mock.ExpectRollback()
	_, _, err = repo.GetWorkspaceSnapshot(context.Background(), wsID)
	assert.ErrorContains(t, err, "Workspace not found")

	// Direct tx reader checks: GetUserQuota ErrNoRows, CountOwnedWorkspaces, GetWorkspacePlanAndQuota ErrNoRows, HasMemberOrPendingInvite.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT user_id, max_owned_workspaces`).
		WithArgs(ownerID).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "max_owned_workspaces", "updated_by", "updated_at"}))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM workspaces WHERE owner_id = \$1`).
		WithArgs(ownerID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectQuery(`SELECT billing_plan_id FROM workspaces`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_plan_id"}).AddRow(nil))
	mock.ExpectQuery(`SELECT workspace_id, max_users.*FROM workspace_quotas`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"workspace_id"}))
	mock.ExpectQuery(`(?s)SELECT EXISTS`).
		WithArgs(wsID, "alice@example.com").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectRollback()
	tx, err := repo.db.BeginTxx(context.Background(), nil)
	require.NoError(t, err)
	qr := &quotaTxReader{tx: tx}
	uq, err := qr.GetUserQuota(context.Background(), ownerID)
	require.NoError(t, err)
	assert.Nil(t, uq)
	owned, err := qr.CountOwnedWorkspaces(context.Background(), ownerID)
	require.NoError(t, err)
	assert.Equal(t, 3, owned)
	gotPlan, wq, err := qr.GetWorkspacePlanAndQuota(context.Background(), wsID)
	require.NoError(t, err)
	assert.Equal(t, "", gotPlan)
	assert.Nil(t, wq)
	exists, err := qr.HasMemberOrPendingInvite(context.Background(), wsID, "  Alice@Example.com ")
	require.NoError(t, err)
	assert.True(t, exists)
	require.NoError(t, tx.Rollback())

	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotaRepo_ReadOnlyTouchUpdateAndAdminFilters(t *testing.T) {
	repo, mock := newQuotaRepoMock(t)
	wsID := uuid.New()
	ownerID := uuid.New()
	sentinel := assert.AnError
	reason := "overdue"
	plan := "enterprise"
	cust := "cus_ent"
	maxOwned := 10
	maxUsers := 50
	exp := time.Now().UTC().Truncate(time.Second)

	// GetReadOnlyState: true+reason, not found, error.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(wsID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT read_only_mode, read_only_reason FROM workspace_quotas`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"read_only_mode", "read_only_reason"}).AddRow(true, reason))
	mock.ExpectCommit()
	state, err := repo.GetReadOnlyState(context.Background(), wsID)
	require.NoError(t, err)
	assert.True(t, state.ReadOnly)
	assert.Equal(t, "overdue", state.Reason)

	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(wsID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT read_only_mode, read_only_reason FROM workspace_quotas`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"read_only_mode", "read_only_reason"}))
	mock.ExpectCommit()
	state, err = repo.GetReadOnlyState(context.Background(), wsID)
	require.NoError(t, err)
	assert.False(t, state.ReadOnly)

	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(wsID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT read_only_mode, read_only_reason FROM workspace_quotas`).
		WithArgs(wsID).
		WillReturnError(sentinel)
	mock.ExpectRollback()
	_, err = repo.GetReadOnlyState(context.Background(), wsID)
	assert.ErrorIs(t, err, sentinel)

	// TouchLastActivity.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(wsID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)INSERT INTO workspace_quotas.*last_activity_at`).
		WithArgs(wsID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.TouchLastActivity(context.Background(), wsID))

	// UpdateWorkspaceLimits: billing + overrides + clear null + user_quotas upsert.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(wsID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT owner_id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}).AddRow(ownerID))
	mock.ExpectExec(`UPDATE workspaces SET billing_plan_id = \$1, billing_customer_id = \$2, updated_at = NOW\(\)`).
		WithArgs(&plan, &cust, wsID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)INSERT INTO workspace_quotas.*ON CONFLICT`).
		WithArgs(wsID, "admin_token").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)UPDATE workspace_quotas SET max_users = \$1, max_agents = \$2, read_only_reason = \$3, expires_at = \$4`).
		WithArgs(&maxUsers, (*int)(nil), &reason, &exp, "admin_token", wsID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)INSERT INTO user_quotas.*ON CONFLICT`).
		WithArgs(ownerID, &maxOwned, "admin_token").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{
		BillingPlanID:      domain.OptionalNullable[string]{Present: true, Value: &plan},
		BillingCustomerID:  domain.OptionalNullable[string]{Present: true, Value: &cust},
		MaxUsers:           domain.OptionalNullable[int]{Present: true, Value: &maxUsers},
		MaxAgents:          domain.OptionalNullable[int]{Present: true, Value: nil},
		ReadOnlyReason:     domain.OptionalNullable[string]{Present: true, Value: &reason},
		ExpiresAt:          domain.OptionalNullable[time.Time]{Present: true, Value: &exp},
		MaxOwnedWorkspaces: domain.OptionalNullable[int]{Present: true, Value: &maxOwned},
	}, "admin_token"))

	// UpdateWorkspaceLimits: workspace not found returns 404.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(wsID.String()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT owner_id FROM workspaces WHERE id = \$1 AND deleted_at IS NULL FOR UPDATE`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}))
	mock.ExpectRollback()
	err = repo.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{}, "admin_token")
	assert.ErrorContains(t, err, "Workspace not found")

	// ListAdminWorkspaces: clamps limit>200 and offset<0, applies plan_id/owner_id/search,
	// handles user_identities table missing required columns.
	mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*COALESCE\(w\.billing_plan_id, ''\) = \$1.*w\.owner_id = \$2.*w\.name ILIKE \$3`).
		WithArgs("pro", ownerID, "%acme%").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`(?s)SELECT.*FROM workspaces w.*LIMIT \$4 OFFSET \$5`).
		WithArgs("pro", ownerID, "%acme%", 200, 0).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "slug", "owner_id", "billing_plan_id", "billing_customer_id",
			"created_at", "last_activity_at", "read_only_mode", "read_only_reason",
			"expires_at", "owner_casdoor_user_id", "owner_email",
		}).AddRow(wsID, "Acme", "acme", ownerID, "pro", "", exp, exp, false, nil, nil, nil, nil))
	mock.ExpectQuery(`SELECT to_regclass\('public\.user_identities'\) IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(`(?s)SELECT column_name.*FROM information_schema\.columns`).
		WillReturnRows(sqlmock.NewRows([]string{"column_name"}).AddRow("id").AddRow("user_id"))
	items, total, err := repo.ListAdminWorkspaces(context.Background(), domain.AdminWorkspaceFilter{
		PlanID:  "pro",
		OwnerID: &ownerID,
		Search:  "acme",
		Limit:   999,
		Offset:  -5,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, items, 1)
	assert.Empty(t, items[0].OwnerIdentities)

	// ListAdminWorkspaces: count error propagates.
	mock.ExpectQuery(`SELECT COUNT\(\*\)`).WillReturnError(sentinel)
	_, _, err = repo.ListAdminWorkspaces(context.Background(), domain.AdminWorkspaceFilter{})
	assert.ErrorIs(t, err, sentinel)

	require.NoError(t, mock.ExpectationsWereMet())
}
