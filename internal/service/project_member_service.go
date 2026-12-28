package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type projectMemberService struct {
	memberRepo              repository.ProjectMemberRepository
	workspaceMemberRepo     repository.WorkspaceMemberRepository
	projectRepo             repository.ProjectRepository
	agentRepo               repository.AgentRepository
	agentWorkspaceGrantRepo repository.AgentWorkspaceGrantRepository
	events                  PublicEventDispatcher
}

// NewProjectMemberService returns a new ProjectMemberService.
func NewProjectMemberService(
	memberRepo repository.ProjectMemberRepository,
	workspaceMemberRepo repository.WorkspaceMemberRepository,
	projectRepo repository.ProjectRepository,
	opts ...ProjectMemberServiceOption,
) ProjectMemberService {
	s := &projectMemberService{
		memberRepo:          memberRepo,
		workspaceMemberRepo: workspaceMemberRepo,
		projectRepo:         projectRepo,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ProjectMemberServiceOption is a functional option for projectMemberService.
type ProjectMemberServiceOption func(*projectMemberService)

// WithAgentRepo injects the agent repository for agent membership validation.
func WithAgentRepo(repo repository.AgentRepository) ProjectMemberServiceOption {
	return func(s *projectMemberService) { s.agentRepo = repo }
}

// WithAgentWorkspaceGrantRepo injects the grant repository so AddAgentMember
// can recognize a GUEST agent (invited into project.WorkspaceID via
// agent_workspace_grants, task U1/U3) and not just a HOME one
// (agent.WorkspaceID == project.WorkspaceID). Without this, a guest agent
// that is genuinely a member of the target workspace is rejected with
// "agent does not belong to this workspace" — the U1-U3 invite/grant epic
// produced agents that can authenticate into a workspace but can never be
// added to any of its projects.
func WithAgentWorkspaceGrantRepo(repo repository.AgentWorkspaceGrantRepository) ProjectMemberServiceOption {
	return func(s *projectMemberService) { s.agentWorkspaceGrantRepo = repo }
}

// WithProjectMemberEvents wires public events for user memberships.
func WithProjectMemberEvents(events PublicEventDispatcher) ProjectMemberServiceOption {
	return func(s *projectMemberService) { s.events = events }
}

func publishProjectMemberEvent(ctx context.Context, events PublicEventDispatcher, event string, workspaceID, projectID, userID uuid.UUID, role string) {
	if events == nil {
		return
	}
	go events.Dispatch(context.WithoutCancel(ctx), workspaceID, event, map[string]any{
		"workspace_id": workspaceID, "project_id": projectID, "user_id": userID, "role": role,
	})
}

var validProjectRoles = map[string]bool{
	domain.ProjectRoleAdmin:  true,
	domain.ProjectRoleMember: true,
	domain.ProjectRoleViewer: true,
}

// ListMembers returns all members of a project with user/agent details.
func (s *projectMemberService) ListMembers(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectMemberWithUser, error) {
	return s.memberRepo.List(ctx, projectID)
}

// AddMember adds a user to a project. The user must already be a workspace member.
func (s *projectMemberService) AddMember(ctx context.Context, projectID, userID uuid.UUID, role string) (*domain.ProjectMemberWithUser, error) {
	if role == "" {
		role = domain.ProjectRoleMember
	}
	if !validProjectRoles[role] {
		return nil, apierror.ValidationError(map[string]string{
			"role": "role must be one of: admin, member, viewer",
		})
	}

	// Verify the project exists and get the workspace_id for membership check.
	project, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddMember: %w", err)
	}
	if project == nil {
		return nil, apierror.NotFound("Project")
	}

	// User must already be a workspace member.
	wsMember, err := s.workspaceMemberRepo.GetByWorkspaceAndUser(ctx, project.WorkspaceID, userID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddMember: %w", err)
	}
	if wsMember == nil {
		return nil, apierror.BadRequest("user is not a member of the workspace")
	}

	// Check for duplicate project membership.
	existing, err := s.memberRepo.GetByProjectAndUser(ctx, projectID, userID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddMember: %w", err)
	}
	if existing != nil {
		return nil, apierror.Conflict("user is already a member of this project")
	}

	now := time.Now()
	member := &domain.ProjectMember{
		ID:        uuid.New(),
		ProjectID: projectID,
		UserID:    &userID,
		Role:      role,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err = s.memberRepo.Create(ctx, member); err != nil {
		return nil, fmt.Errorf("project_member_service.AddMember: %w", err)
	}

	publishProjectMemberEvent(ctx, s.events, extensions.EventProjectMemberAdded, project.WorkspaceID, projectID, userID, role)

	// Fetch the full member-with-user record.
	members, err := s.memberRepo.List(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddMember: %w", err)
	}
	for i := range members {
		if members[i].UserID != nil && *members[i].UserID == userID {
			return &members[i], nil
		}
	}
	return nil, fmt.Errorf("project_member_service.AddMember: could not retrieve created member")
}

// AddAgentMember adds an agent to a project. The agent must belong to the same workspace.
func (s *projectMemberService) AddAgentMember(ctx context.Context, projectID, agentID uuid.UUID, role string) (*domain.ProjectMemberWithUser, error) {
	if role == "" {
		role = domain.ProjectRoleMember
	}
	if !validProjectRoles[role] {
		return nil, apierror.ValidationError(map[string]string{
			"role": "role must be one of: admin, member, viewer",
		})
	}

	// Verify the project exists.
	project, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddAgentMember: %w", err)
	}
	if project == nil {
		return nil, apierror.NotFound("Project")
	}

	// Verify agent exists and belongs to the same workspace.
	if s.agentRepo != nil {
		var agent *domain.Agent
		agent, err = s.agentRepo.GetByID(ctx, agentID)
		if err != nil {
			return nil, fmt.Errorf("project_member_service.AddAgentMember: %w", err)
		}
		if agent == nil {
			return nil, apierror.NotFound("Agent")
		}
		if agent.WorkspaceID != project.WorkspaceID {
			// Not a HOME member — check whether it's a GUEST one instead
			// (invited into project.WorkspaceID via agent_workspace_grants,
			// task U1/U3) before refusing. Same shape as AgentIsInWorkspace
			// (internal/middleware/workspace.go): home OR active grant.
			belongsAsGuest := false
			if s.agentWorkspaceGrantRepo != nil {
				grant, grantErr := s.agentWorkspaceGrantRepo.GetByAgentAndWorkspace(ctx, agentID, project.WorkspaceID)
				if grantErr != nil {
					return nil, fmt.Errorf("project_member_service.AddAgentMember: %w", grantErr)
				}
				belongsAsGuest = grant != nil && !grant.IsRevoked()
			}
			if !belongsAsGuest {
				return nil, apierror.BadRequest("agent does not belong to this workspace")
			}
		}
	}

	// Check for duplicate.
	existing, err := s.memberRepo.GetByProjectAndAgent(ctx, projectID, agentID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddAgentMember: %w", err)
	}
	if existing != nil {
		return nil, apierror.Conflict("agent is already a member of this project")
	}

	now := time.Now()
	member := &domain.ProjectMember{
		ID:        uuid.New(),
		ProjectID: projectID,
		AgentID:   &agentID,
		Role:      role,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err = s.memberRepo.Create(ctx, member); err != nil {
		return nil, fmt.Errorf("project_member_service.AddAgentMember: %w", err)
	}

	// Fetch the full member record.
	members, err := s.memberRepo.List(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("project_member_service.AddAgentMember: %w", err)
	}
	for i := range members {
		if members[i].AgentID != nil && *members[i].AgentID == agentID {
			return &members[i], nil
		}
	}
	return nil, fmt.Errorf("project_member_service.AddAgentMember: could not retrieve created member")
}

// UpdateMemberRole changes a member's project-level role.
func (s *projectMemberService) UpdateMemberRole(ctx context.Context, projectID, userID uuid.UUID, newRole string) error {
	if !validProjectRoles[newRole] {
		return apierror.ValidationError(map[string]string{
			"role": "role must be one of: admin, member, viewer",
		})
	}

	existing, err := s.memberRepo.GetByProjectAndUser(ctx, projectID, userID)
	if err != nil {
		return fmt.Errorf("project_member_service.UpdateMemberRole: %w", err)
	}
	if existing == nil {
		return apierror.NotFound("ProjectMember")
	}

	project, err := s.eventProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("project_member_service.UpdateMemberRole: %w", err)
	}
	if err := s.memberRepo.UpdateRole(ctx, projectID, userID, newRole); err != nil {
		return fmt.Errorf("project_member_service.UpdateMemberRole: %w", err)
	}
	if project != nil {
		publishProjectMemberEvent(ctx, s.events, extensions.EventProjectMemberUpdated, project.WorkspaceID, projectID, userID, newRole)
	}
	return nil
}

// RemoveMember removes a user's project membership.
func (s *projectMemberService) RemoveMember(ctx context.Context, projectID, userID uuid.UUID) error {
	existing, err := s.memberRepo.GetByProjectAndUser(ctx, projectID, userID)
	if err != nil {
		return fmt.Errorf("project_member_service.RemoveMember: %w", err)
	}
	if existing == nil {
		return apierror.NotFound("ProjectMember")
	}

	project, err := s.eventProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("project_member_service.RemoveMember: %w", err)
	}
	if err := s.memberRepo.Delete(ctx, projectID, userID); err != nil {
		return fmt.Errorf("project_member_service.RemoveMember: %w", err)
	}
	if project != nil {
		publishProjectMemberEvent(ctx, s.events, extensions.EventProjectMemberRemoved, project.WorkspaceID, projectID, userID, existing.Role)
	}
	return nil
}

// eventProject resolves the event's tenant before changing membership.
func (s *projectMemberService) eventProject(ctx context.Context, projectID uuid.UUID) (*domain.Project, error) {
	if s.events == nil {
		return nil, nil
	}
	return s.projectRepo.GetByID(ctx, projectID)
}

// RemoveAgentMember removes an agent's project membership.
func (s *projectMemberService) RemoveAgentMember(ctx context.Context, projectID, agentID uuid.UUID) error {
	existing, err := s.memberRepo.GetByProjectAndAgent(ctx, projectID, agentID)
	if err != nil {
		return fmt.Errorf("project_member_service.RemoveAgentMember: %w", err)
	}
	if existing == nil {
		return apierror.NotFound("ProjectMember")
	}

	if err := s.memberRepo.DeleteAgent(ctx, projectID, agentID); err != nil {
		return fmt.Errorf("project_member_service.RemoveAgentMember: %w", err)
	}
	return nil
}
