package postgres

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

// dbQueryer abstracts *sqlx.DB and *sqlx.Tx so repository queries run identically
// against either the primary pool or a transaction-local RLS transaction.
type dbQueryer interface {
	GetContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
	SelectContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryRowxContext(ctx context.Context, query string, args ...interface{}) *sqlx.Row
}

// runTenantQuery executes fn inside WithWorkspaceTx on tenantDB when tenantDB is
// distinct from systemDB and ctx carries a non-nil workspace ID.
// Otherwise it falls back to systemDB for single-pool mode, unit tests, and
// legitimate cross-workspace or pre-resolution callers.
func runTenantQuery(
	ctx context.Context,
	systemDB, tenantDB *sqlx.DB,
	fn func(ctx context.Context, q dbQueryer) error,
) error {
	if fn == nil {
		return errNilTxCallback
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if tenantDB != nil && tenantDB != systemDB {
		if wsID, ok := repository.WorkspaceIDFromContext(ctx); ok && wsID != uuid.Nil {
			return WithWorkspaceTx(ctx, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
				return fn(txCtx, tx)
			})
		}
	}
	if systemDB == nil {
		return errNilDatabaseHandle
	}
	return fn(ctx, systemDB)
}

// runAmbientTenantQuery lets workflow queries join an in-progress write. For
// standalone calls, it follows the normal tenant routing rules.
func runAmbientTenantQuery(ctx context.Context, systemDB, tenantDB *sqlx.DB, fn func(context.Context, dbQueryer) error) error {
	if tx := ambientTxFromContext(ctx); tx != nil {
		return fn(ctx, tx)
	}
	return runTenantQuery(ctx, systemDB, tenantDB, fn)
}

// runExplicitWorkspaceQuery executes fn inside WithWorkspaceTx on tenantDB when
// ctx carries a workspace ID, or inside WithExplicitWorkspaceTx when ctx lacks
// one but workspaceID is non-nil (and tenantDB is distinct from systemDB).
// When tenantDB is nil or shares systemDB, or when neither ctx nor workspaceID
// carries a tenant ID, it falls back to systemDB.
func runExplicitWorkspaceQuery(
	ctx context.Context,
	systemDB, tenantDB *sqlx.DB,
	workspaceID uuid.UUID,
	fn func(ctx context.Context, q dbQueryer) error,
) error {
	if fn == nil {
		return errNilTxCallback
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if tenantDB != nil && tenantDB != systemDB {
		if wsID, ok := repository.WorkspaceIDFromContext(ctx); ok && wsID != uuid.Nil {
			return WithWorkspaceTx(ctx, tenantDB, func(txCtx context.Context, tx *sqlx.Tx) error {
				return fn(txCtx, tx)
			})
		}
		if workspaceID != uuid.Nil {
			return WithExplicitWorkspaceTx(ctx, tenantDB, workspaceID, func(txCtx context.Context, tx *sqlx.Tx) error {
				return fn(txCtx, tx)
			})
		}
	}
	if systemDB == nil {
		return errNilDatabaseHandle
	}
	return fn(ctx, systemDB)
}
