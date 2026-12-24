package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// CheckoutTask acquires an exclusive application-level lock on the task for the
// calling agent. The TTL is clamped to [1, 240] minutes; default is 15.
// Only agents may checkout — users should assign tasks instead.
// sessionMetadata is recorded into the activity log entry (forensics) and is
// distinct from the persisted session/request checkout scope.
func (s *taskService) CheckoutTask(ctx context.Context, taskID uuid.UUID, ttlMinutes int, sessionMetadata map[string]interface{}, scopes ...domain.CheckoutScope) (*CheckoutResult, error) {
	actorID, actorType := actorctx.FromContext(ctx)
	if actorType != domain.ActorTypeAgent || actorID == uuid.Nil {
		return nil, apierror.BadRequest("only agents can checkout tasks")
	}

	// Pre-fetch the task to validate existence and status category before locking.
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, apierror.NotFound("Task")
	}
	wasTodo := false
	if status, sErr := s.statusRepo.GetByID(ctx, task.StatusID); sErr == nil && status != nil {
		switch status.Category {
		case domain.StatusCategoryDone, domain.StatusCategoryCancelled:
			return nil, apierror.BadRequest("cannot checkout a task in " + string(status.Category) + " status")
		case domain.StatusCategoryTodo:
			if task.DelegationLevel == domain.DelegationLevelSupervised {
				return nil, apierror.ForbiddenWithDetails(
					"supervised_mode_requires_manual_start",
					"task must be moved to in_progress by a human before agent checkout",
				)
			}
			wasTodo = true
		}
	}

	if ttlMinutes <= 0 {
		ttlMinutes = 15
	}
	if ttlMinutes > 240 {
		ttlMinutes = 240
	}

	scope := domain.CheckoutScope{}
	if len(scopes) > 0 {
		scope = scopes[0]
	}
	if (scope.SessionID == nil) != (scope.RequestID == nil) || (scope.SessionID != nil && (*scope.SessionID == uuid.Nil || *scope.RequestID == uuid.Nil)) {
		return nil, apierror.BadRequest("session_id and request_id must be non-zero UUIDs supplied together")
	}
	token := uuid.New()
	expiresAt := timeNow().Add(time.Duration(ttlMinutes) * time.Minute)
	lease, err := s.taskRepo.AcquireCheckout(ctx, taskID, actorID, token, expiresAt, scope)
	if err != nil {
		if errors.Is(err, repository.ErrCheckoutConflict) {
			// Fetch the task to surface the current holder's info in the error.
			latest, fetchErr := s.taskRepo.GetByID(ctx, taskID)
			if fetchErr == nil && latest != nil && latest.CheckedOutBy != nil && latest.CheckoutExpires != nil {
				conflict := &CheckoutConflictError{
					CheckedOutBy:     *latest.CheckedOutBy,
					CheckedOutByKind: "agent",
					ExpiresAt:        *latest.CheckoutExpires,
					AcquiredAt:       latest.CheckoutAcquiredAt,
				}
				if s.agentRepo != nil {
					if agent, agentErr := s.agentRepo.GetByID(ctx, *latest.CheckedOutBy); agentErr == nil && agent != nil {
						conflict.CheckedOutByName = agent.Name
					}
				}
				return nil, conflict
			}
			// Concurrent lock/release race: return a clean 409 instead of leaking
			// the raw sentinel (which handleError cannot map and would return 500).
			return nil, apierror.Conflict("task is already checked out")
		}
		return nil, err
	}

	payload := map[string]interface{}{
		"expires_at": lease.ExpiresAt.Format(time.RFC3339),
		"ttl_min":    ttlMinutes,
		"generation": lease.Generation,
		"session_id": lease.SessionID,
		"request_id": lease.RequestID,
	}
	if len(sessionMetadata) > 0 {
		payload["session_metadata"] = sessionMetadata
	}
	if lease.Changed {
		s.logActivity(ctx, task.ProjectID, taskID, "task.checkout_acquired", payload)
	}

	// Reflect the checkout on the board: a card in an agent's hands belongs in
	// In Progress, not in Todo.
	if wasTodo {
		s.reflectCheckoutInStatus(ctx, task, actorID)
	}

	return checkoutResult(task, taskID, lease), nil
}

// reflectCheckoutInStatus moves a just-checked-out todo task into the project's
// first in_progress status, so that work in an agent's hands is visible on the
// board instead of being indistinguishable from untouched todo.
//
// Why the move is made as SYSTEM and never fails the checkout:
//
// The lock is already held when this runs — the work IS in someone's hands, and
// that is a fact, not a request. The status change reports the fact; it does not
// grant permission. Refusing it (a capacity rule, a workflow gate, a transient
// status-repo error) would not stop the agent working the card, it would only
// hide the card again — which is precisely the bug this exists to fix. So every
// failure here is logged and swallowed: the caller still gets its lock.
//
// Concretely, the workspace runs an active block-enforcement
// `capacity_limit.max_in_progress` rule with limit 2, counted per ACTOR. That rule
// was authored when nothing ever entered in_progress, so it has been dormant, and
// under an agent actor it would begin refusing the 3rd concurrent card of a
// sanctioned fan-out (the fleet convention allows one own card plus up to three
// delegated). Moving as SYSTEM — the same actor the lease reaper uses for the
// mirror-image transition in task_lease_reaper.go — keeps this path a report
// rather than a second, accidental throttle. The WIP throttle that actually binds
// is the checkout itself and the fan-out cap, neither of which is weakened here.
// Re-tuning or retiring that rule is a policy decision, deliberately left to its
// owner rather than made silently as a side effect of a visibility fix.
func (s *taskService) reflectCheckoutInStatus(ctx context.Context, task *domain.Task, actorID uuid.UUID) {
	inProgressID := s.findStatusIDByCategory(ctx, task.ProjectID, domain.StatusCategoryInProgress)
	if inProgressID == nil {
		slog.Warn("checkout auto-progress: no in_progress status for project, task stays in todo", "project_id", task.ProjectID, "task_id", task.ID)
		return
	}

	sysCtx := actorctx.WithActor(ctx, uuid.Nil, domain.ActorTypeSystem)
	if err := s.MoveTask(sysCtx, task.ID, MoveTaskInput{StatusID: inProgressID, Source: "checkout", CheckoutStage: true}); err != nil {
		// Fail open: the checkout stands, only the board display is degraded.
		slog.Warn("checkout auto-progress: task stays in todo after checkout", "task_id", task.ID, "actor_id", actorID, "error", err)
		s.logActivity(ctx, task.ProjectID, task.ID, "task.checkout_auto_progress_failed", map[string]interface{}{
			"reason":         err.Error(),
			"checked_out_by": actorID.String(),
		})
		return
	}
	s.logActivity(ctx, task.ProjectID, task.ID, "task.checkout_auto_progress", map[string]interface{}{
		"checked_out_by": actorID.String(),
	})
}

// findStatusIDByCategory returns the ID of the project's first status in the given
// category, or nil when the project has none.
func (s *taskService) findStatusIDByCategory(ctx context.Context, projectID uuid.UUID, cat domain.StatusCategory) *uuid.UUID {
	statuses, err := s.statusRepo.ListByProject(ctx, projectID)
	if err != nil {
		slog.Warn("checkout auto-progress: cannot list statuses for project", "project_id", projectID, "error", err)
		return nil
	}
	for i := range statuses {
		if statuses[i].Category == cat {
			id := statuses[i].ID
			return &id
		}
	}
	return nil
}

// ReleaseCheckout clears the checkout on a task. The token must match.
func (s *taskService) ReleaseCheckout(ctx context.Context, taskID, token uuid.UUID) error {
	return s.releaseExpectedCheckout(ctx, taskID, domain.CheckoutExpectation{Token: &token}, "task.checkout_released", "token")
}

func (s *taskService) SelfReleaseCheckout(ctx context.Context, taskID uuid.UUID, inputs ...domain.CheckoutExpectation) error {
	caller, _ := actorctx.FromContext(ctx)
	if caller == uuid.Nil {
		return apierror.Forbidden("authenticated identity required to self-release")
	}
	expected := domain.CheckoutExpectation{Holder: &caller, Legacy: true}
	if len(inputs) > 0 {
		expected = inputs[0]
		expected.Holder = &caller
		expected.Token = nil
		expected.Legacy = false
		if expected.Generation <= 0 || expected.SessionID == nil || *expected.SessionID == uuid.Nil {
			return apierror.BadRequest("session_id and generation are required for scoped release")
		}
	}
	reason := "owner_release"
	if expected.Legacy {
		reason = "legacy_unscoped"
	}
	return s.releaseExpectedCheckout(ctx, taskID, expected, "task.checkout_released", reason)
}

func (s *taskService) releaseExpectedCheckout(ctx context.Context, id uuid.UUID, expected domain.CheckoutExpectation, action, reason string) error {
	lease, err := s.taskRepo.CompareReleaseCheckout(ctx, id, expected)
	if errors.Is(err, repository.ErrInvalidCheckoutToken) {
		return apierror.Forbidden("checkout precondition does not match")
	}
	if err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	if task, fetchErr := s.taskRepo.GetByID(ctx, id); fetchErr == nil && task != nil {
		s.logActivity(ctx, task.ProjectID, id, action, map[string]interface{}{"reason": reason, "previous_holder": lease.Holder, "generation": lease.Generation, "session_id": lease.SessionID})
	}
	return nil
}

func checkoutResult(task *domain.Task, id uuid.UUID, lease *domain.CheckoutLease) *CheckoutResult {
	result := &CheckoutResult{TaskID: id, CheckoutToken: *lease.Token, CheckedOutBy: *lease.Holder, ExpiresAt: *lease.ExpiresAt, Generation: lease.Generation, SessionID: lease.SessionID, RequestID: lease.RequestID}
	if task != nil {
		result.ProjectID = task.ProjectID
		result.DelegationLevel = task.DelegationLevel
	}
	return result
}

func (s *taskService) ExtendCheckout(ctx context.Context, id, token uuid.UUID, ttl int, inputs ...domain.CheckoutExpectation) (*CheckoutResult, error) {
	if ttl <= 0 {
		ttl = 15
	}
	if ttl > 240 {
		ttl = 240
	}
	expected := domain.CheckoutExpectation{Token: &token}
	if token == uuid.Nil {
		if len(inputs) == 0 {
			return nil, apierror.BadRequest("checkout token or generation precondition required")
		}
		expected = inputs[0]
		caller, _ := actorctx.FromContext(ctx)
		expected.Holder = &caller
		expected.Token = nil
		expected.Legacy = false
		if caller == uuid.Nil || expected.Generation <= 0 || expected.SessionID == nil || *expected.SessionID == uuid.Nil {
			return nil, apierror.BadRequest("session_id and generation required")
		}
	}
	lease, err := s.taskRepo.ExtendScopedCheckout(ctx, id, expected, timeNow().Add(time.Duration(ttl)*time.Minute))
	if errors.Is(err, repository.ErrInvalidCheckoutToken) {
		return nil, apierror.Forbidden("invalid or expired checkout precondition")
	}
	if err != nil {
		return nil, err
	}
	task, _ := s.taskRepo.GetByID(ctx, id)
	return checkoutResult(task, id, lease), nil
}

// Force recovery is a human admin operation; the handler additionally enforces
// workspace owner/admin RBAC. The generation and reason must be explicit.
func (s *taskService) ForceReleaseCheckout(ctx context.Context, id uuid.UUID, inputs ...domain.CheckoutExpectation) error {
	_, kind := actorctx.FromContext(ctx)
	if kind != domain.ActorTypeUser || actorctx.IsUserPAT(ctx) {
		return apierror.Forbidden("admin recovery requires a human workspace owner/admin")
	}
	if len(inputs) == 0 || inputs[0].Generation <= 0 || inputs[0].Holder == nil || *inputs[0].Holder == uuid.Nil || strings.TrimSpace(inputs[0].Reason) == "" {
		return apierror.BadRequest("recovery requires previous_holder, generation and reason")
	}
	expected := inputs[0]
	expected.Token = nil
	expected.Legacy = false
	if expected.SessionID != nil && *expected.SessionID == uuid.Nil {
		return apierror.BadRequest("session_id must be a nonzero UUID")
	}
	return s.releaseExpectedCheckout(ctx, id, expected, "task.checkout_force_released", strings.TrimSpace(expected.Reason))
}

// ExtendCheckoutsOnHeartbeat pushes checkout_expires forward for every live
// checkout the agent holds, in projects that have opted into
// mid_pipeline.heartbeat_extends_checkout (see task_repo.go for the actual
// per-project gating). Best-effort and silent on the happy path — this is
// called from the agent heartbeat request path (agentService.Heartbeat via
// CheckoutHeartbeatExtender), which must not fail or slow down because a
// checkout extension had trouble; only a real error gets logged.
//
// *taskService satisfies CheckoutHeartbeatExtender structurally — no import
// cycle risk from adding it to the TaskService interface, since agentService
// is constructed before taskService in cmd/api/main.go and only needs this
// one narrow method.
func (s *taskService) ExtendCheckoutsOnHeartbeat(ctx context.Context, agentID uuid.UUID) {
	if _, err := s.taskRepo.ExtendCheckoutsOnHeartbeat(ctx, agentID); err != nil {
		slog.Warn("heartbeat: failed to extend checkouts for agent", "agent_id", agentID, "error", err)
	}
}
