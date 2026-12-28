package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// prepareTransitionAssignee computes assignment and the review stash before the
// atomic status update. Notifications and comments are emitted only after commit.
func (s *taskService) prepareTransitionAssignee(ctx context.Context, task *domain.Task, oldStatusID uuid.UUID, input MoveTaskInput, changed bool) (string, error) {
	authorID, authorType := task.AssigneeID, task.AssigneeType
	entering := false
	if changed {
		next, nerr := s.statusRepo.GetByID(ctx, task.StatusID)
		old, oerr := s.statusRepo.GetByID(ctx, oldStatusID)
		entering = nerr == nil && oerr == nil && next != nil && old != nil &&
			next.Category == domain.StatusCategoryReview && old.Category != domain.StatusCategoryReview
	}
	if entering {
		task.PreReviewRestore = false // a stale flag from an earlier cycle must not survive
	}
	reason, err := s.prepareTransitionAssigneeRoute(ctx, task, oldStatusID, input, changed)
	if err != nil {
		return "", err
	}
	if err := s.requireHumanGateForUserAssignee(ctx, task, task.AssigneeType, false); err != nil {
		return "", err
	}
	// The route returns a reason when it selected and validated an assignee.
	// Enroll only after checking the gate against the resulting assignment.
	if reason != "" {
		s.enrollTaskPrincipal(ctx, task.ProjectID, task.AssigneeID, task.AssigneeType)
	}
	if !entering || task.PreReviewRestore || authorID == nil {
		return reason, nil
	}
	// Entering review without a reviewer rotation: still record who did the work, so
	// author/not_author rules have it. PreReviewRestore stays false, so bouncing out of
	// review does not move the assignee (only a rotation is ever undone).
	typ := authorType
	task.PreReviewAssigneeID, task.PreReviewAssigneeType = authorID, &typ
	return reason, nil
}

func (s *taskService) prepareTransitionAssigneeRoute(ctx context.Context, task *domain.Task, oldStatusID uuid.UUID, input MoveTaskInput, changed bool) (string, error) {
	if input.AssigneeID != nil {
		typ := s.resolveAssigneeType(ctx, input.AssigneeID, input.AssigneeType)
		if err := s.validateTaskPrincipal(ctx, task.ProjectID, input.AssigneeID, typ); err != nil {
			return "", err
		}
		task.AssigneeID, task.AssigneeType = input.AssigneeID, typ
		return "explicit move assignment", nil
	}
	if !changed {
		return "", nil
	}
	next, err := s.statusRepo.GetByID(ctx, task.StatusID)
	if err != nil {
		return "", err
	}
	if next == nil {
		return "", apierror.NotFound("TaskStatus")
	}
	old, err := s.statusRepo.GetByID(ctx, oldStatusID)
	if err != nil {
		return "", err
	}
	if old == nil {
		return "", nil
	}
	if reason, handled := s.applyOnEnterAssignee(ctx, task, next); handled {
		return reason, nil
	}
	if next.Category == domain.StatusCategoryReview {
		id, typ, reason := s.resolveReviewTarget(ctx, task, old)
		if id == nil || sameAssigneeID(task.AssigneeID, id) {
			return "", nil
		}
		if err := s.assertAssigneeInProjectWorkspace(ctx, task.ProjectID, id, typ); err != nil {
			slog.Warn("review assign: refused", "task_id", task.ID, "error", err)
			s.postReviewerNotAssignedComment(ctx, task, id.String(), err.Error())
			return "", nil
		}
		if err := s.validateTaskPrincipal(ctx, task.ProjectID, id, typ); err != nil {
			s.postReviewerNotAssignedComment(ctx, task, id.String(), err.Error())
			return "", err
		}
		previousType := task.AssigneeType
		task.PreReviewAssigneeID, task.PreReviewAssigneeType, task.PreReviewRestore = task.AssigneeID, &previousType, true
		task.AssigneeID, task.AssigneeType = id, typ
		return reason, nil
	}
	if old.Category == domain.StatusCategoryReview && (next.Category == domain.StatusCategoryTodo || next.Category == domain.StatusCategoryInProgress) && task.PreReviewRestore && task.PreReviewAssigneeType != nil {
		id, typ := task.PreReviewAssigneeID, *task.PreReviewAssigneeType
		if err := s.assertAssigneeInProjectWorkspace(ctx, task.ProjectID, id, typ); err != nil {
			slog.Warn("review assign: refused restore", "task_id", task.ID, "error", err)
			return "", nil
		}
		if err := s.validateTaskPrincipal(ctx, task.ProjectID, id, typ); err != nil {
			return "", err
		}
		task.AssigneeID, task.AssigneeType = id, typ
		task.PreReviewAssigneeID, task.PreReviewAssigneeType, task.PreReviewRestore = nil, nil, false
		return "restored pre-review assignee on bounce out of review", nil
	}
	return "", nil
}

// applyOnEnterAssignee applies the project's on_enter[<status>].assign_to rule to
// a card that just entered next. handled=false means no rule applies (or the
// rules are unreadable) and the caller proceeds exactly as it did before the
// field existed. handled=true with an empty reason means the rule matched but
// nothing changes (already that assignee, or the target is unusable): the rule
// still owns this status, so set_reviewer does not run over it. A bad target
// never blocks the move — it is logged to the activity log as a warning.
func (s *taskService) applyOnEnterAssignee(ctx context.Context, task *domain.Task, next *domain.TaskStatus) (string, bool) {
	if s.rulesConfigSvc == nil {
		return "", false
	}
	wf, err := s.rulesConfigSvc.GetProjectWorkflowRules(ctx, task.ProjectID, nil)
	if err != nil || wf == nil {
		return "", false
	}
	rule, ok := wf.OnEnter[next.Name]
	target := strings.TrimSpace(rule.AssignTo)
	if !ok || target == "" {
		return "", false
	}
	warn := func(why string, err error) (string, bool) {
		msg := why
		if err != nil {
			msg = why + ": " + err.Error()
		}
		slog.Warn("on-enter assign: skipped", "task_id", task.ID, "status", next.Name, "assign_to", target, "reason", msg)
		s.logActivity(ctx, task.ProjectID, task.ID, "task.on_enter_assign_skipped", map[string]interface{}{
			"status": next.Name, "assign_to": target, "warning": msg,
		})
		return "", true
	}
	id, typ, err := s.resolveOnEnterTarget(ctx, task.ProjectID, target)
	if err != nil || id == nil {
		return warn("target not resolvable", err)
	}
	if sameAssigneeID(task.AssigneeID, id) {
		return "", true
	}
	if err := s.validateTaskPrincipal(ctx, task.ProjectID, id, typ); err != nil {
		return warn("target refused", err)
	}
	if next.Category == domain.StatusCategoryReview {
		previousType := task.AssigneeType
		task.PreReviewAssigneeID, task.PreReviewAssigneeType, task.PreReviewRestore = task.AssigneeID, &previousType, true
	}
	task.AssigneeID, task.AssigneeType = id, typ
	return "on_enter assign_to " + target, true
}

// resolveOnEnterTarget turns "agent:<x>" / "user:<x>" into a principal.
func (s *taskService) resolveOnEnterTarget(ctx context.Context, projectID uuid.UUID, target string) (*uuid.UUID, domain.AssigneeType, error) {
	kind, name, found := strings.Cut(target, ":")
	name = strings.TrimSpace(name)
	if !found || name == "" {
		return nil, "", fmt.Errorf("assign_to must be agent:<name> or user:<name>")
	}
	switch kind {
	case "agent":
		if s.rulesConfigSvc == nil {
			return nil, "", fmt.Errorf("rules service not wired")
		}
		return s.resolveSetReviewer(ctx, projectID, name)
	case "user":
		if s.userRepo == nil || s.projectRepo == nil {
			return nil, "", fmt.Errorf("user or project repo not wired")
		}
		proj, err := s.projectRepo.GetByID(ctx, projectID)
		if err != nil || proj == nil {
			return nil, "", fmt.Errorf("project %s not found: %v", projectID, err)
		}
		var u *domain.User
		if uid, perr := uuid.Parse(name); perr == nil {
			u, err = s.userRepo.GetByID(ctx, uid)
		} else if strings.Contains(name, "@") {
			u, err = s.userRepo.GetByEmail(ctx, name)
		} else {
			u, err = s.userRepo.GetByUsername(ctx, proj.WorkspaceID, name)
		}
		if err != nil || u == nil {
			return nil, "", fmt.Errorf("user %q not found: %v", name, err)
		}
		id := u.ID
		return &id, domain.AssigneeTypeUser, nil
	}
	return nil, "", fmt.Errorf("unknown assign_to kind %q", kind)
}

// resolveReviewTarget picks who a card entering review goes to, or nil to leave it
// where it is. The project's workflow set_reviewer wins. Without one, a card the
// executor created for itself (alert cards, self-filed chores) would sit in review
// on the very agent who did the work, and no review path feeds it:
// that case falls back to the project lead
// (default_assignee). Cards created by somebody else keep the builder — the
// existing contract, no creator bounce.
func (s *taskService) resolveReviewTarget(ctx context.Context, task *domain.Task, old *domain.TaskStatus) (*uuid.UUID, domain.AssigneeType, string) {
	if s.rulesConfigSvc == nil {
		return nil, "", ""
	}
	wf, wfErr := s.rulesConfigSvc.GetProjectWorkflowRules(ctx, task.ProjectID, nil)
	if wfErr != nil {
		// Unknown whether a reviewer is configured: do not guess the lead fallback.
		return nil, "", ""
	}
	if wf != nil {
		if tr, ok := wf.Transitions[old.Name]; ok && tr.OnTransition != nil && tr.OnTransition.SetReviewer != "" {
			id, typ, err := s.resolveSetReviewer(ctx, task.ProjectID, tr.OnTransition.SetReviewer)
			if err == nil && id != nil {
				return id, typ, "set_reviewer on review transition"
			}
			if err == nil {
				err = fmt.Errorf("reviewer resolved to no principal")
			}
			s.postReviewerNotAssignedComment(ctx, task, tr.OnTransition.SetReviewer, err.Error())
			return nil, "", ""
		}
	}
	if task.AssigneeID == nil || task.AssigneeType != domain.AssigneeTypeAgent ||
		task.CreatedBy != *task.AssigneeID || task.CreatedByType != domain.ActorTypeAgent {
		return nil, "", ""
	}
	id, typ, err := s.resolveSetReviewer(ctx, task.ProjectID, "lead")
	if err != nil || id == nil {
		// A configured lead that cannot be resolved is a visible failure; a
		// project with no lead at all simply has nobody to route to.
		if err != nil && !errors.Is(err, errNoDefaultAssignee) {
			s.postReviewerNotAssignedComment(ctx, task, "lead", err.Error())
		}
		return nil, "", ""
	}
	return id, typ, "self-created card entering review: routed to the project lead"
}

func sameAssigneeID(a, b *uuid.UUID) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// postAssigneeChangeComment writes an audit comment on the card explaining a
// server-initiated (not caller-requested) assignee change. Reviewer selection
// and pre-review assignee restoration are the two paths that move assignee_id
// without the caller asking for it, and both were
// previously silent: the activity log recorded "old": nil, and no comment was
// posted at all, so an agent reading the thread had no way to tell the card had
// moved out from under them (source: task f06ebeb7). A comment-post failure must
// not unwind the assignee change itself — it is logged loudly and the change stands.
func (s *taskService) postAssigneeChangeComment(ctx context.Context, task *domain.Task, oldID, newID *uuid.UUID, reason string) {
	if s.commentRepo == nil {
		return
	}
	describe := func(id *uuid.UUID) string {
		if id == nil {
			return "(unassigned)"
		}
		return id.String()
	}
	now := timeNow()
	comment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     uuid.Nil,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeAssigneeAutoChanged),
		SystemParams: SysParamsJSON(map[string]any{"from": describe(oldID), "to": describe(newID), "reason": reason}),
		Body: fmt.Sprintf(
			"🔄 Auto: assignee changed: %s → %s (%s).",
			describe(oldID), describe(newID), reason,
		),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, comment); err != nil {
		slog.Warn("review assign: failed to post assignee-change comment", "task_id", task.ID, "error", err)
	}
}

// postReviewerNotAssignedComment tells the caller (and anyone reading the thread)
// that the project's set_reviewer rule matched but the card was NOT handed to the
// reviewer. Until now this was a server-log line only, so a card could sit in
// review on the executor with nothing on it to say why. Best effort: the status
// move itself is never unwound by a failed comment.
func (s *taskService) postReviewerNotAssignedComment(ctx context.Context, task *domain.Task, reviewer, reason string) {
	slog.Warn("review assign: reviewer not assigned", "reviewer", reviewer, "task_id", task.ID, "reason", reason)
	if s.commentRepo == nil {
		return
	}
	now := timeNow()
	comment := &domain.Comment{
		ID:           uuid.New(),
		TaskID:       task.ID,
		AuthorID:     uuid.Nil,
		AuthorType:   domain.ActorTypeSystem,
		SystemCode:   SysCodePtr(SysCodeReviewerNotAssigned),
		SystemParams: SysParamsJSON(map[string]any{"reviewer": reviewer, "reason": reason}),
		Body: fmt.Sprintf(
			"⚠️ Auto: set_reviewer %q was not applied, the card stays with its current assignee: %s.",
			reviewer, reason,
		),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.commentRepo.Create(ctx, comment); err != nil {
		slog.Warn("review assign: failed to post reviewer-not-assigned comment", "task_id", task.ID, "error", err)
	}
}

// errNoDefaultAssignee means the project has no lead configured: for the implicit
// lead fallback that is "nothing to route to", not a failure worth a card comment.
var errNoDefaultAssignee = errors.New("no default_assignee configured for project")

// resolveSetReviewer resolves a SetReviewer config value to an agent UUID.
// "lead" maps to the project's default_assignee from assignment rules;
// any other value is treated as an agent slug.
func (s *taskService) resolveSetReviewer(ctx context.Context, projectID uuid.UUID, reviewer string) (*uuid.UUID, domain.AssigneeType, error) {
	slug := reviewer
	if reviewer == "lead" {
		rules, err := s.rulesConfigSvc.GetEffectiveAssignmentRules(ctx, projectID)
		if err != nil {
			return nil, "", fmt.Errorf("get assignment rules: %w", err)
		}
		if rules == nil || rules.DefaultAssignee == nil || rules.DefaultAssignee.Value == "" {
			return nil, "", errNoDefaultAssignee
		}
		slug = rules.DefaultAssignee.Value
	}

	if s.agentRepo == nil || s.projectRepo == nil {
		return nil, "", fmt.Errorf("agent or project repo not wired")
	}
	proj, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil || proj == nil {
		return nil, "", fmt.Errorf("project %s not found: %w", projectID, err)
	}
	// default_assignee is stored either as a slug or as "agent:<uuid>" (the form
	// the rules API writes); a slug lookup of the latter always misses and the
	// lead fallback silently never fires (an internal ticket live check).
	if raw := strings.TrimPrefix(slug, "agent:"); raw != slug || uuid.Validate(raw) == nil {
		if agentID, perr := uuid.Parse(raw); perr == nil {
			agent, gerr := s.agentRepo.GetByID(ctx, agentID)
			if gerr != nil || agent == nil {
				return nil, "", fmt.Errorf("agent id=%q not found: %v", raw, gerr)
			}
			// Home agent, or an agent holding an ACTIVE grant into this workspace;
			// a revoked/absent grant refuses (same rule as every assignee write).
			id := agent.ID
			if aerr := s.assertAssigneeInProjectWorkspace(ctx, projectID, &id, domain.AssigneeTypeAgent); aerr != nil {
				return nil, "", fmt.Errorf("agent id=%q is neither native nor actively granted in the project's workspace: %w", raw, aerr)
			}
			return &id, domain.AssigneeTypeAgent, nil
		}
	}
	agent, err := s.agentRepo.GetBySlug(ctx, proj.WorkspaceID, slug)
	if err != nil {
		return nil, "", fmt.Errorf("agent slug=%q lookup failed: %w", slug, err)
	}
	if agent != nil {
		// A home agent always wins over a grant agent with the same slug.
		id := agent.ID
		return &id, domain.AssigneeTypeAgent, nil
	}
	// Not native: look among agents with an ACTIVE grant into this workspace.
	// Revoked grants are not listed; two grant agents sharing the slug is an
	// ambiguity that is reported, never resolved by picking one.
	if s.agentGrantRepo == nil {
		return nil, "", fmt.Errorf("agent slug=%q not found in workspace (grant directory unavailable)", slug)
	}
	grants, gerr := s.agentGrantRepo.ListActiveByWorkspace(ctx, proj.WorkspaceID)
	if gerr != nil {
		return nil, "", fmt.Errorf("agent slug=%q not found in workspace; could not read grants: %w", slug, gerr)
	}
	var matches []uuid.UUID
	for _, g := range grants {
		if g.Agent.Slug == slug {
			matches = append(matches, g.AgentID)
		}
	}
	switch len(matches) {
	case 0:
		return nil, "", fmt.Errorf("agent slug=%q not found in workspace or among active grants", slug)
	case 1:
		id := matches[0]
		return &id, domain.AssigneeTypeAgent, nil
	}
	return nil, "", fmt.Errorf("agent slug=%q is ambiguous: %d granted agents share it; use agent:<uuid>", slug, len(matches))
}
