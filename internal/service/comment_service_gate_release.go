package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// humanActorLabel resolves a human-readable display label for the user who
// authored comment, preferring userRepo (to avoid placeholder email/local-part
// strings in AuthorName) and falling back to non-email AuthorName, actorctx,
// and finally "a human".
func (s *commentService) humanActorLabel(ctx context.Context, comment *domain.Comment) string {
	if s.userRepo != nil && comment != nil && comment.AuthorID != uuid.Nil {
		if u, err := s.userRepo.GetByID(ctx, comment.AuthorID); err == nil && u != nil {
			if !u.NameIsPlaceholder() {
				return strings.TrimSpace(u.Name)
			}
			if un := strings.TrimSpace(u.Username); un != "" {
				return "@" + un
			}
			return "a human"
		}
	}
	if comment != nil && comment.AuthorName != nil {
		if n := strings.TrimSpace(*comment.AuthorName); n != "" && !strings.Contains(n, "@") {
			return n
		}
	}
	if n := strings.TrimSpace(actorctx.NameFromContext(ctx)); n != "" && !strings.Contains(n, "@") {
		return n
	}
	return "a human"
}

// releaseHumanGate is the symmetric counterpart to enforceBlockingTriage. When a human
// user (a human user) posts a comment on a task whose human_gate flag is true, and at least one
// prior comment on that task carries a "❓ Blocking @user" marker, the gate is cleared:
//
//  1. human_gate is set to false in the DB;
//  2. a system comment records the release for the audit trail;
//  3. the assignee agent is notified via AgentNotifyService so fiddler/dispatcher
//     sessions wake and can re-feed the task.
//
// Every step is best-effort — failures are logged but never block the comment mutation.
//
// Guards (in order):
//   - taskSvc must be wired;
//   - task.HumanGate must be true;
//   - comment.AuthorType must be ActorTypeUser (agents/system cannot release the gate);
//   - at least one prior comment on the task (excluding this one) must carry a blocking
//     marker (ensures the gate had a backing signal, not just a manual PATCH). The whole
//     thread is scanned, however long. Without a marker the gate stays up and a one-time
//     system hint names the door that does lift it (clear endpoint / button).
func (s *commentService) releaseHumanGate(ctx context.Context, comment *domain.Comment, task *domain.Task, wsID uuid.UUID) {
	if s.taskSvc == nil {
		return
	}
	if !task.HumanGate {
		return
	}
	if comment.AuthorType != domain.ActorTypeUser {
		return
	}
	// A personal API token without human_gate:answer may comment, but its
	// comment is not an answer that lifts the gate.
	if !actorctx.CanAnswerHumanGate(ctx) {
		return
	}

	// Walk the WHOLE thread for a prior blocking marker. The real repository
	// hardcodes ORDER BY created_at ASC (SortDir is ignored), so a single
	// PageSize-100 read only ever saw the OLDEST 100 comments: on a longer thread
	// a marker past comment 100 was invisible and a human's answer silently left
	// the gate up. Same page walk as scanHumanGateOwnership.
	foundBlocking, hintPosted, err := s.scanForBlockingMarker(ctx, task.ID, comment.ID)
	if err != nil {
		slog.Warn("human gate: ListByTask failed", "task_id", task.ID, "error", err)
		return
	}
	if !foundBlocking {
		// No marker backs this gate: it was armed through a door a comment does not
		// open (set_human_gate / button → clear_endpoint, or a raw PATCH). By design
		// a human comment does not lift it, but doing so SILENTLY reads as "the system
		// ignored my answer" — say which door works, once per thread.
		if !hintPosted {
			s.postEndpointGateHint(ctx, task)
		}
		return
	}

	// Release the sticky flag.
	prevStatusID := task.StatusID
	if err := s.taskSvc.SetHumanGate(ctx, task.ID, false); err != nil {
		slog.Warn("human gate: SetHumanGate(false) failed", "task_id", task.ID, "error", err)
		return
	}

	// The gate release itself (taskSvc.SetHumanGate(false)) returns a triage task to
	// todo (returnTriageToTodoAfterGateClear); here we only detect that it happened so
	// the audit comment can say so.
	movedFromTriage := s.movedByGateRelease(ctx, task.ID, prevStatusID)

	// Append a system comment to document the release in the task's audit trail.
	now := timeNow()
	actorLabel := s.humanActorLabel(ctx, comment)
	releaseBody := fmt.Sprintf("🔓 Auto: human_gate cleared — %s commented after the blocking request.", actorLabel)
	if movedFromTriage {
		releaseBody = fmt.Sprintf("🔓 Auto: human_gate cleared, task moved from triage → todo — %s commented after the blocking request.", actorLabel)
	}
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeGateReleasedHumanReply),
		SystemParams: SysParamsJSON(map[string]any{"from_triage": movedFromTriage}),
		Body:         releaseBody,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create system comment failed", "task_id", task.ID, "error", err)
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}

	// Notify the assignee agent so it re-enters the feed on next fiddler cycle.
	if s.agentNotifySvc != nil && task.AssigneeType == domain.AssigneeTypeAgent && task.AssigneeID != nil {
		taskSnap := s.buildTaskSnap(ctx, task)
		actorID, _ := actorctx.FromContext(ctx)
		commentBody := comment.Body
		if len(commentBody) > 500 {
			commentBody = commentBody[:500]
		}
		s.agentNotifySvc.NotifyAgent(ctx, *task.AssigneeID, AgentNotification{
			EventType:   "task.human_gate_released",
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

// minReaffirmToWithdrawalGap is the minimum real time that must separate a
// reaffirming marker from that same (non-sole) agent's own negator before
// releaseHumanGateOnWithdrawal will honour it — see that function's own
// comment for the full rationale. 30 minutes is long enough
// that a scripted two-comment sequence in one turn cannot satisfy it, and
// short enough not to meaningfully delay a genuine hand-off that actually
// did the work (the case took real investigation, not seconds).
const minReaffirmToWithdrawalGap = 30 * time.Minute

// releaseHumanGateOnWithdrawal is the AGENT-side counterpart to releaseHumanGate,
// closing the gap: a human-gate ask has no path to be withdrawn once
// its underlying blocker has resolved but the workspace owner hasn't (and may never)
// comment. Left unaddressed, human_gate stays sticky forever — an internal ticket sat
// gated 20 days after its triggering alert had already self-healed.
//
// Only the SAME agent who raised the currently-live ask may withdraw it — allowing
// any other agent to do so would let the fleet learn to silence its own human gate,
// which is strictly worse than the original defect. This mirrors how the ask is
// armed: enforceBlockingTriage arms on whoever posts the marker; this releases on
// that same author retracting it, never on a bystander's say-so.
//
// Guards (in order):
//   - taskSvc must be wired;
//   - task.HumanGate must be true;
//   - comment.AuthorType must be ActorTypeAgent (user withdrawal is releaseHumanGate;
//     system/driver comments cannot withdraw anything on anyone's behalf);
//   - comment.Body must ASSERT a withdrawal negator (hasNegatorInScope: the same
//     triageExitNegators vocabulary enforceTriageExit uses, matched against the body
//     with code spans, fences and blockquotes stripped — a comment that merely QUOTES
//     "не нужен" while explaining the mechanism withdraws nothing). ⚠️ The match is
//     NOT run over the whole body: hasNegatorInScope searches only negatorScope —
//     text at-or-after the body's own LAST blocking marker, or, for the marker-less
//     comment that a real withdrawal usually is, the body's LAST PARAGRAPH. A
//     thorough withdrawal whose negator sits in a heading or a first paragraph is
//     a no-op — measured live, 2026-08-20. A second, narrower trap
//     sits next to it: blockerStillOpenMarkers in the SAME scope override the
//     negator, so "…не нужен, но регресс-тест не закрыт" withdraws nothing.
//     That one matches only the short forms; the inflected "не закрытая" does
//     NOT veto (containsNegatorWholeWord needs a word boundary) — both pinned in
//     TestDiagnoseNegatorMiss. Since an internal ticket neither miss is silent — see
//     reportWithdrawalMiss;
//   - of all prior comments that hasBlockingMarker, the CHRONOLOGICALLY LAST one
//     must be authored by this SAME agent (that marker's OWN body
//     may itself carry a negator — e.g. it doubled as an FYI aside — and that no
//     longer disqualifies it as the live ask; see scanHumanGateOwnership's doc).
//     A live ask with no marker found at all, or one raised/most-recently
//     reaffirmed by someone else, is left gated — this is the negative control:
//     an unwithdrawn or another-agent's ask must not clear.
//   - minReaffirmToWithdrawalGap (below) if this agent is not the ask's SOLE
//     marker-author — see that guard's own comment for why.
//   - minReaffirmToWithdrawalGap ALSO applies, even when this agent IS the sole
//     marker-author, if a raw PATCH/UI arm (hasRawArmMarker) predates the live
//     marker — a marker posted onto an already-armed gate
//     proves nothing about who raised the ask, so soleMarkerAuthor's fast path
//     must not apply to it.
//
// ListByTask's SortDir is NOT honoured by the real repository (it hardcodes
// ORDER BY created_at ASC regardless — see CommentRepo.ListByTask), unlike what
// releaseHumanGate's own comment above claims. So "most recent" here means the
// LAST qualifying match found while iterating in that real ascending order, not
// the first — do not copy the break-on-first-match idiom other scans in this
// file use for simple existence checks.
// humanGateMarkerScan is the raw result of scanning a task's comment thread
// for who owns its currently-live human_gate ask. Extracted 2026-07-31
// so releaseHumanGateOnWithdrawal (which GATES clearing on this)
// and GetHumanGateOwner (which only REPORTS it) share ONE predicate — the
// same reason fleet_gate_labels.py is a single imported module rather than
// two copies: two independently-maintained copies of "who owns this ask"
// would drift, and drift here means the API tells an agent something the
// server itself would refuse.
type humanGateMarkerScan struct {
	found                bool
	markerCommentID      uuid.UUID
	markerAuthorID       uuid.UUID
	markerAuthorType     domain.ActorType
	markerAuthorName     string
	markerCreatedAt      time.Time
	soleMarkerAuthor     bool
	rawArmPrecedesMarker bool
	// threadTruncated is true when the thread holds MORE comments than the one
	// page this scan reads (page.HasMore). It does NOT mean a marker was missed —
	// only that "no marker found" cannot be trusted to mean "no marker exists".
	// Load-bearing only for the gate_author fallback; see ownerFromGateAuthor.
	threadTruncated bool

	// markerSlugs are the handles the live marker itself addresses (the people or
	// agents whose answer the ask waits for).
	markerSlugs []string
	// afterMarker holds, in thread order, every comment posted AFTER the live marker.
	// A later marker resets it, so it only ever answers "what happened since the
	// ask that is live now".
	afterMarker []gateAnswerCandidate
}

// gateAnswerCandidate is the minimum a decision check needs about one comment.
type gateAnswerCandidate struct {
	id         uuid.UUID
	authorID   uuid.UUID
	authorType domain.ActorType
	authorName string
	body       string
	createdAt  time.Time
	note       bool // metadata.wakes=false: a note, never an answer
}

// scanHumanGateOwnership finds who owns taskID's currently-live human_gate
// ask: the CHRONOLOGICALLY LAST marker-bearing comment. Mirrors
// enforceBlockingTriage's own arm criterion EXACTLY (hasBlockingMarker, no
// negator carve-out, no auto-generated-comment carve-out) so "who armed it"
// is judged by the same rule that actually armed it — see the fixed defect
// below for what happens when the two rules disagree.
//
// Fixed 2026-08-05 (found by Gary reproducing an internal ticket):
// this scan used to skip a marker-bearing comment when hasNegatorInScope(c.Body)
// found a negator AFTER the marker WITHIN THAT SAME COMMENT — e.g. "❓ Blocking
// @owner: … отвечать не нужно, отзову сам". enforceBlockingTriage arms on
// hasBlockingMarker alone and has never looked at negators, so that comment
// armed human_gate regardless. The two predicates then disagreed on the ask
// this exact comment raised: armed with no owner (scan.found=false ⇒
// ReasonIfNot="no_live_marker"), which releaseHumanGateOnWithdrawal's own
// !scan.found fail-closed guard (below) makes permanent — not even the
// marker's own author could ever withdraw it, because the withdrawal path
// requires scan.found=true to compare authors against. A live census (48
// gated tasks) found 2 real cards stuck exactly this way, both fulfilled asks
// with no path back down.
//
// For "who owns this ask", a negator inside the marker's own body answers a
// different question (whether the ask is even live) than the one this scan
// asks (who raised it, given that it undisputedly IS live — task.HumanGate is
// already true by the time anything calls this). If the gate is up, it has an
// author; hasNegatorInScope stays exactly as it was for the ONE question it
// still answers here — does a SEPARATE, LATER comment (no marker of its own,
// checked by releaseHumanGateOnWithdrawal directly against comment.Body, not
// through this scan) assert a withdrawal of the marker this scan finds.
// Negator narrowing itself (which substrings count, how quoting is stripped)
// is unchanged and out of scope — an internal ticket owns that surface.
//
// While iterating, also tracks (a) that marker's own CreatedAt, for the
// time-gap guard callers apply, and (b) whether every marker-bearing comment
// on the whole thread shares ONE author (soleMarkerAuthor) —
// both computed from the same page fetched once, no second query — and (c)
// whether a raw PATCH/UI arm (hasRawArmMarker) predates the
// live marker, meaning the marker did not establish anything new.
//
// excludeCommentID, if non-nil, skips that one comment — used by
// releaseHumanGateOnWithdrawal to exclude the withdrawal comment itself from
// being misread as a marker. GetHumanGateOwner (a pure read, no withdrawal
// comment in flight) passes nil.
//
// ListByTask's SortDir is NOT honoured by the real repository (it hardcodes
// ORDER BY created_at ASC regardless — see CommentRepo.ListByTask). So "most
// recent" here means the LAST qualifying match found while iterating in that
// real ascending order, not the first.
//
// Fixed 2026-09-09 (found by Liam reviewing an internal ticket): this
// scan used to read ONLY page 1 (PageSize 100) of the thread. On a thread
// longer than 100 comments a live marker sitting past comment 100 was
// invisible to it — both to the legitimate withdrawal path
// (releaseHumanGateOnWithdrawal gates on scan.found) and to the read-only
// GetHumanGateOwner report, which fell back to threadTruncated/
// marker_scan_truncated instead of the real owner. Now it walks every page
// (MaxPageSize=200 per round trip, so a 1000-comment thread costs 5 queries,
// not 1) until the repository itself says there is nothing left — HasMore is
// therefore always false on the page this function finally inspects, which
// is what makes threadTruncated below a genuine "read everything" signal
// again rather than "read the first page and hope".
func (s *commentService) scanHumanGateOwnership(ctx context.Context, taskID uuid.UUID, excludeCommentID *uuid.UUID) (*humanGateMarkerScan, error) {
	scan := &humanGateMarkerScan{soleMarkerAuthor: true}
	haveSeenAnyMarkerAuthor := false
	var firstMarkerAuthorSeen uuid.UUID
	var lastRawArmAt time.Time

	pg := pagination.Params{Page: 1, PageSize: pagination.MaxPageSize}
	pg.Normalize()
	var lastPage *pagination.Page[domain.Comment]
	for {
		page, err := s.commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{IncludeInternal: true}, pg)
		if err != nil {
			return nil, err
		}
		lastPage = page

		if page != nil {
			for _, c := range page.Items {
				if excludeCommentID != nil && c.ID == *excludeCommentID {
					continue
				}
				// Track the most recent raw PATCH/UI arm marker
				// regardless of whether this comment also happens to carry a
				// blocking marker (it never does — see hasRawArmMarker's doc —
				// but the two checks are independent on principle).
				if isRawArmComment(&c) && c.CreatedAt.After(lastRawArmAt) {
					lastRawArmAt = c.CreatedAt
				}
				if !hasBlockingMarker(c.Body) {
					if scan.found {
						cand := gateAnswerCandidate{id: c.ID, authorID: c.AuthorID, authorType: c.AuthorType, body: c.Body, createdAt: c.CreatedAt, note: !domain.CommentWakes(c.Metadata)}
						if c.AuthorName != nil {
							cand.authorName = *c.AuthorName
						}
						scan.afterMarker = append(scan.afterMarker, cand)
					}
					continue
				}
				scan.markerSlugs = blockingMarkerSlugs(c.Body)
				scan.afterMarker = nil
				// SoleMarkerAuthor scan intentionally counts EVERY
				// marker-bearing comment ever posted on this thread, negated or not —
				// unlike the "who owns it right now" scan just below, which only cares
				// about the live one. A negated marker still PROVES someone else once
				// held this ask, which is exactly the fact the time-gap guard needs.
				if !haveSeenAnyMarkerAuthor {
					firstMarkerAuthorSeen = c.AuthorID
					haveSeenAnyMarkerAuthor = true
				} else if c.AuthorID != firstMarkerAuthorSeen {
					scan.soleMarkerAuthor = false
				}
				// Deliberately NOT checking hasNegatorInScope(c.Body) here — see the
				// function doc above. enforceBlockingTriage armed this gate
				// on hasBlockingMarker alone; ownership must be judged by the same rule,
				// or an armed gate can end up with no owner at all.
				scan.found = true
				scan.markerCommentID = c.ID
				scan.markerAuthorID = c.AuthorID
				scan.markerAuthorType = c.AuthorType
				if c.AuthorName != nil {
					scan.markerAuthorName = *c.AuthorName
				}
				scan.markerCreatedAt = c.CreatedAt
			}
		}

		if page == nil || !page.HasMore {
			break
		}
		pg.Page++
	}

	// Was the currently-live marker itself what armed the gate,
	// or was the gate already true (raw PATCH/UI, no comment) before this
	// marker was ever posted? soleMarkerAuthor alone cannot tell — a bystander
	// who fabricates one marker onto an already-armed gate is, by that check
	// alone, indistinguishable from the genuine sole raiser of an ask (see the
	// long comment on rawArmMarkerSubstring). A raw-arm system comment at or
	// before markerCreatedAt is the positive signal that the marker did NOT
	// establish anything new — treat this exactly like "not sole author" and
	// require the same time-gap friction, even though the thread-wide author
	// count alone would have said otherwise. No such comment (the overwhelming
	// majority of real gates, and every pre-existing test fixture, which never
	// simulate task_handler.go's raw-arm path) leaves today's behavior intact.
	scan.rawArmPrecedesMarker = scan.found && !lastRawArmAt.IsZero() && !lastRawArmAt.After(scan.markerCreatedAt)
	scan.threadTruncated = lastPage != nil && lastPage.HasMore
	return scan, nil
}

// GetHumanGateOwner exposes, READ-ONLY, who currently owns task taskID's live
// human_gate ask — a live measurement found 46 of 47 gated
// tasks had a clearable owner, but nothing ever told them so. Uses the EXACT
// SAME scanHumanGateOwnership that releaseHumanGateOnWithdrawal gates
// clearing on, so this can never report an owner who could not, in fact,
// clear the gate by commenting a negator.
//
// This changes nothing about who CAN clear a gate — see that doc comment for
// the actual rule. ClearableByOwner/ReasonIfNot describe what would happen if
// OwnerAgentID posted a withdrawal negator RIGHT NOW (using timeNow(), so a
// "not yet, wait for the gap" answer becomes "yes" once real time passes,
// with no further action needed on this task).
func (s *commentService) GetHumanGateOwner(ctx context.Context, taskID uuid.UUID) (*domain.HumanGateInfo, error) {
	scan, err := s.scanHumanGateOwnership(ctx, taskID, nil)
	if err != nil {
		return nil, err
	}

	info := &domain.HumanGateInfo{Gated: true}
	if !scan.found {
		// The gate_author fallback is only sound when "no marker" is a FACT about
		// the thread, not an artefact of reading one page of it. This scan fetches
		// PageSize=100 in ascending order and never loops, so on a longer thread a
		// live "❓ Blocking @owner" sitting past comment 100 is invisible to it —
		// and a marker arm ALSO writes gate_author for the marker's own poster.
		// Without this guard the two together would let that agent clear a real,
		// still-unanswered ask to a human with its own key, which is precisely the
		// wall the fallback must not touch. Before the fallback existed the same
		// blind spot merely misreported such a gate as unclearable, i.e. it failed
		// CLOSED; it must keep failing closed now that the answer grants a right.
		//
		// Found by adversarial verification, not in production.
		// The underlying single-page scan is pre-existing and unchanged — it is
		// its own defect (a marker past 100 also blocks the legitimate withdrawal
		// path) and is deliberately NOT widened here.
		if scan.threadTruncated {
			slog.Warn("human gate: marker scan saw only first page, gate_author not trusted as owner", "task_id", taskID)
			info.ReasonIfNot = "marker_scan_truncated"
			return info, nil
		}
		return s.ownerFromGateAuthor(ctx, taskID), nil
	}

	ownerID := scan.markerAuthorID
	markerID := scan.markerCommentID
	markerAt := scan.markerCreatedAt
	info.OwnerAgentID = &ownerID
	info.OwnerName = scan.markerAuthorName
	info.MarkerCommentID = &markerID
	info.MarkerCreatedAt = &markerAt

	s.applyGateDecision(ctx, info, scan, taskID)

	gapRequired := !scan.soleMarkerAuthor || scan.rawArmPrecedesMarker
	if gapRequired && timeNow().Sub(scan.markerCreatedAt) < minReaffirmToWithdrawalGap {
		info.ClearableByOwner = false
		if scan.rawArmPrecedesMarker {
			info.ReasonIfNot = "raw_armed"
		} else {
			info.ReasonIfNot = "reaffirm_pending"
		}
	} else {
		info.ClearableByOwner = true
		info.ClearPath = domain.HumanGateClearPathWithdrawMarker
	}
	return info, nil
}

// ownerFromGateAuthor answers "who owns this gate" for the one shape the comment
// scan structurally cannot: a gate armed through POST /tasks/:id/human-gate, which
// leaves no marker comment to find.
//
// Why the fallback belongs here and not in the handler. Since an internal ticket every
// arm writes gate_author onto the task row, taken from the caller's AUTHENTICATED
// identity and unforgeable — so the server has known the author of an API arm all
// along, and simply never looked there. The old answer, "no_live_marker", is a true
// statement about the COMMENT THREAD that every reader took as a statement about the
// gate: "armed without an ask an author could withdraw — there is no withdrawal path
// here by construction". For a raw PATCH/UI arm that is still exactly right. For an
// API arm it was never right; it just read the wrong column.
//
// The three cases that deliberately do NOT get an owner here, each for its own reason:
//   - gate_author IS NULL — a raw PATCH/UI arm. Authorless BY CONSTRUCTION (see
//     TaskRepo.SetHumanGate); there is genuinely nobody to hand this to.
//   - gate_author_type is user — the workspace owner (or any human) armed it. An agent releasing a
//     human's gate with its own key is the precedent this card exists to refuse:
//     it bypasses not a technical limit but the POINT of the control.
//   - gate_author_type is system — no session to withdraw it, and a system arm is
//     resolved by the mechanism that raised it (the timeout sweep) or by a human.
//
// Fail-closed throughout: a missing repo or a failed read returns the pre-existing
// "no_live_marker" answer, never an owner. "I could not look" must not read as
// "I looked and it is yours".
func (s *commentService) ownerFromGateAuthor(ctx context.Context, taskID uuid.UUID) *domain.HumanGateInfo {
	info := &domain.HumanGateInfo{Gated: true, ReasonIfNot: "no_live_marker"}
	if s.taskRepo == nil {
		return info
	}
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil {
		slog.Warn("human gate: gate_author fallback could not read task", "task_id", taskID, "error", err)
		return info
	}
	if task.GateAuthor == nil || *task.GateAuthor == uuid.Nil ||
		task.GateAuthorType == nil || *task.GateAuthorType != domain.ActorTypeAgent {
		return info
	}

	owner := *task.GateAuthor
	info.OwnerAgentID = &owner
	info.ClearableByOwner = true
	info.ReasonIfNot = ""
	// The withdrawal-comment door is structurally shut for this shape:
	// releaseHumanGateOnWithdrawal gates on scan.found, and by the time we are in
	// this function the scan has already come back empty. Naming the wrong door
	// here would send the owner to a path that fails SILENTLY.
	info.ClearPath = domain.HumanGateClearPathClearEndpoint
	if s.agentSvc != nil {
		if agent, agentErr := s.agentSvc.GetByID(ctx, owner); agentErr == nil && agent != nil {
			info.OwnerName = agent.Name
		}
	}
	return info
}

func (s *commentService) releaseHumanGateOnWithdrawal(ctx context.Context, comment *domain.Comment, task *domain.Task, wsID uuid.UUID) {
	if s.taskSvc == nil {
		return
	}
	if !task.HumanGate {
		return
	}
	if comment.AuthorType != domain.ActorTypeAgent {
		return
	}
	// Fiddler/balancer/no-stall comments are posted under the
	// author's key but carry none of their intent — never a withdrawal.
	if isServiceComment(comment.Body) {
		return
	}
	// (twice): the author's own «⏳ WAIT …» / «↻ NEXT …»
	// line means "state kept", not "ask withdrawn" — a negator word in its prose
	// ("resolved mapping paths") must not lift the gate.
	if isHoldMarkerComment(comment.Body) {
		return
	}
	if !hasNegatorInScope(comment.Body) {
		s.reportWithdrawalMiss(ctx, comment, task)
		return
	}

	// A comment that withdraws a prior ask AND raises a fresh
	// "❓ Blocking @user" marker of its own is genuinely ambiguous — negatorScope
	// anchors to this comment's OWN last marker when one is present, so a
	// negator word anywhere at-or-after that marker reads as "in scope"
	// regardless of whether the author meant to cancel a DIFFERENT, earlier ask
	// or this brand-new one. Textually these two intents are indistinguishable.
	//
	// Live repro (throwaway task, same-session, 2026-08-21): task already
	// human_gate=true from an earlier marker; one comment posts a fresh marker
	// followed by "Предыдущий вопрос снят — …" → enforceBlockingTriage (which
	// runs first in the same request) reaffirms the gate on the new marker,
	// then this function, unaware a marker was just reasserted, read "снят" as
	// negating it and cleared human_gate=false in the same request — the new
	// ask silently vanished the instant it was raised, and human_gate_armed_at
	// was left holding this comment's timestamp despite the flag ending false.
	//
	// Fail closed (contract's own stated preference, §5 "safer to freeze extra
	// than to thaw needed"): one comment, one intention. When both are present,
	// leave the gate exactly as enforceBlockingTriage already set it — do NOT
	// also process the withdrawal — and tell the author why, so the silence
	// doesn't read as success. This does not touch the case of an ordinary
	// withdrawal-only comment (no marker) or a marker-only comment (no negator
	// word) — hasNegatorInScope above already gates entry to this branch.
	if hasBlockingMarker(comment.Body) {
		slog.Warn("human gate: comment carries both withdrawal negator and Blocking marker, leaving gate as-is",
			"task_id", task.ID,
			"comment_id", comment.ID,
			"agent_id", comment.AuthorID,
		)
		s.reportWithdrawalMarkerConflict(ctx, task)
		return
	}

	scan, err := s.scanHumanGateOwnership(ctx, task.ID, &comment.ID)
	if err != nil {
		slog.Warn("human gate: ListByTask failed", "task_id", task.ID, "error", err)
		return
	}
	if !scan.found {
		return // no live marker on record — fail closed, leave the flag as-is
	}
	if scan.markerAuthorType != domain.ActorTypeAgent || scan.markerAuthorID != comment.AuthorID {
		return // a different author owns the live ask — only they (or a human) may release it
	}
	markerAuthorID := scan.markerAuthorID
	markerCreatedAt := scan.markerCreatedAt
	soleMarkerAuthor := scan.soleMarkerAuthor
	rawArmPrecedesMarker := scan.rawArmPrecedesMarker

	// Fixed 2026-07-31 (live finding by Bill on prod-sha b2a8068):
	// the guard above only checked that the WITHDRAWING agent matches the CURRENT
	// live marker's author — but ownership of "the current live marker" transfers
	// to WHOEVER posts the next fresh, non-negated marker (enforceBlockingTriage's
	// own arm criterion, deliberately reused here so orphaned asks
	// stay withdrawable once their original raiser is gone). That is correct and
	// load-bearing on its own. Composed with an UNCONDITIONAL self-negate, it is
	// not: any agent could arm the SAME gate as "themselves" in one comment, then
	// immediately negate their own brand-new marker in the very next — becoming
	// owner and releasing owner in two back-to-back comments, no permission check,
	// no trace in activity_log. Bill's live repro on b2a8068 did exactly this.
	//
	// The two scenarios that must be told apart are structurally identical in the
	// comment data (an agent withdraws a marker that is their own) — the only real
	// difference is INTENT, and intent isn't recoverable from comment text. What
	// IS recoverable: whether this agent has EVER shared this ask with a different
	// author (soleMarkerAuthor, computed above). If nobody else has ever posted a
	// marker here, this agent has always been the sole owner — self-clear stays
	// immediate, exactly AC1, unaffected. If ownership was transferred
	// via a reaffirm, require the reaffirming marker and this negator to be
	// genuinely separated in time — a same-turn hijack cannot satisfy that; a real
	// hand-off (the case: read the thread, check Alertmanager, THEN
	// withdraw) always does.
	//
	// This is a mitigation, not a semantic proof of good faith — an attacker who is
	// willing to wait out minReaffirmToWithdrawalGap still succeeds. What it removes
	// is the free, silent, single-turn version Bill demonstrated; what makes even a
	// patient attempt visible is the activity_log entry below (AC4). Whether a
	// deliberate, time-spaced takeover of someone else's live ask should ALSO be
	// blocked outright is a policy call this fix does not make — see the PR/task
	// comment for that open question.
	if !soleMarkerAuthor || rawArmPrecedesMarker {
		if comment.CreatedAt.Sub(markerCreatedAt) < minReaffirmToWithdrawalGap {
			reason := "this agent is not the ask's sole author"
			if rawArmPrecedesMarker {
				reason = "the gate was armed directly (PATCH/UI) before this agent's marker existed"
			}
			slog.Warn("human gate: withdrawal rejected, reaffirmed marker too recent",
				"task_id", task.ID,
				"agent_id", comment.AuthorID,
				"age", comment.CreatedAt.Sub(markerCreatedAt),
				"min_gap", minReaffirmToWithdrawalGap,
				"reason", reason,
			)
			return
		}
	}

	prevStatusID := task.StatusID
	if err := s.taskSvc.SetHumanGate(ctx, task.ID, false); err != nil {
		slog.Warn("human gate: SetHumanGate(false) on agent withdrawal failed", "task_id", task.ID, "error", err)
		return
	}

	// AC4: make every release of this specific path visible in the
	// task's activity log — before this, /activity carried no human_gate signal at
	// all (only created/checkout/moved), so a withdrawal — legitimate or not — left
	// no audit trail distinguishing it from any other cause of human_gate=false.
	if s.activityRepo != nil {
		changes, _ := json.Marshal(map[string]any{
			"released_by":             comment.AuthorID,
			"marker_author_id":        markerAuthorID,
			"sole_marker_author":      soleMarkerAuthor,
			"reaffirm_gap":            comment.CreatedAt.Sub(markerCreatedAt).String(),
			"raw_arm_precedes_marker": rawArmPrecedesMarker,
		})
		if logErr := s.activityRepo.Create(ctx, &domain.ActivityLog{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EntityType:  "task",
			EntityID:    task.ID,
			Action:      "human_gate.released_by",
			ActorID:     comment.AuthorID,
			ActorType:   domain.ActorTypeAgent,
			Changes:     changes,
			CreatedAt:   timeNow(),
		}); logErr != nil {
			slog.Warn("human gate: activity log for withdrawal failed", "task_id", task.ID, "error", logErr)
		}
	}

	// The gate release itself (taskSvc.SetHumanGate(false)) returns a triage task to
	// todo (returnTriageToTodoAfterGateClear); here we only detect that it happened so
	// the audit comment can say so.
	movedFromTriage := s.movedByGateRelease(ctx, task.ID, prevStatusID)

	now := timeNow()
	releaseBody := "🔓 Auto: human_gate cleared — the author of the request withdrew it (the blocker resolved itself)."
	if movedFromTriage {
		releaseBody = "🔓 Auto: human_gate cleared, task moved from triage → todo — the author of the request withdrew it (the blocker resolved itself)."
	}
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeGateReleasedWithdrawn),
		SystemParams: SysParamsJSON(map[string]any{"from_triage": movedFromTriage}),
		Body:         releaseBody,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create system comment failed", "task_id", task.ID, "error", err)
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}

	if s.agentNotifySvc != nil && task.AssigneeType == domain.AssigneeTypeAgent && task.AssigneeID != nil {
		taskSnap := s.buildTaskSnap(ctx, task)
		actorID, _ := actorctx.FromContext(ctx)
		commentBody := comment.Body
		if len(commentBody) > 500 {
			commentBody = commentBody[:500]
		}
		s.agentNotifySvc.NotifyAgent(ctx, *task.AssigneeID, AgentNotification{
			EventType:   "task.human_gate_released",
			Timestamp:   now,
			WorkspaceID: wsID,
			Task:        taskSnap,
			AgentID:     *task.AssigneeID,
			ActorID:     actorID,
			ActorType:   string(domain.ActorTypeAgent),
			Comment: map[string]any{
				"id":   comment.ID,
				"body": commentBody,
			},
			TaskID:    task.ID,
			ProjectID: task.ProjectID,
		})
	}
}

// reportWithdrawalMiss leaves a trace when a comment on a gated task talks about
// withdrawing the ask but did not satisfy hasNegatorInScope — AC2 of an internal ticket.
//
// The log line fires for every such comment. The task-thread notice is narrower:
// only for the agent who OWNS the live marker, i.e. the one agent whose
// withdrawal could have succeeded, so the advice it gives is actionable rather
// than addressed to a bystander who never had that power.
//
// It deliberately does NOT claim the author intended a withdrawal. Intent is not
// recoverable from comment text — that is the whole finding, where a
// genuine status update carried mid-body negators about other topics while its
// final paragraph reaffirmed the ask. So the notice states two facts that hold in
// BOTH readings: the gate is still up, and here is the region the server read.
// A notice that said "твой отзыв отклонён" would be wrong on every status update.
func (s *commentService) reportWithdrawalMiss(ctx context.Context, comment *domain.Comment, task *domain.Task) {
	reason := diagnoseNegatorMiss(comment.Body)
	if reason == "" {
		return
	}
	slog.Info("human gate: comment mentions withdrawal but human_gate stays true",
		"task_id", task.ID,
		"comment_id", comment.ID,
		"agent_id", comment.AuthorID,
		"reason", reason,
	)

	scan, err := s.scanHumanGateOwnership(ctx, task.ID, &comment.ID)
	if err != nil || !scan.found {
		return
	}
	if scan.markerAuthorType != domain.ActorTypeAgent || scan.markerAuthorID != comment.AuthorID {
		return
	}

	hint := withdrawalMissHint[reason]
	if hint == "" {
		return
	}
	now := timeNow()
	sysComment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     systemActorID,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeGateStillRaised),
		SystemParams: SysParamsJSON(map[string]any{"hint": hint}),
		Body: "🔒 human_gate is still raised — this comment did not lift it: " + hint +
			"\n\nIf the withdrawal was intentional, repeat it in a **separate comment** where the withdrawal words " +
			"(`not needed` / `not required` / `resolved` / …) are in the last paragraph with no " +
			"statements next to them that the blocker is alive. Keep analysis and probes in the previous comment — they do not spoil the withdrawal. " +
			"Afterwards re-read `human_gate`.",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create withdrawal-miss notice failed", "task_id", task.ID, "error", err)
		return
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}

// reportWithdrawalMarkerConflict posts the system notice for the case
// releaseHumanGateOnWithdrawal refuses on purpose: a comment that
// both withdraws a prior ask and raises a fresh Blocking marker of its own.
// Mirrors reportWithdrawalMiss's shape but is a distinct reason — the negator
// DID count, it was refused for a different one, and conflating the two
// notices would tell the author "reword the negator" when the actual fix is
// "split this into two comments".
func (s *commentService) reportWithdrawalMarkerConflict(ctx context.Context, task *domain.Task) {
	now := timeNow()
	sysComment := &domain.Comment{
		ID:         uuid.New(),
		TaskID:     task.ID,
		AuthorID:   systemActorID,
		AuthorType: domain.ActorTypeSystem,
		SystemCode: SysCodePtr(SysCodeGateWithdrawalConflict),
		Body: "🔒 human_gate is still raised — this comment carried BOTH withdrawal words AND a new `❓ Blocking @user`, " +
			"which is contradictory, so the gate was left as is (not cleared). " +
			"If you meant to withdraw the old question and ask a new one — split it into two comments: " +
			"first the withdrawal of the old one as its own comment (the gate clears after it), " +
			"then the new `❓ **Blocking @user**` — it arms the gate again for that question.",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, sysComment); err != nil {
		slog.Warn("human gate: create withdrawal-marker-conflict notice failed", "task_id", task.ID, "error", err)
		return
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, task.ID)
	}
}
