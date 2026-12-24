package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/handler"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// startSweepers starts the agent event, backlog, close_on_merge, human_gate,
// stale session and closed-card follow-up sweepers.
func startSweepers(deps *apiDeps) {
	projectRepo := deps.projectRepo
	taskRepo := deps.taskRepo
	taskStatusRepo := deps.taskStatusRepo
	taskDependencyRepo := deps.taskDependencyRepo
	commentRepo := deps.commentRepo
	activityLogRepo := deps.activityLogRepo
	vcsLinkRepo := deps.vcsLinkRepo
	agentEventsRepo := deps.agentEventsRepo
	rulesService := deps.rulesService
	notificationService := deps.notificationService
	taskService := deps.taskService
	commentService := deps.commentService
	sessionRepo := deps.sessionRepo
	schedulerShutdownCh := deps.schedulerShutdownCh

	// 10b. Agent events sweeper — delete expired rows from agent_events every 5 minutes.
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if n, sweepErr := agentEventsRepo.DeleteExpired(ctx); sweepErr != nil {
					slog.Error("[agent-events-sweeper] failed", "error", sweepErr)
				} else if n > 0 {
					slog.Info("[agent-events-sweeper] deleted expired events", "count", n)
				}
				cancel()
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("Agent events sweeper started", "interval", "5m")

	// 10b-upl. Two-step upload sweeper: an upload declared and never confirmed
	// leaves a session row and possibly a staged object under uploads/; both go
	// once the session has been expired for a grace period. Confirmed sessions
	// are kept a week so a repeated confirm still answers, then go too.
	if deps.uploadSessionRepo != nil && deps.s3Client != nil {
		uploadRepo, uploadStore := deps.uploadSessionRepo, deps.s3Client
		go func() {
			ticker := time.NewTicker(handler.UploadSweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					if n, sweepErr := handler.SweepUploads(ctx, uploadRepo, uploadStore); sweepErr != nil {
						slog.Error("[upload-sweeper] failed", "error", sweepErr)
					} else if n > 0 {
						slog.Info("[upload-sweeper] removed expired upload sessions", "count", n)
					}
					cancel()
				case <-schedulerShutdownCh:
					return
				}
			}
		}()
		slog.Info("Upload session sweeper started")
	}

	// 10b-bis. Backlog promotion sweeper — auto-unparks ANY backlog task whose due_date
	// has passed, moving it back to todo (CLAUDE-workflow-reference.md §0m passive-wait
	// pattern; complements the event-driven dependency-unblock auto-transition, which
	// only fires on task completion, with a time-based trigger).
	//
	// Scope widened from backlog+kind:monitor to every dated backlog card by an internal ticket:
	// the label filter meant a due_date only woke cards parked by the lease reaper (the
	// one thing that writes that label), so 8 cards sat with an already-passed date and
	// no promotion path. The freeze/human_gate/shipped/open-blocks guards that decide
	// which candidates actually move live in the service, not the query.
	var monitorOpts []service.MonitorPromotionOption
	if deps.cfg != nil {
		monitorOpts = append(monitorOpts, service.WithMonitorBacklogPromotionConfig(deps.cfg.BacklogPromotion))
	}
	monitorPromotionSvc := service.NewMonitorPromotionService(
		taskRepo, taskStatusRepo, commentRepo, taskDependencyRepo, activityLogRepo, taskService,
		monitorOpts...,
	)
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				n, err := monitorPromotionSvc.SweepDueBacklogTasks(ctx)
				cancel()
				if err != nil {
					slog.Error("[monitor-promotion] sweeping due backlog tasks failed", "error", err)
				} else if n > 0 {
					slog.Info("[monitor-promotion] promoted due backlog tasks to todo", "count", n)
				}
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("Backlog due-date promotion sweeper started", "interval", "60s")

	startBacklogPromotionAdvisorySweeper(deps)

	// 10b-quater-bis. close_on_merge SHADOW sweeper: journals the
	// close board-services would do for a merged-but-open card; never moves anything.
	closeOnMergeShadowSvc := service.NewCloseOnMergeShadowService(vcsLinkRepo, activityLogRepo, projectRepo, rulesService)
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				n, err := closeOnMergeShadowSvc.Sweep(ctx)
				cancel()
				if err != nil {
					slog.Error("[close-on-merge-shadow] failed", "error", err)
				} else if n > 0 {
					slog.Info("[close-on-merge-shadow] journaled cards (shadow, no moves)", "count", n)
				}
			case <-schedulerShutdownCh:
				return
			}
		}
	}()

	// 10b-quater-ter. merged_at backfill: fills the provider's merge time on
	// merged PR/MR links that predate the column or whose read failed at merge
	// time. One page of 50 links per 2 minutes; after a full pass it rests 6h,
	// so an unresolvable link is asked at most once per pass.
	if backfiller, ok := deps.vcsLinkService.(service.MergedAtBackfiller); ok {
		mergedAtSweeper := service.NewMergedAtSweeper(backfiller, 50, 6*time.Hour)
		go func() {
			ticker := time.NewTicker(2 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
					page, err := mergedAtSweeper.Tick(ctx)
					cancel()
					if err != nil {
						slog.Error("[vcs-merged-at] failed", "error", err)
					} else if page.Filled > 0 {
						slog.Info("[vcs-merged-at] filled merged_at", "filled", page.Filled, "seen", page.Seen)
					}
				case <-schedulerShutdownCh:
					return
				}
			}
		}()
		slog.Info("merged_at backfill sweeper started", "interval", "2m", "rest_after_full_pass", "6h")
	} else {
		slog.Warn("[vcs-merged-at] vcs link service has no merged_at backfill; sweeper not started")
	}

	// 10b-ter. human_gate soft-timeout sweeper (contract
	// docs/human-gate-decision-recorded.md §5). Releases soft-classified gates armed
	// past DefaultHumanGateSoftTimeout; a hard-classified gate is structurally
	// unreachable from this sweep (see FindSoftTimedOutGates in task_repo.go) — no
	// interval here can accidentally release one, so a short poll interval is safe.
	humanGateSoftWindow := humanGateSoftTimeoutWindow()
	humanGateSoftTimeoutSvc := service.NewHumanGateSoftTimeoutService(taskRepo, commentRepo, humanGateSoftWindow)
	if humanGateSoftWindow > 0 {
		slog.Info("[human-gate-soft-timeout] window overridden via HUMAN_GATE_SOFT_TIMEOUT", "window", humanGateSoftWindow)
	} else {
		slog.Info("[human-gate-soft-timeout] window using default", "window", service.DefaultHumanGateSoftTimeout)
	}
	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				n, err := humanGateSoftTimeoutSvc.SweepExpiredSoftGates(ctx)
				cancel()
				if err != nil {
					slog.Error("[human-gate-soft-timeout] sweeping expired soft gates failed", "error", err)
				} else if n > 0 {
					slog.Info("[human-gate-soft-timeout] released soft-classified gates", "count", n)
				}
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("human_gate soft-timeout sweeper started", "interval", "15m")

	// 10b-quater. human_gate default-on-timeout sweeper. Applies each
	// expired gate's own stated recommended_default, records it as a decision, releases
	// the gate, and returns the task to todo. Deliberately a separate sweep from the one
	// above rather than a parameter on it — see FindSoftTimedOutGates' doc for why the
	// two must not both act on the same row, and human_gate_default_timeout.go for the
	// rest of the contract. Same 15-minute cadence as the sweep above; a hard-classified
	// gate is structurally unreachable here too (FindExpiredDefaultGates' class literal).
	humanGateDefaultTimeoutSvc := service.NewHumanGateDefaultTimeoutService(
		taskRepo, taskStatusRepo, projectRepo, commentService, taskService, notificationService,
	)
	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				// First give marker gates armed hard under the old
				// tag-only rule their current class, so a stated default that is
				// already past its deadline is applied in this same pass.
				if rn, rerr := commentService.ReconcileMarkerGateClasses(ctx); rerr != nil {
					slog.Error("[human-gate-reclassify] failed", "error", rerr)
				} else if rn > 0 {
					slog.Info("[human-gate-reclassify] reclassified marker gates soft", "count", rn)
				}
				n, err := humanGateDefaultTimeoutSvc.SweepExpiredDefaultGates(ctx)
				cancel()
				if err != nil {
					slog.Error("[human-gate-default-timeout] sweeping expired default gates failed", "error", err)
				} else if n > 0 {
					slog.Info("[human-gate-default-timeout] applied recommended defaults", "count", n)
				}
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("human_gate default-timeout sweeper started", "interval", "15m")

	// 10c. Stale session sweeper — end agent sessions left active longer than 6h every hour.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if n, sweepErr := sessionRepo.EndStale(ctx, 6*time.Hour); sweepErr != nil {
					slog.Error("[session-sweeper] failed", "error", sweepErr)
				} else if n > 0 {
					slog.Info("[session-sweeper] ended stale sessions", "count", n)
				}
				cancel()
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("Stale session sweeper started", "interval", "1h")

	// 10z. Closed-card follow-up pending reconciler: drains
	// closed_followup_pending — findings whose delivery survived the inline
	// ladder undelivered. Same delivery function as the live path, idempotent
	// on the finding's P1 identity. The pass line logs on EVERY tick, empty
	// queue included: a silent job cannot be told from a dead one.
	go func() {
		ticker := time.NewTicker(service.ClosedFollowUpReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				// actorctx.WithActor for the same reason as the recurring
				// scheduler above: claimAndCreateRoot may reach taskSvc.Create,
				// whose task.created activity row reads the actor from this
				// ctx. Reconcile acts as the system, never as a past commenter.
				ctx := actorctx.WithActor(context.Background(), uuid.Nil, domain.ActorTypeSystem)
				ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				delivered, retried, escalated, rerr := commentService.ReconcileClosedFollowUpPending(ctx)
				cancel()
				if rerr != nil {
					slog.Error("[closed-followup-reconcile] failed", "error", rerr)
				} else {
					slog.Info("[closed-followup-reconcile] pass", "delivered", delivered, "retried", retried, "escalated", escalated)
				}
			case <-schedulerShutdownCh:
				return
			}
		}
	}()
	slog.Info("Closed-card follow-up reconciler started", "interval", service.ClosedFollowUpReconcileInterval)
}

// startBacklogPromotionAdvisorySweeper runs the backlog promotion advisory sweeper
// only when MESH_BACKLOG_PROMOTION_ADVISORY_ENABLED is explicitly enabled.
func startBacklogPromotionAdvisorySweeper(deps *apiDeps) bool {
	if deps == nil || deps.cfg == nil || !deps.cfg.BacklogPromotion.AdvisoryEnabled {
		slog.Info("Backlog promotion advisory sweeper disabled", "env", "MESH_BACKLOG_PROMOTION_ADVISORY_ENABLED")
		return false
	}
	backlogPromotionAdvisorySvc := service.NewBacklogPromotionAdvisoryService(
		deps.taskRepo, deps.taskStatusRepo, deps.taskDependencyRepo, deps.activityLogRepo, deps.projectRepo,
		service.WithBacklogPromotionConfig(deps.cfg.BacklogPromotion),
		service.WithLiftBlockersShadow(deps.rulesService),
		service.WithLaneAvailability(deps.agentRepo),
		service.WithCapacityBrake(4), // FLEET_BALANCE_DEV_CAP default in fleet-balancer.py
	)
	shutdownCh := deps.schedulerShutdownCh
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				decisions, err := backlogPromotionAdvisorySvc.SweepAdvisory(ctx)
				cancel()
				if err != nil {
					slog.Error("[backlog-promotion-advisory] sweeping backlog tasks failed", "error", err)
					continue
				}
				var promotable int
				for _, d := range decisions {
					if d.Promote {
						promotable++
					}
				}
				slog.Info("[backlog-promotion-advisory] evaluated backlog tasks (advisory only, no moves made)",
					"evaluated", len(decisions), "advisory_promotable", promotable)
			case <-shutdownCh:
				return
			}
		}
	}()
	slog.Info("Backlog promotion advisory sweeper started", "interval", "60s", "advisory_only", true)
	return true
}
