package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// enforceBlockingTriage is the server-side defense-in-depth for workspace human-gate policy:
// when a comment contains a "❓ **Blocking @user**" marker pointing at a human user, the
// parent task is auto-moved to the project's triage column with an explanatory system
// comment. Every step is best-effort — failures are logged but never block the comment
// mutation that triggered them.
//
// The marker's own line may also carry an optional "[soft]" tag (contract
// docs/human-gate-decision-recorded.md §5) — e.g.
// "❓ **Blocking @owner** [soft]: …" — which classifies the resulting human_gate as
// soft (see blockingMarkerClassForSlug) instead of the fail-closed default hard.
//
// Guards (in order):
//   - required deps (taskSvc/statusRepo/userRepo) present, else no-op;
//   - body actually carries a Blocking marker, else no-op;
//   - human-gate: the slug the marker itself names resolves to a user, not just an agent
//     (agents are notified via SSE and do not need a triage move; a typo'd, unregistered,
//     or agent-only slug logs a warning and is a no-op rather than triaging on a bad mention);
//   - idempotency: the task is not already in triage/done/cancelled;
//   - the project actually has a triage status column.
func (s *commentService) enforceBlockingTriage(ctx context.Context, comment *domain.Comment, task *domain.Task, wsID uuid.UUID) {
	if s.taskSvc == nil || s.statusRepo == nil || s.userRepo == nil {
		return
	}
	if !hasBlockingMarker(comment.Body) {
		return
	}

	// Human-gate: only act when the slug the "Blocking" marker actually names (not just
	// any @-mention elsewhere in the body) resolves to a real user, not just an agent.
	// Resolve this BEFORE the auto-mode early return so we can set the sticky flag.
	blockingSlugs := blockingMarkerSlugs(comment.Body)
	userSlug := s.firstResolvedUserSlug(ctx, wsID, blockingSlugs)
	if userSlug == "" {
		if len(blockingSlugs) > 0 {
			slog.Warn("comment triage: Blocking marker names unresolved slugs, human_gate not armed", "task_id", task.ID, "slugs", blockingSlugs)
		}
		return
	}

	// Secret-leak/rotation suppression (optional instance policy via
	// MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE): when enabled, checked BEFORE the
	// repeat-question lookup below and before arming. The comment itself was already
	// persisted by the caller, so nothing is lost, only the ARM is skipped.
	if reason := secretRotationSuppressionReason(task); reason != "" {
		s.postSecretRotationSuppressedNotice(ctx, task, reason)
		return
	}

	// Repeat-question prevention (contract §6): if this marker
	// is a reply to an already-answered marker thread (comment.ParentCommentID
	// matches a recorded decision's question_ref), or explicitly cites an
	// already-decided canonical_key in its metadata, do NOT arm — point at the
	// existing record instead and leave the task feedable. This is identity
	// matching by KEY, never by text similarity (contract §8: a reformulated
	// question with neither reference is not caught, by design).
	if existing := s.findLiveHumanGateDecision(ctx, task.ID, comment); existing != nil {
		s.postExistingDecisionNotice(ctx, task, existing)
		return
	}

	// Repeat ask after an answer: the previous marker already got a
	// human reply or a recorded decision and this one does not name a new subject.
	// Do not arm; quote the answer. Opt-out is an explicit `supersedes:`.
	if !citesSupersedes(comment) {
		if ans := s.findAnswerSincePriorMarker(ctx, task, comment); ans != nil {
			s.postRepeatAskNotice(ctx, task, ans)
			return
		}
	}

	// Arm the sticky human_gate flag regardless of delegation level so the MoveTask
	// gate protects the task even after a delegation_level change (audit P0 #3).
	//
	// This is deliberately placed BEFORE the isAssigneeCompletionReport check below.
	// Arming is what DELIVERS the ask (freezes the card, queues it for the named user);
	// the completion-report heuristic exists to suppress the TRIAGE MOVE, and gating
	// delivery on it made a live ask vanish silently — see the check's own note.
	//
	// Since an internal ticket this goes through the SAME ArmHumanGate the explicit
	// set_human_gate API uses, with gate_author taken from the comment's authenticated
	// author — so the marker path is one CALLER of the single arming implementation,
	// not a second implementation of it. Class is included in that one call (contract
	// §5): computed from userSlug's own marker line rather than the
	// whole body (see blockingMarkerClassForSlug), and always set — never only when
	// soft — so a later hard marker on an unreleased task correctly downgrades it back.
	armIn := armInputFromMarker(comment, task, userSlug)
	if setErr := s.taskSvc.ArmHumanGate(ctx, armIn); setErr != nil {
		slog.Warn("comment triage: ArmHumanGate failed", "task_id", task.ID, "error", setErr)
	}

	// Completion reports from the task's own assignee must not trigger the triage MOVE —
	// the blocking marker may appear as handoff/escalation context rather than a
	// genuine work blocker (e.g. "Done. ❓ Blocking @owner: please close manually").
	// The gate is already armed above: a live marker naming a real user always delivers.
	if isAssigneeCompletionReport(comment, task) {
		return
	}

	// Idempotency: never re-notify/re-triage a task already in triage or a terminal
	// category. Checked before the notify below (not just before the move) — a repeat
	// marker on a task already parked in triage is not a new ask.
	curStatus, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil || curStatus == nil {
		return
	}
	switch curStatus.Category {
	case domain.StatusCategoryTriage, domain.StatusCategoryDone, domain.StatusCategoryCancelled:
		return
	}

	// Emit blocking_triage notification so the named user is actually alerted. Fired
	// regardless of delegation level and regardless of the triage-entry-strict park
	// decision below — human_gate was just armed unconditionally above for the same
	// reason (a live ask naming a real human always delivers), and an auto-mode task's
	// own workflow choice not to self-triage (or a soft-gate's park instead of a full
	// triage move) has nothing to do with whether the person it names should hear about
	// it. Before this moved here, the notify lived after the triage MOVE below and never
	// fired for auto-mode tasks — which was 103 of 107 currently-armed human_gate tasks
	// in prod (measured 2026-09-06), i.e. the notification this whole
	// mechanism exists for essentially never reached anyone.
	if s.notifySvc != nil {
		targetUser, uErr := s.userRepo.GetByUsername(ctx, wsID, userSlug)
		if uErr != nil || targetUser == nil {
			// Was the one branch here that could eat a failure with zero trace
			// (found live 2026-09-06: an independent verifier posted
			// three real "❓ Blocking @owner" comments and found no log evidence,
			// on either the success or failure side, that this dispatch was ever
			// reached — this line is what tells the two apart from here on).
			// firstResolvedUserSlug already resolved this exact slug moments ago
			// with the same ctx/wsID to arm the gate, so a failure here means the
			// two lookups disagree, not that the slug is unknown.
			slog.Warn("comment triage: task.blocking_triage notify skipped, GetByUsername failed after gate armed",
				"task_id", task.ID,
				"slug", userSlug,
				"error", uErr,
			)
		} else {
			taskIDCopy := task.ID
			projIDCopy := task.ProjectID
			targetIDCopy := targetUser.ID
			slog.Info("comment triage: dispatching task.blocking_triage notify",
				"task_id", task.ID,
				"user_id", targetIDCopy,
				"slug", userSlug,
			)
			s.notifySvc.Notify(ctx, domain.NotificationEvent{
				WorkspaceID:   wsID,
				TaskID:        &taskIDCopy,
				ProjectID:     &projIDCopy,
				EventType:     "task.blocking_triage",
				Title:         "Blocking question: " + task.Title,
				Body:          fmt.Sprintf("@%s asked a blocking question on this task.", userSlug),
				MessageCode:   "notif.task.blocking_triage",
				MessageParams: map[string]any{"task": task.Title, "user": userSlug},
				TargetUserID:  &targetIDCopy,
				Labels:        []string(task.Labels),
				Metadata: map[string]any{
					"task_id":    task.ID,
					"task_title": task.Title,
					"project_id": task.ProjectID,
					"user_slug":  userSlug,
				},
			})
		}
	}

	// auto-mode tasks self-manage; the triage MOVE below is suppressed for them (the
	// flag and the notification above are already delivered unconditionally).
	if task.DelegationLevel == domain.DelegationLevelAuto {
		return
	}

	// Triage-entry gate (mid_pipeline.triage_entry_strict, MoveTask's own copy
	// of this same rule in task_service.go): a soft-classed gate armed by
	// anyone other than a human is not a reason to occupy the "needs human eyes
	// now" column — it is designed to resolve itself via the default-on-timeout
	// sweep instead. Evaluated from armIn directly rather than re-fetching task,
	// because ArmHumanGate above already committed exactly these values and a
	// re-read would answer the identical question at the cost of a round trip.
	//
	// Checked BEFORE resolving triageID: when disqualified, this task never
	// attempts the triage move at all, so a project with no triage column still
	// gets the backlog park it would get anyway.
	qualifies := armIn.AuthorType == domain.ActorTypeUser || armIn.Class == domain.HumanGateClassHard
	if !qualifies && s.taskSvc.TriageEntryStrict(ctx, task.ProjectID) {
		s.parkDisqualifiedGate(ctx, task, userSlug)
		return
	}

	// Resolve the project's triage column, adding the standard stage when the
	// project has none: a hard human gate must not stay parked in a work column
	// just because the project predates triage.
	triageID, err := ensureTriageStatusID(ctx, s.statusRepo, task.ProjectID)
	if err != nil || triageID == uuid.Nil {
		return
	}

	// Move via TaskService so the move gets activity-log + SSE + auto-transition cascade.
	if err := s.taskSvc.MoveTask(ctx, task.ID, MoveTaskInput{StatusID: &triageID}); err != nil {
		slog.Warn("comment triage: move task to triage failed", "task_id", task.ID, "error", err)
		return
	}

	// Append an explanatory system comment. Written directly through the repo (not
	// s.Create) to avoid re-running the marker parser; the body does not start with a
	// Blocking marker, so it cannot re-trigger enforcement regardless.
	now := timeNow()
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeMovedToTriage),
		SystemParams: SysParamsJSON(map[string]any{"target": userSlug}),
		Body: fmt.Sprintf(
			"🤖 Auto: task moved to triage because of the \"❓ Blocking @%s\" in the comment above (per workspace human-gate policy)",
			userSlug,
		),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("comment triage: create system comment failed", "task_id", task.ID, "error", err)
		return
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}

// postSecretRotationSuppressedNotice is enforceBlockingTriage's response when
// secretRotationSuppressionReason suppresses human_gate arming: the gate is skipped,
// while the ORIGINAL comment carrying the marker remains persisted by the caller, and
// this posts an explanatory system comment alongside it. Written directly through
// commentRepo (not s.Create) so it cannot re-trigger enforcement — same reasoning as the
// triage-move notice above and postExistingDecisionNotice
// (comment_service_human_gate_decisions.go).
func (s *commentService) postSecretRotationSuppressedNotice(ctx context.Context, task *domain.Task, reason string) {
	now := timeNow()
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeSecretRotationSuppressed),
		SystemParams: SysParamsJSON(map[string]any{"reason": reason}),
		Body: fmt.Sprintf(
			"🔒 human_gate NOT armed — %s.\n\n"+
				"Instance policy suppresses automatic human_gate arming on credential-rotation "+
				"and secret-leak tasks.\n\n"+
				"What to do: remediate the leak vector directly if it is in your perimeter.\n\n"+
				"Exception — confirmed ACTIVE exploitation: open a separate card "+
				"with `severity:critical`, and human_gate works normally on it.\n\n"+
				"Wrong filter? Put the `%s` label on the card and repeat the marker.",
			reason, secretRotationNotSecretRotationLabel,
		),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("comment triage: create secret-rotation suppression notice failed", "task_id", task.ID, "error", err)
		return
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}

// parkDisqualifiedGate is enforceBlockingTriage's fallback for a gate that does
// not qualify for triage under mid_pipeline.triage_entry_strict (see
// qualifiesForTriage, triage_entry.go): a soft-classed marker posted by anyone
// other than a human. Rather than leave the task wherever it already was —
// which is what happens if the caller just lets the disqualified MoveTask
// attempt fail — this parks it to backlog with a due_date, mirroring the
// arm-before-move ordering task_lease_reaper.parkTask uses for the same
// reason: a task armed with a due_date but not yet moved is simply a task
// with a due_date, harmless and retryable, whereas moved-but-unarmed is a
// silent, invisible park.
//
// No kind:monitor label is added here, unlike parkTask's stall park: this
// task carries human_gate=true, and the weekly digest already walks
// gate_scope_backlog (canon-human-gate-digest-weekly-full-backlog) — a second
// wake path would be redundant, not protective.
func (s *commentService) parkDisqualifiedGate(ctx context.Context, task *domain.Task, userSlug string) {
	if s.taskRepo == nil || s.statusRepo == nil || s.taskSvc == nil {
		return
	}
	backlogID, err := findStatusIDByCategory(ctx, s.statusRepo, task.ProjectID, domain.StatusCategoryBacklog)
	if err != nil || backlogID == uuid.Nil {
		slog.Warn("triage entry: project has no backlog status, leaving task in place", "project_id", task.ProjectID, "task_id", task.ID)
		return
	}

	dueHours := s.taskSvc.TriageParkDueHours(ctx, task.ProjectID)
	due := timeNow().Add(time.Duration(dueHours) * time.Hour)

	fresh, err := s.taskRepo.GetByID(ctx, task.ID)
	if err != nil || fresh == nil {
		slog.Warn("triage entry: re-fetch of task before park failed", "task_id", task.ID, "error", err)
		return
	}
	updated := *fresh
	updated.DueDate = &due
	if err := s.taskRepo.Update(ctx, &updated); err != nil {
		slog.Warn("triage entry: failed to arm due_date on task, leaving unparked", "task_id", task.ID, "error", err)
		return
	}

	if err := s.taskSvc.MoveTask(ctx, task.ID, MoveTaskInput{StatusID: &backlogID}); err != nil {
		slog.Warn("triage entry: failed to park task to backlog", "task_id", task.ID, "error", err)
		return
	}

	now := timeNow()
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeSoftGateParked),
		SystemParams: SysParamsJSON(map[string]any{"target": userSlug, "hours": dueHours}),
		Body: fmt.Sprintf(
			"🤖 Auto: \"❓ Blocking @%s\" — soft-class gate, not raised by a human, so the card "+
				"did NOT go to triage but was parked in backlog with a `due_date` in %d h (per audit §2.3 C2 / "+
				"mid_pipeline.triage_entry_strict). A human's answer lifts the gate as usual; hard gates and "+
				"gates raised by a human still go straight to triage.",
			userSlug, dueHours,
		),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("triage entry: create system comment failed", "task_id", task.ID, "error", err)
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}

// endpointGateHintMarker identifies the system comment postEndpointGateHint writes,
// so a thread gets the hint once, not after every human comment. It is also the
// phrase the arm-time text (taskService.postAPIArmHintComment) carries.
const endpointGateHintMarker = "the gate is lifted with the button"

// endpointGateHintBody is the text a human sees when they comment on a gate that
// no comment can lift. Prefixed "🤖 Auto:" so isServiceComment never reads it as
// the gate author's words.
const endpointGateHintBody = "🤖 Auto: human_gate was raised through the API/button, not by a \"❓ Blocking\" marker — " +
	"a comment does not lift it: " + endpointGateHintMarker + " \"Clear gate\" on the card " +
	"(for an agent — clear_human_gate / DELETE /tasks/{id}/human-gate). Your comment is saved and visible to the assignee."

// scanForBlockingMarker walks every page of taskID's thread (excluding excludeID)
// and reports whether any comment carries a blocking marker, and whether the
// endpoint-gate hint was already posted. It stops early only once both are known.
func (s *commentService) scanForBlockingMarker(ctx context.Context, taskID, excludeID uuid.UUID) (foundBlocking, hintPosted bool, err error) {
	pg := pagination.Params{Page: 1, PageSize: pagination.MaxPageSize}
	pg.Normalize()
	for {
		page, listErr := s.commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{IncludeInternal: true}, pg)
		if listErr != nil {
			return false, false, listErr
		}
		if page != nil {
			for _, c := range page.Items {
				if c.ID == excludeID {
					continue
				}
				if hasBlockingMarker(c.Body) {
					// A marker means the comment path owns this gate; the hint is moot.
					return true, hintPosted, nil
				}
				if isEndpointGateHintComment(&c) {
					hintPosted = true
				}
			}
		}
		if page == nil || !page.HasMore {
			return false, hintPosted, nil
		}
		pg.Page++
	}
}

// postEndpointGateHint answers a human comment on a gate that a comment cannot
// lift. Best-effort, like every other step of the release path.
func (s *commentService) postEndpointGateHint(ctx context.Context, task *domain.Task) {
	now := timeNow()
	sysComment := &domain.Comment{
		ID:         uuid.New(),
		TaskID:     task.ID,
		AuthorID:   systemActorID,
		AuthorType: domain.ActorTypeSystem,
		SystemCode: SysCodePtr(SysCodeEndpointGateHint),
		Body:       endpointGateHintBody,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create endpoint-gate hint failed", "task_id", task.ID, "error", err)
		return
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}

// enforceTriageExit is the general server-side triage EXIT rule, complementing the
// enforceBlockingTriage ENTRY rule and the human_gate release path.
//
// Fires when a human user comments on a task that:
//  1. Is currently in triage status.
//  2. Does NOT have human_gate=true (that path is handled by releaseHumanGate).
//  3. Is not assigned to a human user (those tasks are kept in triage intentionally).
//  4. Is not delegation_level=supervised (supervised tasks need a human manual-start).
//  5. Has at least one prior REAL blocking comment in its history:
//     non-auto-generated, non-user-authored, hasBlockingMarker, and non-negated.
//
// When all conditions are met, the task is moved from triage → in_progress and a
// system comment is appended. This covers the fiddler-parked (count==3) path and
// any manually-triaged tasks that the human_gate sticky flag never touched.
func (s *commentService) enforceTriageExit(ctx context.Context, comment *domain.Comment, task *domain.Task, wsID uuid.UUID) {
	if s.taskSvc == nil || s.statusRepo == nil {
		return
	}
	if comment.AuthorType != domain.ActorTypeUser {
		return
	}
	// human_gate=true is handled by releaseHumanGate; avoid a double move.
	if task.HumanGate {
		return
	}
	// Tasks assigned to a user (workspace owner) live in triage intentionally.
	if task.AssigneeType == domain.AssigneeTypeUser {
		return
	}
	// Supervised tasks need a human manual-start signal; auto-exit would fight fiddler.
	if task.DelegationLevel == domain.DelegationLevelSupervised {
		return
	}
	// Task must currently be in triage.
	curStatus, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil || curStatus == nil || curStatus.Category != domain.StatusCategoryTriage {
		return
	}

	// Scan the most-recent comments for a REAL blocking marker.
	// Exclude: user-authored comments; auto-generated server/fiddler messages;
	// and blocking mentions that also contain a negator (cancellation signal).
	pg := pagination.Params{Page: 1, PageSize: 100, SortDir: "desc"}
	pg.Normalize()
	page, err := s.commentRepo.ListByTask(ctx, task.ID, repository.CommentFilter{IncludeInternal: true}, pg)
	if err != nil {
		slog.Warn("triage exit: ListByTask failed", "task_id", task.ID, "error", err)
		return
	}

	foundRealBlock := false
	if page != nil {
		for _, c := range page.Items {
			if c.ID == comment.ID {
				continue // skip the comment we just persisted
			}
			if c.AuthorType == domain.ActorTypeUser {
				continue // user comments are responses, not owner blocking markers
			}
			if isAutoGeneratedSystemComment(&c) {
				continue // server/fiddler auto-messages aren't real questions
			}
			if !hasBlockingMarker(c.Body) {
				continue
			}
			// A blocking mention that ASSERTS a negator is a cancellation, not a live
			// gate — scoped to text at-or-after the marker (hasNegatorInScope), not the
			// whole body: see an internal ticket, the same self-negation-by-unrelated-prose
			// defect this function shares with releaseHumanGateOnWithdrawal above.
			// One that merely QUOTES the vocabulary is still a live gate.
			if hasNegatorInScope(c.Body) {
				continue
			}
			foundRealBlock = true
			break
		}
	}
	if !foundRealBlock {
		return
	}

	// Exit: move triage → in_progress.
	inProgressID, err := findStatusIDByCategory(ctx, s.statusRepo, task.ProjectID, domain.StatusCategoryInProgress)
	if err != nil || inProgressID == uuid.Nil {
		return
	}
	if moveErr := s.taskSvc.MoveTask(ctx, task.ID, MoveTaskInput{StatusID: &inProgressID}); moveErr != nil {
		slog.Warn("triage exit: move task from triage to in_progress failed", "task_id", task.ID, "error", moveErr)
		return
	}
	if task.StatusChangedAt != nil {
		pkgmetrics.RecordTriageDwell(task.ProjectID.String(), time.Since(*task.StatusChangedAt))
	}

	now := timeNow()
	sysComment := &domain.Comment{
		ID:         uuid.New(),
		TaskID:     task.ID,
		AuthorID:   systemActorID,
		AuthorType: domain.ActorTypeSystem,
		SystemCode: SysCodePtr(SysCodeTriageExit),
		Body:       "🔄 Auto: task moved out of triage → in_progress — a human commented after the blocking request.",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("triage exit: create system comment failed", "task_id", task.ID, "error", err)
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}

	// Notify the assignee agent so it re-enters the feed on the next fiddler cycle.
	if s.agentNotifySvc != nil && task.AssigneeType == domain.AssigneeTypeAgent && task.AssigneeID != nil {
		taskSnap := s.buildTaskSnap(ctx, task)
		actorID, _ := actorctx.FromContext(ctx)
		commentBody := comment.Body
		if len(commentBody) > 500 {
			commentBody = commentBody[:500]
		}
		s.agentNotifySvc.NotifyAgent(ctx, *task.AssigneeID, AgentNotification{
			EventType:   "task.triage_exit",
			Timestamp:   now,
			WorkspaceID: wsID,
			Task:        taskSnap,
			AgentID:     *task.AssigneeID,
			ActorID:     actorID,
			ActorType:   string(domain.ActorTypeUser),
			Comment: map[string]any{
				"id":   comment.ID,
				"body": commentBody,
			},
			TaskID:    task.ID,
			ProjectID: task.ProjectID,
		})
	}
}

// completionKeywordWindowBytes bounds how far back from a blocking-marker match
// isAssigneeCompletionReport scans for a completion keyword. A handoff report
// ("Done. ❓ Blocking @owner: please close manually") states the keyword right
// before the marker; this window is generous for that shape while excluding an
// unrelated completion word used earlier in a long analytical comment.
const completionKeywordWindowBytes = 500

// completionKeywordSearchWindow returns the slice of body immediately preceding
// the first blocking-marker match, bounded to completionKeywordWindowBytes, so
// isAssigneeCompletionReport only sees text that is actually adjacent to the
// marker. Regression: an internal ticket — a comment analyzing an unrelated
// "Helsinki-миграция ... завершена" thousands of bytes before a genuinely live
// "❓ Blocking @owner" question was wrongly classified as a completion report,
// which suppressed enforceBlockingTriage before it ever reached SetHumanGate.
func completionKeywordSearchWindow(body string) string {
	// Operate wholly on the stripped body: the window must be anchored to the first
	// REAL marker, not to a quoted template that happens to appear earlier. Offsets
	// from one string can't index the other, so slice the same string we searched.
	stripped := stripQuotedSpans(body)
	loc := blockingMarkerRegex.FindStringIndex(stripped)
	if loc == nil {
		return stripped
	}
	start := loc[0] - completionKeywordWindowBytes
	if start < 0 {
		start = 0
	}
	for start > 0 && !utf8.RuneStart(stripped[start]) {
		start++
	}
	return stripped[start:loc[0]]
}

// hasImmediateNegationBefore reports whether the word directly preceding byte
// offset pos in lower — skipping whitespace, but no further — is a
// negationTokens entry. Only a word RIGHT BEFORE the match counts: this is a
// local adjacency check, not a clause-level negation parse.
func hasImmediateNegationBefore(lower string, pos int) bool {
	end := pos
	for end > 0 {
		r, size := utf8.DecodeLastRuneInString(lower[:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	if end == 0 {
		return false
	}
	start := end
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(lower[:start])
		if unicode.IsSpace(r) {
			break
		}
		start -= size
	}
	word := strings.TrimFunc(lower[start:end], func(r rune) bool {
		return !unicode.IsLetter(r) && r != '\''
	})
	return negationTokens[word]
}

// hasUnnegatedKeyword reports whether kw occurs anywhere in lower WITHOUT an
// immediately-preceding negation token. A completion keyword that only ever
// appears negated ("AC не выполнен") must not count as a completion report —
// see the live regression this closes.
func hasUnnegatedKeyword(lower, kw string) bool {
	searchFrom := 0
	for {
		rel := strings.Index(lower[searchFrom:], kw)
		if rel == -1 {
			return false
		}
		start := searchFrom + rel
		if !hasImmediateNegationBefore(lower, start) {
			return true
		}
		searchFrom = start + 1
	}
}

// isAssigneeCompletionReport returns true when the comment is authored by the
// task's own assignee AND the text immediately preceding its blocking marker
// contains at least one completion keyword that is not itself negated. Used
// to suppress the TRIAGE MOVE on progress/handoff reports that append a
// "❓ Blocking @user" marker as citation/context, without false-positiving on
// unrelated (or negated) completion words used elsewhere in a longer comment.
//
// SCOPE (2026-08-14): this heuristic must NEVER gate SetHumanGate.
// It is a keyword scan over a 500-byte window, and the canonical ask shape from
// CLAUDE-communication.md §5a — a work report, then "---", then the marker at the
// tail — puts a completion word in that window as a matter of course. Whenever it
// misfired it did not merely skip a triage move: it skipped ARMING, so the card was
// never frozen and the ask was never queued, while the comment published normally
// and the author believed the question was handed over. Two live losses, different
// agents and projects, same shape:
//
//   - an internal ticket (Bill, 10.08) — "…в незакрытые треды…" (закрыт ⊂ незакрытые);
//   - an internal ticket (Deadalus, 13.08) — "**Уже сделано** (авто-intake…)" (сделан ⊂ сделано),
//     a legitimate MIT-violation escalation that sat undelivered for 8 hours.
//
// Both are covered by TestEnforceBlockingTriage_TailMarkerAfterReport_ArmsGate.
// Two prior fixes narrowed this predicate instead of moving it — an internal ticket bounded
// the window to 500 bytes, an internal ticket/#548 added negation tokens — and each left the
// class open, because the defect is not the predicate's width but what it gates.
// Narrowing it a third time is not the fix; keeping it off the arming path is.
func isAssigneeCompletionReport(comment *domain.Comment, task *domain.Task) bool {
	if task.AssigneeID == nil {
		return false
	}
	if comment.AuthorID != *task.AssigneeID || comment.AuthorType != domain.ActorType(task.AssigneeType) {
		return false
	}
	lower := strings.ToLower(completionKeywordSearchWindow(comment.Body))
	for _, kw := range completionKeywords {
		if hasUnnegatedKeyword(lower, kw) {
			return true
		}
	}
	return false
}

// movedByGateRelease reports whether releasing the gate moved the task from its
// pre-release status INTO todo. The move itself happens inside
// taskSvc.SetHumanGate(false); this re-reads the task so the audit comment states what
// actually happened and not what was attempted. A status change to anything other than
// todo (a concurrent checkout or manual move that beat the release) is not reported as
// the gate-release move.
func (s *commentService) movedByGateRelease(ctx context.Context, taskID, prevStatusID uuid.UUID) bool {
	if s.statusRepo == nil {
		return false
	}
	after, err := s.taskSvc.GetByID(ctx, taskID)
	if err != nil || after == nil || after.StatusID == prevStatusID {
		return false
	}
	st, err := s.statusRepo.GetByID(ctx, after.StatusID)
	return err == nil && st != nil && st.Category == domain.StatusCategoryTodo
}
