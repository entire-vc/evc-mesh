package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// AssignTask assigns or unassigns a task.
func (s *taskService) AssignTask(ctx context.Context, taskID uuid.UUID, input AssignTaskInput) error {
	if deadline := input.AssignmentDeadline; deadline != nil {
		_, offset := deadline.Zone()
		if input.Source != domain.AssignmentSourceRule || input.AssigneeID == nil || *input.AssigneeID == uuid.Nil ||
			deadline.IsZero() || offset != 0 || deadline.Nanosecond()%1000 != 0 {
			return apierror.BadRequest("assignment_deadline requires a UTC deadline and a rule assignment to a principal")
		}
	}
	task, err := s.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return apierror.NotFound("Task")
	}

	// The caller's snapshot is the only thing that can be stale here: the write
	// below already carries ExpectedVersion for the read→write window, but a
	// checkout (or any edit) that landed after the caller decided and before this
	// fresh read is invisible to it. Checkout bumps updated_at.
	if preconditionErr := CheckTaskPreconditions(task, input.ExpectedUpdatedAt, input.ExpectedVersion); preconditionErr != nil {
		return preconditionErr
	}

	oldAssigneeID := task.AssigneeID
	oldAssigneeType := task.AssigneeType
	oldAssignedBy := task.AssignedBy

	// Pin-assignee invariant: human assignments cannot be overridden by rule or system sources.
	source := input.Source
	if source == "" {
		source = domain.AssignmentSourceSystem
	}
	if task.AssignedBy == domain.AssignmentSourceHuman && source != domain.AssignmentSourceHuman {
		return &AssignmentPinnedError{}
	}

	// Normalize: look up assignee in agent/user directory to correct assignee_type.
	resolvedType := s.resolveAssigneeType(ctx, input.AssigneeID, input.AssigneeType)
	if err := s.requireHumanGateForUserAssignee(ctx, task, resolvedType, false); err != nil {
		return err
	}

	// A re-assignment that changes nothing (same assignee and type, and for a real
	// assignee the same source/pin; e.g. unassigning an unassigned task) is not
	// written and leaves no none→none activity row. assigned_by describes the
	// current assignee only, so it is not a change while there is none. Push
	// notifications below keep their existing behavior.
	assignmentChanged := uuidPtrChanged(oldAssigneeID, input.AssigneeID) || oldAssigneeType != resolvedType ||
		(input.AssigneeID != nil && oldAssignedBy != source)

	// Refuse a foreign principal BEFORE touching the task. The order matters
	// beyond tidiness: taskRepo hands out a pointer to the live task, so mutating
	// it first and refusing afterwards leaves the rejected assignee sitting on the
	// in-memory object for anything else holding that pointer.
	if err := s.validateTaskPrincipal(ctx, task.ProjectID, input.AssigneeID, resolvedType); err != nil {
		return err
	}
	if input.AssignmentDeadline == nil {
		s.enrollTaskPrincipal(ctx, task.ProjectID, input.AssigneeID, resolvedType)
	} else {
		// Avoid mutating a shared task or granting membership on a refused write.
		candidate := *task
		task = &candidate
	}

	task.AssigneeID = input.AssigneeID
	task.AssigneeType = resolvedType
	task.AssignedBy = source
	task.UpdatedAt = timeNow()

	changes := map[string]any{"assignee_id": map[string]any{"old": oldAssigneeID, "new": input.AssigneeID}, "assignee_type": map[string]any{"old": oldAssigneeType, "new": resolvedType}, "assignment_source": source}
	durable := false
	if !assignmentChanged && input.AssignmentDeadline == nil {
		// nothing to persist or log
	} else if writer, ok := s.taskRepo.(interface {
		UpdateTransition(context.Context, *domain.Task, domain.TaskTransition) error
	}); ok {
		audit := newTransitionAudit(ctx, task, MoveTaskInput{Source: "api"})
		audit.Entries = []domain.TaskAuditEntry{{Action: "task.assigned", Changes: changes}}
		transition := domain.TaskTransition{ExpectedVersion: task.Version, AssignedBy: &source, Audit: audit}
		if input.AssignmentDeadline != nil {
			transition.ExpectedUpdatedAt = input.ExpectedUpdatedAt
			transition.RuleAssignment = &domain.RuleAssignmentGuard{Deadline: *input.AssignmentDeadline, CheckOnly: !assignmentChanged}
		}
		if s.reassignReleasesCheckout && reassignmentEndsLock(ctx, task.CheckedOutBy, oldAssigneeID, oldAssigneeType, input.AssigneeID, resolvedType) {
			// Under the same version check as the assignment: a checkout taken
			// after this read refuses the whole write, it is never cleared blind.
			transition.ReleaseCheckout = true
			audit.Entries = append(audit.Entries, domain.TaskAuditEntry{Action: "task.checkout_released_auto",
				Changes: map[string]any{"reason": "reassignment", "holder": *task.CheckedOutBy, "new_assignee": input.AssigneeID}})
		}
		if err := writer.UpdateTransition(ctx, task, transition); err != nil {
			return err
		}
		if input.AssignmentDeadline != nil {
			if !assignmentChanged {
				return nil
			}
			s.enrollTaskPrincipal(ctx, task.ProjectID, input.AssigneeID, resolvedType)
		}
		durable = true
	} else if input.AssignmentDeadline != nil {
		return apierror.InternalError("guarded assignment requires transactional task storage")
	} else if err := s.taskRepo.Update(ctx, task); err != nil {
		return err
	}
	if s.ctxCacheInv != nil {
		s.ctxCacheInv.Invalidate(ctx, taskID)
	}
	if !durable && assignmentChanged {
		s.logActivity(ctx, task.ProjectID, taskID, "task.assigned", map[string]interface{}{
			"assignee_id":   map[string]interface{}{"old": oldAssigneeID, "new": input.AssigneeID},
			"assignee_type": map[string]interface{}{"old": string(oldAssigneeType), "new": string(input.AssigneeType)},
		})
	}
	if uuidPtrChanged(oldAssigneeID, input.AssigneeID) {
		s.dispatchTaskAssigned(ctx, uuid.Nil, task)
	}

	// Notify newly assigned agent via push mechanisms (callback_url, SSE, long-poll).
	s.notifyAssignedAgent(ctx, task, "task.assigned", map[string]any{
		"assignee_id":   map[string]any{"old": oldAssigneeID, "new": input.AssigneeID},
		"assignee_type": map[string]any{"old": string(oldAssigneeType), "new": string(input.AssigneeType)},
	})

	// Notify the assignee, and only the assignee.
	s.notifyAssignee(ctx, task, "Task assigned: "+task.Title)

	return nil
}

// reassignmentEndsLock: the assignee changes (to another principal or to none)
// while somebody other than the new assignee holds the checkout. A principal is
// its id and its type: the same UUID as a user is another principal than as an
// agent. Handing the card to the agent that already holds its lock keeps the
// lock; the holder of a checkout is always an agent.
//
// The holder giving its own card away (a reviewer returning it to the author:
// assign, then move or hand_off in the same turn) is not a takeover: its lock
// stays until its own turn command or finish ends it, so the rest of that turn
// keeps writing under its fence. Only another actor's reassignment ends it.
func reassignmentEndsLock(ctx context.Context, holder, oldAssignee *uuid.UUID, oldType domain.AssigneeType, newAssignee *uuid.UUID, newType domain.AssigneeType) bool {
	if holder == nil {
		return false
	}
	if actorID, actorType := actorctx.FromContext(ctx); actorType == domain.ActorTypeAgent && actorID == *holder {
		return false
	}
	principalChanged := uuidPtrChanged(oldAssignee, newAssignee) ||
		(oldAssignee != nil && newAssignee != nil && oldType != newType)
	if !principalChanged {
		return false
	}
	return newAssignee == nil || newType != domain.AssigneeTypeAgent || *newAssignee != *holder
}

// applyAutoAssign applies assignment rules to a task if no assignee is set.
// It checks by_type (labels), by_priority, default_assignee, then fallback_chain in order.
// Failures are logged but never block task creation.
func (s *taskService) applyAutoAssign(ctx context.Context, task *domain.Task) {
	if s.rulesConfigSvc == nil {
		return
	}

	effective, err := s.rulesConfigSvc.GetEffectiveAssignmentRules(ctx, task.ProjectID)
	if err != nil {
		slog.Warn("auto-assign: failed to get assignment rules", "project_id", task.ProjectID, "error", err)
		return
	}

	// Collect candidate assignee IDs in priority order.
	// The first one that parses as a valid UUID wins.
	var candidates []string

	// 1. Check by_type — match task labels against type rules.
	if len(effective.ByType) > 0 && len(task.Labels) > 0 {
		for _, label := range task.Labels {
			if rule, ok := effective.ByType[label]; ok && rule.Value != "" {
				candidates = append(candidates, rule.Value)
				break // first matching label wins
			}
		}
	}

	// 2. Check by_priority[task.priority]
	if effective.ByPriority != nil {
		if rule, ok := effective.ByPriority[string(task.Priority)]; ok && rule.Value != "" {
			candidates = append(candidates, rule.Value)
		}
	}

	// 3. Fallback to default_assignee
	if effective.DefaultAssignee != nil && effective.DefaultAssignee.Value != "" {
		candidates = append(candidates, effective.DefaultAssignee.Value)
	}

	// 4. Fallback to first in fallback_chain
	if len(effective.FallbackChain) > 0 {
		candidates = append(candidates, effective.FallbackChain[0])
	}

	// Try each candidate until one parses successfully AND resolves to a live lane.
	for _, assigneeID := range candidates {
		assigneeType := domain.AssigneeTypeAgent
		rawID := assigneeID
		if strings.HasPrefix(assigneeID, "agent:") {
			rawID = strings.TrimPrefix(assigneeID, "agent:")
			assigneeType = domain.AssigneeTypeAgent
		} else if strings.HasPrefix(assigneeID, "user:") {
			rawID = strings.TrimPrefix(assigneeID, "user:")
			assigneeType = domain.AssigneeTypeUser
		}

		parsed, err := uuid.Parse(rawID)
		if err != nil {
			slog.Warn("auto-assign: invalid assignee UUID in rules, trying next candidate", "assignee_id", assigneeID, "error", err)
			continue
		}

		// A no-lane identity (e.g. a form-intake or webhook-receiver agent
		// with no session behind it — see registry.capabilities.no_lane) is
		// syntactically a valid candidate but has nobody to pick the task up.
		// Skip it and try the next candidate rather than stranding the task.
		if assigneeType == domain.AssigneeTypeAgent && s.agentRepo != nil {
			if agent, agErr := s.agentRepo.GetByID(ctx, parsed); agErr != nil {
				slog.Warn("auto-assign: failed to look up candidate agent, trying next candidate", "agent_id", rawID, "error", agErr)
				continue
			} else if agent != nil && agentHasNoLane(agent.Capabilities) {
				slog.Warn("auto-assign: candidate agent is marked no_lane, trying next candidate", "agent_id", rawID)
				continue
			}
		}

		task.AssigneeID = &parsed
		task.AssigneeType = assigneeType
		slog.Info("auto-assign: assigned task via rules", "title", task.Title, "assignee_type", assigneeType, "assignee_id", rawID)
		return
	}

	// No live candidate — leave the task unassigned rather than pin it on a
	// dead identity nobody will ever pick up.
	slog.Warn("auto-assign: no live assignable candidate, leaving unassigned", "title", task.Title)
}

// agentHasNoLane reports whether an agent's capabilities blob marks it as a
// no-agent lane (registry convention: capabilities.no_lane == true — see
// Sage / mesh-dispatcher-svc / CRM). Capabilities is caller-controlled raw
// JSON and may also be a plain string array (the older tag-list shape); in
// that case, or on any parse failure, this reports false — a candidate is
// only ever skipped on an explicit, readable no_lane:true, never on "we
// couldn't tell".
func agentHasNoLane(capabilities json.RawMessage) bool {
	if len(capabilities) == 0 {
		return false
	}
	var flags struct {
		NoLane bool `json:"no_lane"`
	}
	if err := json.Unmarshal(capabilities, &flags); err != nil {
		return false
	}
	return flags.NoLane
}

// ensureAssigneeProjectMember auto-enrolls whoever is about to become a task's
// assignee into that task's project, dispatching on assignee type.
//
// It is also the point at which a cross-workspace assignee is REFUSED: it calls
// assertAssigneeInProjectWorkspace first and returns that error without writing
// anything, so a caller that propagates the error cannot persist the assignment.
// Enrolling a principal from another tenant was the most damaging half of that
// defect — it manufactured the project_members row that made the foreign
// principal look native to every later check.
//
// A second, narrower refusal sits right after: assertAssigneeAcceptsAssignments
// rejects an agent whose accepts_from is the explicit empty array [] — a lane's
// own declaration that it accepts no assignments at all. Same ordering reason:
// it runs before ensureAgentProjectMember for exactly the reason above.
//
// EVERY write path that sets assignee_id must call this AND propagate its error.
// As of this commit that is: Create, Update (and BulkUpdate through it), MoveTask,
// AssignTask, CreateSubtask, applyReviewAssignee and restorePreReviewAssignee —
// seven. applyAutoAssign needs no call of its own: both of its callers enrol after
// it. Task creation from a recurring schedule or a template routes through Create.
// If you add an eighth, add the call — and
// TestEveryAssigneeWritePathIsWorkspaceChecked will fail until you do, which is
// the point: the previous version of this comment was prose, and prose does not
// fail a build.
//
// The caller must pass a TRUE assignee type, because this function dispatches on it
// and a wrong type enrols against the wrong column: an agent-typed user UUID hits the
// project_members.agent_id foreign key, the insert is rejected, and the failure is
// logged and swallowed — indistinguishable from success at the call site. Four of the
// seven resolve it via resolveAssigneeType (Create, Update, MoveTask, AssignTask) and
// CreateSubtask now does too, because its type is caller-supplied. The remaining two
// are safe without a lookup: applyReviewAssignee takes the type from
// resolveSetReviewer's agent lookup, restorePreReviewAssignee restores a type that was
// already resolved when it was stashed. `grep -n 'resolveAssigneeType(ctx' ` next to
// the list above is how that split was checked.
//
// Being the assignee of a
// task in a project you are not a member of is a dead end: task-scoped routes
// (get, comment, assign) are only workspace-gated and succeed, but a status
// transition resolves its status slug through the project-gated
// GET /projects/:proj_id/statuses and 403s — so the assignee can do the work and
// then move the task neither forward nor back. Enrolment on assignment is what
// keeps that state unreachable; a path that assigns without enrolling silently
// manufactures it. A set_reviewer rotation did exactly that in production.
func (s *taskService) ensureAssigneeProjectMember(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) error {
	if err := s.validateTaskPrincipal(ctx, projectID, assigneeID, assigneeType); err != nil {
		return err
	}
	s.enrollTaskPrincipal(ctx, projectID, assigneeID, assigneeType)
	return nil
}

func (s *taskService) prepareTaskPrincipal(ctx context.Context, task *domain.Task, id *uuid.UUID, typ domain.AssigneeType) error {
	return s.ensureAssigneeProjectMember(ctx, task.ProjectID, id, typ)
}

func (s *taskService) validateTaskPrincipal(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) error {
	if assigneeID == nil {
		return nil
	}
	// Typed first: an id that resolved to no principal keeps the caller's declared
	// type, and when that type is not a principal type the tenancy guard below
	// deliberately skips — which used to let the dangling id be written silently.
	if err := assertAssigneeIsTyped(projectID, assigneeID, assigneeType); err != nil {
		return err
	}
	// Tenancy second: refuse before granting anything.
	if err := s.assertAssigneeInProjectWorkspace(ctx, projectID, assigneeID, assigneeType); err != nil {
		return err
	}
	// accepts_from=[] third, same reason tenancy runs before enrolment: the
	// agent is real, typed, and native to this workspace, and has declared —
	// in its own profile — that it accepts no assignments at all. Enrolling it
	// first (below) would manufacture the project_members row that makes a
	// refused agent look native to every check that runs after this one — see
	// assertAssigneeAcceptsAssignments and AssigneeRefusesAssignmentsError in
	// task_assignee_workspace.go.
	return s.assertAssigneeAcceptsAssignments(ctx, projectID, assigneeID, assigneeType)
}

func (s *taskService) enrollTaskPrincipal(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) {
	if assigneeID == nil {
		return
	}
	switch assigneeType {
	case domain.AssigneeTypeAgent:
		s.ensureAgentProjectMember(ctx, projectID, *assigneeID)
	case domain.AssigneeTypeUser:
		s.ensureUserProjectMember(ctx, projectID, *assigneeID)
	}
}

// ensureAgentProjectMember auto-enrolls an agent into a project's member list
// if it is not already a member. This is called on task assignment, task creation,
// and subtask creation so that agents can always access the projects they work in.
func (s *taskService) ensureAgentProjectMember(ctx context.Context, projectID, agentID uuid.UUID) {
	if s.projectMemberRepo == nil || agentID == uuid.Nil {
		return
	}
	// Confirm the id really is an agent before writing it into project_members.agent_id.
	//
	// The type this dispatches on is not always trustworthy: resolveAssigneeType falls
	// back to the caller's value when the id is in neither directory, so a deleted or
	// bogus assignee arrives here typed by guess. Without this check the insert is
	// attempted anyway, the agent_id foreign key rejects it, and the error is logged
	// and swallowed — enrolment silently does not happen and nothing distinguishes
	// that from "already a member".
	// Only a POSITIVE absence blocks the write. A lookup error means we could not
	// check, which is not the same as checking and finding nothing: refusing on an
	// unreadable directory would turn a transient blip into a missing enrolment — the
	// dead end this whole mechanism exists to prevent. On error, fall through and let
	// the foreign key remain the backstop.
	if s.agentRepo != nil {
		a, aerr := s.agentRepo.GetByID(ctx, agentID)
		switch {
		case aerr != nil:
			slog.Warn("task: auto-enroll could not verify agent, attempting enrolment anyway", "agent_id", agentID, "error", aerr)
		case a == nil:
			slog.Warn("task: auto-enroll skipped, not a known agent", "agent_id", agentID, "project_id", projectID)
			return
		}
	}

	exists, err := s.projectMemberRepo.ExistsMember(ctx, projectID, nil, &agentID)
	if err != nil || exists {
		return
	}
	member := &domain.ProjectMember{
		ID:        uuid.New(),
		ProjectID: projectID,
		AgentID:   &agentID,
		Role:      domain.ProjectRoleMember,
		CreatedAt: timeNow(),
		UpdatedAt: timeNow(),
	}
	if err := s.projectMemberRepo.Create(ctx, member); err != nil {
		slog.Warn("task: auto-enroll agent failed", "agent_id", agentID, "project_id", projectID, "error", err)
	}
}

// ensureUserProjectMember auto-enrolls a human user into a project's member list
// if they are not already a member. Analogous to ensureAgentProjectMember.
// Workspace owners are enrolled just like regular users — the middleware already
// bypasses the project membership check for owners, but explicit enrollment
// makes them visible in the project member list and avoids FK-check issues.
func (s *taskService) ensureUserProjectMember(ctx context.Context, projectID, userID uuid.UUID) {
	if s.projectMemberRepo == nil || userID == uuid.Nil {
		return
	}
	// Same guard as the agent path: confirm the id really is a user before writing it
	// into project_members.user_id.
	// Same rule as the agent path: a positive absence blocks, an unreadable directory
	// does not.
	if s.userRepo != nil {
		u, uerr := s.userRepo.GetByID(ctx, userID)
		switch {
		case uerr != nil:
			slog.Warn("task: auto-enroll could not verify user, attempting enrolment anyway", "user_id", userID, "error", uerr)
		case u == nil:
			slog.Warn("task: auto-enroll skipped, not a known user", "user_id", userID, "project_id", projectID)
			return
		}
	}

	exists, err := s.projectMemberRepo.ExistsMember(ctx, projectID, &userID, nil)
	if err != nil || exists {
		return
	}
	member := &domain.ProjectMember{
		ID:        uuid.New(),
		ProjectID: projectID,
		UserID:    &userID,
		Role:      domain.ProjectRoleMember,
		CreatedAt: timeNow(),
		UpdatedAt: timeNow(),
	}
	if err := s.projectMemberRepo.Create(ctx, member); err != nil {
		slog.Warn("task: auto-enroll user failed", "user_id", userID, "project_id", projectID, "error", err)
		return
	}
	if s.webhookSvc != nil && s.projectRepo != nil {
		project, err := s.projectRepo.GetByID(ctx, projectID)
		if err != nil {
			slog.Warn("task: cannot resolve project for membership event", "project_id", projectID, "error", err)
		}
		if project != nil {
			publishProjectMemberEvent(ctx, s.webhookSvc, extensions.EventProjectMemberAdded, project.WorkspaceID, projectID, userID, member.Role)
		}
	}
}

// resolveAssigneeType determines the correct AssigneeType for the given UUID by
// querying the agent and user directories. Never errors — falls back to the
// provided fallback (preserving caller's intent) and logs a warning when the
// UUID cannot be found in either directory.
func (s *taskService) resolveAssigneeType(ctx context.Context, assigneeID *uuid.UUID, fallback domain.AssigneeType) domain.AssigneeType {
	if assigneeID == nil || *assigneeID == uuid.Nil {
		return domain.AssigneeTypeUnassigned
	}
	if s.agentRepo != nil {
		if a, err := s.agentRepo.GetByID(ctx, *assigneeID); err == nil && a != nil {
			return domain.AssigneeTypeAgent
		}
	}
	if s.userRepo != nil {
		if u, err := s.userRepo.GetByID(ctx, *assigneeID); err == nil && u != nil {
			return domain.AssigneeTypeUser
		}
	}
	if s.agentRepo != nil || s.userRepo != nil {
		slog.Warn("task: assignee not found in agents or users, using fallback", "assignee_id", *assigneeID, "fallback", fallback)
	}
	return fallback
}

// ValidateAssigneeForProject is the funnel non-task write paths call into the
// tenancy guard through. See the TaskService interface doc for why it exists.
//
// It runs the exact two steps Create/Update/MoveTask/AssignTask run before
// enrolling an assignee — resolveAssigneeType then assertAssigneeInProjectWorkspace
// — as calls into those functions, not a second copy of either. A re-implemented
// predicate is exactly how a check like this drifts from the one it was meant to
// match without either side failing a build.
func (s *taskService) ValidateAssigneeForProject(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) (domain.AssigneeType, error) {
	if assigneeID == nil || *assigneeID == uuid.Nil {
		return domain.AssigneeTypeUnassigned, nil
	}
	resolved := s.resolveAssigneeType(ctx, assigneeID, assigneeType)
	// Same order as ensureAssigneeProjectMember, and for the same reason: when the id
	// resolves to no principal, resolveAssigneeType hands back the caller's declared
	// type, and a non-principal type makes the tenancy check below skip. Without this
	// line a template or schedule would store an assignee_id that names nobody and
	// report success — the defect this pair of guards exists to close, arriving
	// through the second funnel instead of the first.
	if err := assertAssigneeIsTyped(projectID, assigneeID, resolved); err != nil {
		return resolved, err
	}
	if err := s.assertAssigneeInProjectWorkspace(ctx, projectID, assigneeID, resolved); err != nil {
		return resolved, err
	}
	return resolved, nil
}
