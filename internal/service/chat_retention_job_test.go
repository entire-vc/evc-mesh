package service

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestNewChatRetentionJob_DefaultsInterval(t *testing.T) {
	require.Equal(t, time.Hour, NewChatRetentionJob(nil, 0).interval)
	require.Equal(t, time.Minute, NewChatRetentionJob(nil, time.Minute).interval)
}

func TestChatRetentionJob_RunOnceAndRunStop(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("set DATABASE_URL to run the chat retention job against PostgreSQL")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	job := NewChatRetentionJob(postgres.NewChatThreadDeleteRepo(db, nil), time.Millisecond)

	job.RunOnce(context.Background()) // nothing eligible: must not panic or error out

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { job.Run(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond) // a few ticks
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after its context was cancelled")
	}
}

type stubChatThreadDeleteRepo struct {
	expireN   int
	expireErr error
	purgeRes  repository.PurgeResult
	purgeErr  error
}

func (s *stubChatThreadDeleteRepo) SoftDeleteThread(context.Context, repository.UserRuntimeActor, uuid.UUID, uuid.UUID) error {
	return nil
}

func (s *stubChatThreadDeleteRepo) ExpireHistory(context.Context, int) (int, error) {
	return s.expireN, s.expireErr
}

func (s *stubChatThreadDeleteRepo) PurgeDeleted(context.Context, int) (repository.PurgeResult, error) {
	return s.purgeRes, s.purgeErr
}

func TestChatRetentionJob_RunOnce_CountsAndErrors(t *testing.T) {
	NewChatRetentionJob(&stubChatThreadDeleteRepo{
		expireErr: errors.New("expire boom"),
		purgeErr:  errors.New("purge boom"),
	}, time.Millisecond).RunOnce(context.Background())

	NewChatRetentionJob(&stubChatThreadDeleteRepo{
		expireN:  3,
		purgeRes: repository.PurgeResult{Threads: 2, Objects: 5},
	}, time.Millisecond).RunOnce(context.Background())
}
