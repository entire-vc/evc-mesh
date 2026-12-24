package postgres

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNamedResultMigration_CleanDownUpAndReceiptFailClosed_DB(t *testing.T) {
	db := deliveryOutcomeTestDB(t)
	ctx := context.Background()
	conn, err := db.Connx(ctx)
	require.NoError(t, err)
	schema := "named_result_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = conn.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = conn.Close()
	})
	_, err = conn.ExecContext(ctx, "SET search_path TO "+schema+", public")
	require.NoError(t, err)
	// Copy only table structure, never public receipts or triggers. Remove
	// this migration's columns/checks to obtain its clean predecessor schema.
	_, err = conn.ExecContext(ctx, `CREATE TABLE task_waits (LIKE public.task_waits INCLUDING CONSTRAINTS INCLUDING DEFAULTS);
		CREATE TABLE artifacts (LIKE public.artifacts INCLUDING CONSTRAINTS INCLUDING DEFAULTS);
		ALTER TABLE task_waits DROP COLUMN result_name CASCADE, DROP COLUMN result_head_sha CASCADE,
		DROP COLUMN result_preview_ref CASCADE, DROP COLUMN result_publisher_id CASCADE;
		ALTER TABLE task_waits DROP CONSTRAINT task_waits_result_only, DROP CONSTRAINT task_waits_kind_check;
		ALTER TABLE task_waits ADD CONSTRAINT task_waits_kind_check CHECK
		(kind IN ('card','mr','pipeline','time','decision','human','merge','registered','manual'))`)
	require.NoError(t, err)
	raw, err := os.ReadFile("../../../migrations/20261203100_named_result_waits.sql")
	require.NoError(t, err)
	parts := strings.Split(string(raw), "-- +goose Down")
	require.Len(t, parts, 2)
	up, down := parts[0], parts[1]
	run := func(sql string) { _, e := conn.ExecContext(ctx, sql); require.NoError(t, e) }
	hasBinding := func() bool {
		var exists bool
		require.NoError(t, conn.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema=$1 AND table_name='task_waits' AND column_name='result_name')`, schema))
		return exists
	}
	run(up)
	require.True(t, hasBinding())
	run(down)
	require.False(t, hasBinding())
	run(up)
	require.True(t, hasBinding())
	_, err = conn.ExecContext(ctx, `INSERT INTO task_waits(task_id,agent_id,kind,target_task_id,result_name,result_head_sha,result_preview_ref,result_publisher_id)
		VALUES($1,$2,'result',$3,'preview decision',$4,'https://preview.example/42',$5)`, uuid.New(), uuid.New(), uuid.New(), strings.Repeat("a", 40), uuid.New())
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, down)
	require.ErrorContains(t, err, "named result receipts exist")
	require.True(t, hasBinding())
	var count int
	require.NoError(t, conn.GetContext(ctx, &count, `SELECT count(*) FROM task_waits WHERE kind='result'`))
	require.Equal(t, 1, count, "Down must retain the receipt")
	run(`DELETE FROM task_waits`)
	_, err = conn.ExecContext(ctx, `INSERT INTO artifacts(id,task_id,name,storage_key,uploaded_by,uploaded_by_type,metadata)
		VALUES($1,$2,'decision','test/key',$3,'agent','{"mesh_named_result":{"version":1}}')`, uuid.New(), uuid.New(), uuid.New())
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, down)
	require.ErrorContains(t, err, "named result receipts exist", "artifact envelope protection survives even without waits")
	require.NoError(t, conn.GetContext(ctx, &count, `SELECT count(*) FROM artifacts`))
	require.Equal(t, 1, count)
	t.Log("isolated clean Up/Down/Up passed; Down with wait or artifact receipts fails closed and retains schema/data")
}
