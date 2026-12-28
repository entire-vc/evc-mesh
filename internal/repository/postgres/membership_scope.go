package postgres

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// A quota lock already owns the transaction. Reuse its scope, and never
// switch a locked workspace to a different tenant.
func withMembershipTx(ctx context.Context, db *sqlx.DB, ws uuid.UUID, fn func(context.Context, *sqlx.Tx) error) error {
	if ws == uuid.Nil {
		return ErrMissingWorkspaceContext
	}
	if scope := ambientScope(ctx); scope.tx != nil {
		if scope.lockedWorkspace != uuid.Nil {
			if scope.lockedWorkspace != ws {
				return ErrMissingWorkspaceContext
			}
		} else if err := setWorkspaceScope(ctx, scope.tx, ws); err != nil {
			return err
		}
		return fn(ctx, scope.tx)
	}
	return WithExplicitWorkspaceTx(ctx, db, ws, fn)
}

func workspaceGet(ctx context.Context, db *sqlx.DB, ws uuid.UUID, dest any, query string, args ...any) error {
	return withMembershipTx(ctx, db, ws, func(ctx context.Context, tx *sqlx.Tx) error {
		return tx.GetContext(ctx, dest, query, args...)
	})
}

func workspaceSelect(ctx context.Context, db *sqlx.DB, ws uuid.UUID, dest any, query string, args ...any) error {
	return withMembershipTx(ctx, db, ws, func(ctx context.Context, tx *sqlx.Tx) error {
		return tx.SelectContext(ctx, dest, query, args...)
	})
}

func workspaceExec(ctx context.Context, db *sqlx.DB, ws uuid.UUID, query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := withMembershipTx(ctx, db, ws, func(ctx context.Context, tx *sqlx.Tx) error {
		var err error
		res, err = tx.ExecContext(ctx, query, args...)
		return err
	})
	return res, err
}
