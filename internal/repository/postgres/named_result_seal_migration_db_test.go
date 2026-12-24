package postgres

import (
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNamedResultSealMigration_CleanDownUpRetainsProof_DB(t *testing.T) {
	db := deliveryOutcomeTestDB(t)
	ctx := t.Context()
	conn, err := db.Connx(ctx)
	require.NoError(t, err)
	schema := "named_seal_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = conn.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = conn.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); _ = conn.Close() })
	_, err = conn.ExecContext(ctx, "SET search_path TO "+schema+", public")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `CREATE TABLE task_waits (LIKE public.task_waits INCLUDING CONSTRAINTS INCLUDING DEFAULTS);
		CREATE TABLE artifacts (LIKE public.artifacts INCLUDING CONSTRAINTS INCLUDING DEFAULTS);
		ALTER TABLE task_waits DROP COLUMN result_manifest CASCADE`)
	require.NoError(t, err)
	raw, err := os.ReadFile("../../../migrations/20261203110_named_result_seal.sql")
	require.NoError(t, err)
	parts := strings.Split(string(raw), "-- +goose Down")
	require.Len(t, parts, 2)
	run := func(sql string) { _, execErr := conn.ExecContext(ctx, sql); require.NoError(t, execErr) }
	hasProof := func() bool {
		var found bool
		require.NoError(t, conn.GetContext(ctx, &found, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='task_waits' AND column_name='result_manifest')`, schema))
		return found
	}
	run(parts[0])
	require.True(t, hasProof())
	run(parts[1])
	require.False(t, hasProof())
	run(parts[0])
	require.True(t, hasProof())
	id := uuid.New()
	_, err = conn.ExecContext(ctx, `INSERT INTO task_waits(id,task_id,agent_id,kind,target_task_id,result_name,result_head_sha,result_preview_ref,result_publisher_id)
		VALUES($1,$2,$3,'result',$4,'decision',$5,'https://preview.example/42',$6)`, id, uuid.New(), uuid.New(), uuid.New(), strings.Repeat("a", 40), uuid.New())
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `UPDATE task_waits SET resolved_at=now(),resolution='met' WHERE id=$1`, id)
	require.ErrorContains(t, err, "task_waits_result_proof", "legacy binaries cannot deliver an unsealed approval")
	_, err = conn.ExecContext(ctx, `UPDATE task_waits SET resolved_at=now(),resolution='met',result_manifest='{"version":1,"outcome":"approved"}' WHERE id=$1`, id)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, parts[1])
	require.ErrorContains(t, err, "retain seal schema")
	require.True(t, hasProof())
	var proof string
	require.NoError(t, conn.GetContext(ctx, &proof, `SELECT result_manifest::text FROM task_waits WHERE id=$1`, id))
	require.JSONEq(t, `{"version":1,"outcome":"approved"}`, proof)
	t.Log("seal schema clean Down/Up passed; unsealed met refused; rollback with proof fails closed and retains receipt")
}
