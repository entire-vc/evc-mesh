package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

type failingChatWSPub struct{}

func (failingChatWSPub) Publish(context.Context, string, any) error {
	return errors.New("ws unavailable")
}

type stubChatTurnEventsRepo struct {
	expireOut []repository.ChatTurnOutcome
	expireErr error
	expires   atomic.Int32
}

func (s *stubChatTurnEventsRepo) ApplyEvents(context.Context, repository.ChatEventsInput) (*repository.ChatEventsResult, *repository.ChatEventEffects, error) {
	return nil, nil, nil
}
func (s *stubChatTurnEventsRepo) LockTurn(context.Context, uuid.UUID) (func(), error) {
	return func() {}, nil
}
func (s *stubChatTurnEventsRepo) HoldsClaim(context.Context, uuid.UUID, string, string) bool {
	return true
}
func (s *stubChatTurnEventsRepo) OfflineTTL(context.Context, uuid.UUID) (time.Duration, error) {
	return time.Minute, nil
}
func (s *stubChatTurnEventsRepo) ExpireQueued(context.Context, int) ([]repository.ChatTurnOutcome, error) {
	s.expires.Add(1)
	return s.expireOut, s.expireErr
}
func (s *stubChatTurnEventsRepo) RequestCancel(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (*repository.ChatTurnOutcome, error) {
	return &repository.ChatTurnOutcome{}, nil
}

func TestChatTurnEventsService_PublishAndExpiryLoggingPaths(t *testing.T) {
	ctx := context.Background()
	pub := NewChatEventPublisher(failingChatWSPub{}, &countingSeq{})
	ownerID := uuid.New()
	threadID := uuid.New()
	turnID := uuid.New()
	msg := &repository.ChatMessageRow{ID: uuid.New(), ThreadID: threadID, Role: "agent", Body: "hi", Status: "done"}
	errCode := "timeout"

	svc := NewChatTurnEventsService(&stubChatTurnEventsRepo{
		expireErr: errors.New("expire query failed"),
	}, pub)

	// Cover every publish error branch (MessageCreated, Deltas stream.Close, TurnTool, MessageCompleted, TurnState).
	svc.publish(ctx, &repository.ChatEventEffects{
		WorkspaceID: uuid.New(),
		ProjectID:   uuid.New(),
		ThreadID:    threadID,
		OwnerID:     ownerID,
		TurnID:      turnID,
		Created:     msg,
		Deltas:      []string{"a", "b"},
		Tools:       []repository.ChatToolEffect{{Kind: "read", Label: "file.go"}},
		Terminal:    &repository.ChatStateEffect{State: "failed", ErrorCode: &errCode},
		Message:     msg,
	})

	// Cover publishOutcome error branches (UserMessage + TurnState).
	svc.publishOutcome(ctx, repository.ChatTurnOutcome{
		ChatEventEffects: repository.ChatEventEffects{
			WorkspaceID: uuid.New(),
			ProjectID:   uuid.New(),
			ThreadID:    threadID,
			OwnerID:     ownerID,
			TurnID:      turnID,
		},
		State:       repository.ChatTurnCancelled,
		ErrorCode:   &errCode,
		UserMessage: msg,
	})

	// ExpireOnce error path.
	assert.Equal(t, 0, svc.ExpireOnce(ctx))

	// RunExpiry positive expired count + context cancellation.
	runRepo := &stubChatTurnEventsRepo{
		expireOut: []repository.ChatTurnOutcome{{
			ChatEventEffects: repository.ChatEventEffects{
				WorkspaceID: uuid.New(), ProjectID: uuid.New(), ThreadID: threadID, OwnerID: ownerID, TurnID: turnID,
			},
			State: repository.ChatTurnCancelled,
		}},
	}
	runSvc := NewChatTurnEventsService(runRepo, pub)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		runSvc.RunExpiry(runCtx, 5*time.Millisecond)
		close(done)
	}()
	deadline := time.After(2 * time.Second)
	for runRepo.expires.Load() == 0 {
		select {
		case <-deadline:
			cancel()
			t.Fatal("RunExpiry did not tick")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunExpiry did not exit")
	}
}
