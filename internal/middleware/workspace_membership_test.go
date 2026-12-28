package middleware

import (
	"context"
	"errors"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These three helpers are the membership rule in a form callers outside the Echo
// middleware chain can use — the WebSocket handshake in particular. They are
// tested here rather than only through the middleware because a divergence
// between the socket's answer and the API's answer is a cross-tenant hole, and
// the socket is the caller that cannot reuse the middleware.

func TestUserIsWorkspaceMember(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	member := uuid.New()
	mock.ExpectQuery(`SELECT m.role FROM workspaces w\s+CROSS JOIN LATERAL mesh_workspace_member_role\(w.id, \$2\) AS m\(role\)\s+WHERE w.id = \$1 AND w.deleted_at IS NULL AND m.role IS NOT NULL`).
		WithArgs(wsID, member).
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow("viewer"))
	assert.True(t, UserIsWorkspaceMember(context.Background(), sqlxDB, wsID, member))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestUserIsWorkspaceMember_OwnerWithoutMemberRow covers the case that exists in
// production: the owner membership row is written best-effort after the workspace
// itself, so a partial failure leaves an owner who is not one of its members.
// Without the fallback, this fix would lock those owners out of their own live
// event feed.
func TestUserIsWorkspaceMember_OwnerWithoutMemberRow(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	owner := uuid.New()
	mock.ExpectQuery(`SELECT m.role FROM workspaces w\s+CROSS JOIN LATERAL mesh_workspace_member_role\(w.id, \$2\) AS m\(role\)\s+WHERE w.id = \$1 AND w.deleted_at IS NULL AND m.role IS NOT NULL`).
		WithArgs(wsID, owner).
		WillReturnError(errors.New("no rows"))
	mock.ExpectQuery("SELECT owner_id FROM workspaces").
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}).AddRow(owner))

	assert.True(t, UserIsWorkspaceMember(context.Background(), sqlxDB, wsID, owner))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestUserIsWorkspaceMember_EmptyRoleIsNotMembership: a blank role must not read
// as membership just because the query succeeded.
func TestUserIsWorkspaceMember_EmptyRoleIsNotMembership(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	userID := uuid.New()
	mock.ExpectQuery(`SELECT m.role FROM workspaces w\s+CROSS JOIN LATERAL mesh_workspace_member_role\(w.id, \$2\) AS m\(role\)\s+WHERE w.id = \$1 AND w.deleted_at IS NULL AND m.role IS NOT NULL`).
		WithArgs(wsID, userID).
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow(""))
	mock.ExpectQuery("SELECT owner_id FROM workspaces").
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}).AddRow(uuid.New()))

	assert.False(t, UserIsWorkspaceMember(context.Background(), sqlxDB, wsID, userID))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestUserIsWorkspaceMember_DeletedWorkspaceMemberRowIsNotMembership: an
// existing workspace_members row must stop granting access once the
// workspace itself is soft-deleted — the join's own WHERE clause makes this
// the same "no rows" shape as never having been a member, so the owner
// fallback below has to run and, for a non-owner, also come up empty.
func TestUserIsWorkspaceMember_DeletedWorkspaceMemberRowIsNotMembership(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	member := uuid.New()
	// The join's own deleted_at filter is what excludes the row — modelled
	// here as the query returning nothing, same as sqlmock has no way to
	// evaluate a WHERE clause itself.
	mock.ExpectQuery(`SELECT m.role FROM workspaces w\s+CROSS JOIN LATERAL mesh_workspace_member_role\(w.id, \$2\) AS m\(role\)\s+WHERE w.id = \$1 AND w.deleted_at IS NULL AND m.role IS NOT NULL`).
		WithArgs(wsID, member).
		WillReturnRows(sqlmock.NewRows([]string{"role"}))
	mock.ExpectQuery("SELECT owner_id FROM workspaces").
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}).AddRow(uuid.New()))

	assert.False(t, UserIsWorkspaceMember(context.Background(), sqlxDB, wsID, member))
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestUserOwnsWorkspace(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	owner := uuid.New()
	mock.ExpectQuery("SELECT owner_id FROM workspaces").
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_id"}).AddRow(owner))
	assert.True(t, UserOwnsWorkspace(context.Background(), sqlxDB, wsID, owner))

	mock.ExpectQuery("SELECT owner_id FROM workspaces").
		WithArgs(wsID).
		WillReturnError(errors.New("no rows"))
	assert.False(t, UserOwnsWorkspace(context.Background(), sqlxDB, wsID, owner))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// agentIsInWorkspaceQueryPattern matches AgentIsInWorkspace's UNION query
// regardless of formatting — a change in this pattern must be a deliberate
// review of the function above, not silent drift.
const agentIsInWorkspaceQueryPattern = `SELECT 1 FROM agents a\s+JOIN workspaces w ON w\.id = a\.workspace_id\s+WHERE a\.id = \$1 AND a\.workspace_id = \$2 AND a\.deleted_at IS NULL AND w\.deleted_at IS NULL\s+UNION ALL\s+SELECT 1 FROM agent_workspace_grants g\s+JOIN workspaces w ON w\.id = g\.workspace_id\s+WHERE g\.agent_id = \$1 AND g\.workspace_id = \$2 AND g\.revoked_at IS NULL AND w\.deleted_at IS NULL\s+LIMIT 1`

func TestAgentIsInWorkspace_HomeWorkspaceMatch(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	agentID := uuid.New()
	mock.ExpectQuery(agentIsInWorkspaceQueryPattern).
		WithArgs(agentID, wsID).
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(1))
	assert.True(t, AgentIsInWorkspace(context.Background(), sqlxDB, wsID, agentID))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// An agent whose home is elsewhere and who holds no active connection either
// — the UNION returns no rows at all.
func TestAgentIsInWorkspace_NoHomeNoGrant_NotAMember(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	agentID := uuid.New()
	mock.ExpectQuery(agentIsInWorkspaceQueryPattern).
		WithArgs(agentID, wsID).
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}))
	assert.False(t, AgentIsInWorkspace(context.Background(), sqlxDB, wsID, agentID))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestAgentIsInWorkspace_DeletedWorkspaceIsNotMembership: an agent whose own
// row is untouched must still be refused once its workspace is deleted — the
// mock's empty result stands in for both JOINs excluding it via w.deleted_at.
func TestAgentIsInWorkspace_DeletedWorkspaceIsNotMembership(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	wsID := uuid.New()
	agentID := uuid.New()
	mock.ExpectQuery(agentIsInWorkspaceQueryPattern).
		WithArgs(agentID, wsID).
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}))

	assert.False(t, AgentIsInWorkspace(context.Background(), sqlxDB, wsID, agentID))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestAgentIsInWorkspace_GrantOnlyMatch is the U3 regression: an agent whose
// HOME is a different workspace, but who holds an ACTIVE
// agent_workspace_grants connection to wsID, must be recognized as a member
// of wsID — this is the exact gap that let U3's own invited key
// authenticate successfully and then 403 on every workspace-scoped route.
func TestAgentIsInWorkspace_GrantOnlyMatch(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	sqlxDB := sqlx.NewDb(db, "postgres")

	guestWS := uuid.New()
	agentID := uuid.New()
	// The mock can't distinguish which UNION branch produced the row (both
	// SELECT the literal 1), which is correct: the caller only needs to know
	// membership holds, not through which mechanism.
	mock.ExpectQuery(agentIsInWorkspaceQueryPattern).
		WithArgs(agentID, guestWS).
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(1))
	assert.True(t, AgentIsInWorkspace(context.Background(), sqlxDB, guestWS, agentID))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestMembershipHelpers_NilDBFailClosed: no database means no proof of
// membership, which must read as "not a member".
func TestMembershipHelpers_NilDBFailClosed(t *testing.T) {
	ctx := context.Background()
	assert.False(t, UserIsWorkspaceMember(ctx, nil, uuid.New(), uuid.New()))
	assert.False(t, UserOwnsWorkspace(ctx, nil, uuid.New(), uuid.New()))
	assert.False(t, AgentIsInWorkspace(ctx, nil, uuid.New(), uuid.New()))
}

// TestRoleHasPermission mirrors the matrix RequirePermission uses, for the one
// caller that has to borrow it: Spark's install route, whose target workspace is
// in the request body where no middleware can see it.
func TestRoleHasPermission(t *testing.T) {
	assert.True(t, RoleHasPermission("owner", PermRegisterAgent))
	assert.True(t, RoleHasPermission("admin", PermRegisterAgent))
	assert.False(t, RoleHasPermission("member", PermRegisterAgent))
	assert.False(t, RoleHasPermission("viewer", PermRegisterAgent))
	assert.False(t, RoleHasPermission("", PermRegisterAgent))
	assert.False(t, RoleHasPermission("not-a-role", PermRegisterAgent))
}
