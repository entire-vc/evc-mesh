package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

// MemoryReadUsageJob attributes recall answers to their use
// (memory_read_usage, U3) off the request path: every interval it runs one
// MemoryReadUsageRepository.ProcessOnce. It runs only with MEMORY_READ_LOG on.
type MemoryReadUsageJob struct {
	repo     repository.MemoryReadUsageRepository
	interval time.Duration
	now      func() time.Time
}

// NewMemoryReadUsageJob creates the job; interval <= 0 means 5 minutes.
func NewMemoryReadUsageJob(repo repository.MemoryReadUsageRepository, interval time.Duration) *MemoryReadUsageJob {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	return &MemoryReadUsageJob{repo: repo, interval: interval, now: time.Now}
}

// RunOnce runs one attribution pass; an error is logged and the next pass
// retries the same reads (nothing is finalized on a failed batch).
func (j *MemoryReadUsageJob) RunOnce(ctx context.Context) {
	res, err := j.repo.ProcessOnce(ctx, j.now())
	if err != nil {
		slog.Warn("memory read usage: process failed", "error", err)
	}
	if res.Inserted > 0 || res.Finalized > 0 {
		slog.Info("memory read usage: processed batch", "reads", res.Reads, "inserted", res.Inserted, "finalized", res.Finalized)
	}
}

// Run blocks until ctx is done: one pass at start, then one every interval.
func (j *MemoryReadUsageJob) Run(ctx context.Context) {
	j.RunOnce(ctx)
	t := time.NewTicker(j.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			j.RunOnce(ctx)
		}
	}
}
