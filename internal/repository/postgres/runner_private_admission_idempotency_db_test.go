package postgres

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/privateadmission"
)

func TestPrivateAdmissionIdempotencyWriteConflictDB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("requires DATABASE_URL; make test-pkg runs ephemeral Postgres")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	policy := &privateadmission.Policy{InstanceBinding: "idempotency-test", WorkspaceID: uuid.New()}
	actor := uuid.New()
	repo := NewRunnerPrivateAdmissionRepo(db, policy, nil)
	requestSHA := strings.Repeat("a", 64)
	originalResponse := map[string]string{"result": "original"}

	// The key is durable before a stale writer tries to claim it. A losing
	// INSERT must fail, so its caller cannot commit unrelated new records.
	tx, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, repo.saveIdempotency(ctx, tx, policy, actor, "admissions", "shared-key", requestSHA, nil, 201, originalResponse, nil, nil, nil))
	require.NoError(t, tx.Commit())
	before, err := repo.lookupIdempotency(ctx, db, policy, actor, "admissions", "shared-key")
	require.NoError(t, err)
	require.NotNil(t, before)
	require.JSONEq(t, `{"result":"original"}`, string(before.ResponseBody))

	for _, sha := range []string{requestSHA, strings.Repeat("b", 64)} {
		tx, err = db.BeginTxx(ctx, nil)
		require.NoError(t, err)
		err = repo.saveIdempotency(ctx, tx, policy, actor, "admissions", "shared-key", sha, nil, 200, map[string]string{"result": "replacement"}, nil, nil, nil)
		require.NoError(t, tx.Rollback())
		var conflict *privateadmission.Error
		require.ErrorAs(t, err, &conflict)
		require.Equal(t, privateadmission.CodeIdempotencyConflict, conflict.Code)
		require.Equal(t, 409, conflict.Status)
		after, err := repo.lookupIdempotency(ctx, db, policy, actor, "admissions", "shared-key")
		require.NoError(t, err)
		require.Equal(t, before, after, "conflict must preserve the original durable key and response")
	}
}
