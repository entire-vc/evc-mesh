package repository

import (
	"context"
	"time"
)

// UTCDay returns the start of t's UTC day.
func UTCDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// MemoryDailyRollupRepository persists daily memory rollup stats and base snapshots.
type MemoryDailyRollupRepository interface {
	JournalSince(ctx context.Context) (*time.Time, error)
	StatsWrittenDays(ctx context.Context, from, to time.Time) (map[time.Time]bool, error)
	PendingUsageReads(ctx context.Context, day time.Time) (int64, error)
	WriteStatsDay(ctx context.Context, day time.Time) (int64, error)
	WriteBaseDay(ctx context.Context, day time.Time, journalSince *time.Time) (int64, bool, error)
}

// UsagePassResult describes what one MemoryReadUsageRepository.ProcessOnce pass did.
type UsagePassResult struct {
	Reads     int   // recall reads evaluated
	Inserted  int64 // new memory_read_usage rows
	Finalized int64 // reads whose window closed in this pass
}

// MemoryReadUsageRepository attributes recall answers to their downstream usage.
type MemoryReadUsageRepository interface {
	ProcessOnce(ctx context.Context, now time.Time) (UsagePassResult, error)
}
