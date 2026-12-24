package postgres

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestDeviceAuthMigration_UpDownUp verifies migrations/20261126200_device_auth_codes.sql
// up -> down -> up against a real PostgreSQL instance in an isolated throwaway
// schema, and proves the DB CHECK constraint refuses plaintext encrypted_token.
func TestDeviceAuthMigration_UpDownUp(t *testing.T) {
	db := pmFKTestDB(t)

	raw, err := os.ReadFile("../../../migrations/20261126200_device_auth_codes.sql")
	require.NoError(t, err)
	body := string(raw)
	upStart := strings.Index(body, "-- +goose Up")
	downStart := strings.Index(body, "-- +goose Down")
	require.True(t, upStart >= 0 && downStart > upStart)
	up, down := body[upStart:downStart], body[downStart:]

	ctx := context.Background()
	schema := "devauth_mig_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	conn, err := db.Connx(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = conn.Close()
	})
	_, err = conn.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "SET search_path TO "+schema+", public")
	require.NoError(t, err)

	exists := func() bool {
		var n int
		require.NoError(t, conn.GetContext(ctx, &n,
			`SELECT count(*) FROM information_schema.tables WHERE table_schema = $1 AND table_name = 'device_auth_codes'`, schema))
		return n == 1
	}
	publicExists := func() bool {
		var n int
		require.NoError(t, conn.GetContext(ctx, &n,
			`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'device_auth_codes'`))
		return n == 1
	}
	assertLocalForeignKeys := func() {
		t.Helper()
		var parents []string
		require.NoError(t, conn.SelectContext(ctx, &parents, `
			SELECT pn.nspname || '.' || parent.relname
			FROM pg_constraint c
			JOIN pg_class child ON child.oid = c.conrelid
			JOIN pg_namespace cn ON cn.oid = child.relnamespace
			JOIN pg_class parent ON parent.oid = c.confrelid
			JOIN pg_namespace pn ON pn.oid = parent.relnamespace
			WHERE c.contype = 'f' AND cn.nspname = $1 AND child.relname = 'device_auth_codes'`, schema))
		require.ElementsMatch(t, []string{schema + ".users", schema + ".workspaces", schema + ".user_api_tokens"},
			parents, "all three device_auth_codes foreign keys must reference the throwaway schema")
	}
	run := func(q string) {
		_, execErr := conn.ExecContext(ctx, q)
		require.NoError(t, execErr)
	}
	// Shadow the unqualified FK parents so migration DDL locks only tables in this schema.
	for _, parent := range []string{"users", "workspaces", "user_api_tokens"} {
		run("CREATE TABLE " + schema + "." + parent + " (id UUID PRIMARY KEY)")
	}

	publicBefore := publicExists()
	require.False(t, exists())
	run(up)
	require.True(t, exists(), "Up must create device_auth_codes")
	assertLocalForeignKeys()

	// DB CHECK constraint must reject plaintext tokens (missing enc:v1: prefix).
	_, err = conn.ExecContext(ctx, `
		INSERT INTO device_auth_codes (device_code_sha256, user_code, client_name, encrypted_token, expires_at)
		VALUES ('digest1', 'ABCD-EFGH', 'BB Plugin', 'mpat_plain_secret', now() + interval '10 minutes')`)
	require.Error(t, err, "CHECK constraint must refuse plaintext encrypted_token")

	// enc:v1: prefixed ciphertext succeeds.
	_, err = conn.ExecContext(ctx, `
		INSERT INTO device_auth_codes (device_code_sha256, user_code, client_name, encrypted_token, expires_at)
		VALUES ('digest2', 'ABCD-EFGJ', 'BB Plugin', 'enc:v1:AAAA', now() + interval '10 minutes')`)
	require.NoError(t, err)

	run(down)
	require.False(t, exists(), "Down must drop device_auth_codes")
	run(up)
	require.True(t, exists(), "re-applying Up after Down must succeed")
	assertLocalForeignKeys()
	require.Equal(t, publicBefore, publicExists(), "public.device_auth_codes must stay untouched")
}
