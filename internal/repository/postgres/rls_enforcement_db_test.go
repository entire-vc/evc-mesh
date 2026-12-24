package postgres

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

const rlsTestAppRole = "mesh_app_rls_test"

func setupRLSTestRoleAndPool(t *testing.T, ctx context.Context, systemDB *sqlx.DB, dsn string) *sqlx.DB {
	t.Helper()

	_, err := systemDB.ExecContext(ctx, `
		DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mesh_app_rls_test') THEN
				CREATE ROLE mesh_app_rls_test LOGIN PASSWORD 'mesh_app_rls_test_pw' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
			ELSE
				ALTER ROLE mesh_app_rls_test WITH LOGIN PASSWORD 'mesh_app_rls_test_pw' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
			END IF;
		END
		$$;
	`)
	require.NoError(t, err)

	var roleCheck struct {
		RolSuper     bool `db:"rolsuper"`
		RolBypassRLS bool `db:"rolbypassrls"`
	}
	require.NoError(t, systemDB.GetContext(ctx, &roleCheck, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = $1`, rlsTestAppRole))
	require.False(t, roleCheck.RolSuper, "test app role must be NOSUPERUSER")
	require.False(t, roleCheck.RolBypassRLS, "test app role must be NOBYPASSRLS")

	_, err = systemDB.ExecContext(ctx, `GRANT USAGE ON SCHEMA public TO mesh_app_rls_test`)
	require.NoError(t, err)
	_, err = systemDB.ExecContext(ctx, `GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO mesh_app_rls_test`)
	require.NoError(t, err)
	_, err = systemDB.ExecContext(ctx, `GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO mesh_app_rls_test`)
	require.NoError(t, err)

	appDSN := buildRoleDSN(t, dsn, rlsTestAppRole, "mesh_app_rls_test_pw")
	tenantDB, err := sqlx.Connect("postgres", appDSN)
	require.NoError(t, err)
	// Single-connection pool proves transaction-local GUC never leaks across pooled reuse.
	tenantDB.SetMaxOpenConns(1)
	tenantDB.SetMaxIdleConns(1)

	t.Cleanup(func() {
		_ = tenantDB.Close()
		_, _ = systemDB.Exec(`REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public FROM mesh_app_rls_test`)
		_, _ = systemDB.Exec(`REVOKE ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public FROM mesh_app_rls_test`)
		_, _ = systemDB.Exec(`REVOKE ALL PRIVILEGES ON SCHEMA public FROM mesh_app_rls_test`)
		_, _ = systemDB.Exec(`DROP ROLE IF EXISTS mesh_app_rls_test`)
	})

	return tenantDB
}

func buildRoleDSN(t *testing.T, baseDSN, role, password string) string {
	t.Helper()
	trimmed := strings.TrimSpace(baseDSN)
	if strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://") {
		u, err := url.Parse(trimmed)
		require.NoError(t, err)
		u.User = url.UserPassword(role, password)
		return u.String()
	}
	cfg, err := pq.NewConfig(trimmed)
	require.NoError(t, err)
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(role, password),
	}
	q := url.Values{}
	if strings.HasPrefix(cfg.Host, "/") || strings.HasPrefix(cfg.Host, "@") {
		q.Set("host", cfg.Host)
		if cfg.Port > 0 {
			q.Set("port", strconv.Itoa(int(cfg.Port)))
		}
	} else if cfg.Host != "" {
		if cfg.Port > 0 {
			u.Host = net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
		} else {
			u.Host = cfg.Host
		}
	}
	if cfg.Database != "" {
		u.Path = "/" + cfg.Database
	}
	if cfg.SSLMode != "" {
		q.Set("sslmode", string(cfg.SSLMode))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func requireSQLState42501(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()
	require.Error(t, err, msgAndArgs...)
	var pqErr *pq.Error
	require.ErrorAs(t, err, &pqErr, msgAndArgs...)
	require.Equal(t, "42501", string(pqErr.Code), "expected SQLSTATE 42501 (insufficient_privilege / RLS violation), got %s (%s)", pqErr.Code, pqErr.Message)
}

func TestRLS_NonSuperuserAppRoleEnforcement(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("set DATABASE_URL to run PostgreSQL RLS enforcement tests")
	}

	ctx := context.Background()
	systemDB, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)

	wsA := uuid.New()
	wsB := uuid.New()
	ownerA := uuid.New()
	ownerB := uuid.New()
	stopA := uuid.New()
	stopB := uuid.New()
	idemActorA := uuid.New()
	idemActorB := uuid.New()
	idemKeyA := "rls-idem-a-" + wsA.String()[:8]
	idemKeyB := "rls-idem-b-" + wsB.String()[:8]
	var extraStopIDs []uuid.UUID
	var extraIdemKeys []string

	t.Cleanup(func() {
		_, _ = systemDB.Exec(`DELETE FROM chat_session_stops WHERE chat_session_id = ANY($1)`, pq.Array(append([]uuid.UUID{stopA, stopB}, extraStopIDs...)))
		_, _ = systemDB.Exec(`DELETE FROM idempotency_keys WHERE idem_key = ANY($1)`, pq.Array(append([]string{idemKeyA, idemKeyB}, extraIdemKeys...)))
		_, _ = systemDB.Exec(`DELETE FROM workspaces WHERE id IN ($1, $2)`, wsA, wsB)
		_, _ = systemDB.Exec(`DELETE FROM users WHERE id IN ($1, $2)`, ownerA, ownerB)
		_ = systemDB.Close()
	})

	// 1. Verify pg_class reports relrowsecurity = true AND relforcerowsecurity = true
	// for all 157 tenant tables (147 core + 7 ext_agent_chat_* + 3 ext_dashboards_*).
	type pgClassRow struct {
		RelName    string `db:"relname"`
		RLSEnabled bool   `db:"relrowsecurity"`
		RLSForced  bool   `db:"relforcerowsecurity"`
	}
	var pgTables []pgClassRow
	require.NoError(t, systemDB.SelectContext(ctx, &pgTables, `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relkind IN ('r', 'p')
		ORDER BY c.relname
	`))

	var tenantTables []string
	var missingEnable, missingForce, unexpectedExempt []string
	for _, row := range pgTables {
		if row.RelName == "goose_db_version" {
			continue
		}
		if _, exempt := nonTenantTablesAllowlist[row.RelName]; exempt {
			if row.RLSEnabled || row.RLSForced {
				unexpectedExempt = append(unexpectedExempt, row.RelName)
			}
			continue
		}
		tenantTables = append(tenantTables, row.RelName)
		if !row.RLSEnabled {
			missingEnable = append(missingEnable, row.RelName)
		}
		if !row.RLSForced {
			missingForce = append(missingForce, row.RelName)
		}
	}
	sort.Strings(missingEnable)
	sort.Strings(missingForce)
	sort.Strings(unexpectedExempt)
	require.Empty(t, unexpectedExempt, "exempt tables must not enable RLS")
	require.Empty(t, missingEnable, "tenant tables missing pg_class.relrowsecurity")
	require.Empty(t, missingForce, "tenant tables missing pg_class.relforcerowsecurity")
	require.Len(t, tenantTables, 157, "expected 157 tenant tables with ENABLE+FORCE RLS in pg_class")

	// 2. Idempotently create non-superuser, non-bypassrls app role and open a 1-conn pool.
	tenantDB := setupRLSTestRoleAndPool(t, ctx, systemDB, dsn)

	// 3. Seed wsA & wsB fixtures through systemDB across Group A, Group B2, and Group B3 tables.
	shortA := wsA.String()[:8]
	shortB := wsB.String()[:8]
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO users (id, email, username, password_hash, display_name)
		VALUES ($1, $2, $3, 'x', 'RLS Owner A'),
		       ($4, $5, $6, 'x', 'RLS Owner B')
	`, ownerA, "rls-a-"+shortA+"@example.com", "rls-a-"+shortA,
		ownerB, "rls-b-"+shortB+"@example.com", "rls-b-"+shortB)
	require.NoError(t, err)

	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO workspaces (id, name, slug, owner_id)
		VALUES ($1, 'RLS WS A', $2, $3),
		       ($4, 'RLS WS B', $5, $6)
	`, wsA, "rls-ws-a-"+shortA, ownerA, wsB, "rls-ws-b-"+shortB, ownerB)
	require.NoError(t, err)

	// Group A: projects (direct workspace_id)
	projA := uuid.New()
	projB := uuid.New()
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO projects (id, workspace_id, name, slug)
		VALUES ($1, $2, 'Project A', $3),
		       ($4, $5, 'Project B', $6)
	`, projA, wsA, "rls-proj-a-"+shortA, projB, wsB, "rls-proj-b-"+shortB)
	require.NoError(t, err)

	// Group B2: task_statuses, tasks, and comments (FK-joinable child tables without workspace_id)
	statusA := uuid.New()
	statusB := uuid.New()
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO task_statuses (id, project_id, name, slug, category)
		VALUES ($1, $2, 'Todo', 'todo', 'todo'),
		       ($3, $4, 'Todo', 'todo', 'todo')
	`, statusA, projA, statusB, projB)
	require.NoError(t, err)

	taskA := uuid.New()
	taskB := uuid.New()
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO tasks (id, project_id, status_id, title, task_number, created_by)
		VALUES ($1, $2, $3, 'Task A', 1, $4),
		       ($5, $6, $7, 'Task B', 1, $8)
	`, taskA, projA, statusA, ownerA, taskB, projB, statusB, ownerB)
	require.NoError(t, err)

	commentA := uuid.New()
	commentB := uuid.New()
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO comments (id, task_id, author_id, author_type, body)
		VALUES ($1, $2, $3, 'user', 'Comment A'),
		       ($4, $5, $6, 'user', 'Comment B')
	`, commentA, taskA, ownerA, commentB, taskB, ownerB)
	require.NoError(t, err)

	// Extension table (ext_dashboards_dashboards)
	dashA := uuid.New()
	dashB := uuid.New()
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO ext_dashboards_dashboards (id, workspace_id, scope, name)
		VALUES ($1, $2, 'workspace', 'Dash A'),
		       ($3, $4, 'workspace', 'Dash B')
	`, dashA, wsA, dashB, wsB)
	require.NoError(t, err)

	// Group B3: chat_session_stops & idempotency_keys (workspace_id added in MR-D1)
	now := time.Now().UTC()
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO chat_session_stops (chat_session_id, stopped_at, reason, workspace_id)
		VALUES ($1, $2, 'rls-test', $3),
		       ($4, $2, 'rls-test', $5)
	`, stopA, now, wsA, stopB, wsB)
	require.NoError(t, err)

	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO idempotency_keys (actor_type, actor_id, method, path, idem_key, request_hash, claim_token, state, expires_at, workspace_id)
		VALUES ('agent', $1, 'POST', '/api/v1/tasks', $2, 'hash-a', $3, 'done', $4, $5),
		       ('agent', $6, 'POST', '/api/v1/tasks', $7, 'hash-b', $8, 'done', $4, $9)
	`, idemActorA, idemKeyA, uuid.New(), now.Add(time.Hour), wsA,
		idemActorB, idemKeyB, uuid.New(), wsB)
	require.NoError(t, err)

	ctxA := repository.WithWorkspaceID(ctx, wsA)
	ctxB := repository.WithWorkspaceID(ctx, wsB)

	t.Run("without_workspace_tx_denies_reads_and_writes", func(t *testing.T) {
		var count int
		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM projects WHERE id IN ($1, $2)`, projA, projB))
		assert.Zero(t, count, "Group A SELECT outside WithWorkspaceTx must return 0 rows")

		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM task_statuses WHERE id IN ($1, $2)`, statusA, statusB))
		assert.Zero(t, count, "Group B2 task_statuses SELECT outside WithWorkspaceTx must return 0 rows")

		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM tasks WHERE id IN ($1, $2)`, taskA, taskB))
		assert.Zero(t, count, "Group B2 tasks SELECT outside WithWorkspaceTx must return 0 rows")

		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM comments WHERE id IN ($1, $2)`, commentA, commentB))
		assert.Zero(t, count, "Group B2 comments SELECT outside WithWorkspaceTx must return 0 rows")

		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM chat_session_stops WHERE chat_session_id IN ($1, $2)`, stopA, stopB))
		assert.Zero(t, count, "Group B3 chat_session_stops SELECT outside WithWorkspaceTx must return 0 rows")

		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM idempotency_keys WHERE idem_key IN ($1, $2)`, idemKeyA, idemKeyB))
		assert.Zero(t, count, "Group B3 idempotency_keys SELECT outside WithWorkspaceTx must return 0 rows")

		require.NoError(t, tenantDB.GetContext(ctx, &count, `SELECT COUNT(*) FROM ext_dashboards_dashboards WHERE id IN ($1, $2)`, dashA, dashB))
		assert.Zero(t, count, "Extension table SELECT outside WithWorkspaceTx must return 0 rows")

		_, execErr := tenantDB.ExecContext(ctx, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ($1, $2, 'Denied', $3)`,
			uuid.New(), wsA, "denied-"+shortA)
		requireSQLState42501(t, execErr, "Group A INSERT without WithWorkspaceTx")

		_, execErr = tenantDB.ExecContext(ctx, `INSERT INTO task_statuses (id, project_id, name, slug, category) VALUES ($1, $2, 'Denied', 'denied', 'todo')`,
			uuid.New(), projA)
		requireSQLState42501(t, execErr, "Group B2 task_statuses INSERT without WithWorkspaceTx")

		_, execErr = tenantDB.ExecContext(ctx, `INSERT INTO comments (id, task_id, author_id, author_type, body) VALUES ($1, $2, $3, 'user', 'Denied')`,
			uuid.New(), taskA, ownerA)
		requireSQLState42501(t, execErr, "Group B2 comments INSERT without WithWorkspaceTx")

		_, execErr = tenantDB.ExecContext(ctx, `INSERT INTO chat_session_stops (chat_session_id, stopped_at, reason, workspace_id) VALUES ($1, $2, 'denied', $3)`,
			uuid.New(), now, wsA)
		requireSQLState42501(t, execErr, "Group B3 chat_session_stops INSERT without WithWorkspaceTx")

		_, execErr = tenantDB.ExecContext(ctx, `INSERT INTO idempotency_keys (actor_type, actor_id, method, path, idem_key, request_hash, claim_token, state, expires_at, workspace_id) VALUES ('agent', $1, 'POST', '/api/v1/tasks', $2, 'h', $3, 'done', $4, $5)`,
			idemActorA, "denied-idem-"+shortA, uuid.New(), now.Add(time.Hour), wsA)
		requireSQLState42501(t, execErr, "Group B3 idempotency_keys INSERT without WithWorkspaceTx")

		_, execErr = tenantDB.ExecContext(ctx, `INSERT INTO ext_dashboards_dashboards (id, workspace_id, scope, name) VALUES ($1, $2, 'workspace', 'Denied Dash')`,
			uuid.New(), wsA)
		requireSQLState42501(t, execErr, "Extension table INSERT without WithWorkspaceTx")
	})

	t.Run("with_workspace_tx_isolates_reads_and_blocks_cross_tenant_writes", func(t *testing.T) {
		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			gotWS, ok := repository.WorkspaceIDFromContext(txCtx)
			assert.True(t, ok)
			assert.Equal(t, wsA, gotWS)

			var projIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &projIDs, `SELECT id FROM projects WHERE id IN ($1, $2)`, projA, projB))
			assert.Equal(t, []uuid.UUID{projA}, projIDs, "Group A must see only wsA")

			var statusIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &statusIDs, `SELECT id FROM task_statuses WHERE id IN ($1, $2)`, statusA, statusB))
			assert.Equal(t, []uuid.UUID{statusA}, statusIDs, "Group B2 task_statuses must see only wsA")

			var taskIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &taskIDs, `SELECT id FROM tasks WHERE id IN ($1, $2)`, taskA, taskB))
			assert.Equal(t, []uuid.UUID{taskA}, taskIDs, "Group B2 tasks must see only wsA")

			var commentIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &commentIDs, `SELECT id FROM comments WHERE id IN ($1, $2)`, commentA, commentB))
			assert.Equal(t, []uuid.UUID{commentA}, commentIDs, "Group B2 comments must see only wsA")

			var stopIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &stopIDs, `SELECT chat_session_id FROM chat_session_stops WHERE chat_session_id IN ($1, $2)`, stopA, stopB))
			assert.Equal(t, []uuid.UUID{stopA}, stopIDs, "Group B3 chat_session_stops must see only wsA")

			var idemKeys []string
			require.NoError(t, tx.SelectContext(txCtx, &idemKeys, `SELECT idem_key FROM idempotency_keys WHERE idem_key IN ($1, $2)`, idemKeyA, idemKeyB))
			assert.Equal(t, []string{idemKeyA}, idemKeys, "Group B3 idempotency_keys must see only wsA")

			var dashIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &dashIDs, `SELECT id FROM ext_dashboards_dashboards WHERE id IN ($1, $2)`, dashA, dashB))
			assert.Equal(t, []uuid.UUID{dashA}, dashIDs, "Extension table must see only wsA")

			// Positive same-tenant inserts succeed across Group A, Group B2, Group B3, and extension table.
			newProjA := uuid.New()
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ($1, $2, 'Project A2', $3)`,
				newProjA, wsA, "rls-proj-a2-"+shortA)
			require.NoError(t, execErr)

			newStatusA := uuid.New()
			_, execErr = tx.ExecContext(txCtx, `INSERT INTO task_statuses (id, project_id, name, slug, category) VALUES ($1, $2, 'Doing', 'doing', 'in_progress')`,
				newStatusA, newProjA)
			require.NoError(t, execErr)

			_, execErr = tx.ExecContext(txCtx, `INSERT INTO comments (id, task_id, author_id, author_type, body) VALUES ($1, $2, $3, 'user', 'Comment A2')`,
				uuid.New(), taskA, ownerA)
			require.NoError(t, execErr)

			newStopA := uuid.New()
			extraStopIDs = append(extraStopIDs, newStopA)
			_, execErr = tx.ExecContext(txCtx, `INSERT INTO chat_session_stops (chat_session_id, stopped_at, reason, workspace_id) VALUES ($1, $2, 'rls-ok', $3)`,
				newStopA, now, wsA)
			require.NoError(t, execErr)

			newIdemA := "rls-idem-ok-" + shortA
			extraIdemKeys = append(extraIdemKeys, newIdemA)
			_, execErr = tx.ExecContext(txCtx, `INSERT INTO idempotency_keys (actor_type, actor_id, method, path, idem_key, request_hash, claim_token, state, expires_at, workspace_id) VALUES ('agent', $1, 'POST', '/api/v1/tasks', $2, 'h', $3, 'done', $4, $5)`,
				idemActorA, newIdemA, uuid.New(), now.Add(time.Hour), wsA)
			require.NoError(t, execErr)

			_, execErr = tx.ExecContext(txCtx, `INSERT INTO ext_dashboards_dashboards (id, workspace_id, scope, name) VALUES ($1, $2, 'workspace', 'Dash A2')`,
				uuid.New(), wsA)
			require.NoError(t, execErr)

			// Cross-tenant UPDATE/DELETE must affect 0 rows.
			res, execErr := tx.ExecContext(txCtx, `UPDATE projects SET name = 'Hijacked' WHERE id = $1`, projB)
			require.NoError(t, execErr)
			affected, affErr := res.RowsAffected()
			require.NoError(t, affErr)
			assert.Zero(t, affected)

			return nil
		})
		require.NoError(t, err)

		// Cross-tenant INSERT attempts under wsA must fail with SQLSTATE 42501.
		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ($1, $2, 'Cross A->B', $3)`,
				uuid.New(), wsB, "cross-a-b-"+shortB)
			return execErr
		})
		requireSQLState42501(t, err, "Group A cross-tenant INSERT")

		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO task_statuses (id, project_id, name, slug, category) VALUES ($1, $2, 'Cross', 'cross', 'todo')`,
				uuid.New(), projB)
			return execErr
		})
		requireSQLState42501(t, err, "Group B2 task_statuses cross-tenant INSERT")

		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO comments (id, task_id, author_id, author_type, body) VALUES ($1, $2, $3, 'user', 'Cross Comment')`,
				uuid.New(), taskB, ownerA)
			return execErr
		})
		requireSQLState42501(t, err, "Group B2 comments (2-hop) cross-tenant INSERT")

		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO chat_session_stops (chat_session_id, stopped_at, reason, workspace_id) VALUES ($1, $2, 'cross', $3)`,
				uuid.New(), now, wsB)
			return execErr
		})
		requireSQLState42501(t, err, "Group B3 chat_session_stops cross-tenant INSERT")

		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO idempotency_keys (actor_type, actor_id, method, path, idem_key, request_hash, claim_token, state, expires_at, workspace_id) VALUES ('agent', $1, 'POST', '/api/v1/tasks', $2, 'h', $3, 'done', $4, $5)`,
				idemActorB, "cross-idem-"+shortB, uuid.New(), now.Add(time.Hour), wsB)
			return execErr
		})
		requireSQLState42501(t, err, "Group B3 idempotency_keys cross-tenant INSERT")

		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO ext_dashboards_dashboards (id, workspace_id, scope, name) VALUES ($1, $2, 'workspace', 'Cross Dash')`,
				uuid.New(), wsB)
			return execErr
		})
		requireSQLState42501(t, err, "Extension table cross-tenant INSERT")
	})

	t.Run("pool_reuse_does_not_leak_guc_across_transactions_or_panics", func(t *testing.T) {
		var pidA int
		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			require.NoError(t, tx.GetContext(txCtx, &pidA, `SELECT pg_backend_pid()`))
			var setting string
			require.NoError(t, tx.GetContext(txCtx, &setting, `SELECT current_setting('app.current_workspace_id', true)`))
			assert.Equal(t, wsA.String(), setting)
			return nil
		})
		require.NoError(t, err)

		// Outside tx on the same 1-connection pool: GUC must be cleared and rows hidden.
		var afterState struct {
			PID     int    `db:"pid"`
			Setting string `db:"setting"`
			Count   int    `db:"cnt"`
		}
		require.NoError(t, tenantDB.GetContext(ctx, &afterState, `
			SELECT pg_backend_pid() AS pid,
			       COALESCE(current_setting('app.current_workspace_id', true), '') AS setting,
			       (SELECT COUNT(*) FROM projects WHERE id IN ($1, $2)) AS cnt
		`, projA, projB))
		assert.Equal(t, pidA, afterState.PID, "expected single-conn pool to reuse the exact backend connection")
		assert.Empty(t, afterState.Setting, "is_local=true GUC must not leak after transaction commit")
		assert.Zero(t, afterState.Count, "no workspace rows may remain visible after transaction commit")

		// Subsequent WithWorkspaceTx(wsB) on the same pooled connection sees ONLY wsB.
		err = WithWorkspaceTx(ctxB, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			var pidB int
			require.NoError(t, tx.GetContext(txCtx, &pidB, `SELECT pg_backend_pid()`))
			assert.Equal(t, pidA, pidB)

			var setting string
			require.NoError(t, tx.GetContext(txCtx, &setting, `SELECT current_setting('app.current_workspace_id', true)`))
			assert.Equal(t, wsB.String(), setting)

			var projIDs []uuid.UUID
			require.NoError(t, tx.SelectContext(txCtx, &projIDs, `SELECT id FROM projects WHERE id IN ($1, $2)`, projA, projB))
			assert.Equal(t, []uuid.UUID{projB}, projIDs)
			return nil
		})
		require.NoError(t, err)

		// Panic inside WithWorkspaceTx must roll back uncommitted writes and clear GUC.
		uncommittedProj := uuid.New()
		func() {
			defer func() {
				r := recover()
				require.Equal(t, "simulated handler panic", r)
			}()
			_ = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
				_, execErr := tx.ExecContext(txCtx, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ($1, $2, 'Panic Rollback', $3)`,
					uncommittedProj, wsA, "panic-rb-"+shortA)
				require.NoError(t, execErr)
				panic("simulated handler panic")
			})
		}()

		var leakedCount int
		require.NoError(t, systemDB.GetContext(ctx, &leakedCount, `SELECT COUNT(*) FROM projects WHERE id = $1`, uncommittedProj))
		assert.Zero(t, leakedCount, "panic inside WithWorkspaceTx must roll back writes")

		var settingAfterPanic string
		require.NoError(t, tenantDB.GetContext(ctx, &settingAfterPanic, `SELECT COALESCE(current_setting('app.current_workspace_id', true), '')`))
		assert.Empty(t, settingAfterPanic, "panic inside WithWorkspaceTx must not leak GUC")
	})

	t.Run("go_error_inside_workspace_tx_rolls_back_and_clears_guc", func(t *testing.T) {
		uncommittedProj := uuid.New()
		handlerErr := errors.New("simulated repository error")

		err = WithWorkspaceTx(ctxA, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
			_, execErr := tx.ExecContext(txCtx, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ($1, $2, 'Err Rollback', $3)`,
				uncommittedProj, wsA, "err-rb-"+shortA)
			require.NoError(t, execErr)
			return handlerErr
		})
		require.ErrorIs(t, err, handlerErr)

		var leakedCount int
		require.NoError(t, systemDB.GetContext(ctx, &leakedCount, `SELECT COUNT(*) FROM projects WHERE id = $1`, uncommittedProj))
		assert.Zero(t, leakedCount, "returned Go error inside WithWorkspaceTx must roll back writes")

		var settingAfterErr string
		require.NoError(t, tenantDB.GetContext(ctx, &settingAfterErr, `SELECT COALESCE(current_setting('app.current_workspace_id', true), '')`))
		assert.Empty(t, settingAfterErr, "returned Go error inside WithWorkspaceTx must not leak GUC")
	})

	t.Run("missing_workspace_context_fails_closed_before_db", func(t *testing.T) {
		called := false
		cb := func(context.Context, *sqlx.Tx) error {
			called = true
			return nil
		}

		err = WithWorkspaceTx(context.Background(), tenantDB, cb)
		require.ErrorIs(t, err, ErrMissingWorkspaceContext)
		assert.False(t, called)

		err = WithWorkspaceTx(repository.WithWorkspaceID(context.Background(), uuid.Nil), tenantDB, cb)
		require.ErrorIs(t, err, ErrMissingWorkspaceContext)
		assert.False(t, called)
	})
}

func TestRLS_RepoWithTenantDBEnforcement(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("set DATABASE_URL to run PostgreSQL RLS repository enforcement tests")
	}

	ctx := context.Background()
	systemDB, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)

	wsA := uuid.New()
	wsB := uuid.New()
	ownerA := uuid.New()
	ownerB := uuid.New()
	projA := uuid.New()
	projB := uuid.New()
	statusA := uuid.New()
	statusB := uuid.New()
	taskA := uuid.New()
	taskB := uuid.New()
	for taskB.String()[:8] == taskA.String()[:8] {
		taskB = uuid.New()
	}
	docA := uuid.New()
	docB := uuid.New()

	t.Cleanup(func() {
		_, _ = systemDB.Exec(`DELETE FROM workspaces WHERE id IN ($1, $2)`, wsA, wsB)
		_, _ = systemDB.Exec(`DELETE FROM users WHERE id IN ($1, $2)`, ownerA, ownerB)
		_ = systemDB.Close()
	})

	tenantDB := setupRLSTestRoleAndPool(t, ctx, systemDB, dsn)

	shortA := wsA.String()[:8]
	shortB := wsB.String()[:8]
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO users (id, email, username, password_hash, display_name)
		VALUES ($1, $2, $3, 'x', 'Repo RLS Owner A'),
		       ($4, $5, $6, 'x', 'Repo RLS Owner B')
	`, ownerA, "repo-rls-a-"+shortA+"@example.com", "repo-rls-a-"+shortA,
		ownerB, "repo-rls-b-"+shortB+"@example.com", "repo-rls-b-"+shortB)
	require.NoError(t, err)

	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO workspaces (id, name, slug, owner_id)
		VALUES ($1, 'Repo RLS WS A', $2, $3),
		       ($4, 'Repo RLS WS B', $5, $6)
	`, wsA, "repo-rls-ws-a-"+shortA, ownerA, wsB, "repo-rls-ws-b-"+shortB, ownerB)
	require.NoError(t, err)

	projSlugA := "repo-rls-proj-a-" + shortA
	projSlugB := "repo-rls-proj-b-" + shortB
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO projects (id, workspace_id, name, slug)
		VALUES ($1, $2, 'Repo Project A', $3),
		       ($4, $5, 'Repo Project B', $6)
	`, projA, wsA, projSlugA, projB, wsB, projSlugB)
	require.NoError(t, err)

	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO task_statuses (id, project_id, name, slug, category)
		VALUES ($1, $2, 'Todo', 'todo', 'todo'),
		       ($3, $4, 'Todo', 'todo', 'todo')
	`, statusA, projA, statusB, projB)
	require.NoError(t, err)

	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO tasks (id, project_id, status_id, title, task_number, created_by)
		VALUES ($1, $2, $3, 'Repo Task A', 1, $4),
		       ($5, $6, $7, 'Repo Task B', 1, $8)
	`, taskA, projA, statusA, ownerA, taskB, projB, statusB, ownerB)
	require.NoError(t, err)

	docSlugA := "repo-doc-a-" + shortA
	docSlugB := "repo-doc-b-" + shortB
	_, err = systemDB.ExecContext(ctx, `
		INSERT INTO documents (id, project_id, slug, title, storage_key, created_by, created_by_type, version)
		VALUES ($1, $2, $3, 'Repo Doc A', 'docs/a.md', $4, 'user', 1),
		       ($5, $6, $7, 'Repo Doc B', 'docs/b.md', $8, 'user', 1)
	`, docA, projA, docSlugA, ownerA, docB, projB, docSlugB, ownerB)
	require.NoError(t, err)

	projectRepo := NewProjectRepo(systemDB).WithTenantDB(tenantDB)
	taskRepo := NewTaskRepo(systemDB).WithTenantDB(tenantDB)
	docRepo := NewDocumentRepo(systemDB).WithTenantDB(tenantDB)

	ctxA := repository.WithWorkspaceID(ctx, wsA)
	ctxB := repository.WithWorkspaceID(ctx, wsB)
	pg := pagination.Params{Page: 1, PageSize: 20}

	// Control: unscoped systemDB sees rows across both workspaces.
	ctrlProj, err := NewProjectRepo(systemDB).GetByID(ctx, projB)
	require.NoError(t, err)
	require.NotNil(t, ctrlProj)

	t.Run("workspace_a_context_isolates_projects_tasks_and_documents", func(t *testing.T) {
		gotProjA, getErr := projectRepo.GetByID(ctxA, projA)
		require.NoError(t, getErr)
		require.NotNil(t, gotProjA)
		assert.Equal(t, projA, gotProjA.ID)

		gotProjB, getErr := projectRepo.GetByID(ctxA, projB)
		require.NoError(t, getErr)
		assert.Nil(t, gotProjB, "ProjectRepo.GetByID under wsA must not return wsB project")

		gotBySlugA, getErr := projectRepo.GetBySlug(ctxA, wsA, projSlugA)
		require.NoError(t, getErr)
		require.NotNil(t, gotBySlugA)

		gotBySlugB, getErr := projectRepo.GetBySlug(ctxA, wsB, projSlugB)
		require.NoError(t, getErr)
		assert.Nil(t, gotBySlugB, "ProjectRepo.GetBySlug under wsA must block wsB slug even when wsB arg is passed")

		projPageA, listErr := projectRepo.List(ctxA, wsA, repository.ProjectFilter{}, pg)
		require.NoError(t, listErr)
		require.Len(t, projPageA.Items, 1)
		assert.Equal(t, projA, projPageA.Items[0].ID)

		projPageB, listErr := projectRepo.List(ctxA, wsB, repository.ProjectFilter{}, pg)
		require.NoError(t, listErr)
		assert.Empty(t, projPageB.Items)
		assert.Zero(t, projPageB.TotalCount)

		gotTaskA, getErr := taskRepo.GetByID(ctxA, taskA)
		require.NoError(t, getErr)
		require.NotNil(t, gotTaskA)
		assert.Equal(t, taskA, gotTaskA.ID)

		gotTaskB, getErr := taskRepo.GetByID(ctxA, taskB)
		require.NoError(t, getErr)
		assert.Nil(t, gotTaskB, "TaskRepo.GetByID under wsA must not return wsB task")

		gotShortA, getErr := taskRepo.GetByShortID(ctxA, taskA.String()[:8])
		require.NoError(t, getErr)
		require.NotNil(t, gotShortA)
		assert.Equal(t, taskA, gotShortA.ID)

		_, shortErr := taskRepo.GetByShortID(ctxA, taskB.String()[:8])
		var apiErr *apierror.Error
		require.ErrorAs(t, shortErr, &apiErr)
		assert.Equal(t, 404, apiErr.Code)

		taskPageA, listErr := taskRepo.List(ctxA, projA, repository.TaskFilter{}, pg)
		require.NoError(t, listErr)
		require.Len(t, taskPageA.Items, 1)
		assert.Equal(t, taskA, taskPageA.Items[0].ID)

		taskPageB, listErr := taskRepo.List(ctxA, projB, repository.TaskFilter{}, pg)
		require.NoError(t, listErr)
		assert.Empty(t, taskPageB.Items, "TaskRepo.List under wsA must return 0 tasks for wsB project")
		assert.Zero(t, taskPageB.TotalCount)

		searchPageB, listErr := taskRepo.Search(ctxA, wsB, repository.TaskFilter{}, pg)
		require.NoError(t, listErr)
		assert.Empty(t, searchPageB.Items)
		assert.Zero(t, searchPageB.TotalCount)

		catPageB, listErr := taskRepo.ListByStatusCategory(ctxA, wsB, domain.StatusCategoryTodo, pg)
		require.NoError(t, listErr)
		assert.Empty(t, catPageB.Items)
		assert.Zero(t, catPageB.TotalCount)

		gotDocA, getErr := docRepo.GetByID(ctxA, docA)
		require.NoError(t, getErr)
		require.NotNil(t, gotDocA)
		assert.Equal(t, docA, gotDocA.ID)

		gotDocB, getErr := docRepo.GetByID(ctxA, docB)
		require.NoError(t, getErr)
		assert.Nil(t, gotDocB, "DocumentRepo.GetByID under wsA must not return wsB document")

		gotDocInWSB, getErr := docRepo.GetByIDInWorkspace(ctxA, docB, wsB)
		require.NoError(t, getErr)
		assert.Nil(t, gotDocInWSB, "DocumentRepo.GetByIDInWorkspace under wsA must not return wsB document")

		docPageA, listErr := docRepo.ListByProject(ctxA, projA, pg)
		require.NoError(t, listErr)
		require.Len(t, docPageA.Items, 1)
		assert.Equal(t, docA, docPageA.Items[0].ID)

		docPageB, listErr := docRepo.ListByProject(ctxA, projB, pg)
		require.NoError(t, listErr)
		assert.Empty(t, docPageB.Items, "DocumentRepo.ListByProject under wsA must return 0 documents for wsB project")
		assert.Zero(t, docPageB.TotalCount)

		byPathA, depth, pathErr := docRepo.GetByPathInProject(ctxA, projA, []string{docSlugA})
		require.NoError(t, pathErr)
		require.NotNil(t, byPathA)
		assert.Equal(t, 1, depth)

		byPathB, depth, pathErr := docRepo.GetByPathInProject(ctxA, projB, []string{docSlugB})
		require.NoError(t, pathErr)
		assert.Nil(t, byPathB)
		assert.Zero(t, depth)
	})

	t.Run("workspace_b_context_on_reused_pool_sees_only_wsB_and_clears_guc", func(t *testing.T) {
		var settingAfterA string
		require.NoError(t, tenantDB.GetContext(ctx, &settingAfterA, `SELECT COALESCE(current_setting('app.current_workspace_id', true), '')`))
		assert.Empty(t, settingAfterA, "repo WithWorkspaceTx calls must not leak GUC on pooled connection")

		gotProjB, getErr := projectRepo.GetByID(ctxB, projB)
		require.NoError(t, getErr)
		require.NotNil(t, gotProjB)
		gotProjA, getErr := projectRepo.GetByID(ctxB, projA)
		require.NoError(t, getErr)
		assert.Nil(t, gotProjA)

		gotTaskB, getErr := taskRepo.GetByID(ctxB, taskB)
		require.NoError(t, getErr)
		require.NotNil(t, gotTaskB)
		gotTaskA, getErr := taskRepo.GetByID(ctxB, taskA)
		require.NoError(t, getErr)
		assert.Nil(t, gotTaskA)

		gotDocB, getErr := docRepo.GetByID(ctxB, docB)
		require.NoError(t, getErr)
		require.NotNil(t, gotDocB)
		gotDocA, getErr := docRepo.GetByID(ctxB, docA)
		require.NoError(t, getErr)
		assert.Nil(t, gotDocA)
	})

	t.Run("unscoped_context_preserves_system_fallback_and_explicit_workspace_tx", func(t *testing.T) {
		gotProjB, getErr := projectRepo.GetByID(ctx, projB)
		require.NoError(t, getErr)
		require.NotNil(t, gotProjB, "unscoped GetByID must fall back to systemDB for pre-resolution callers")

		gotTaskB, getErr := taskRepo.GetByID(ctx, taskB)
		require.NoError(t, getErr)
		require.NotNil(t, gotTaskB)

		gotDocB, getErr := docRepo.GetByID(ctx, docB)
		require.NoError(t, getErr)
		require.NotNil(t, gotDocB)

		explicitPage, listErr := projectRepo.List(ctx, wsB, repository.ProjectFilter{}, pg)
		require.NoError(t, listErr)
		require.Len(t, explicitPage.Items, 1)
		assert.Equal(t, projB, explicitPage.Items[0].ID)
	})
}
