package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

// ErrMissingWorkspaceContext is returned when a tenant-scoped transaction is
// attempted without a valid non-nil workspace ID in context.
var ErrMissingWorkspaceContext = errors.New("missing workspace context")

var (
	errNilDatabaseHandle = errors.New("postgres: database handle is nil")
	errNilTxCallback     = errors.New("postgres: transaction callback is nil")
)

// WithWorkspaceTx opens a transaction on db, binds the PostgreSQL session's
// transaction-local app.current_workspace_id GUC from ctx, runs fn, and commits
// on success. It fails closed with ErrMissingWorkspaceContext when ctx lacks a
// non-nil workspace ID, and rolls back on error or panic.
func WithWorkspaceTx(ctx context.Context, db *sqlx.DB, fn func(ctx context.Context, tx *sqlx.Tx) error) error {
	workspaceID, ok := repository.WorkspaceIDFromContext(ctx)
	if !ok || workspaceID == uuid.Nil {
		return ErrMissingWorkspaceContext
	}
	return WithExplicitWorkspaceTx(ctx, db, workspaceID, fn)
}

// WithExplicitWorkspaceTx opens a transaction on db, sets the transaction-local
// app.current_workspace_id GUC to workspaceID, runs fn with workspaceID attached
// to ctx, and commits on success. It fails closed on uuid.Nil, nil db, or nil fn.
func WithExplicitWorkspaceTx(ctx context.Context, db *sqlx.DB, workspaceID uuid.UUID, fn func(ctx context.Context, tx *sqlx.Tx) error) error {
	if workspaceID == uuid.Nil {
		return ErrMissingWorkspaceContext
	}
	if db == nil {
		return errNilDatabaseHandle
	}
	if fn == nil {
		return errNilTxCallback
	}
	if ctx == nil {
		ctx = context.Background()
	}

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin workspace transaction: %w", err)
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			slog.Error("failed to rollback workspace transaction", "error", rbErr)
		}
	}()

	if setErr := setWorkspaceScope(ctx, tx, workspaceID); setErr != nil {
		return setErr
	}

	txCtx := repository.WithWorkspaceID(ctx, workspaceID)
	if fnErr := fn(txCtx, tx); fnErr != nil {
		return fnErr
	}

	if commitErr := tx.Commit(); commitErr != nil {
		return fmt.Errorf("commit workspace transaction: %w", commitErr)
	}
	committed = true
	return nil
}

func setWorkspaceScope(ctx context.Context, tx *sqlx.Tx, workspaceID uuid.UUID) error {
	if workspaceID == uuid.Nil {
		return ErrMissingWorkspaceContext
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_workspace_id', $1, true)`, workspaceID.String()); err != nil {
		return fmt.Errorf("set workspace RLS context: %w", err)
	}
	return nil
}
