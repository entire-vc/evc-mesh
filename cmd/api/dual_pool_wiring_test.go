package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/logging"
)

type stubConnector struct{}

func (*stubConnector) Connect(context.Context) (driver.Conn, error) { return stubConn{}, nil }
func (*stubConnector) Driver() driver.Driver                        { return nil }

type stubConn struct{}

func (stubConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (stubConn) Close() error                        { return nil }
func (stubConn) Begin() (driver.Tx, error)           { return nil, nil }

func newFakeSQLXDB() *sqlx.DB {
	return sqlx.NewDb(sql.OpenDB(&stubConnector{}), "postgres")
}

func TestOpenDualDBPools_SinglePoolWhenAppDSNEmpty(t *testing.T) {
	cfg := &config.Config{
		Database: config.DatabaseConfig{
			Host:     "localhost",
			Port:     5437,
			User:     "mesh",
			Password: "pw",
			Name:     "mesh",
			SSLMode:  "disable",
		},
	}

	var openedDSNs []string
	var tracingFlags []bool
	deps := &apiDeps{cfg: cfg}

	sysDB, tenantDB, err := openDualDBPools(cfg, func(dsn string, tracingEnabled bool) (*sqlx.DB, error) {
		openedDSNs = append(openedDSNs, dsn)
		tracingFlags = append(tracingFlags, tracingEnabled)
		return newFakeSQLXDB(), nil
	}, deps.atExit)
	require.NoError(t, err)
	require.NotNil(t, sysDB)
	assert.Same(t, sysDB, tenantDB, "tenantDB must default to systemDB when AppDSN is empty")
	assert.Equal(t, []string{cfg.Database.DSN()}, openedDSNs)
	assert.Equal(t, []bool{false}, tracingFlags)
	assert.Len(t, deps.exitFns, 1, "single-pool mode must register only one close hook")

	deps.db = sysDB
	deps.tenantDB = tenantDB
	assert.Same(t, sysDB, deps.TenantDB())

	deps.runAtExit()
	// After Close(), sql.DB.Ping returns "sql: database is closed".
	assert.ErrorContains(t, sysDB.Ping(), "closed")
}

func TestOpenDualDBPools_SeparateTenantPoolWhenAppDSNSet(t *testing.T) {
	cfg := &config.Config{
		Database: config.DatabaseConfig{
			Host:        "pg.internal",
			Port:        5432,
			User:        "mesh",
			Password:    "sys-pw",
			Name:        "mesh",
			SSLMode:     "disable",
			AppUser:     "mesh_app",
			AppPassword: "app-pw",
		},
		OTel: config.OTelConfig{
			Endpoint: "http://127.0.0.1:4318",
		},
	}

	var openedDSNs []string
	var tracingFlags []bool
	deps := &apiDeps{cfg: cfg}

	sysDB, tenantDB, err := openDualDBPools(cfg, func(dsn string, tracingEnabled bool) (*sqlx.DB, error) {
		openedDSNs = append(openedDSNs, dsn)
		tracingFlags = append(tracingFlags, tracingEnabled)
		return newFakeSQLXDB(), nil
	}, deps.atExit)
	require.NoError(t, err)
	require.NotNil(t, sysDB)
	require.NotNil(t, tenantDB)
	assert.NotSame(t, sysDB, tenantDB, "tenantDB must be a distinct pool when AppDSN is set")
	assert.Equal(t, []string{cfg.Database.DSN(), cfg.Database.AppDSN()}, openedDSNs)
	assert.Equal(t, []bool{true, true}, tracingFlags)
	assert.Len(t, deps.exitFns, 2, "dual-pool mode must register close hooks for both pools")

	deps.db = sysDB
	deps.tenantDB = tenantDB
	assert.Same(t, tenantDB, deps.TenantDB())

	deps.runAtExit()
	assert.ErrorContains(t, tenantDB.Ping(), "closed")
	assert.ErrorContains(t, sysDB.Ping(), "closed")
}

func TestOpenDualDBPools_ClosesSystemDBIfTenantPoolFails(t *testing.T) {
	cfg := &config.Config{
		Database: config.DatabaseConfig{
			Host:    "localhost",
			Port:    5437,
			User:    "mesh",
			Name:    "mesh",
			SSLMode: "disable",
			AppURL:  "postgres://mesh_app:pw@localhost:5437/mesh?sslmode=disable",
		},
	}

	var sysDB *sqlx.DB
	deps := &apiDeps{cfg: cfg}
	boom := errors.New("tenant auth failed")

	_, _, err := openDualDBPools(cfg, func(dsn string, _ bool) (*sqlx.DB, error) {
		if dsn == cfg.Database.AppDSN() {
			return nil, boom
		}
		sysDB = newFakeSQLXDB()
		return sysDB, nil
	}, deps.atExit)
	require.ErrorIs(t, err, boom)
	require.NotNil(t, sysDB)
	assert.Empty(t, deps.exitFns, "failed startup must not leak exit hooks")
	assert.ErrorContains(t, sysDB.Ping(), "closed", "systemDB must be closed when opening tenantDB fails")
}

func TestApiDeps_TenantDBFallback(t *testing.T) {
	var nilDeps *apiDeps
	assert.Nil(t, nilDeps.TenantDB())

	sysDB := newFakeSQLXDB()
	defer func() { _ = sysDB.Close() }()
	d := &apiDeps{db: sysDB}
	assert.Same(t, sysDB, d.TenantDB())

	appDB := newFakeSQLXDB()
	defer func() { _ = appDB.Close() }()
	d.tenantDB = appDB
	assert.Same(t, appDB, d.TenantDB())
}

func captureJSONLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	slog.SetDefault(logging.New("json", "info", &buf))
	return &buf
}

func parseJSONLogRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		records = append(records, rec)
	}
	return records
}

func TestVerifyTenantPoolRole_NoOpWhenSharedOrNil(t *testing.T) {
	buf := captureJSONLogs(t)
	sysDB := newFakeSQLXDB()
	defer func() { _ = sysDB.Close() }()

	require.NoError(t, verifyTenantPoolRole(context.Background(), sysDB, nil))
	require.NoError(t, verifyTenantPoolRole(context.Background(), sysDB, sysDB))
	assert.Empty(t, buf.String(), "shared/nil tenant pool must not log or query")
}

func TestVerifyTenantPoolRole_NonPrivilegedLogsInfoWithoutWarn(t *testing.T) {
	buf := captureJSONLogs(t)
	sysDB := newFakeSQLXDB()
	defer func() { _ = sysDB.Close() }()

	rawDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)
	defer func() { _ = rawDB.Close() }()
	tenantDB := sqlx.NewDb(rawDB, "postgres")

	mock.ExpectPing()
	mock.ExpectQuery(`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).
		WillReturnRows(sqlmock.NewRows([]string{"current_user", "rolsuper", "rolbypassrls"}).
			AddRow("mesh_app", false, false))

	require.NoError(t, verifyTenantPoolRole(context.Background(), sysDB, tenantDB))
	require.NoError(t, mock.ExpectationsWereMet())

	records := parseJSONLogRecords(t, buf)
	require.Len(t, records, 1)
	assert.Equal(t, "INFO", records[0]["level"])
	assert.Equal(t, "PostgreSQL tenant pool role verified", records[0]["msg"])
	assert.Equal(t, "mesh_app", records[0]["role"])
	assert.Equal(t, false, records[0]["super"])
	assert.Equal(t, false, records[0]["bypass_rls"])
}

func TestVerifyTenantPoolRole_PrivilegedRoleEmitsLoudWarning(t *testing.T) {
	for _, tc := range []struct {
		name      string
		role      string
		super     bool
		bypassRLS bool
	}{
		{name: "superuser", role: "postgres", super: true, bypassRLS: false},
		{name: "bypassrls", role: "mesh_owner", super: false, bypassRLS: true},
		{name: "both", role: "admin", super: true, bypassRLS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureJSONLogs(t)
			sysDB := newFakeSQLXDB()
			defer func() { _ = sysDB.Close() }()

			rawDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			defer func() { _ = rawDB.Close() }()
			tenantDB := sqlx.NewDb(rawDB, "postgres")

			mock.ExpectPing()
			mock.ExpectQuery(`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).
				WillReturnRows(sqlmock.NewRows([]string{"current_user", "rolsuper", "rolbypassrls"}).
					AddRow(tc.role, tc.super, tc.bypassRLS))

			require.NoError(t, verifyTenantPoolRole(context.Background(), sysDB, tenantDB))
			require.NoError(t, mock.ExpectationsWereMet())

			records := parseJSONLogRecords(t, buf)
			require.Len(t, records, 2)
			assert.Equal(t, "INFO", records[0]["level"])
			assert.Equal(t, "PostgreSQL tenant pool role verified", records[0]["msg"])
			assert.Equal(t, tc.role, records[0]["role"])
			assert.Equal(t, tc.super, records[0]["super"])
			assert.Equal(t, tc.bypassRLS, records[0]["bypass_rls"])

			assert.Equal(t, "WARN", records[1]["level"])
			assert.Contains(t, records[1]["msg"], "bypasses RLS")
			assert.Equal(t, tc.role, records[1]["role"])
			assert.Equal(t, tc.super, records[1]["super"])
			assert.Equal(t, tc.bypassRLS, records[1]["bypass_rls"])
		})
	}
}

func TestVerifyTenantPoolRole_ConnectivityAndQueryErrors(t *testing.T) {
	sysDB := newFakeSQLXDB()
	defer func() { _ = sysDB.Close() }()

	t.Run("ping failure", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = rawDB.Close() }()
		tenantDB := sqlx.NewDb(rawDB, "postgres")

		boom := errors.New("connection refused")
		mock.ExpectPing().WillReturnError(boom)

		//nolint:staticcheck // SA1012: intentionally exercising nil context handling
		gotErr := verifyTenantPoolRole(nil, sysDB, tenantDB)
		require.ErrorIs(t, gotErr, boom)
		assert.ErrorContains(t, gotErr, "ping tenant db")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("pg_roles query failure", func(t *testing.T) {
		rawDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = rawDB.Close() }()
		tenantDB := sqlx.NewDb(rawDB, "postgres")

		boom := errors.New("permission denied for pg_roles")
		mock.ExpectPing()
		mock.ExpectQuery(`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).
			WillReturnError(boom)

		gotErr := verifyTenantPoolRole(context.Background(), sysDB, tenantDB)
		require.ErrorIs(t, gotErr, boom)
		assert.ErrorContains(t, gotErr, "query tenant db role")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestWireStorage_CallsVerifyRoleAndWiresTenantDBOnRepos(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "wire_storage.go", nil, 0)
	require.NoError(t, err)

	var wireFn *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "wireStorage" {
			wireFn = fn
			break
		}
	}
	require.NotNil(t, wireFn)

	var (
		foundVerifyCall bool
		foundWithTenant = map[string]bool{
			"NewProjectRepo":  false,
			"NewTaskRepo":     false,
			"NewDocumentRepo": false,
			"NewAgentRepo":    false,
		}
	)

	ast.Inspect(wireFn.Body, func(n ast.Node) bool {
		call, isCall := n.(*ast.CallExpr)
		if !isCall {
			return true
		}
		if id, isIdent := call.Fun.(*ast.Ident); isIdent && id.Name == "verifyTenantPoolRole" {
			foundVerifyCall = true
		}
		sel, isSel := call.Fun.(*ast.SelectorExpr)
		if !isSel || sel.Sel.Name != "WithTenantDB" || len(call.Args) != 1 {
			return true
		}
		argCall, isArgCall := call.Args[0].(*ast.CallExpr)
		if !isArgCall {
			return true
		}
		argSel, isArgSel := argCall.Fun.(*ast.SelectorExpr)
		if !isArgSel || argSel.Sel.Name != "TenantDB" {
			return true
		}
		recvCall, isRecvCall := sel.X.(*ast.CallExpr)
		if !isRecvCall {
			return true
		}
		recvSel, isRecvSel := recvCall.Fun.(*ast.SelectorExpr)
		if !isRecvSel {
			return true
		}
		if _, tracked := foundWithTenant[recvSel.Sel.Name]; tracked {
			foundWithTenant[recvSel.Sel.Name] = true
		}
		return true
	})

	assert.True(t, foundVerifyCall, "wireStorage must invoke verifyTenantPoolRole")
	for ctor, wired := range foundWithTenant {
		assert.True(t, wired, "wireStorage must chain .WithTenantDB(deps.TenantDB()) onto %s", ctor)
	}
}
