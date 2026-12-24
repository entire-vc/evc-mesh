package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

type testSQLDriver struct{}

func (testSQLDriver) Open(string) (driver.Conn, error) { return testSQLConn{}, nil }

type testSQLConn struct{}

func (testSQLConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (testSQLConn) Close() error                        { return nil }
func (testSQLConn) Begin() (driver.Tx, error)           { return nil, nil }
func (testSQLConn) Ping(context.Context) error          { return nil }
func (testSQLConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

var registerOTelTestSQLDriver sync.Once

const otelTestSQLDriverName = "otelsql-test-mock"

func ensureOTelTestSQLDriver() {
	registerOTelTestSQLDriver.Do(func() {
		sql.Register(otelTestSQLDriverName, testSQLDriver{})
	})
}

func TestOpenDB_TracingEnabledAndDisabled(t *testing.T) {
	ensureOTelTestSQLDriver()

	prevTP := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)

	t.Run("disabled preserves plain driver with zero spans", func(t *testing.T) {
		exp.Reset()
		db, err := openDB(otelTestSQLDriverName, "", false)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		_, err = db.ExecContext(context.Background(), "SELECT 1")
		require.NoError(t, err)
		assert.Empty(t, exp.GetSpans())
	})

	t.Run("enabled emits SQL spans with PostgreSQL system attribute", func(t *testing.T) {
		exp.Reset()
		db, err := openDB(otelTestSQLDriverName, "", true)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		_, err = db.ExecContext(context.Background(), "SELECT 1")
		require.NoError(t, err)

		spans := exp.GetSpans()
		require.NotEmpty(t, spans)

		var foundDBAttr bool
		for _, s := range spans {
			for _, kv := range s.Attributes {
				if kv == semconv.DBSystemNamePostgreSQL {
					foundDBAttr = true
				}
			}
		}
		assert.True(t, foundDBAttr, "expected db.system.name=postgresql attribute on SQL span")
	})

	t.Run("unknown driver returns error for both modes", func(t *testing.T) {
		_, err := openDB("no-such-sql-driver", "", true)
		require.Error(t, err)

		_, err = openDB("no-such-sql-driver", "", false)
		require.Error(t, err)
	})
}

func TestNewDBAndNewDBWithTracing_UnreachableDSN(t *testing.T) {
	const badDSN = "host=127.0.0.1 port=1 user=mesh password=mesh dbname=mesh sslmode=disable connect_timeout=1"

	_, err := NewDB(badDSN)
	require.Error(t, err)

	_, err = NewDBWithTracing(badDSN, true)
	require.Error(t, err)
}
