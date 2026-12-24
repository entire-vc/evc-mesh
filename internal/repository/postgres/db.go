package postgres

import (
	"time"

	"github.com/XSAM/otelsql"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// NewDB opens a connection to PostgreSQL and returns a configured *sqlx.DB.
func NewDB(dsn string) (*sqlx.DB, error) {
	return NewDBWithTracing(dsn, false)
}

// NewDBWithTracing opens a connection to PostgreSQL and wraps the driver with
// OpenTelemetry tracing when tracingEnabled is true. When false, it preserves
// sqlx.Connect("postgres", dsn) untouched.
func NewDBWithTracing(dsn string, tracingEnabled bool) (*sqlx.DB, error) {
	return openDB("postgres", dsn, tracingEnabled)
}

func openDB(driverName, dsn string, tracingEnabled bool) (*sqlx.DB, error) {
	var db *sqlx.DB
	if tracingEnabled {
		sqlDB, err := otelsql.Open(driverName, dsn,
			otelsql.WithAttributes(semconv.DBSystemNamePostgreSQL),
		)
		if err != nil {
			return nil, err
		}
		db = sqlx.NewDb(sqlDB, driverName)
		if pingErr := db.Ping(); pingErr != nil {
			_ = db.Close()
			return nil, pingErr
		}
	} else {
		var err error
		db, err = sqlx.Connect(driverName, dsn)
		if err != nil {
			return nil, err
		}
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}
