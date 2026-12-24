package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// systemActorID is the author_id used for system-generated comments. uuid.Nil is safe:
// comments.author_id is NOT NULL but carries no foreign key, and the author_name SELECT
// resolves system comments to NULL (rendered as "System" in the UI) regardless of value.
var systemActorID = uuid.Nil

// autoMarkerSubstrings marks a comment as automation-generated (server or fiddler).
// Such comments must NOT be treated as real "❓ Blocking @user" gates even if they
// incidentally match the blocking marker regex.
var autoMarkerSubstrings = []string{
	"🤖 auto:", "🤖 auto:",
	"[fiddler]",
	"переведена в triage", "moving to triage",
}

// rawArmMarkerSubstring identifies the system comment task_handler.go's Update
// handler posts whenever human_gate transitions false→true via a raw PATCH or
// UI request — i.e. NOT through a "❓ Blocking @user" comment marker.
//
// (follow-up to an internal ticket): releaseHumanGateOnWithdrawal grants
// an instant, zero-gap self-clear whenever the withdrawing agent is the ask's
// soleMarkerAuthor (the only agent to have EVER posted a marker on this
// thread). That is correct when the marker is what raised the ask. But a gate
// armed via PATCH/UI has NO marker in the thread at all — so a bystander who
// posts their own marker and immediately negates it also satisfies
// soleMarkerAuthor trivially (there is still only one marker author ever),
// and the two scenarios are byte-identical in the comment log. This system
// comment is the only trace the raw arm leaves; its presence, chronologically
// at-or-before the live marker, is what lets releaseHumanGateOnWithdrawal
// tell "this marker raised the ask" apart from "this marker was fabricated
// onto an already-armed gate".
const rawArmMarkerSubstring = "human_gate взведён напрямую"

// triageExitNegators are lower-cased substrings that, when present in a blocking comment,
// indicate the block was cancelled — so the comment is NOT a live gate.
//
// Extended 2026-08-24: the
// vocabulary was Russian-only apart from "resolved"/"async",
// which read as process jargon rather than general negation. A genuine
// withdrawal written in English ("Retracting the gate marker... not as a
// second independent ask... nothing further needed here") matched none of
// it and no-opped silently — same shape as the language gap already closed
// for blockerStillOpenMarkers ("still blocked") and askWords/repeatPingWords
// (already bilingual) two sections down, just never carried over to this
// list. CLAUDE.md asks agents to write task comments in Russian, but the
// mechanism should not depend on that policy being followed to fail safely.
var triageExitNegators = []string{
	"не нужен", "не нужно", "не требуется",
	"снят", "снято",
	"resolved", "async",
	"разблок", "уже ответил", "ответил в коммент",
	"not needed", "not required", "no longer needed",
	"withdrawn", "withdrawing", "retracting",
	"unblocked",
}

// hasNegatorInScope reports whether body carries a triageExitNegators substring,
// scoped by negatorScope: text at-or-after the comment's OWN blocking marker
// (the LAST one, if several) — or, when the body carries NO marker, the body's
// OWN LAST PARAGRAPH. Never text that only precedes either boundary.
//
// READ THAT SECOND HALF BEFORE THE HISTORY BELOW. The marker-less case is the
// ordinary shape of a real withdrawal, and the scope there is the last
// paragraph — NOT the whole body. An earlier revision of this comment said
// "the whole body is used", and the paragraph that superseded it
// (four paragraphs down) was easy to stop short of: an agent whose withdrawal
// silently failed came here to find out why, read the older sentence as
// current, and concluded the mechanism agreed with them. Measured live
// 2026-08-20 on an internal ticket (prod-sha a635137, Bill): three withdrawals by the
// marker's own owner, clearable_by_owner=true — a detailed one with the
// negator in its heading and a two-paragraph one with the negator FIRST both
// no-opped; the same words as a single line cleared the gate instantly. The
// superseded sentence is kept below, marked, because the reasoning that
// produced it is still the reasoning behind the marker case — but it no
// longer describes the marker-less one. Filed as an internal ticket.
//
// Fixed 2026-07-30 (live incident, found by Robin):
// a whole-body strings.Contains search let a comment self-negate its OWN marker
// via unrelated prose. Robin's comment raised a fresh "❓ Blocking @owner" as its
// final line, but earlier paragraphs discussed a DIFFERENT, already-resolved ask
// using the word "снят" — a whole-body scan found that substring and treated the
// brand-new marker as pre-cancelled, silently handing ownership of the live ask
// to whoever's marker preceded it. A marker is conventionally the operative ask
// of a comment; analysis before it is context, not itself the thing negated —
// so only text from the marker onward is searched. [SUPERSEDED by an internal ticket,
// below — this revision continued: "A comment with no marker at all (the
// ordinary shape of a real withdrawal — a separate later comment with nothing
// else in it) has no scope to restrict, so the whole body is used." That has
// NOT been true since 2026-07-30; a marker-less body is scoped to its last
// paragraph.]
//
// Extended 2026-07-30: the body is first
// passed through stripQuotedSpans, so only text the comment ASSERTS is searched —
// never a negator it merely QUOTES in inline code, a fenced block or a blockquote.
// Marker-scoping alone does not cover this: the comment that disarmed a live gate
// carried NO marker (it was a markerless post-mortem), so its scope was the whole
// body and its backticked `не нужен` counted. Scoping answers "which ask is this
// about"; stripping answers "is this an assertion or a citation". Both are needed.
//
// Extended again 2026-07-30 (live incident, Bill):
// the "no marker → whole body" fallback above assumed a real withdrawal is always
// a short, dedicated comment with "nothing else in it" — but Bill's genuine status
// update was a ~90-line multi-section report that, in an EARLIER section, revised
// away one framing of the SAME still-live ask ("не нужен") and, in another, said a
// completely unrelated product line was "снят" (dropped from scope) — while the
// comment's own LAST paragraph reaffirmed the ask as the sole remaining option.
// A whole-body scan cannot tell "superseded earlier in this body" from "actually
// withdrawn"; mirroring the marker-scoping precedent above (only the LAST relevant
// unit counts, never an earlier one), a marker-less body is now scoped to its own
// last paragraph — the comment's final say, which is the closest marker-less
// equivalent of "at-or-after the marker".
//
// Also switched from strings.Contains to containsNegatorWholeWord: the same real
// comment contained "мне нужно" (ordinary "what I need"), which Contains matched
// as the negator "не нужно" purely because "мне" ends in "не" — a plain substring
// hit spanning two unrelated words. Go's \b is ASCII-only (RE2's \w excludes every
// Cyrillic letter), so a regexp anchor would not have caught this; the whole-word
// check below inspects the actual rune on each side instead.
//
// Search and slice the SAME stripped string — offsets taken from the raw body
// cannot index the stripped one, and mixing them would cut at a meaningless byte.
// blockerStillOpenMarkers are whole-word/phrase assertions that the blocker
// itself is still live. Present anywhere in a negator scope, they override
// any triageExitNegators match found in the same scope — a comment cannot
// simultaneously say "the blocker is not closed" and have that same body
// read as a withdrawal of the ask. See an internal ticket / live case an internal ticket.
var blockerStillOpenMarkers = []string{
	"не закрыт", "не забыт", "still blocked",
}

// explicitNonWithdrawalMarkers are phrases that assert, ANYWHERE in the
// stripped body, that a gate/marker/blocker is explicitly staying up. Present
// anywhere, they override any triageExitNegators match found in negatorScope —
// the same kind of override blockerStillOpenMarkers applies, but checked over
// the WHOLE body rather than just the negator's own scope, because the
// refusal is typically stated in an EARLIER paragraph than the one
// negatorScope reads.
//
// Added 2026-09-08 (found by Bill).
// Robin's comment on the incident's `❓ Blocking @owner` card said, second
// paragraph: "Gate `❓ Blocking @owner` stays as-is; not withdrawing it." —
// then, in its own LAST (and therefore only-scoped) paragraph, reported on
// three OTHER cards: "…no action needed there." negatorScope for a
// marker-less body is the last paragraph only (see an internal ticket above), so the
// explicit refusal one paragraph up was never read, "no action needed"
// matched "not needed" in triageExitNegators, and the still-live incident
// gate was released a second after the author had just reaffirmed it in the
// same breath. blockerStillOpenMarkers does not cover this: it is scoped to
// the SAME negatorScope as the negator it vetoes, and here the two phrases
// are in different paragraphs by construction — the veto must read past the
// scope boundary that everything else in this file deliberately narrows to.
var explicitNonWithdrawalMarkers = []string{
	"not withdrawing", "не отзываю", "не снимаю",
	"stays as-is", "остаётся в силе", "гейт остаётся", "маркер остаётся",
	"оставляю гейт", "оставляю маркер",
}

// repeatPingWords / askWords: see isRepeatPingNegation.
var repeatPingWords = []string{"повторный", "повторно", "дублир", "repeat", "duplicate"}

var askWords = []string{"ask", "пинг", "вопрос", "ping", "question"}

type commentService struct {
	commentRepo    repository.CommentRepository
	taskRepo       repository.TaskRepository
	activityRepo   repository.ActivityLogRepository
	agentNotifySvc AgentNotifyService
	agentSvc       AgentService
	notifySvc      NotificationService
	statusRepo     repository.TaskStatusRepository
	projectRepo    repository.ProjectRepository
	workspaceRepo  repository.WorkspaceRepository
	extRefRepo     repository.TaskExternalRefRepository
	ctxCacheInv    ContextCacheInvalidator
	userRepo       repository.UserRepository
	mentionRepo    repository.CommentMentionRepository
	deliveryRepo   repository.CommentDeliveryOutcomeRepository
	wsPublisher    WSPublisher
	taskSvc        TaskService
	hgdRepo        repository.HumanGateDecisionRepository
	rulesSvc       RulesService
	depRepo        repository.TaskDependencyRepository
	followUpRoots  repository.ClosedFollowUpRootRepository
	// followUpPending parks a finding whose delivery failed on a read/write
	// error instead of letting it vanish: the reconcile job
	// re-delivers from this queue. nil in non-server builds — delivery then
	// keeps P1's logged-return behavior rather than queueing.
	followUpPending repository.ClosedFollowUpPendingRepository
	// webhookSvc carries the public comment.created event to webhook receivers
	// and extension subscriptions; nil disables it.
	webhookSvc WebhookService
	// textGateOff disables the comment-text gate door (COMMENT_TEXT_GATE_PARSING
	// =off): no arming from a "❓ Blocking" marker, no release by a human reply
	// or a negator word, no triage exit keyed on an old marker. The zero value
	// keeps today's parsing on.
	textGateOff bool
}

// CommentServiceOption configures optional dependencies for CommentService.
type CommentServiceOption func(*commentService)

// WithCommentTextGateParsing turns the comment-text gate door on or off.
// Off leaves set_human_gate / clear_human_gate as the only way to arm or clear
// human_gate.
func WithCommentTextGateParsing(enabled bool) CommentServiceOption {
	return func(s *commentService) { s.textGateOff = !enabled }
}

// WithCommentWebhookService makes a created comment dispatch comment.created.
func WithCommentWebhookService(ws WebhookService) CommentServiceOption {
	return func(s *commentService) { s.webhookSvc = ws }
}

// WithCommentAgentNotify sets the agent notification service on the comment service.
func WithCommentAgentNotify(ans AgentNotifyService) CommentServiceOption {
	return func(s *commentService) { s.agentNotifySvc = ans }
}

// WithCommentAgentService sets the agent service used to resolve @-mention slugs.
func WithCommentAgentService(as AgentService) CommentServiceOption {
	return func(s *commentService) { s.agentSvc = as }
}

// WithCommentUserRepo sets the user repository used to resolve @username mentions.
func WithCommentUserRepo(r repository.UserRepository) CommentServiceOption {
	return func(s *commentService) { s.userRepo = r }
}

// WithCommentMentionRepo sets the mention repository for persisting comment_mentions rows.
func WithCommentMentionRepo(r repository.CommentMentionRepository) CommentServiceOption {
	return func(s *commentService) { s.mentionRepo = r }
}

// WithCommentDeliveryOutcomeRepo sets the repository that records, for every
// @-addressed handle on a comment, whether it reached anybody and why.
//
// Optional like every other dependency here: when it is nil the delivery
// record is simply not written, and mentions behave exactly as they did
// before. Nothing on the comment path is failed because the verdict about it
// could not be stored.
func WithCommentDeliveryOutcomeRepo(r repository.CommentDeliveryOutcomeRepository) CommentServiceOption {
	return func(s *commentService) { s.deliveryRepo = r }
}

// WithCommentWSPublisher sets the WS publisher used to push badge-update events to users.
func WithCommentWSPublisher(p WSPublisher) CommentServiceOption {
	return func(s *commentService) { s.wsPublisher = p }
}

// WithCommentStatusRepo sets the status repo for building task snapshots.
func WithCommentStatusRepo(r repository.TaskStatusRepository) CommentServiceOption {
	return func(s *commentService) { s.statusRepo = r }
}

// WithCommentProjectRepo sets the project repo for resolving workspace_id.
func WithCommentProjectRepo(r repository.ProjectRepository) CommentServiceOption {
	return func(s *commentService) { s.projectRepo = r }
}

// WithCommentWorkspaceRepo resolves the workspace slug that names the live WS
// channel (ws:<slug>) a created comment is announced on.
func WithCommentWorkspaceRepo(r repository.WorkspaceRepository) CommentServiceOption {
	return func(s *commentService) { s.workspaceRepo = r }
}

// WithCommentContextCacheInvalidator sets an optional cache invalidator that is
// called after every comment mutation so the parent task's context cache is evicted.
func WithCommentContextCacheInvalidator(inv ContextCacheInvalidator) CommentServiceOption {
	return func(s *commentService) { s.ctxCacheInv = inv }
}

// WithCommentNotificationService sets the notification service for dispatching
// in-app notifications to workspace users when a new comment is created.
func WithCommentNotificationService(ns NotificationService) CommentServiceOption {
	return func(s *commentService) { s.notifySvc = ns }
}

// WithCommentTaskService injects the task service used to auto-move a task to triage
// when a "❓ Blocking @user" marker targeting a human is detected in a comment
// (server-side enforcement of workspace human-gate policy). Optional — if unset, the
// enforcement step is skipped entirely.
func WithCommentTaskService(ts TaskService) CommentServiceOption {
	return func(s *commentService) { s.taskSvc = ts }
}

// WithCommentRulesService supplies the team directory / assignment rules used to confirm
// that a decision comes from the project's lead. Nil refuses the lead path.
func WithCommentRulesService(r RulesService) CommentServiceOption {
	return func(s *commentService) { s.rulesSvc = r }
}

// WithHumanGateDecisionRepo injects the repository backing the third
// human_gate exit — "decision recorded" (contract
// docs/human-gate-decision-recorded.md). Optional — if unset,
// RecordHumanGateDecision/RevokeHumanGateDecision return an error and
// enforceBlockingTriage's repeat-check is skipped (arms as before this
// feature existed).
func WithHumanGateDecisionRepo(repo repository.HumanGateDecisionRepository) CommentServiceOption {
	return func(s *commentService) { s.hgdRepo = repo }
}

// WithCommentExternalRefRepo lets task.gate.decided carry the card's external
// binding (external_ref / external_hash), so the external side can tie the answer
// to the exact request it pinned.
func WithCommentExternalRefRepo(repo repository.TaskExternalRefRepository) CommentServiceOption {
	return func(s *commentService) { s.extRefRepo = repo }
}

// WithCommentDependencyRepo injects the task-dependency repository, used by the
// closed-card follow-up mechanism (comment_closed_task_followup.go) to link the
// follow-up card back to the closed one with a relates_to edge. Optional:
// unset, follow-up cards are still created, just unlinked.
func WithCommentDependencyRepo(repo repository.TaskDependencyRepository) CommentServiceOption {
	return func(s *commentService) { s.depRepo = repo }
}

// WithClosedFollowUpRootRepo injects the persistent finding-identity store the
// closed-card follow-up mechanism keys its dedup on: one
// (source card, finding) pair → one root for the pair's whole life, closed
// repeats reopen that root instead of opening a second card. Optional only so
// non-server builds compile: unset, the whole mechanism is off — without the
// identity store there is no honest dedup left (the old label-scan absorbed
// DIFFERENT findings into one open root, which the approved contract forbids).
func WithClosedFollowUpRootRepo(repo repository.ClosedFollowUpRootRepository) CommentServiceOption {
	return func(s *commentService) { s.followUpRoots = repo }
}

// WithClosedFollowUpPendingRepo injects the pending-delivery queue of the
// closed-card follow-up mechanism: a finding whose root search
// hit a read error is parked there for the 5-minute reconcile job — visible
// pending row, visible system comment, no silent fail-open. Optional for the
// same compile-compat reason as the roots repo; unset, a failed delivery is
// logged and dropped exactly as before this queue existed.
func WithClosedFollowUpPendingRepo(repo repository.ClosedFollowUpPendingRepository) CommentServiceOption {
	return func(s *commentService) { s.followUpPending = repo }
}

// NewCommentService returns a new CommentService backed by the given repositories.
func NewCommentService(
	commentRepo repository.CommentRepository,
	taskRepo repository.TaskRepository,
	activityRepo repository.ActivityLogRepository,
	opts ...CommentServiceOption,
) CommentService {
	s := &commentService{
		commentRepo:  commentRepo,
		taskRepo:     taskRepo,
		activityRepo: activityRepo,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// maxCommentMetadataBytes caps comment.metadata. The field is a label ("which automation
// posted this, was it an auto-nudge"), not a payload store — 4 KiB is far above any
// legitimate tag set and keeps a JSONB column from becoming an accidental blob dump.
const maxCommentMetadataBytes = 4096

// validateCommentMetadata rejects anything that is not a JSON object, loudly.
//
// Absent/null metadata is legal and means "no metadata" — that is the common case and not
// an error. Anything present but not an object (array, string, number, bool, malformed
// JSON) is refused with 4xx naming the actual shape received.
//
// The refusal is the point. The defect this replaces was not that metadata
// was rejected but that it was accepted-and-discarded: the API answered 201 and returned
// `{}`, so a caller could not distinguish "stored" from "thrown away", and neither could
// the detectors reading the field months later. A caller that sends the wrong shape must
// find out from the response, not from a filter that silently never matches.
//
// This validates SHAPE, not provenance. metadata.source is self-declared by whoever posts
// the comment and is not authenticated — it is a cooperative label for distinguishing
// automation from human activity, and must not be treated as proof of origin by anything
// making a security or trust decision.
func validateCommentMetadata(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}

	if len(raw) > maxCommentMetadataBytes {
		return apierror.ValidationError(map[string]string{
			"metadata": fmt.Sprintf("metadata must be at most %d bytes, got %d", maxCommentMetadataBytes, len(raw)),
		})
	}

	var probe any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return apierror.ValidationError(map[string]string{
			"metadata": "metadata must be a valid JSON object: " + err.Error(),
		})
	}

	if _, ok := probe.(map[string]any); !ok {
		return apierror.ValidationError(map[string]string{
			"metadata": fmt.Sprintf("metadata must be a JSON object, got %s", jsonKindName(probe)),
		})
	}

	return nil
}

// jsonKindName names the JSON type of a decoded value for error messages, so a rejected
// caller is told what it actually sent rather than just that something was wrong.
//
// There is deliberately no `case nil`: a bare `null` returns early from
// validateCommentMetadata as legal-and-absent, so nil cannot reach here. The default is
// the only fallback and exists for a value encoding/json does not currently produce when
// decoding into `any` — it is unreachable today rather than a path worth pretending is
// live with its own branch.
func jsonKindName(v any) string {
	switch v.(type) {
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	default:
		return "non-object value"
	}
}

// Create validates and persists a new comment.
// It checks that the task exists, the body is not empty, and if a parent comment
// is specified, the parent exists and belongs to the same task.
func (s *commentService) Create(ctx context.Context, comment *domain.Comment) error {
	if strings.TrimSpace(comment.Body) == "" {
		return apierror.ValidationError(map[string]string{
			"body": "body is required",
		})
	}

	if err := validateCommentMetadata(comment.Metadata); err != nil {
		return err
	}

	// Validate the task exists.
	task, err := s.taskRepo.GetByID(ctx, comment.TaskID)
	if err != nil {
		return err
	}
	if task == nil {
		return apierror.NotFound("Task")
	}

	// Validate parent comment if provided.
	if comment.ParentCommentID != nil {
		parent, err := s.commentRepo.GetByID(ctx, *comment.ParentCommentID)
		if err != nil {
			return err
		}
		if parent == nil {
			return apierror.NotFound("ParentComment")
		}
		if parent.TaskID != comment.TaskID {
			return apierror.BadRequest("parent comment does not belong to the same task")
		}
	}

	// Resolve workspace ID once — needed below by the mention-handoff gate
	// (must run BEFORE the comment is persisted, not just before it is
	// notified) and again afterwards for agent/user notification.
	var wsID uuid.UUID
	if s.projectRepo != nil {
		if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
			wsID = proj.WorkspaceID
		}
	}

	// metadata.wakes=false marks a note (typed outcomes §4.5): it is written
	// and shown, but creates no mention or handoff delivery, wakes no assignee
	// and opens no closed-card follow-up. Its @-handles are plain text, so the
	// handoff gate below has nothing to protect.
	wakes := domain.CommentWakes(comment.Metadata)

	// Mention-handoff gate (audit §3.1): refuse to persist a
	// comment that @-mentions a fiddler-driven agent lane with no real path
	// for them to see it. Must run before commentRepo.Create — the whole
	// point is that the dead-letter comment never gets written, not merely
	// that it goes un-notified.
	if wakes {
		if err := s.enforceMentionHandoffGate(ctx, comment, task, wsID); err != nil {
			return err
		}
	}

	if comment.ID == uuid.Nil {
		comment.ID = uuid.New()
	}

	now := timeNow()
	comment.CreatedAt = now
	comment.UpdatedAt = now

	if err := s.commentRepo.Create(ctx, comment); err != nil {
		return err
	}
	// Re-fetch so the returned comment includes the computed author_name.
	if enriched, err2 := s.commentRepo.GetByID(ctx, comment.ID); err2 == nil && enriched != nil {
		*comment = *enriched
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, comment.TaskID)
	}

	// Public event comment.created. Internal notes stay inside the workspace.
	if s.webhookSvc != nil && wsID != uuid.Nil && !comment.IsInternal {
		go s.webhookSvc.Dispatch(ctx, wsID, "comment.created", map[string]interface{}{
			"comment_id": comment.ID,
			"task_id":    comment.TaskID,
			"project_id": task.ProjectID,
			"author_id":  comment.AuthorID,
		})
	}
	s.publishCommentCreatedLive(ctx, comment, task, wsID)

	// Notify assigned agent about the new comment, but suppress for terminal tasks
	// (done/cancelled). A task.commented event on a closed task causes the
	// dispatcher to spawn a new agent session whose prompt instructs
	// checkout + move_to_in_progress, silently reopening work that is already
	// shipped (false reactivation churn, incident 2026-06-15 an internal ticket).
	// @-mentions in terminal tasks still reach mentioned agents via notifyMentions.
	terminalTask := false
	if s.statusRepo != nil {
		if st, err2 := s.statusRepo.GetByID(ctx, task.StatusID); err2 == nil && st != nil {
			terminalTask = st.Category == domain.StatusCategoryDone || st.Category == domain.StatusCategoryCancelled
		}
	}
	if wakes && s.agentNotifySvc != nil && task.AssigneeType == domain.AssigneeTypeAgent && task.AssigneeID != nil && !terminalTask {
		taskSnap := s.buildTaskSnap(ctx, task)

		commentBody := comment.Body
		if len(commentBody) > 500 {
			commentBody = commentBody[:500]
		}

		// Extract actor info from request context.
		actorID, actorType := actorctx.FromContext(ctx)
		actorName := actorctx.NameFromContext(ctx)

		s.agentNotifySvc.NotifyAgent(ctx, *task.AssigneeID, AgentNotification{
			EventType:   "task.commented",
			Timestamp:   now,
			WorkspaceID: wsID,
			Task:        taskSnap,
			AgentID:     *task.AssigneeID,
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
		})
	}

	// Notify @-mentioned agents.
	if wsID != uuid.Nil {
		// A person naming the assignee on their own parked card lifts it into
		// the lane's feed first, so the verdict recorded below reads the card
		// where it now is.
		if wakes {
			s.liftParkedCardOnAssigneeMention(ctx, comment, task, wsID)
			s.notifyMentions(ctx, comment, task, "", wsID)
		}
		// An addressee's answer reaches the gate owner whether or not it
		// @-mentions them; record that receipt here, independent of the mention path.
		if wakes {
			s.recordGateOwnerDelivery(ctx, comment, task)
		}
		if !s.textGateOff {
			// Server-side enforcement: "❓ Blocking @user" → auto-move task to triage + arm gate.
			s.enforceBlockingTriage(ctx, comment, task, wsID)
			// Symmetric release: user comment after a prior blocking marker → clear human_gate.
			s.releaseHumanGate(ctx, comment, task, wsID)
			// Symmetric release: the SAME agent who raised a still-live ask withdraws it.
			wasGated := task.HumanGate
			s.releaseHumanGateOnWithdrawal(ctx, comment, task, wsID)
			comment.GateReceipt = s.gateWithdrawalReceipt(ctx, comment, task, wasGated)
			// General triage EXIT: human user responds on a non-gated triage task → in_progress.
			s.enforceTriageExit(ctx, comment, task, wsID)
		}
	}

	// Surface what became of each @-addressed handle in the SAME response that
	// created the comment. notifyMentions above already wrote these rows, but
	// until now nothing read them back before returning — a missed handle
	// (no_queue_path) was recorded in comment_delivery_outcomes and then never
	// seen by the one person who could still fix it: the comment's own author,
	// who had already moved on believing the mention was handed off. Re-read
	// through the same helper ListByTask uses, so a freshly created comment and
	// one read back later carry identically-shaped delivery + hint.
	if s.deliveryRepo != nil {
		withOutcomes := []domain.Comment{*comment}
		s.attachDeliveryOutcomes(ctx, withOutcomes)
		comment.Delivery = withOutcomes[0].Delivery
	}

	// Closed-card follow-up (audit 1.14). The suppression a few
	// lines above is correct and stays — a task.commented on a closed card used
	// to reopen shipped work. But suppressing the only channel left
	// the remark with no recipient at all: a comment on a done card reaches
	// nobody, and nothing about writing one looks unusual. So instead of waking
	// the closed card, route the remark onto a card the feed actually polls.
	// Deliberately placed AFTER the comment is persisted: this routes a remark,
	// it never rejects one.
	if wakes {
		s.createClosedTaskFollowUp(ctx, comment, task, terminalTask)
	}

	// Dispatch in-app notification to subscribed workspace users for comment.created.
	// Automation housekeeping ([fiddler] nudges, "🤖 auto:" notes) is not news
	// to a person; it stays on the card and does not become mail or a push.
	if s.notifySvc != nil && s.projectRepo != nil && !suppressHumanCommentNotifications(comment) {
		if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
			taskIDCopy := task.ID
			projIDCopy := task.ProjectID
			commentBody := comment.Body
			if len(commentBody) > 200 {
				commentBody = commentBody[:200]
			}
			s.notifySvc.Notify(ctx, domain.NotificationEvent{
				WorkspaceID:     proj.WorkspaceID,
				TaskID:          &taskIDCopy,
				ProjectID:       &projIDCopy,
				EventType:       "comment.created",
				Title:           "New comment on: " + task.Title,
				Body:            commentBody,
				MessageCode:     "notif.comment.created",
				MessageParams:   map[string]any{"task": task.Title},
				RelevantUserIDs: s.commentParticipants(ctx, comment, task),
				ActorUserID:     humanActor(comment.AuthorID, comment.AuthorType),
				Labels:          []string(task.Labels),
				Metadata: map[string]any{
					"task_id":    task.ID,
					"task_title": task.Title,
					"project_id": task.ProjectID,
					"comment_id": comment.ID,
				},
			})
		}
	}

	return nil
}

// Update validates that the comment exists and persists body changes.
func (s *commentService) Update(ctx context.Context, comment *domain.Comment) error {
	existing, err := s.commentRepo.GetByID(ctx, comment.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Comment")
	}

	actorID, actorType := actorctx.FromContext(ctx)
	if existing.AuthorID != actorID || existing.AuthorType != actorType {
		return apierror.Forbidden("you can only edit your own comments")
	}

	// Only allow body updates; preserve other fields from the existing record.
	oldBody := existing.Body
	existing.Body = comment.Body
	existing.UpdatedAt = timeNow()

	if err := s.commentRepo.Update(ctx, existing); err != nil {
		return err
	}
	// Re-fetch so the caller gets the fully enriched record (author_name etc.).
	if enriched, err2 := s.commentRepo.GetByID(ctx, existing.ID); err2 == nil && enriched != nil {
		*comment = *enriched
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, existing.TaskID)
	}

	// Notify newly @-mentioned agents/users (diff against previous body).
	if s.projectRepo != nil {
		if task, err := s.taskRepo.GetByID(ctx, existing.TaskID); err == nil && task != nil {
			if proj, err := s.projectRepo.GetByID(ctx, task.ProjectID); err == nil && proj != nil {
				s.notifyMentions(ctx, existing, task, oldBody, proj.WorkspaceID)
				// Re-evaluate enforcement only when the marker was newly added by this
				// edit (absent in oldBody). The status idempotency check below is a
				// second safeguard against double-triage.
				if !s.textGateOff && !hasBlockingMarker(oldBody) {
					s.enforceBlockingTriage(ctx, existing, task, proj.WorkspaceID)
				}
			}
		}
	}

	return nil
}

// Delete removes a comment after verifying it exists.
func (s *commentService) Delete(ctx context.Context, id uuid.UUID) error {
	existing, err := s.commentRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Comment")
	}

	actorID, actorType := actorctx.FromContext(ctx)
	if existing.AuthorID != actorID || existing.AuthorType != actorType {
		return apierror.Forbidden("you can only delete your own comments")
	}

	if err := s.commentRepo.Delete(ctx, id); err != nil {
		return err
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, existing.TaskID)
	}
	return nil
}

// ListByTask returns a paginated list of comments for the given task, each
// carrying the record of what became of the handles it addressed.
func (s *commentService) ListByTask(ctx context.Context, taskID uuid.UUID, filter repository.CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error) {
	pg.Normalize()
	page, err := s.commentRepo.ListByTask(ctx, taskID, filter, pg)
	if err != nil || page == nil {
		return page, err
	}
	s.attachDeliveryOutcomes(ctx, page.Items)
	return page, nil
}

// attachDeliveryOutcomes fills in Delivery for a batch of comments in one
// query, so the record is visible wherever the thread is read rather than
// only to whoever thinks to go looking for it.
//
// Best-effort by design: a thread still renders if the delivery record cannot
// be read. The failure is logged rather than swallowed, because "no rows" and
// "could not read the rows" would otherwise both render as "everything was
// delivered" — the precise ambiguity this feature exists to remove.
func (s *commentService) attachDeliveryOutcomes(ctx context.Context, comments []domain.Comment) {
	if s.deliveryRepo == nil || len(comments) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(comments))
	for i := range comments {
		ids = append(ids, comments[i].ID)
	}
	byComment, err := s.deliveryRepo.ListByCommentIDs(ctx, ids)
	if err != nil {
		slog.Warn("comment delivery: could not read delivery outcomes", "count", len(ids), "error", err)
		return
	}
	for i := range comments {
		if rows, ok := byComment[comments[i].ID]; ok {
			domain.ApplyHints(rows)
			comments[i].Delivery = rows
		}
	}
}

// ListByAuthor returns the caller's own comments, newest first (activity feed).
func (s *commentService) ListByAuthor(ctx context.Context, authorID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error) {
	items, cursor, err := s.commentRepo.ListByAuthor(ctx, authorID, filter)
	if err != nil {
		return nil, err
	}
	return commentViewPage(items, cursor), nil
}

// ListRecentByWorkspace returns workspace-wide recent comments, newest first (activity feed).
func (s *commentService) ListRecentByWorkspace(ctx context.Context, wsID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error) {
	items, cursor, err := s.commentRepo.ListRecentByWorkspace(ctx, wsID, filter)
	if err != nil {
		return nil, err
	}
	return commentViewPage(items, cursor), nil
}

// commentViewPage splits a repo-level tuple cursor back into the page's two
// JSON fields — NextCursor (RFC3339, read by old and new clients alike) and
// NextCursorID (the tie-breaker new clients should echo back as before_id).
func commentViewPage(items []domain.CommentView, cursor *domain.CommentCursor) *domain.CommentViewPage {
	page := &domain.CommentViewPage{Items: items}
	if cursor != nil {
		page.NextCursor = &cursor.CreatedAt
		page.NextCursorID = &cursor.ID
	}
	return page
}

// legacyEndpointGateHintMarker is the Russian phrase the same hints carried before
// they were translated; comments already in the database still have it.
const legacyEndpointGateHintMarker = "гейт снимается кнопкой"

// completionKeywords are lower-cased substrings whose presence near a blocking
// marker indicates a progress/completion report rather than a live work blocker.
var completionKeywords = []string{
	// Russian
	"выполнен", "завершен", "закрыт", "готово", "сделан", "работа завершена",
	"все фикс", "все подзадач", "вся работа",
	// English
	"done", "completed", "finished", "all done", "work done", "task done",
}

// negationTokens are lower-cased words that, immediately preceding a
// completionKeywords match, invert its meaning ("AC не выполнен" = the AC is
// NOT done). isAssigneeCompletionReport does not do full negation-scope
// parsing — it only checks the single word directly before the match — but
// that is enough to close the failure mode an internal ticket measured live:
// "выполнен" (done) is a bare substring of "не выполнен" (NOT done), and the
// old strings.Contains scan could not tell them apart.
var negationTokens = map[string]bool{
	"не": true, "not": true,
	"isn't": true, "wasn't": true, "doesn't": true, "didn't": true,
	"hasn't": true, "haven't": true, "aren't": true, "weren't": true,
}

// publishCommentCreatedLive announces a new task comment on the workspace's
// live WS channel so open views (the recent-comments dashboard widget) reload
// without a page refresh. The hub takes the frame's type from event_type and
// hands it to every ws:<slug> subscriber plus the project:<id> subscribers.
//
// The frame carries ids only — no body, no author: a client re-reads the list
// through an endpoint that checks access. Internal notes are not announced,
// because ws:<slug> reaches members without access to the project too. Live
// delivery is best effort and never fails the comment.
func (s *commentService) publishCommentCreatedLive(ctx context.Context, comment *domain.Comment, task *domain.Task, wsID uuid.UUID) {
	if s.wsPublisher == nil || s.workspaceRepo == nil || wsID == uuid.Nil || comment.IsInternal {
		return
	}
	ws, err := s.workspaceRepo.GetByID(ctx, wsID)
	if err != nil || ws == nil || ws.Slug == "" {
		return
	}
	if err := s.wsPublisher.Publish(ctx, "ws:"+ws.Slug, map[string]any{
		"event_type":   "comment.created",
		"workspace_id": wsID.String(),
		"project_id":   task.ProjectID.String(),
		"task_id":      comment.TaskID.String(),
		"comment_id":   comment.ID.String(),
	}); err != nil {
		slog.Warn("comment: live comment.created not published", "comment_id", comment.ID, "error", err)
	}
}
