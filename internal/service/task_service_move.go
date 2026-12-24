package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
)

// MoveTask transitions a task to a new status and/or position.
// It validates that the status exists and belongs to the same project as the task.
// If the target status category is "done", it sets CompletedAt.
func (s *taskService) MoveTask(ctx context.Context, taskID uuid.UUID, input MoveTaskInput) error {
	// The write is guarded by the row version read at the start of moveTaskOnce,
	// and any committed write to the task (a trailing release/gate write, a
	// comment, an artifact) advances that version. A caller that supplied no
	// precondition did not ask to be rejected by such a write, so re-read and
	// recompute on the fresh state instead of surfacing a spurious 409. Callers
	// with their own CAS and the reaper/auto-transition keep fail-fast semantics.
	attempts := 1
	if input.ExpectedVersion == nil && input.ExpectedStatusID == nil && input.ExpectedUpdatedAt == nil && input.ExpectedAssigneeID == nil &&
		input.Reaper == nil && input.Source != "auto_transition" {
		attempts = moveTaskImplicitCASAttempts
	}
	var err error
	for i := 0; i < attempts; i++ {
		err = s.moveTaskOnce(ctx, taskID, input)
		var conflict *CASConflictError
		if err == nil || !errors.As(err, &conflict) {
			return err
		}
	}
	return err
}

// moveTaskImplicitCASAttempts bounds the internal retry for moves without
// caller-supplied preconditions.
const moveTaskImplicitCASAttempts = 3

func (s *taskService) moveTaskOnce(ctx context.Context, taskID uuid.UUID, input MoveTaskInput) error {
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return apierror.NotFound("Task")
	}
	// A fenced move under a lost lock is refused even when it would change
	// nothing; the write below checks the fence again under the row lock.
	if err := input.Fence.Check(resultFenceStateOf(task)); err != nil {
		return err
	}

	oldVersion := task.Version
	if input.ExpectedVersion != nil && *input.ExpectedVersion != task.Version {
		return taskConflictOf(task)
	}

	// CAS precondition: fail fast if the caller's snapshot is stale.
	if input.ExpectedStatusID != nil && *input.ExpectedStatusID != task.StatusID {
		return taskConflictOf(task)
	}
	if input.ExpectedUpdatedAt != nil && !input.ExpectedUpdatedAt.Equal(task.UpdatedAt) {
		return taskConflictOf(task)
	}
	if input.ExpectedAssigneeID != nil && !assigneeMatches(task.AssigneeID, *input.ExpectedAssigneeID) {
		return taskConflictOf(task)
	}
	// finish_task: another agent's live checkout refuses the close; the
	// kind:* mirror is computed from the row this attempt read and written
	// under its version, so a concurrent label edit conflicts instead of
	// being overwritten.
	if f := input.Finish; f != nil {
		if task.CheckedOutBy != nil && *task.CheckedOutBy != f.Caller && task.CheckoutExpires != nil && task.CheckoutExpires.After(timeNow()) {
			return apierror.Conflict("the card is checked out by another agent")
		}
		f.Labels = domain.MirrorResultKindLabel(task.Labels, f.ResultKind)
	}

	// Tenancy of an explicit assignee is decided BEFORE anything is applied.
	//
	// Resolve tenancy before preparing the atomic status and assignment write.
	if input.AssigneeID != nil {
		assigneeType := s.resolveAssigneeType(ctx, input.AssigneeID, input.AssigneeType)
		if err := s.assertAssigneeInProjectWorkspace(ctx, task.ProjectID, input.AssigneeID, assigneeType); err != nil {
			return err
		}
	}

	oldStatusID := task.StatusID
	oldPosition := task.Position
	oldStatusChangedAt := task.StatusChangedAt
	// Policy checks see the alarm that will commit in the same guarded write.
	if input.AlarmDue != nil {
		task.DueDate, task.Labels = input.AlarmDue, input.AlarmLabels
	}

	var transitionViolation map[string]interface{}
	statusChanged := false
	if input.StatusID != nil && *input.StatusID != oldStatusID {
		status, err := s.statusRepo.GetByID(ctx, *input.StatusID)
		if err != nil {
			return err
		}
		if status == nil {
			return apierror.NotFound("TaskStatus")
		}
		if status.ProjectID != task.ProjectID {
			return apierror.BadRequest("status does not belong to the same project as the task")
		}

		// Supervised signoff gate: only human actors (user) may move supervised tasks
		// to terminal categories. Agents and system actors are blocked unconditionally.
		if task.DelegationLevel == domain.DelegationLevelSupervised {
			// A personal API token without human_gate:answer is not a sign-off.
			if !actorctx.CanAnswerHumanGate(ctx) {
				switch status.Category {
				case domain.StatusCategoryReview, domain.StatusCategoryDone, domain.StatusCategoryCancelled:
					return apierror.ForbiddenWithDetails(
						"supervised_requires_human_signoff",
						"supervised tasks must be signed off by a human: only users may move to review/done/cancelled",
					)
				}
			}
		}

		// Human-gate freeze: when a task is awaiting human sign-off, only a user
		// may move it to backlog/done/cancelled. Prevents SupersedeRecurringInstances,
		// auto_transition, and other system actors from silently closing gated tasks.
		//
		// Narrow exception: the AGENT who raised THIS gate may park it
		// in backlog — never done/cancelled, and never any other agent — while the
		// ask is still open and unanswered. Without it the gate author has no way
		// to say "still waiting, nothing changed" short of lying (withdrawing a
		// marker that is still valid); the feed re-fed the same unresolved ask on
		// every cycle because the predicate is a pure function of history that is
		// never consumed. The gate itself is untouched by this move — HumanGate
		// stays true, so closing the task remains a human-only act.
		if task.HumanGate {
			actorID, actorType := actorctx.FromContext(ctx)
			if !actorctx.CanAnswerHumanGate(ctx) {
				switch status.Category {
				case domain.StatusCategoryDone, domain.StatusCategoryCancelled:
					return &HumanGateFrozenError{TargetCategory: status.Category}
				case domain.StatusCategoryBacklog:
					isGateAuthor := actorType == domain.ActorTypeAgent &&
						task.GateAuthor != nil && *task.GateAuthor == actorID &&
						task.GateAuthorType != nil && *task.GateAuthorType == domain.ActorTypeAgent
					if !isGateAuthor {
						return &HumanGateFrozenError{TargetCategory: status.Category}
					}
				}
			}
		}

		// Shipped flag: a terminally shipped task may not be moved to any non-done category.
		// Clearing the flag (ShipTask with shipped=false) is the only escape hatch.
		if task.IsShipped {
			if status.Category != domain.StatusCategoryDone {
				return &TaskShippedError{}
			}
		}

		// Park-alarm gate: refuse a move into backlog that leaves the card parked
		// under a passive-wait label with no future due_date — a park with no exit.
		// Backlog is polled by no agent feed, so the ONLY thing that can bring such a
		// card back is MonitorPromotionService firing on due_date; without one it
		// sleeps until a human happens to find it (34 such cards, 11
		// already in the "parked with no exit" bucket).
		//
		// Not exempted for system actors, on the same reasoning as the triage-entry
		// gate: the point is that no caller creates an unwakeable park. Every in-tree
		// system park path already complies by construction — checkoutLeaseReaper.parkTask
		// prepares its alarm in this transition; the enforceBlockingTriage fallback
		// writes due_date before calling MoveTask. Both reach this check armed.
		//
		// ⚠️ Deliberate divergence from midPipelineConfig's documented fail-OPEN
		// contract: ParkAlarmRequired() answers TRUE on a nil block, so an unreadable
		// rules service turns this gate ON rather than off. That is the right direction
		// for THIS gate specifically. The flags that fail open (review evidence, triage
		// entry) guard transitions the whole fleet's work moves through, where a blip
		// failing closed stalls the estate. This one refuses a single, narrowly-shaped
		// write and tells the caller exactly how to satisfy it; a blip costs a project
		// that opted OUT one extra field on a park, not a stall.
		if isBacklogCategory(status.Category) && s.midPipelineConfig(ctx, task.ProjectID).ParkAlarmRequired() {
			if label, alarmless := wouldBeAlarmlessPark(task.Labels, task.DueDate); alarmless {
				return &ParkAlarmError{Label: label}
			}
		}

		// Workflow-rules transition gate: advisory or strict enforcement from ProjectRuleConfig.
		enfMode, vMsg, shipDiag, gateWrites := s.applyTransitionGate(ctx, task, oldStatusID, status)
		// The gate may write vcs_links (GitHub evidence sync); the vcs_task_snapshot
		// trigger then advances tasks.version under us, once per row written.
		// Re-base on exactly that many bumps, so the CAS below still rejects
		// any other concurrent write, a child-table one included.
		if gateWrites > 0 {
			oldVersion = s.rebaseVersionAfterChildWrite(ctx, task, oldVersion, gateWrites)
		}
		if vMsg != "" {
			if enfMode == domain.RuleConfigEnforcementStrict {
				s.logTransitionViolation(ctx, task, oldStatusID, status.ID, vMsg, "blocked")
				if shipDiag != nil {
					return shipDiag.apiError(vMsg)
				}
				return apierror.ForbiddenWithDetails("workflow_transition_blocked", vMsg)
			}
			// Advisory: record the permitted violation only after the move commits.
			transitionViolation = map[string]interface{}{
				"violation":        vMsg,
				"from_status_id":   oldStatusID.String(),
				"to_status_id":     status.ID.String(),
				"enforcement_mode": "advisory",
			}
		}

		// Review-evidence gate: block evidence-less moves to review.
		//
		// Two conditions, selected per project by mid_pipeline.review_evidence_strict:
		//   loose (default)  — artifact, VCS link, or ANY comment
		//   strict (opt-in)  — artifact, VCS link, a PASSING dod_check, or a
		//                      comment carrying a URL
		//
		// The loose form is what shipped in June and is preserved byte-for-byte
		// for every project that has not opted in, so enabling strict mode
		// somewhere cannot change behaviour anywhere else.
		//
		// Gate is skipped when commentRepo is not wired (e.g. tests without it).
		// System actors (auto_transition) are exempt, consistent with the done-evidence gate.
		// PRE-CHANGE finish checks the exact artifact in the transition
		// transaction, which also supplies the evidence required by this gate.
		prechangeFinish := input.Finish != nil && input.Finish.Prechange != nil
		if status.Category == domain.StatusCategoryReview && s.commentRepo != nil && !prechangeFinish {
			_, actorType := actorctx.FromContext(ctx)
			if actorType != domain.ActorTypeSystem {
				var pending *domain.Comment
				if input.Finish != nil {
					pending = input.Finish.Comment
				}
				if ok, strict := s.passesReviewEvidenceGate(ctx, task, pending); !ok {
					return &ReviewEvidenceError{Strict: strict}
				}
			}
		}

		// Triage-entry gate: block moves into the triage category unless the task's
		// human_gate metadata says a human genuinely needs to look at it now — see
		// qualifiesForTriage (triage_entry.go). Behind
		// mid_pipeline.triage_entry_strict, default OFF (MidPipelineConfig doc):
		// this refuses the dispatcher's un-gated auto-triage paths (stale-
		// redispatch count==3, manual escalation) with 422 rather than adding a
		// fifth silent way into a column that already has one barely-reachable
		// exit. Not exempted for any actor type: unlike the review/done gates,
		// which trust system-authored auto_transition, the whole point here is
		// that NO caller — including one running as system — may move a task into
		// triage without a qualifying gate already armed on it.
		if status.Category == domain.StatusCategoryTriage {
			if ok, _ := s.passesTriageEntryGate(ctx, task); !ok {
				return &TriageEntryError{}
			}
		}

		// Done-evidence gate: block moves to done when a linked PR is not yet merged,
		// or when the task has no evidence at all (no VCS links, no artifact, no comment).
		// System actors (auto_transition) are exempt; gate fails open if vcsLinkRepo is not wired.
		if status.Category == domain.StatusCategoryDone && s.vcsLinkRepo != nil {
			_, actorType := actorctx.FromContext(ctx)
			if actorType != domain.ActorTypeSystem {
				// A task whose only links are relates_to mentions has no VCS
				// evidence of its own and falls back to the artifact/comment check.
				needsEvidence := task.VCSLinkCount == 0
				if task.VCSLinkCount > 0 {
					links, linksErr := s.vcsLinkRepo.ListByTask(ctx, taskID)
					if linksErr == nil {
						needsEvidence = true
						// Resolved once per gate check, not per link: every
						// link on this task belongs to the same task, hence
						// the same workspace.
						workspaceID, _ := s.resolveProjectWorkspace(ctx, task.ProjectID)
						for _, l := range links {
							if !l.IsRelatesTo() {
								needsEvidence = false
							}
							if l.LinkType != domain.VCSLinkTypePR || l.Status == domain.VCSLinkStatusMerged || l.Status == domain.VCSLinkStatusClosed {
								continue
							}
							// A review card's deliverable is the verdict, not the
							// merge of the MR it reviews; a mention is
							// not the task's work at all.
							if l.IsReviewSubject() || l.IsRelatesTo() {
								continue
							}
							// Cached status says not-yet-merged (or unknown).
							// Before blocking, ask the provider (GitHub or
							// GitLab) directly — the cache is only ever as
							// fresh as the last webhook delivery, and a
							// delivery can be missed, delayed, or (the
							// reported incident) simply never arrive for a
							// link created after the PR/MR was already
							// merged.
							if merged, live := s.isPRMergedLive(ctx, l, workspaceID); live {
								if merged {
									// Self-heal the cache so the next read —
									// and the next agent hitting this gate —
									// doesn't pay for another live round trip
									// or hit the same stale block.
									s.healVCSLinkStatus(ctx, l)
									continue
								}
								return &DoneEvidenceError{PRURL: l.URL, PRTitle: l.Title, PRStatus: string(l.Status), PRProvider: string(l.Provider), PRStatusCheckedLive: true}
							}
							return &DoneEvidenceError{
								PRURL: l.URL, PRTitle: l.Title, PRStatus: string(l.Status), PRProvider: string(l.Provider),
								PRLinkedAt:                 l.CreatedAt,
								PRProviderAccessConfigured: s.hasLiveChecker(ctx, l.Provider, workspaceID),
							}
						}
					}
				}
				if needsEvidence && s.commentRepo != nil {
					// No VCS links of its own: require artifact, prior comment, or the
					// atomic closing comment written by finish_task in the same transition.
					if task.ArtifactCount == 0 {
						hasFinishComment := input.Finish != nil && input.Finish.Comment != nil && strings.TrimSpace(input.Finish.Comment.Body) != ""
						if !hasFinishComment {
							if hasComment, gateErr := s.commentRepo.HasAnyComment(ctx, taskID); gateErr == nil && !hasComment {
								return &DoneEvidenceError{}
							}
						}
					}
				}
			}
		}

		// DoD-gate check: block move to done when the project has required gates that have not passed.
		// System actors are exempt to allow auto-close of e.g. cancelled recurring instances.
		if status.Category == domain.StatusCategoryDone && s.projectRepo != nil {
			_, actorType := actorctx.FromContext(ctx)
			if actorType != domain.ActorTypeSystem {
				if proj, projErr := s.projectRepo.GetByID(ctx, task.ProjectID); projErr == nil && proj != nil {
					if blocking := dodBlockingGates(proj.GetSettings(), task.DodChecks); len(blocking) > 0 {
						pkgmetrics.RecordDoDGate(proj.Slug, "dod_required_gates", "fail")
						return &DodGateBlockedError{BlockingGates: blocking}
					}
					pkgmetrics.RecordDoDGate(proj.Slug, "dod_required_gates", "pass")
				}
			}
		}

		// Evaluate governance rules before applying the move.
		if s.ruleSvc != nil {
			if violations, evalErr := s.evaluateRulesForMove(ctx, task, status, input); evalErr != nil {
				slog.Warn("rules: rule evaluation failed", "task_id", taskID, "error", evalErr)
			} else if len(violations) > 0 {
				// Find blocking violations.
				var blockingViolations []domain.RuleViolation
				for _, v := range violations {
					if v.Enforcement == domain.RuleEnforcementBlock {
						blockingViolations = append(blockingViolations, v)
					}
				}
				if len(blockingViolations) > 0 {
					return &RuleViolationError{Violations: blockingViolations}
				}
			}
		}

		task.StatusID = *input.StatusID
		statusChanged = true

		if status.Category == domain.StatusCategoryDone {
			now := timeNow()
			task.CompletedAt = &now
		} else {
			task.CompletedAt = nil
		}

		// Advance status_changed_at so the next transition can measure dwell time.
		scAt := timeNow()
		task.StatusChangedAt = &scAt
	}

	positionChanged := input.Position != nil && *input.Position != oldPosition
	if positionChanged {
		task.Position = *input.Position
	}

	oldAssigneeID, oldAssigneeType := task.AssigneeID, task.AssigneeType
	assignmentReason, assignmentErr := s.prepareTransitionAssignee(ctx, task, oldStatusID, input, statusChanged)
	if assignmentErr != nil {
		return assignmentErr
	}
	assignmentChanged := !sameAssigneeID(oldAssigneeID, task.AssigneeID) || oldAssigneeType != task.AssigneeType

	// Nothing changed — return early without touching the DB.
	if !statusChanged && !positionChanged && !assignmentChanged && input.AlarmDue == nil && input.Finish == nil {
		// A caller with preconditions is told they held: confirm the row is still
		// the one they were checked against, else a write since the pre-read
		// (a reassignment, say) would be answered with success instead of 409.
		// A fenced no-op never reaches the locked check of the write, so its
		// lock is confirmed on the fresh row too: a release since the pre-read
		// is a 409, not a success an Idempotency-Key would replay.
		if input.Fence != nil || input.ExpectedVersion != nil || input.ExpectedStatusID != nil || input.ExpectedUpdatedAt != nil || input.ExpectedAssigneeID != nil {
			fresh, err := s.taskRepo.GetByID(ctx, taskID)
			if err != nil {
				return err
			}
			if fresh == nil {
				return apierror.NotFound("Task")
			}
			if err := input.Fence.Check(resultFenceStateOf(fresh)); err != nil {
				return err
			}
			if fresh.Version != oldVersion {
				return taskConflictOf(fresh)
			}
		}
		return nil
	}

	task.UpdatedAt = timeNow()
	transition := domain.TaskTransition{ExpectedVersion: oldVersion, ExpectedStatusID: input.ExpectedStatusID, ExpectedUpdatedAt: input.ExpectedUpdatedAt, ExpectedAssigneeID: input.ExpectedAssigneeID, Reaper: input.Reaper, AlarmDue: input.AlarmDue, AlarmLabels: input.AlarmLabels}
	transition.DisallowParkedWait = input.Source == "auto_transition"
	transition.Finish = input.Finish
	transition.Fence = input.Fence
	transition.CheckoutStage = input.CheckoutStage && statusChanged
	transition.Audit = s.moveAudit(ctx, task, input, oldStatusID, oldPosition, oldAssigneeID, oldAssigneeType, statusChanged, positionChanged, assignmentChanged, assignmentReason, transitionViolation)
	if statusChanged && task.CheckedOutBy != nil {
		if st, err := s.statusRepo.GetByID(ctx, task.StatusID); err == nil && st != nil && (st.Category == domain.StatusCategoryDone || st.Category == domain.StatusCategoryReview || st.Category == domain.StatusCategoryCancelled) {
			transition.ReleaseCheckout = true
			transition.Audit.Entries = append(transition.Audit.Entries, domain.TaskAuditEntry{Action: "task.checkout_released_auto", Changes: map[string]any{"reason": "terminal_status_transition", "new_status": st.Name, "new_category": string(st.Category)}})
		}
	}
	if input.Finish != nil && !transition.ReleaseCheckout && task.CheckedOutBy != nil {
		// Finishing into the status the card already has still hands it back.
		transition.ReleaseCheckout = true
		transition.Audit.Entries = append(transition.Audit.Entries, domain.TaskAuditEntry{Action: "task.checkout_released_auto", Changes: map[string]any{"reason": "finish_task"}})
	}
	if s.reassignReleasesCheckout && !transition.ReleaseCheckout && assignmentChanged && reassignmentEndsLock(ctx, task.CheckedOutBy, oldAssigneeID, oldAssigneeType, task.AssigneeID, task.AssigneeType) {
		// A move that hands the card to someone else ends the old holder's lock
		// like an assignment does, under the same version check of this write.
		transition.ReleaseCheckout = true
		transition.Audit.Entries = append(transition.Audit.Entries, domain.TaskAuditEntry{Action: "task.checkout_released_auto", Changes: map[string]any{"reason": "reassignment", "holder": *task.CheckedOutBy, "new_assignee": task.AssigneeID}})
	}
	if input.Finish != nil && len(transition.Audit.Entries) == 0 {
		// finish_task into the status the card already has, with no lease to
		// hand back, changes nothing else: the result itself is the action.
		transition.Audit.Entries = append(transition.Audit.Entries, domain.TaskAuditEntry{Action: "task.finished", Changes: map[string]any{"result_kind": string(input.Finish.ResultKind), "reason": "finish_same_status"}})
	}
	durable := false
	if writer, ok := s.taskRepo.(interface {
		UpdateTransition(context.Context, *domain.Task, domain.TaskTransition) error
	}); ok {
		if err := writer.UpdateTransition(ctx, task, transition); err != nil {
			return err
		}
		durable = true
	} else {
		// Minimal repository doubles can exercise policy without SQL. Reaper guards
		// are never silently downgraded on an implementation lacking the atomic API.
		if input.Reaper != nil || input.Finish != nil || input.Fence != nil {
			return fmt.Errorf("repository lacks guarded task transitions")
		}
		if input.AlarmDue != nil {
			task.DueDate, task.Labels = input.AlarmDue, input.AlarmLabels
		}
		if err := s.taskRepo.Update(ctx, task); err != nil {
			return err
		}
	}
	if transitionViolation != nil {
		s.logTransitionViolation(ctx, task, oldStatusID, *input.StatusID, transitionViolation["violation"].(string), "allowed")
	}
	if transitionViolation != nil && !durable {
		s.logActivity(ctx, task.ProjectID, taskID, "task.transition_violation", transitionViolation)
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, taskID)
	}

	// Closing a parent over open children is allowed but should not be silent.
	if statusChanged {
		s.collectParentCloseWarning(ctx, task)
	}

	// Shadow review route: journaled only now that the move is committed, with the
	// author as it was before any reassignment (explicit or rotated).
	if statusChanged {
		if entered, gerr := s.statusRepo.GetByID(ctx, task.StatusID); gerr == nil && entered != nil {
			s.shadowRecordReviewRoute(ctx, task, oldAssigneeID, oldAssigneeType, entered)
		}
	}

	// Auto-release checkout when the task transitions to a terminal category
	// (done, review, cancelled). The current holder is unlikely to call
	// release_task on a task they just handed off, and a stale lock blocks
	// other agents from picking it up after the move.
	if !durable && statusChanged && task.CheckedOutBy != nil {
		if newStatus, err := s.statusRepo.GetByID(ctx, task.StatusID); err == nil && newStatus != nil {
			switch newStatus.Category {
			case domain.StatusCategoryDone, domain.StatusCategoryReview, domain.StatusCategoryCancelled:
				previousHolder := task.CheckedOutBy.String()
				released, relErr := s.taskRepo.CompareReleaseCheckout(ctx, taskID, domain.CheckoutExpectation{Token: task.CheckoutToken, Holder: task.CheckedOutBy, SessionID: task.CheckoutSessionID, Generation: task.CheckoutGeneration})
				if relErr != nil {
					slog.Warn("checkout auto-release: failed to release checkout", "task_id", taskID, "error", relErr)
				} else if released != nil {
					s.logActivity(ctx, task.ProjectID, taskID, "task.checkout_released_auto", map[string]interface{}{
						"reason":          "terminal_status_transition",
						"new_status":      newStatus.Name,
						"new_category":    string(newStatus.Category),
						"previous_holder": previousHolder,
						"generation":      released.Generation,
						"session_id":      released.SessionID,
					})
					task.CheckedOutBy = nil
					task.CheckoutToken = nil
					task.CheckoutExpires = nil
					task.CheckoutAcquiredAt = nil
				}
			}
		}
	}

	moveChanges := map[string]interface{}{}
	if statusChanged {
		// Resolve status names for human-readable activity log.
		oldName := oldStatusID.String()
		newName := input.StatusID.String()
		if oldStatus, err := s.statusRepo.GetByID(ctx, oldStatusID); err == nil && oldStatus != nil {
			oldName = oldStatus.Name
		}
		if newStatus, err := s.statusRepo.GetByID(ctx, *input.StatusID); err == nil && newStatus != nil {
			newName = newStatus.Name
		}
		moveChanges["status"] = map[string]interface{}{"old": oldName, "new": newName}
		if input.Source != "" {
			moveChanges["source"] = input.Source
		}
		if input.Reason != "" {
			moveChanges["reason"] = input.Reason
		}
		if input.TriggerTaskID != nil {
			moveChanges["trigger_task_id"] = input.TriggerTaskID.String()
		}

		// Emit task-flow Prometheus metrics.
		var dur *time.Duration
		if oldStatusChangedAt != nil {
			d := timeNow().Sub(*oldStatusChangedAt)
			dur = &d
		}
		pkgmetrics.RecordTaskTransition(task.ProjectID.String(), oldName, newName, dur)
	}
	if positionChanged {
		moveChanges["position"] = map[string]interface{}{"old": oldPosition, "new": *input.Position}
	}
	if len(moveChanges) > 0 {
		moveChanges["old_version"], moveChanges["new_version"] = oldVersion, task.Version
		if !durable {
			s.logActivity(ctx, task.ProjectID, taskID, "task.moved", moveChanges)
		}
	}

	// Fire auto-transition checks when the status changed.
	if statusChanged && s.autoTransSvc != nil {
		// Look up the new status category so EvaluateOnTaskMove can decide what to do.
		if newStatus, err := s.statusRepo.GetByID(ctx, *input.StatusID); err == nil && newStatus != nil {
			if atErr := s.autoTransSvc.EvaluateOnTaskMove(ctx, taskID, newStatus.Category); atErr != nil {
				slog.Warn("auto-transition: EvaluateOnTaskMove failed", "task_id", taskID, "error", atErr)
			}
		}
	}

	if assignmentChanged {
		changes := map[string]interface{}{"assignee_id": map[string]interface{}{"old": oldAssigneeID, "new": task.AssigneeID}, "reason": assignmentReason, "source": input.Source, "old_version": oldVersion, "new_version": task.Version}
		if !durable {
			s.logActivity(ctx, task.ProjectID, taskID, "task.assigned", changes)
		}
		s.notifyAssignedAgent(ctx, task, "task.assigned", changes)
		if !sameAssigneeID(oldAssigneeID, task.AssigneeID) {
			s.dispatchTaskAssigned(ctx, uuid.Nil, task)
		}
		if input.AssigneeID == nil {
			s.postAssigneeChangeComment(ctx, task, oldAssigneeID, task.AssigneeID, assignmentReason)
		}
	}

	// Dispatch webhook for task.status_changed (agent wakeup pipeline).
	if statusChanged && s.webhookSvc != nil && s.projectRepo != nil {
		if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
			go s.webhookSvc.Dispatch(ctx, proj.WorkspaceID, "task.status_changed", map[string]interface{}{
				"task_id":       task.ID,
				"project_id":    task.ProjectID,
				"old_status_id": oldStatusID,
				"new_status_id": *input.StatusID,
			})
		}
	}

	// Notify assigned agent about status change via push mechanisms (SSE, long-poll, callback).
	if statusChanged {
		s.notifyAssignedAgent(ctx, task, "task.status_changed", map[string]any{
			"status_id": map[string]any{"old": oldStatusID.String(), "new": input.StatusID.String()},
		})
		// Dispatch in-app notification to subscribed workspace users.
		actorID, _ := actorctx.FromContext(ctx)
		s.dispatchUserNotification(ctx, task, "task.status_changed", "Task status changed: "+task.Title, taskParticipants(task, actorID))
	}

	// Task carrying a reviewer just landed on a review-category status: tell the
	// reviewer specifically, so they don't have to watch the board to know it's
	// their turn.
	if statusChanged && task.ReviewerID != nil {
		if newStatus, err := s.statusRepo.GetByID(ctx, task.StatusID); err == nil && newStatus != nil &&
			newStatus.Category == domain.StatusCategoryReview {
			s.notifyReviewer(ctx, task, "task.ready_for_review", "Ready for review: "+task.Title)
		}
	}

	return nil
}

// CASConflictError is returned by MoveTask when an expected_status_id or
// expected_updated_at precondition does not match the current task state.
// Callers should re-read the task using the returned fields and retry.
type CASConflictError = domain.TaskConflict

// rebaseVersionAfterChildWrite returns the version the transition's CAS must
// expect after the gate's own vcs_links writes. Each such write bumps
// tasks.version by one without touching the row's own fields, so the newer
// version is adopted only when it is exactly version+ownWrites and status,
// assignee and updated_at still match what this call read. Any further bump
// (a concurrent comment, artifact or link write) keeps the original version
// and lets the CAS refuse.
func (s *taskService) rebaseVersionAfterChildWrite(ctx context.Context, read *domain.Task, version, ownWrites int64) int64 {
	fresh, err := s.taskRepo.GetByID(ctx, read.ID)
	if err != nil || fresh == nil || fresh.Version != version+ownWrites {
		return version
	}
	if fresh.StatusID == read.StatusID && fresh.UpdatedAt.Equal(read.UpdatedAt) && sameAssigneeID(fresh.AssigneeID, read.AssigneeID) {
		return fresh.Version
	}
	return version
}

func taskConflictOf(task *domain.Task) *CASConflictError {
	return &CASConflictError{CurrentVersion: task.Version, CurrentStatusID: task.StatusID, CurrentUpdatedAt: task.UpdatedAt, CurrentAssigneeID: task.AssigneeID}
}

// assigneeMatches compares a task's assignee with an expected_assignee_id,
// where uuid.Nil stands for "unassigned".
func assigneeMatches(current *uuid.UUID, expected uuid.UUID) bool {
	if expected == uuid.Nil {
		return current == nil
	}
	return current != nil && *current == expected
}

// ListRevisionStaleError is returned by List (ADR-0004,
// dev-docs/adrs/0004-task-list-revision-and-stale-cursor.md) when a caller's
// list_revision no longer matches the project's current task_list_revision —
// meaning tasks/artifacts/vcs_links changed since the page the caller is
// continuing from was issued. The handler maps this to HTTP 410 Gone with
// the exact body shape ADR-0004 Decision 4 specifies: restarting pagination
// from page 1 (no list_revision) is the only correct recovery, never a
// silent fallback to a fresh or stale snapshot under the same page number.
type ListRevisionStaleError struct {
	Requested int64
	Current   int64
}

func (e *ListRevisionStaleError) Error() string {
	return fmt.Sprintf("list_revision_stale: requested %d, current %d", e.Requested, e.Current)
}

// RuleViolationError is returned when a governance rule blocks an action.
type RuleViolationError struct {
	Violations []domain.RuleViolation
}

func (e *RuleViolationError) Error() string {
	return fmt.Sprintf("action blocked by %d governance rule(s)", len(e.Violations))
}

// ReviewEvidenceError is returned when a task is moved to review without
// evidence. Strict records which condition refused it, so the caller can be told
// what would actually satisfy the gate rather than a generic list — under strict
// mode "add a comment" is no longer an answer, and saying otherwise would send
// the caller round the loop a second time.
type ReviewEvidenceError struct {
	Strict bool
}

func (e *ReviewEvidenceError) Error() string {
	if e.Strict {
		return "review requires evidence: add a PR/VCS link, an artifact upload, a passing dod_check, " +
			"or a comment containing a URL to the proof (a pipeline, MR, deployed page or log) before moving to review"
	}
	return "review requires evidence: add a PR/VCS link, artifact upload, or comment with proof before moving to review"
}

// TriageEntryError is returned when a caller attempts to move a task into the
// triage status category without a qualifying, actively-armed human_gate (see
// qualifiesForTriage in triage_entry.go). Only refused under
// mid_pipeline.triage_entry_strict — see MidPipelineConfig.
type TriageEntryError struct{}

func (e *TriageEntryError) Error() string {
	return "triage requires a qualifying human_gate: either a human authored the blocking marker directly, " +
		"or the gate is hard-classed (the default for \"❓ Blocking @user\"); arm it first via a Blocking comment " +
		"or POST /tasks/:id/human-gate, then retry the move"
}

// TaskShippedError is returned when a caller attempts to move a shipped task to a
// non-done category. Clear the flag via ShipTask(ctx, id, false) before reopening.
type TaskShippedError struct{}

func (e *TaskShippedError) Error() string {
	return "task is marked as shipped and cannot be moved to a non-done status; clear the shipped flag first (PATCH /tasks/:id/ship with shipped=false)"
}

// AssignmentPinnedError is returned when a rule or system source tries to reassign
// a task that is pinned by a human assignment. Only another human-source call can override.
type AssignmentPinnedError struct{}

func (e *AssignmentPinnedError) Error() string {
	return "task assignee is pinned by a human; only a human-source assignment (source=human) can override it"
}

// HumanGateFrozenError is returned when an agent or system actor attempts to move a
// human-gated task to backlog/done/cancelled without a human sign-off (audit 2026-06-15 P0 #3).
//
// TargetCategory names the destination status category that was actually refused, so
// callers (the HTTP handler) can render an accurate message instead of always naming
// the full backlog/done/cancelled trio. That matters because backlog has its own,
// narrower rule since that fix: the gate's own author MAY park it there — a refusal
// hitting this branch always means "you are not that author", never "only a human",
// and the old one-size-fits-all text told the gate author the one door they'd just
// been given was still locked.
type HumanGateFrozenError struct {
	TargetCategory domain.StatusCategory
}

func (e *HumanGateFrozenError) Error() string {
	if e.TargetCategory == domain.StatusCategoryBacklog {
		return "task is human-gated: awaiting human sign-off; only the gate's own author may park it in backlog while the ask is still open — to close it (done/cancelled) only a user may do that"
	}
	return "task is human-gated: awaiting human sign-off; only a user may move it to done/cancelled"
}

// DodGateBlockedError is returned when a task is moved to done but one or more
// required Definition-of-Done gates have not passed.
type DodGateBlockedError struct {
	// BlockingGates lists the names of required gates that are not yet "pass".
	BlockingGates []string
}

func (e *DodGateBlockedError) Error() string {
	return fmt.Sprintf("move to done blocked: required DoD gate(s) not passed: %s", strings.Join(e.BlockingGates, ", "))
}

// evaluateRulesForMove evaluates governance rules before a MoveTask operation.
// Returns violations; the caller decides whether to block.
func (s *taskService) evaluateRulesForMove(ctx context.Context, task *domain.Task, targetStatus *domain.TaskStatus, move MoveTaskInput) ([]domain.RuleViolation, error) {
	if s.ruleSvc == nil {
		return nil, nil
	}

	actorID, actorType := actorctx.FromContext(ctx)

	// Resolve workspace_id.
	var wsID uuid.UUID
	if s.projectRepo != nil {
		if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
			wsID = proj.WorkspaceID
		}
	}
	if wsID == uuid.Nil {
		return nil, nil
	}

	taskID := task.ID
	projID := task.ProjectID
	statusID := targetStatus.ID

	input := EvaluateInput{
		Action:         "move_task",
		TaskID:         &taskID,
		Task:           task,
		TargetStatusID: &statusID,
		TargetStatus:   targetStatus,
		ActorID:        actorID,
		ActorType:      actorType,
		WorkspaceID:    wsID,
		ProjectID:      &projID,
	}
	if f := move.Finish; f != nil && f.Comment != nil {
		// The rule judges what the caller wrote: the evidence, not the
		// "**Result: …** · result kind …" header the server puts in front of
		// it, which alone is longer than a typical min_comment_length.
		pending := *f.Comment
		if f.Outcome != nil {
			pending.Body = f.Outcome.Note
		}
		input.PendingComment = &pending
	}

	return s.ruleSvc.Evaluate(ctx, input)
}
