package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

func TestWithWorkspaceTx_FailClosedGuards(t *testing.T) {
	called := false
	cb := func(context.Context, *sqlx.Tx) error {
		called = true
		return nil
	}

	// nil context
	//nolint:staticcheck // SA1012: intentionally testing nil context safety
	err := WithWorkspaceTx(nil, nil, cb)
	require.ErrorIs(t, err, ErrMissingWorkspaceContext)
	assert.False(t, called)

	// missing workspace ID in context
	err = WithWorkspaceTx(context.Background(), nil, cb)
	require.ErrorIs(t, err, ErrMissingWorkspaceContext)
	assert.False(t, called)

	// uuid.Nil in context
	err = WithWorkspaceTx(repository.WithWorkspaceID(context.Background(), uuid.Nil), nil, cb)
	require.ErrorIs(t, err, ErrMissingWorkspaceContext)
	assert.False(t, called)

	// valid workspace ID but nil db
	err = WithWorkspaceTx(repository.WithWorkspaceID(context.Background(), uuid.New()), nil, cb)
	require.ErrorIs(t, err, errNilDatabaseHandle)
	assert.False(t, called)

	// explicit uuid.Nil
	err = WithExplicitWorkspaceTx(context.Background(), nil, uuid.Nil, cb)
	require.ErrorIs(t, err, ErrMissingWorkspaceContext)
	assert.False(t, called)

	// explicit valid workspace ID but nil db
	err = WithExplicitWorkspaceTx(context.Background(), nil, uuid.New(), cb)
	require.ErrorIs(t, err, errNilDatabaseHandle)
	assert.False(t, called)

	// explicit valid workspace ID and non-nil db handle (unopened) with nil fn
	err = WithExplicitWorkspaceTx(context.Background(), &sqlx.DB{}, uuid.New(), nil)
	require.ErrorIs(t, err, errNilTxCallback)
}
