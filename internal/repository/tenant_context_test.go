package repository

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestWorkspaceIDContext(t *testing.T) {
	// nil context returns (uuid.Nil, false) without panicking.
	//nolint:staticcheck // SA1012: intentionally testing nil context safety
	got, ok := WorkspaceIDFromContext(nil)
	assert.False(t, ok)
	assert.Equal(t, uuid.Nil, got)

	// Background context without workspace ID returns (uuid.Nil, false).
	got, ok = WorkspaceIDFromContext(context.Background())
	assert.False(t, ok)
	assert.Equal(t, uuid.Nil, got)

	// Valid workspace ID round-trips.
	wsID := uuid.New()
	ctx := WithWorkspaceID(context.Background(), wsID)
	got, ok = WorkspaceIDFromContext(ctx)
	assert.True(t, ok)
	assert.Equal(t, wsID, got)

	// WithWorkspaceID(nil, wsID) handles nil context safely.
	//nolint:staticcheck // SA1012: intentionally testing nil context safety
	nilBaseCtx := WithWorkspaceID(nil, wsID)
	got, ok = WorkspaceIDFromContext(nilBaseCtx)
	assert.True(t, ok)
	assert.Equal(t, wsID, got)

	// uuid.Nil is never returned as present and clears any outer value.
	clearedCtx := WithWorkspaceID(ctx, uuid.Nil)
	got, ok = WorkspaceIDFromContext(clearedCtx)
	assert.False(t, ok)
	assert.Equal(t, uuid.Nil, got)
}
