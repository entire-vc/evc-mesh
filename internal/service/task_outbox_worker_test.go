package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

type stubTaskOutboxRepo struct {
	calls atomic.Int32
}

func (s *stubTaskOutboxRepo) DeliverNext(context.Context, func(context.Context, *domain.EventBusMessage) error) (bool, error) {
	if s.calls.Add(1) == 1 {
		return false, errors.New("delivery failed")
	}
	return false, nil
}

func TestRunTaskOutbox_LogsErrorAndStopsOnCancel(t *testing.T) {
	repo := &stubTaskOutboxRepo{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunTaskOutbox(ctx, repo, func(context.Context, *domain.EventBusMessage) error { return nil })
		close(done)
	}()

	deadline := time.After(4 * time.Second)
	for repo.calls.Load() == 0 {
		select {
		case <-deadline:
			cancel()
			t.Fatal("DeliverNext was never called")
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunTaskOutbox did not exit on cancel")
	}
}
