package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

type stubMemoryReadUsageRepo struct {
	res repository.UsagePassResult
	err error
}

func (s *stubMemoryReadUsageRepo) ProcessOnce(context.Context, time.Time) (repository.UsagePassResult, error) {
	return s.res, s.err
}

func TestNewMemoryReadUsageJob_DefaultsInterval(t *testing.T) {
	require.Equal(t, 5*time.Minute, NewMemoryReadUsageJob(nil, 0).interval)
	require.Equal(t, time.Second, NewMemoryReadUsageJob(nil, time.Second).interval)
}

func TestMemoryReadUsageJob_RunOnce_SuccessAndError(t *testing.T) {
	NewMemoryReadUsageJob(&stubMemoryReadUsageRepo{err: errors.New("db down")}, time.Millisecond).
		RunOnce(context.Background())

	NewMemoryReadUsageJob(&stubMemoryReadUsageRepo{
		res: repository.UsagePassResult{Reads: 4, Inserted: 2, Finalized: 1},
	}, time.Millisecond).RunOnce(context.Background())
}

func TestMemoryReadUsageJob_RunStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		NewMemoryReadUsageJob(&stubMemoryReadUsageRepo{}, time.Millisecond).Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancelled context")
	}
}
