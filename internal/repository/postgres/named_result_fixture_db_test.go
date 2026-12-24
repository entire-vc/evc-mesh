package postgres

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

// Sealed receipts deliberately cannot be deleted. Keep the real schema and
// triggers in a disposable database so shared-suite migration tests can still
// exercise a clean Down without weakening the receipt-retention guard.
func namedResultTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	admin := deliveryOutcomeTestDB(t)
	name := "named_result_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pq.QuoteIdentifier(name)
	_, createErr := admin.ExecContext(t.Context(), "CREATE DATABASE "+quoted)
	require.NoError(t, createErr)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), "DROP DATABASE "+quoted+" WITH (FORCE)")
		require.NoError(t, err)
	})
	dsn := userRepoTestDSN()
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("invalid test database URL") // Do not include a DSN in an error.
		}
		u.Path = "/" + name
		dsn = u.String()
	} else {
		dsn += " dbname=" + name
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	provider, err := goose.NewProvider(goose.DialectPostgres, db.DB, os.DirFS("../../../migrations"))
	require.NoError(t, err)
	_, err = provider.Up(t.Context())
	require.NoError(t, err)
	return db
}
