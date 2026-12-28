package postgres

import (
	"context"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type ambientTxKey struct{}

type ambientTx struct {
	tx              *sqlx.Tx
	lockedWorkspace uuid.UUID
}

// withAmbientTx binds an active *sqlx.Tx to ctx so repository write methods
// executed inside QuotaRepo.RunWithUserLock / RunWithWorkspaceLock participate
// in the same transaction instead of opening a second connection (which would
// deadlock against the held FOR UPDATE row lock).
func withAmbientTx(ctx context.Context, tx *sqlx.Tx) context.Context {
	return context.WithValue(ctx, ambientTxKey{}, ambientTx{tx: tx})
}

func ambientTxFromContext(ctx context.Context) *sqlx.Tx {
	return ambientScope(ctx).tx
}

func ambientScope(ctx context.Context) ambientTx {
	if ctx == nil {
		return ambientTx{}
	}
	tx, _ := ctx.Value(ambientTxKey{}).(ambientTx)
	return tx
}

func dbOrAmbientTx(ctx context.Context, db *sqlx.DB) dbQueryer {
	if tx := ambientTxFromContext(ctx); tx != nil {
		return tx
	}
	return db
}
