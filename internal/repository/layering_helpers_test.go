package repository_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

func TestLayeringHelpers(t *testing.T) {
	refusal := &repository.LeadAcceptRefusal{Code: "stale", Message: "expired observation"}
	require.Equal(t, "stale: expired observation", refusal.Error())

	ts := time.Date(2026, 12, 13, 18, 45, 30, 123, time.FixedZone("MSK", 3*3600))
	require.Equal(t, time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC), repository.UTCDay(ts))

	require.Equal(t, uuid.Nil, repository.RuntimeAuthorFromContext(context.Background()))
	uid := uuid.New()
	ctx := repository.WithRuntimeAuthor(context.Background(), uid)
	require.Equal(t, uid, repository.RuntimeAuthorFromContext(ctx))

	notFound := repository.ChatThreadNotFound()
	require.Equal(t, http.StatusNotFound, notFound.Code)
	require.Equal(t, repository.ChatCodeThreadNotFound, notFound.ErrorCode)

	require.Equal(t, "assistant", repository.ChatWireRole("agent"))
	require.Equal(t, "user", repository.ChatWireRole("user"))
	require.Equal(t, "system", repository.ChatWireRole("system"))

	a1, a2 := uuid.New(), uuid.New()
	ps := repository.ChatProjectSettings{
		Agents:       []uuid.UUID{a1},
		AllowedRoles: []string{"admin", "member"},
	}
	require.True(t, ps.Allows("member"))
	require.False(t, ps.Allows("viewer"))
	require.True(t, ps.HasAgent(a1))
	require.False(t, ps.HasAgent(a2))

	require.Error(t, repository.ErrCheckoutConflict)
	require.Error(t, repository.ErrInvalidCheckoutToken)
	require.Error(t, repository.ErrEventFeedNoScope)
}
