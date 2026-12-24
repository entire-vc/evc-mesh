package main

import (
	"context"
	"log/slog"
	"time"
)

// startMemoryJobs starts memory decay and cleanup, OAuth housekeeping,
// connector membership resync and the nightly memory review triage.
func startMemoryJobs(deps *apiDeps) {
	memoryRepo := deps.memoryRepo
	schedulerStateRepo := deps.schedulerStateRepo
	memoryEdgesRepo := deps.memoryEdgesRepo
	memReconciler := deps.memReconciler
	oauthService := deps.oauthService
	chatSessionService := deps.chatSessionService
	schedulerShutdownCh := deps.schedulerShutdownCh

	// 10a. Memory decay + cleanup scheduler (every 6 hours).
	// DecayRelevance, CleanExpired, DecayWeights, and PruneDeadEdges are all idempotent.
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if n, decayErr := memoryRepo.DecayRelevance(ctx); decayErr != nil {
					slog.Error("[memory-decay] failed", "error", decayErr)
				} else if n > 0 {
					slog.Info("[memory-decay] decayed stale memories", "count", n)
				}
				if n, cleanErr := memoryRepo.CleanExpired(ctx); cleanErr != nil {
					slog.Error("[memory-cleanup] failed", "error", cleanErr)
				} else if n > 0 {
					slog.Info("[memory-cleanup] cleaned expired memories", "count", n)
				}
				if n, archErr := memoryRepo.ArchiveStaleWorkspaceCheckpoints(ctx, 30*24*time.Hour, 0.40); archErr != nil {
					slog.Error("[memory-archive] failed", "error", archErr)
				} else if n > 0 {
					slog.Info("[memory-archive] archived stale workspace checkpoints", "count", n)
				}
				if n, edgeDecayErr := memoryEdgesRepo.DecayWeights(ctx); edgeDecayErr != nil {
					slog.Error("[edge-decay] failed", "error", edgeDecayErr)
				} else if n > 0 {
					slog.Info("[edge-decay] decayed stale edges", "count", n)
				}
				if n, pruneErr := memoryEdgesRepo.PruneDeadEdges(ctx); pruneErr != nil {
					slog.Error("[edge-prune] failed", "error", pruneErr)
				} else if n > 0 {
					slog.Info("[edge-prune] pruned dead edges", "count", n)
				}
				cancel()

				// Memory reconciler (P1-C): monitor (expire/stale) + linker (supersede).
				// Given a longer timeout since the linker may issue embedding API calls.
				recCtx, recCancel := context.WithTimeout(context.Background(), 5*time.Minute)
				if err := memReconciler.Run(recCtx); err != nil {
					slog.Error("[memory-reconciler] failed", "error", err)
				}
				recCancel()
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("Memory decay scheduler started", "interval", "6h")

	// 10a-ter. OAuth housekeeping: expired authorization codes and
	// tokens are dead weight — the auth path already rejects them — but nothing
	// deleted them, so oauth_tokens grew by two rows per connector refresh
	// forever. Hourly, with the first pass a minute after start so a service
	// that restarts more often than the interval (every deploy) still purges.
	// PurgeExpired is idempotent and only removes rows past their retention.
	go func() {
		purge := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			codes, tokens, err := oauthService.PurgeExpired(ctx)
			if err != nil {
				slog.Error("[oauth-purge] failed", "error", err)
			}
			if codes > 0 || tokens > 0 {
				slog.Info("[oauth-purge] removed expired OAuth records", "codes", codes, "tokens", tokens)
			}
			// Chat-session tokens live minutes; rows a day past expiry are only history.
			if n, cerr := chatSessionService.PurgeExpired(ctx); cerr != nil {
				slog.Error("[chat-token-purge] failed", "error", cerr)
			} else if n > 0 {
				slog.Info("[chat-token-purge] removed expired chat session tokens", "count", n)
			}
		}
		first := time.NewTimer(time.Minute)
		defer first.Stop()
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-first.C:
				purge()
			case <-ticker.C:
				purge()
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("OAuth expired-token purge started", "interval", "1h")

	// 10a-quater. Connector-membership resync (task cf226500): mirrorProjectMemberships
	// (MR!1044) only ever runs once, at connector-agent registration — an
	// existing grant's reuse path never re-mirrors. A human later removed from a
	// project (or demoted) keeps their connector agent holding the stale access
	// until something re-syncs it; the OAuth re-consent path can't be relied on for
	// this given the 30-day refresh-token TTL. Same hourly cadence and 1-minute
	// first-run offset as the purge job above, deliberately: this is the same class
	// of best-effort, no-request-in-flight background job.
	go func() {
		resync := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			result, err := oauthService.ResyncConnectorMemberships(ctx)
			if err != nil {
				slog.Error("[oauth-membership-resync] failed", "error", err)
			}
			if result.Added > 0 || result.Removed > 0 || result.Updated > 0 {
				slog.Info("[oauth-membership-resync] synced connector memberships",
					"agents", result.Agents, "added", result.Added, "removed", result.Removed, "updated", result.Updated)
			}
		}
		first := time.NewTimer(time.Minute)
		defer first.Stop()
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-first.C:
				resync()
			case <-ticker.C:
				resync()
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("OAuth connector-membership resync started", "interval", "1h")

	// 10a-bis. Memory review-triage nightly job (plan:1.11):
	// disposes of the review_needed backlog that the 6h reconciler's linker phase
	// above never revisits (it only ever compares memories created in the last 24h
	// against similar history — once a memory is parked at review_needed, that
	// phase never looks at it again). Deliberately its own ~24h ticker rather than
	// folded into the 6h loop above — see RunReviewTriage's doc.
	//
	// A bare time.NewTicker(24h) is keyed off THIS PROCESS'S OWN
	// START, not wall-clock time since the job last actually ran. Measured on
	// prod-host over 6 days: 70 process restarts, only 2 real triage runs — the
	// service almost never stays up 24h straight, so the ticker almost never
	// fires. Fixed by persisting last_run_at (schedulerStateRepo,
	// scheduler_job_runs table) and computing the FIRST wait from it at startup:
	// a restart 3h after the last real run now waits the remaining 21h, not a
	// fresh 24h. Every tick re-persists last_run_at before rearming for the next
	// interval, so the watermark keeps surviving future restarts too.
	go func() {
		const reviewTriageInterval = 24 * time.Hour
		const reviewTriageJobName = "memory-review-triage"

		initialWait := reviewTriageInterval
		lastRun, err := schedulerStateRepo.GetLastRun(context.Background(), reviewTriageJobName)
		if err != nil {
			slog.Warn("[memory-review-triage] failed reading last_run_at, falling back to full wait", "interval", reviewTriageInterval, "error", err)
		} else {
			initialWait = reviewTriageInitialWait(lastRun, time.Now(), reviewTriageInterval)
		}

		timer := time.NewTimer(initialWait)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				runAt := time.Now()
				recCtx, recCancel := context.WithTimeout(context.Background(), 10*time.Minute)
				stats, err := memReconciler.RunReviewTriage(recCtx)
				recCancel()
				if err != nil {
					slog.Error("[memory-review-triage] failed", "error", err)
				} else {
					slog.Info("[memory-review-triage] completed",
						"considered", stats.Considered, "superseded", stats.Superseded, "stale", stats.Stale, "active", stats.Active, "errored", stats.Errored)
				}
				// Persisted regardless of err: matches the old ticker's behavior of not
				// retrying before the next full interval on failure, and prevents a
				// persistently-failing run from turning into a tight restart-retry loop.
				if setErr := schedulerStateRepo.SetLastRun(context.Background(), reviewTriageJobName, runAt); setErr != nil {
					slog.Error("[memory-review-triage] failed persisting last_run_at", "error", setErr)
				}
				timer.Reset(reviewTriageInterval)
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("Memory review-triage scheduler started", "interval", "24h", "mode", "wall-clock persisted")
}
