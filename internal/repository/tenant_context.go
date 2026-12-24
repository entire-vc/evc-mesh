package repository

import (
	"context"

	"github.com/google/uuid"
)

type workspaceIDContextKey struct{}

// WithWorkspaceID attaches workspaceID to ctx for downstream repository calls
// that enforce transaction-local RLS context via WithWorkspaceTx.
func WithWorkspaceID(ctx context.Context, workspaceID uuid.UUID) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, workspaceIDContextKey{}, workspaceID)
}

// WorkspaceIDFromContext extracts the resolved workspace ID from ctx.
// Returns (uuid.Nil, false) when ctx is nil, unset, or holds uuid.Nil.
func WorkspaceIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	if ctx == nil {
		return uuid.Nil, false
	}
	wsID, ok := ctx.Value(workspaceIDContextKey{}).(uuid.UUID)
	if !ok || wsID == uuid.Nil {
		return uuid.Nil, false
	}
	return wsID, true
}
