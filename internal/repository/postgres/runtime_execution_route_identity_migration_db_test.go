package postgres

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRuntimeExecutionRouteIdentityMigration_UpDownUp(t *testing.T) {
	db := pmFKTestDB(t)
	raw, err := os.ReadFile("../../../migrations/20261202200_execution_selected_route_identity.sql")
	require.NoError(t, err)
	body := string(raw)
	upStart, downStart := strings.Index(body, "-- +goose Up"), strings.Index(body, "-- +goose Down")
	require.True(t, upStart >= 0 && downStart > upStart)
	ctx := context.Background()
	conn, err := db.Connx(ctx)
	require.NoError(t, err)
	schema := "rex_identity_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		_, _ = conn.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = conn.Close()
	})
	run := func(sql string) {
		_, err := conn.ExecContext(ctx, sql)
		require.NoError(t, err)
	}
	run("CREATE SCHEMA " + schema)
	run("SET search_path TO " + schema)
	// An isolated table with legacy rows is sufficient for this ALTER-only
	// migration; no shared production/test parent table is locked or changed.
	run("CREATE TABLE runtime_execution_attempts (id INTEGER PRIMARY KEY, route_model TEXT)")
	run("INSERT INTO runtime_execution_attempts VALUES (1, 'legacy-model')")
	columns := func() int {
		var count int
		require.NoError(t, conn.GetContext(ctx, &count, `SELECT count(*) FROM information_schema.columns WHERE table_schema=$1 AND table_name='runtime_execution_attempts' AND column_name IN ('route_provider','route_account_ref','route_generation')`, schema))
		return count
	}
	require.Zero(t, columns())
	run(body[upStart:downStart])
	require.Equal(t, 3, columns())
	var legacyUnknown bool
	require.NoError(t, conn.GetContext(ctx, &legacyUnknown, `SELECT route_provider IS NULL AND route_account_ref IS NULL AND route_generation IS NULL FROM runtime_execution_attempts WHERE id=1`))
	require.True(t, legacyUnknown)
	run("INSERT INTO runtime_execution_attempts VALUES (2, 'selected-model', 'google', 'google/gemini', '000185.0100')")
	var generation string
	require.NoError(t, conn.GetContext(ctx, &generation, "SELECT route_generation FROM runtime_execution_attempts WHERE id=2"))
	require.Equal(t, "000185.0100", generation)
	run(body[downStart:])
	require.Zero(t, columns())
	var legacyModels []string
	require.NoError(t, conn.SelectContext(ctx, &legacyModels, "SELECT route_model FROM runtime_execution_attempts ORDER BY id"))
	require.Equal(t, []string{"legacy-model", "selected-model"}, legacyModels, "downgrade preserves existing execution data")
	run(body[upStart:downStart])
	require.Equal(t, 3, columns())
}
