package service

import (
	"context"
	"log/slog"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/presence"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// mentionRegex matches @-slug references in comment bodies.
// Slug pattern mirrors agents.slug and users.username: starts/ends with alnum, middle may contain hyphens, 2-40 chars total.
// The leading boundary allows start-of-string, whitespace, or open bracket/paren/brace.
//
// Case-insensitive (2026-09-03): `agents.slug`/`users.username` are
// stored lowercase and looked up exact-match, but a HANDLE as written in prose
// is not — "@Dana", "@Liam" are ordinary capitalized words to a human or an
// agent typing naturally, same as `blockingMarkerRegex`/`blockingMarkerClassRegex`
// below already treat their own slug/keyword text. Before this fix the character
// class was `[a-z0-9]` only, so an uppercase-led handle did not match this regex
// AT ALL — not "resolved to nobody", simply never became a candidate — and
// `extractMentionSlugs`'s `strings.ToLower` never got a chance to run. That made
// the failure invisible from both ends: `notifyMentions` only ever writes a
// delivery-outcome row for a slug it extracted, so an uppercase handle produced
// no comment_mentions row AND no `recipient_unknown` outcome row — a silent miss
// indistinguishable from "nobody was mentioned", live-measured on prod (`@Liam`
// vs `@liam` on an identical fixture, 0 delivery records vs 1). `(?i)` widens
// only the two `[a-z0-9]` character classes to `[A-Za-z0-9]`; the boundary
// anchors (`\s`, brackets, `\b`) are untouched by it.
var mentionRegex = regexp.MustCompile(`(?i)(?:^|[\s(\[{])@([a-z0-9][a-z0-9-]{0,38}[a-z0-9])\b`)

// extractMentionSlugs returns unique lowercase slugs found in body, preserving order.
func extractMentionSlugs(body string) []string {
	matches := mentionRegex.FindAllStringSubmatch(body, -1)
	seen := make(map[string]bool, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		slug := strings.ToLower(m[1])
		if !seen[slug] {
			seen[slug] = true
			out = append(out, slug)
		}
	}
	return out
}

// truncateDesc truncates a string to maxLen characters.
func truncateDesc(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

// buildTaskSnap constructs the task snapshot map used in agent notifications.
func (s *commentService) buildTaskSnap(ctx context.Context, task *domain.Task) map[string]any {
	snap := map[string]any{
		"id":            task.ID,
		"project_id":    task.ProjectID,
		"title":         task.Title,
		"priority":      string(task.Priority),
		"description":   truncateDesc(task.Description, 500),
		"assignee_id":   task.AssigneeID,
		"assignee_type": string(task.AssigneeType),
		"labels":        task.Labels,
	}
	if s.statusRepo != nil {
		if status, err := s.statusRepo.GetByID(ctx, task.StatusID); err == nil && status != nil {
			snap["status"] = map[string]any{
				"id": status.ID, "name": status.Name, "category": string(status.Category),
			}
		}
	}
	return snap
}

// notifyMentions resolves @-mentioned slugs to agents/users, persists comment_mentions rows,
// sends task.mentioned SSE to agents, and pushes WS badge-update events to users.
// On edit, only new handles are notified, except humans previously suppressed
// by housekeeping. Agent mentions keep their original per-handle deduplication.
func (s *commentService) notifyMentions(
	ctx context.Context,
	comment *domain.Comment,
	task *domain.Task,
	oldBody string,
	workspaceID uuid.UUID,
) {
	newSlugs := extractMentionSlugs(comment.Body)
	if len(newSlugs) == 0 {
		return
	}
	oldSet := make(map[string]bool)
	previousHumanMentions := make(map[uuid.UUID]bool)
	humanHistoryKnown := true
	if oldBody != "" {
		oldComment := *comment // Keep the saved author, not the editor's input.
		oldComment.Body = oldBody
		restoreHumanMentions := suppressHumanCommentNotifications(&oldComment) && !suppressHumanCommentNotifications(comment)
		if restoreHumanMentions {
			// Outcomes survive housekeeping edits. Restore only a human who
			// has never had an ordinary mention attempted on this comment.
			// An agent outcome for the same slug is not human delivery.
			humanHistoryKnown = false
			if s.deliveryRepo != nil {
				rows, err := s.deliveryRepo.ListByCommentIDs(ctx, []uuid.UUID{comment.ID})
				if err != nil {
					slog.Warn("comment mention: cannot restore human mentions on comment", "comment_id", comment.ID, "error", err)
				} else {
					humanHistoryKnown = true
					for _, row := range rows[comment.ID] {
						if row.CommentID == comment.ID && row.RecipientKind == domain.RecipientKindUser && row.RecipientID != nil {
							previousHumanMentions[*row.RecipientID] = true
						}
					}
				}
			}
		}
		for _, sl := range extractMentionSlugs(oldBody) {
			oldSet[sl] = true
		}
		diff := newSlugs[:0]
		for _, sl := range newSlugs {
			if !oldSet[sl] || restoreHumanMentions {
				diff = append(diff, sl)
			}
		}
		newSlugs = diff
		if len(newSlugs) == 0 {
			return
		}
	}

	actorID, actorType := actorctx.FromContext(ctx)
	actorName := actorctx.NameFromContext(ctx)

	commentBody := comment.Body
	if len(commentBody) > 500 {
		commentBody = commentBody[:500]
	}

	var taskSnap map[string]any
	if s.agentNotifySvc != nil {
		taskSnap = s.buildTaskSnap(ctx, task)
	}
	now := timeNow()

	// The task's status category, resolved once: it decides whether the card is
	// in the feed a mentioned agent actually polls, which is the difference
	// between a comment they will be handed and one they will never see.
	statusCategory := s.taskStatusCategory(ctx, task)
	taskInTodo := statusCategory == string(domain.StatusCategoryTodo)
	taskGated := task.HumanGate
	taskScheduled := task.StartAfter != nil && task.StartAfter.After(now)
	// On a gated card the owner of the live ask is reachable by one
	// path only — an answer from the ask's addressee. Resolved once per comment.
	var gateInfo *domain.HumanGateInfo
	if taskGated {
		if gi, gerr := s.GetHumanGateOwner(ctx, task.ID); gerr == nil {
			gateInfo = gi
		}
	}

	seenID := make(map[uuid.UUID]bool)
	var dbRows []domain.CommentMention
	// One verdict per addressed handle, recorded whether or not the handle
	// resolved. This slice is the thing that makes a failed mention visible;
	// before it existed, an unresolvable handle wrote nothing anywhere.
	outcomes := make([]domain.CommentDeliveryOutcome, 0, len(newSlugs))

	// Slugs actually named by a "❓ Blocking @slug" marker in this comment,
	// not just anywhere in the body — a person addressed by the marker itself
	// can also be reached via their task.blocking_triage subscription, not
	// only task.mentioned. Computed once: the recorded delivery outcome for
	// THAT slug must reflect the wider set of events that could actually
	// carry it, or a workspace-owner-style narrowed subscription reads as a permanent
	// "skipped" here even while enforceBlockingTriage's own Notify() call
	// (a separate code path) delivers it correctly.
	blockingSlugSet := make(map[string]bool)
	for _, sl := range blockingMarkerSlugs(comment.Body) {
		blockingSlugSet[sl] = true
	}

	for _, slug := range newSlugs {
		// Whether this handle named somebody at all. A handle that resolves to
		// nothing is the case with no trace today, so it gets its own row at
		// the bottom of the loop rather than falling off the end silently.
		resolved := false

		// Try agent lookup first.
		//
		// Deliberately does NOT `continue` past a match: an agent slug and a
		// human username live in separate namespaces that nothing keeps
		// disjoint (task f4f47938). A `continue` here used to let the agent
		// match eat the slug — @hugh always resolved to the QA agent, and the
		// person hugh@example.com was never notified and never even got a
		// recorded "skipped" row, while enforceBlockingTriage (a fully
		// independent lookup) still resolved the user and froze the card. The
		// two addressing paths do not compete for one delivery slot, so both
		// must run for the same slug — this block falls through into the user
		// lookup below on purpose.
		if s.agentSvc != nil {
			agent, err := s.agentSvc.GetBySlug(ctx, workspaceID, slug)
			if err == nil && agent != nil {
				resolved = true
			}
			if err == nil && agent != nil && !seenID[agent.ID] && !oldSet[slug] {
				seenID[agent.ID] = true
				isSelf := actorType == domain.ActorTypeAgent && agent.ID == actorID
				outcomes = append(outcomes, newOutcomeRow(comment.ID, deliveryFacts{
					Slug:            slug,
					Agent:           agent,
					SelfMention:     isSelf,
					StreamConnected: presence.IsConnected(agent.ID),
					InTaskQueue:     taskInTodo && taskAssignedToAgent(task, agent.ID),
					IsAssignee:      taskAssignedToAgent(task, agent.ID),
					StatusCategory:  statusCategory,
					Gated:           taskGated,
					GateOwnerDecision: gateInfo != nil && gateInfo.DecisionPending &&
						gateInfo.DecisionCommentID != nil && *gateInfo.DecisionCommentID == comment.ID &&
						gateInfo.OwnerAgentID != nil && *gateInfo.OwnerAgentID == agent.ID,
					Scheduled: taskScheduled,
					Presence:  agent.ComputedStatus(presence.IsConnected(agent.ID)),
				}, now))
				dbRows = append(dbRows, domain.CommentMention{
					CommentID:     comment.ID,
					MentionedID:   agent.ID,
					MentionedKind: "agent",
					MentionedSlug: slug,
					ExtractedAt:   now,
				})
				if s.agentNotifySvc != nil && !isSelf {
					s.agentNotifySvc.NotifyAgent(ctx, agent.ID, AgentNotification{
						EventType:   "task.mentioned",
						Timestamp:   now,
						WorkspaceID: workspaceID,
						Task:        taskSnap,
						AgentID:     agent.ID,
						ActorID:     actorID,
						ActorType:   string(actorType),
						ActorName:   actorName,
						Comment: map[string]any{
							"id":        comment.ID,
							"body":      commentBody,
							"author_id": comment.AuthorID,
						},
						TaskID:    task.ID,
						ProjectID: task.ProjectID,
						Payload:   map[string]any{"mentioned_slug": slug},
						// If the durable store rejects the event, the verdict
						// recorded a moment ago is no longer true. Downgrade it
						// rather than leaving a confident "delivered" standing
						// over a write that did not happen — a stale optimistic
						// record is the failure mode this whole table replaces.
						OnPersistErr: s.markDeliveryFailed(comment.ID, slug, domain.RecipientKindAgent),
					})
				}
			}
		}

		// User lookup — always attempted, not just when the agent lookup
		// missed. See the comment above the agent block for why.
		if s.userRepo != nil {
			user, err := s.userRepo.GetByUsername(ctx, workspaceID, slug)
			if err == nil && user != nil {
				resolved = true
			}
			if err == nil && user != nil && !seenID[user.ID] {
				// Housekeeping may wake an agent, but it must not create a
				// human mention, badge, subscription or channel notification.
				// Resolve first so an intentionally ignored user is not
				// misreported as an unknown handle in delivery outcomes.
				if suppressHumanCommentNotifications(comment) {
					continue
				}
				if oldSet[slug] && (!humanHistoryKnown || previousHumanMentions[user.ID]) {
					continue
				}
				isSelf := actorType == domain.ActorTypeUser && user.ID == actorID
				if !isSelf {
					// Before recording HasSubscription, so a first-time mention
					// is reflected in the very outcome row it produces — not
					// caught up on the next one.
					s.ensureMentionDelivery(ctx, workspaceID, user.ID)
				}
				relevantEvents := []string{"task.mentioned"}
				if blockingSlugSet[slug] {
					relevantEvents = append(relevantEvents, "task.blocking_triage")
				}
				outcomes = append(outcomes, newOutcomeRow(comment.ID, deliveryFacts{
					Slug:            slug,
					User:            user,
					SelfMention:     isSelf,
					HasSubscription: s.userHasSubscriptionForAnyEvent(ctx, user.ID, relevantEvents),
				}, now))
				if isSelf {
					// Recorded above as skipped/self_mention; nothing to send,
					// and no Mention-feed row for naming yourself.
					seenID[user.ID] = true
					continue
				}
				seenID[user.ID] = true
				dbRows = append(dbRows, domain.CommentMention{
					CommentID:     comment.ID,
					MentionedID:   user.ID,
					MentionedKind: "user",
					MentionedSlug: slug,
					ExtractedAt:   now,
				})
				if s.wsPublisher != nil {
					channel := "ws:user:" + user.ID.String()
					_ = s.wsPublisher.Publish(ctx, channel, map[string]any{
						"event":        "mention.badge",
						"workspace_id": workspaceID,
						"task_id":      task.ID,
						"comment_id":   comment.ID,
					})
				}

				// Hand the mention to the notification service as well, so it
				// reaches the channels the mentioned person actually subscribed
				// to — in-app, browser push, email, Telegram.
				//
				// The WS badge above is not a notification: it only lands if
				// that user has the app open at the instant the comment is
				// written, and it is discarded otherwise. Until this dispatch
				// existed, "task.mentioned" was emitted solely to agents via
				// AgentNotifyService, so the "When someone @mentions you"
				// toggle the settings page offers a human could be switched on
				// and would never produce anything on any channel — an
				// advertised subscription with no publisher behind it.
				//
				// TargetUserID is what keeps a mention private to the person
				// mentioned: dispatch delivers a targeted event only to that
				// user's own preference rows, so a comment naming one member
				// is not fanned out to everyone in the workspace who happens
				// to subscribe to task.mentioned.
				s.notifyUserMention(ctx, comment, task, workspaceID, user.ID, actorName)
			}
		}

		if !resolved {
			// The expensive silent case: the comment is published, the handle
			// is highlighted in the rendered body, and it addresses nobody.
			// Until this row, that was indistinguishable from the handle never
			// having been written — a lookup that records only its successes
			// cannot tell "nobody asked" from "every ask missed".
			outcomes = append(outcomes, newOutcomeRow(comment.ID, deliveryFacts{
				Slug: slug,
			}, now))
		}
	}

	if s.mentionRepo != nil && len(dbRows) > 0 {
		_ = s.mentionRepo.InsertBatch(ctx, dbRows)
	}
	if s.deliveryRepo != nil && len(outcomes) > 0 {
		if err := s.deliveryRepo.InsertBatch(ctx, outcomes); err != nil {
			slog.Warn("comment delivery: failed to record delivery outcomes", "comment_id", comment.ID, "error", err)
		}
	}
}

// markDeliveryFailed returns the callback that downgrades one recorded verdict
// to failed when the durable event write errors.
//
// Returns nil when there is no repository to write to, which is what keeps the
// notification payload free of a closure that would do nothing — and keeps the
// hook's own "is it set" check meaningful.
//
// kind is fixed to the caller's recipient, not re-derived here: this hook is
// only ever attached to the agent-notify path (see the call site below), so
// it always downgrades the agent-kind row — never the user row a colliding
// slug may also carry for the same comment_id + slug.
func (s *commentService) markDeliveryFailed(commentID uuid.UUID, slug, kind string) func(error) {
	if s.deliveryRepo == nil {
		return nil
	}
	repo := s.deliveryRepo
	return func(persistErr error) {
		// Deliberately a fresh background context: this runs inside dispatch's
		// own goroutine, long after the request that created the comment has
		// returned and its context has been cancelled. Reusing that context
		// would make the downgrade fail exactly when it is needed.
		if err := repo.MarkFailed(context.Background(), commentID, slug, kind, domain.ReasonEventPersistFailed); err != nil {
			slog.Warn("comment delivery: could not downgrade delivery outcome to failed",
				"comment_id", commentID,
				"slug", slug,
				"kind", kind,
				"persist_error", persistErr,
				"error", err,
			)
		}
	}
}

// taskIsInTodoCategory reports whether the task currently sits in a
// todo-category status — i.e. whether it is in the feed an assigned agent
// polls via GET /agents/me/tasks?status_category=todo.
//
// Fails CLOSED: if the status cannot be read, the answer is "not in the
// queue". The alternative would let an unreadable status render as a
// confident "delivered", which is the shape of error this record exists to
// eliminate — an unknown must never be reported as a reassurance.
func (s *commentService) taskIsInTodoCategory(ctx context.Context, task *domain.Task) bool {
	return s.taskStatusCategory(ctx, task) == string(domain.StatusCategoryTodo)
}

// taskStatusCategory returns the task's status category, or "" when it cannot
// be read — which every caller treats as "not todo" (fail closed, as above).
func (s *commentService) taskStatusCategory(ctx context.Context, task *domain.Task) string {
	if s.statusRepo == nil || task == nil {
		return ""
	}
	status, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil || status == nil {
		return ""
	}
	return string(status.Category)
}

// taskAssignedToAgent reports whether the task's assignee is this agent.
func taskAssignedToAgent(task *domain.Task, agentID uuid.UUID) bool {
	return task.AssigneeType == domain.AssigneeTypeAgent &&
		task.AssigneeID != nil && *task.AssigneeID == agentID
}

// userHasMentionSubscription reports whether the mentioned person has any
// notification preference row that could carry a plain task.mentioned event.
// Kept as its own named entry point (rather than inlining the single-event
// call below) because it is exercised directly by
// TestUserHasMentionSubscription_FailsClosedWithoutANotifyService.
func (s *commentService) userHasMentionSubscription(ctx context.Context, userID uuid.UUID) bool {
	return s.userHasSubscriptionForAnyEvent(ctx, userID, []string{"task.mentioned"})
}

// userHasSubscriptionForAnyEvent reports whether the mentioned person has any
// enabled notification preference row that lists at least one of wantEvents.
//
// Generalized from a task.mentioned-only check (found by an
// independent verifier 2026-09-06): a comment's own recorded delivery outcome
// — the field agents actually look at to tell whether an @-mention landed —
// used to hardcode task.mentioned regardless of what the comment actually
// asked for. Once a person's subscription is scoped to task.blocking_triage
// only (e.g. a user's "только блокеры" narrowing), every future
// "❓ Blocking @owner" comment recorded outcome=skipped/no_subscription in
// this field even though enforceBlockingTriage's own Notify() call — a
// completely separate code path — delivered it correctly. A false "skipped"
// here is exactly the failure mode this whole notification-delivery task
// exists to kill, just inverted: agents would read the comment's own visible
// delivery field and wrongly conclude the ask never reached anyone.
//
// Fails CLOSED for the same reason as the other checks in this file, with one
// extra consideration: a person who has never opened notification settings
// has no preference row at all, and dispatch then produces nothing on any
// channel without erroring. That is the state this answer is mostly
// reporting, and calling it "subscribed" because the lookup failed would hide
// precisely it.
func (s *commentService) userHasSubscriptionForAnyEvent(ctx context.Context, userID uuid.UUID, wantEvents []string) bool {
	if s.notifySvc == nil {
		return false
	}
	prefs, err := s.notifySvc.GetPreferences(ctx, userID)
	if err != nil {
		return false
	}
	// The same three conditions dispatch applies, in the same order: a row
	// belonging to this user, enabled, and listing one of these events.
	// Re-deriving the gate loosely here would produce a report that disagrees
	// with the code it is reporting on, which is worse than no report.
	for i := range prefs {
		p := prefs[i]
		if p.UserID == nil || *p.UserID != userID {
			continue
		}
		if !p.IsEnabled {
			continue
		}
		for _, ev := range p.Events {
			for _, want := range wantEvents {
				if ev == want {
					return true
				}
			}
		}
	}
	return false
}

// mentionEmailChannel is the notification_preferences channel ensureMentionDelivery
// provisions. Email, not the in-app bell document_watch_service.go uses for
// Watch: a person with no preference row at all also has no app open and no
// Telegram bot bound, and email is the one channel that still reaches them.
const mentionEmailChannel = "email"

// ensureMentionDelivery gives a person who has never configured notification
// preferences somewhere for an @-mention to actually arrive, instead of
// silently recording them as delivered-or-skipped while every channel stays
// empty either way. Root cause measured on prod 2026-08-23:
// notification_preferences had rows for none of the humans being @-mentioned
// in "❓ Blocking" comments, so every one of them landed as skipped/
// no_subscription regardless of how the mention itself was handled.
//
// Deliberately narrow, mirroring documentWatchService.ensureInAppDelivery:
//   - only the email channel. Being mentioned is not consent to be pushed to
//     or messaged on Telegram — those need an explicit opt-in same as today.
//   - only for a person with NO existing email-channel row at all. An
//     existing row — enabled or not, whatever events it lists — reflects a
//     configuration someone already made and must not be silently widened.
//
// This used to union task.mentioned into whatever an existing email row
// already carried, on the theory that only an explicit disable should be
// respected. That broke within hours of a user narrowing his own row to
// {task.blocking_triage} only (2026-09-02 decision, "только блокеры",
// an internal ticket): the very next plain @-mention silently re-added
// task.mentioned to his row, because the row existed but didn't cover it —
// exactly the case the union branch was written to handle. There is no way
// to tell "never configured" apart from "deliberately narrowed" from the
// array alone, so the row's mere existence is now what's respected — same
// direction as the disabled-row case just below, generalized to any prior
// configuration rather than only an explicit off. Being named is a strong
// signal for someone who has configured NOTHING; it is not a license to
// override someone who has.
//
// Runs only for being addressed directly — @-mentioned by name — never for
// merely having commented on the same task.
//
// Best-effort by construction — a mention that was recorded must not be
// rolled back because the preference row could not be provisioned.
func (s *commentService) ensureMentionDelivery(ctx context.Context, workspaceID, userID uuid.UUID) {
	if s.notifySvc == nil {
		return
	}
	prefs, err := s.notifySvc.GetPreferences(ctx, userID)
	if err != nil {
		slog.Warn("comment mention: notification preferences unreadable, email delivery unconfirmed",
			"user_id", userID,
			"workspace_id", workspaceID,
			"error", err,
		)
		return
	}

	var email *domain.NotificationPreference
	for i := range prefs {
		p := &prefs[i]
		if p.UserID == nil || *p.UserID != userID || p.WorkspaceID != workspaceID {
			continue
		}
		// Any enabled channel that already carries task.mentioned is enough —
		// someone already reachable by Telegram does not also need email.
		if p.IsEnabled && coversAll(p.Events, []string{"task.mentioned"}) {
			return
		}
		if p.Channel == mentionEmailChannel {
			email = p
		}
	}

	if email != nil {
		if !email.IsEnabled {
			slog.Info("comment mention: email notifications disabled for user", "user_id", userID, "workspace_id", workspaceID)
		} else {
			slog.Info("comment mention: existing email preference does not cover task.mentioned",
				"user_id", userID,
				"workspace_id", workspaceID,
				"events", []string(email.Events),
			)
		}
		return
	}

	pref := &domain.NotificationPreference{
		WorkspaceID: workspaceID,
		UserID:      &userID,
		Channel:     mentionEmailChannel,
		Events:      []string{"task.mentioned"},
		IsEnabled:   true,
	}
	if _, err := s.notifySvc.UpsertPreferences(ctx, pref); err != nil {
		slog.Warn("comment mention: email channel could not be provisioned",
			"user_id", userID,
			"workspace_id", workspaceID,
			"error", err,
		)
	}
}

// notifyUserMention dispatches the "task.mentioned" notification event for one
// @-mentioned human, so the mention reaches whichever channels that person
// subscribed to rather than only the live WebSocket badge.
//
// Targeted at the mentioned user via TargetUserID: dispatch's personal-event
// rule then restricts delivery to that user's own preference rows. Without it,
// a mention would be broadcast to every task.mentioned subscriber in the
// workspace — which, since the body carries the comment text, would turn one
// person being named into a workspace-wide disclosure.
//
// Best-effort, like every other notify call on this path: a comment is never
// failed because of what could not be announced about it.
func (s *commentService) notifyUserMention(
	ctx context.Context,
	comment *domain.Comment,
	task *domain.Task,
	workspaceID, mentionedUserID uuid.UUID,
	actorName string,
) {
	if s.notifySvc == nil {
		return
	}

	body := comment.Body
	if len(body) > 200 {
		body = body[:200]
	}

	title := "You were mentioned on: " + task.Title
	mentionCode := "notif.task.mentioned_anon"
	if actorName != "" {
		title = actorName + " mentioned you on: " + task.Title
		mentionCode = "notif.task.mentioned"
	}

	taskIDCopy := task.ID
	projIDCopy := task.ProjectID
	mentionedCopy := mentionedUserID

	s.notifySvc.Notify(ctx, domain.NotificationEvent{
		WorkspaceID:   workspaceID,
		TaskID:        &taskIDCopy,
		ProjectID:     &projIDCopy,
		TargetUserID:  &mentionedCopy,
		EventType:     "task.mentioned",
		Title:         title,
		Body:          body,
		MessageCode:   mentionCode,
		MessageParams: map[string]any{"task": task.Title, "actor": actorName},
		Labels:        []string(task.Labels),
		Metadata: map[string]any{
			"task_id":    task.ID,
			"task_title": task.Title,
			"project_id": task.ProjectID,
			"comment_id": comment.ID,
		},
	})
}

// firstResolvedUserSlug returns the first slug in candidates that resolves to a human
// user in the workspace, or "" if none do. Agent, typo'd, or unregistered slugs return
// (nil, nil) from GetByUsername and are skipped.
func (s *commentService) firstResolvedUserSlug(ctx context.Context, wsID uuid.UUID, candidates []string) string {
	for _, slug := range candidates {
		// A slug that names a workspace agent is an agent address (WAIT decision:@hugh),
		// never a human gate, even when a same-named login exists (hugh, ralph —
		// an internal ticket). A human owner with such a slug is addressed via a distinct handle.
		if s.agentSvc != nil {
			if agent, err := s.agentSvc.GetBySlug(ctx, wsID, slug); err == nil && agent != nil {
				continue
			}
		}
		if user, err := s.userRepo.GetByUsername(ctx, wsID, slug); err == nil && user != nil {
			return slug
		}
	}
	return ""
}
