package service

import (
	"context"
	"errors"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

type stubQuotaVisibility struct {
	seenWS    uuid.UUID
	seenActor repository.RuntimeActor
	allow     bool
	err       error
}

func (s *stubQuotaVisibility) CanSeeQuota(_ context.Context, ws uuid.UUID, actor repository.RuntimeActor) (bool, error) {
	s.seenWS = ws
	s.seenActor = actor
	return s.allow, s.err
}

func TestGetUsage_WithAnalyticsQuota(t *testing.T) {
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)

	t.Run("user viewer allowed sets quota capability", func(t *testing.T) {
		raw, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })

		wsID, userID := uuid.New(), uuid.New()
		stub := &stubQuotaVisibility{allow: true}
		svc := NewAnalyticsService(sqlx.NewDb(raw, "postgres"), nil, WithAnalyticsQuota(stub))

		mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"coalesce"}).AddRow(true))
		mock.ExpectQuery("FROM tasks").WillReturnRows(sqlmock.NewRows([]string{"bucket", "gkey", "skey", "turns"}))
		mock.ExpectQuery("FROM agent_usage_hourly").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

		res, err := svc.GetUsage(context.Background(), UsageQuery{
			WorkspaceID: wsID,
			Metric:      UsageMetricCardsDone,
			GroupBy:     UsageDimAgent,
			Step:        UsageStepDay,
			From:        from,
			To:          to,
			Loc:         time.UTC,
			Viewer:      AnalyticsViewer{ActorID: userID, AllProjects: true},
		})
		require.NoError(t, err)
		require.True(t, res.Capabilities.Quota)
		require.Equal(t, wsID, stub.seenWS)
		require.Equal(t, repository.RuntimeActor{UserID: userID}, stub.seenActor)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("agent viewer maps ActorID to AgentID", func(t *testing.T) {
		raw, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })

		wsID, agentID := uuid.New(), uuid.New()
		stub := &stubQuotaVisibility{allow: false}
		svc := NewAnalyticsService(sqlx.NewDb(raw, "postgres"), WithAnalyticsQuota(stub))

		mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"coalesce"}).AddRow(true))
		mock.ExpectQuery("FROM tasks").WillReturnRows(sqlmock.NewRows([]string{"bucket", "gkey", "skey", "turns"}))

		res, err := svc.GetUsage(context.Background(), UsageQuery{
			WorkspaceID: wsID,
			Metric:      UsageMetricCardsDone,
			GroupBy:     UsageDimAgent,
			Step:        UsageStepDay,
			From:        from,
			To:          to,
			Loc:         time.UTC,
			Viewer:      AnalyticsViewer{ActorID: agentID, Agent: true, AllProjects: true},
		})
		require.NoError(t, err)
		require.False(t, res.Capabilities.Quota)
		require.Equal(t, repository.RuntimeActor{AgentID: agentID}, stub.seenActor)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("quota check error propagates", func(t *testing.T) {
		raw, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })

		stub := &stubQuotaVisibility{err: errors.New("boom")}
		svc := NewAnalyticsService(sqlx.NewDb(raw, "postgres"), WithAnalyticsQuota(stub))

		mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"coalesce"}).AddRow(true))

		_, err = svc.GetUsage(context.Background(), UsageQuery{
			WorkspaceID: uuid.New(),
			Metric:      UsageMetricCardsDone,
			GroupBy:     UsageDimAgent,
			Step:        UsageStepDay,
			From:        from,
			To:          to,
			Loc:         time.UTC,
			Viewer:      AnalyticsViewer{ActorID: uuid.New(), AllProjects: true},
		})
		require.ErrorContains(t, err, "usage quota access")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("nil quota collaborator leaves quota capability false", func(t *testing.T) {
		raw, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })

		svc := NewAnalyticsService(sqlx.NewDb(raw, "postgres"))
		mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"coalesce"}).AddRow(true))
		mock.ExpectQuery("FROM tasks").WillReturnRows(sqlmock.NewRows([]string{"bucket", "gkey", "skey", "turns"}))
		mock.ExpectQuery("FROM agent_usage_hourly").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

		res, err := svc.GetUsage(context.Background(), UsageQuery{
			WorkspaceID: uuid.New(),
			Metric:      UsageMetricCardsDone,
			GroupBy:     UsageDimAgent,
			Step:        UsageStepDay,
			From:        from,
			To:          to,
			Loc:         time.UTC,
			Viewer:      AnalyticsViewer{ActorID: uuid.New(), AllProjects: true},
		})
		require.NoError(t, err)
		require.False(t, res.Capabilities.Quota)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
