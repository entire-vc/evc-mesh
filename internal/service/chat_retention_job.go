package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/entire-vc/evc-mesh/internal/repository"
)

// chatRetentionBatch bounds one pass so a large backlog never holds a worker.
const chatRetentionBatch = 200

// ChatRetentionJob runs the two periodic halves of chat deletion: threads past
// their workspace's history retention are soft-deleted, and threads soft-deleted
// more than 30 days ago are purged (rows and S3 objects).
type ChatRetentionJob struct {
	repo     repository.ChatThreadDeleteRepository
	interval time.Duration
}

func NewChatRetentionJob(repo repository.ChatThreadDeleteRepository, interval time.Duration) *ChatRetentionJob {
	if interval <= 0 {
		interval = time.Hour
	}
	return &ChatRetentionJob{repo: repo, interval: interval}
}

// RunOnce does one expire + purge pass; errors are logged and the other half
// still runs.
func (j *ChatRetentionJob) RunOnce(ctx context.Context) {
	if n, err := j.repo.ExpireHistory(ctx, chatRetentionBatch); err != nil {
		slog.Warn("chat retention: expire history failed", "error", err)
	} else if n > 0 {
		slog.Info("chat retention: soft-deleted expired threads", "threads", n)
	}
	if res, err := j.repo.PurgeDeleted(ctx, chatRetentionBatch); err != nil {
		slog.Warn("chat retention: purge failed", "error", err)
	} else if res.Threads > 0 {
		slog.Info("chat retention: purged deleted threads", "threads", res.Threads, "objects", res.Objects)
	}
}

// Run blocks until ctx is done, running a pass every interval.
func (j *ChatRetentionJob) Run(ctx context.Context) {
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
