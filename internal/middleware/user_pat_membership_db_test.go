package middleware_test

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

// UserWorkspaceMembership answers like UserIsWorkspaceMember (member row or
// owner fallback, live workspace only) and returns a storage failure as an
// error, so personal API token auth can answer 503 instead of 401.
func TestUserWorkspaceMembership_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://mesh:mesh@localhost:5432/mesh?sslmode=disable" // pragma: allowlist secret
	}
	db, err := sqlx.Connect("postgres", dsn)
	if err != nil {
		t.Skipf("no reachable Postgres, skipping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	suffix := uuid.New().String()[:8]

	users := postgres.NewUserRepo(db)
	mkUser := func(tag string) *domain.User {
		u := &domain.User{ID: uuid.New(), Email: tag + "-" + suffix + "@example.com", PasswordHash: "x", Name: tag, Username: tag + "-" + suffix, IsActive: true}
		require.NoError(t, users.Create(ctx, u))
		return u
	}
	owner, member, stranger := mkUser("pat-own"), mkUser("pat-mem"), mkUser("pat-str")
	ws := &domain.Workspace{ID: uuid.New(), Name: "pat", Slug: "pat-" + suffix, OwnerID: owner.ID}
	require.NoError(t, postgres.NewWorkspaceRepo(db).Create(ctx, ws))
	// Owner fallback: no membership row for the owner.
	_, err = db.ExecContext(ctx, `DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, ws.ID, owner.ID)
	require.NoError(t, err)
	require.NoError(t, postgres.NewWorkspaceMemberRepo(db).Create(ctx, &domain.WorkspaceMember{ID: uuid.New(), WorkspaceID: ws.ID, UserID: member.ID, Role: domain.RoleMember}))

	for name, tc := range map[string]struct {
		user uuid.UUID
		want bool
	}{"member": {member.ID, true}, "owner without row": {owner.ID, true}, "stranger": {stranger.ID, false}} {
		got, lookupErr := middleware.UserWorkspaceMembership(ctx, db, ws.ID, tc.user)
		require.NoError(t, lookupErr, name)
		assert.Equal(t, tc.want, got, name)
		assert.Equal(t, middleware.UserIsWorkspaceMember(ctx, db, ws.ID, tc.user), got, "%s: same answer as UserIsWorkspaceMember", name)
	}

	// A storage failure is an error, not "not a member".
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	got, err := middleware.UserWorkspaceMembership(cancelled, db, ws.ID, member.ID)
	require.Error(t, err)
	assert.False(t, got)
	_, err = middleware.UserWorkspaceMembership(ctx, nil, ws.ID, member.ID)
	require.Error(t, err)

	// A deleted workspace has no members.
	require.NoError(t, postgres.NewWorkspaceRepo(db).Delete(ctx, ws.ID))
	for _, u := range []uuid.UUID{member.ID, owner.ID} {
		got, lookupErr := middleware.UserWorkspaceMembership(ctx, db, ws.ID, u)
		require.NoError(t, lookupErr)
		assert.False(t, got)
	}
}
