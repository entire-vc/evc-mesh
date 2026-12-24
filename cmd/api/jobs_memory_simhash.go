package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/entire-vc/evc-mesh/internal/reconciler"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/internal/simhash"
)

// memorySimhashBackfillBatch is the rows per transaction of the recompute.
const memorySimhashBackfillBatch = 500

// runMemorySimhashBackfill recomputes content_simhash of the stored memories
// with the current simhash.Algorithm once, then brings the daily aggregates
// counted on the old hashes onto the new ones (#37d7268f): the
// memory_base_daily dup columns are recounted, the memory_stats_daily days
// with misses are queued for the nightly job's rewrite. Both steps record their
// completion in memory_simhash_backfill, so a later start does nothing; a run
// interrupted before completion is redone from the first row on the next start
// (rows already current are only read). A row skipped because its content
// changed meanwhile got the new hash from that write (Upsert computes it). A
// replica that finds the recompute locked leaves both steps to the holder.
//
// Last, the linker supersedes decided on the old hashes are repaired once on
// the new ones (#b9dad579, RepairLinkerSimhashSupersedes): it needs the
// finished recompute, so it runs after it, and a failed recount does not hold
// it back.
func runMemorySimhashBackfill(ctx context.Context, memoryRepo *postgres.MemoryRepo, rollupRepo *postgres.MemoryDailyRollupRepo) {
	res, err := memoryRepo.BackfillContentSimhash(ctx, simhash.Algorithm, simhash.Compute, memorySimhashBackfillBatch)
	if err != nil {
		slog.Error("[memory-simhash] recompute failed",
			"algorithm", simhash.Algorithm, "error", err, "scanned", res.Scanned, "updated", res.Updated, "skipped", res.Skipped)
		return
	}
	if res.Locked {
		slog.Info("[memory-simhash] recompute runs elsewhere", "algorithm", simhash.Algorithm)
		return
	}
	if !res.AlreadyDone {
		slog.Info("[memory-simhash] recomputed",
			"algorithm", simhash.Algorithm, "scanned", res.Scanned, "updated", res.Updated, "skipped_content_changed", res.Skipped)
	}
	statsFrom := time.Now().Add(-service.MemoryRollupLookback)
	baseDays, statsDays, err := rollupRepo.RecountSimhashAggregates(ctx, simhash.Algorithm, statsFrom)
	switch {
	case err != nil:
		slog.Error("[memory-simhash] recount daily aggregates failed", "error", err)
	case baseDays > 0 || statsDays > 0:
		slog.Info("[memory-simhash] recounted daily aggregates", "base_days", baseDays, "stats_days_queued", statsDays)
	}

	rep, err := memoryRepo.RepairLinkerSimhashSupersedes(ctx, simhash.Algorithm, reconciler.LinkerSimhashMaxBits)
	switch {
	case err != nil:
		slog.Error("[memory-simhash] repair linker supersedes failed", "error", err)
	case rep.NotReady:
		slog.Info("[memory-simhash] linker supersede repair waits for recompute", "algorithm", simhash.Algorithm)
	case !rep.AlreadyDone:
		slog.Info("[memory-simhash] repaired linker supersedes on old hash",
			"restored_review_needed", rep.Restored, "repointed", rep.Repointed, "journal", "memory_linker_simhash_repair_log")
	}
}
