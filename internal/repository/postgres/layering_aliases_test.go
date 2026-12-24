package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestRuntimeAuthorWrapper(t *testing.T) {
	require.Equal(t, uuid.Nil, runtimeAuthor(context.Background()))
	uid := uuid.New()
	ctx := WithRuntimeAuthor(context.Background(), uid)
	require.Equal(t, uid, runtimeAuthor(ctx))
}

func TestFillExistingSessionReceiver(t *testing.T) {
	id1, id2 := uuid.New(), uuid.New()
	r := ExistingSessionReceiver{
		AllowedSenders: pq.StringArray{id1.String(), "not-a-uuid", id2.String()},
	}
	fillExistingSessionReceiver(&r)
	require.Equal(t, []uuid.UUID{id1, id2}, r.AllowedSenderIDs)
}
