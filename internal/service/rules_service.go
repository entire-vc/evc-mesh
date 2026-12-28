package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/presence"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// rulesService implements RulesService.
type rulesService struct {
	wsRuleRepo     repository.WorkspaceRuleConfigRepository
	projRuleRepo   repository.ProjectRuleConfigRepository
	violationRepo  repository.RuleViolationLogRepository
	agentRepo      repository.AgentRepository
	memberRepo     repository.WorkspaceMemberRepository
	workspaceRepo  repository.WorkspaceRepository
	projectRepo    repository.ProjectRepository
	events         PublicEventDispatcher
	ruleRepo       repository.RuleRepository                // optional; used for task count queries in team directory
	statusRepo     repository.TaskStatusRepository          // optional; used to expand my_permissions.can_transition for empty configs
	agentGrantRepo repository.AgentWorkspaceGrantRepository // optional; adds guest agents (task U3) to GetTeamDirectory
}

// NewRulesService creates a new rulesService.
func NewRulesService(
	wsRuleRepo repository.WorkspaceRuleConfigRepository,
	projRuleRepo repository.ProjectRuleConfigRepository,
	violationRepo repository.RuleViolationLogRepository,
	agentRepo repository.AgentRepository,
	memberRepo repository.WorkspaceMemberRepository,
	workspaceRepo repository.WorkspaceRepository,
	projectRepo repository.ProjectRepository,
) RulesService {
	return &rulesService{
		wsRuleRepo:    wsRuleRepo,
		projRuleRepo:  projRuleRepo,
		violationRepo: violationRepo,
		agentRepo:     agentRepo,
		memberRepo:    memberRepo,
		workspaceRepo: workspaceRepo,
		projectRepo:   projectRepo,
	}
}

// WithRuleRepo sets the RuleRepository on the rulesService, enabling real task
// count queries in GetTeamDirectory.
func WithRulesRuleRepo(rr repository.RuleRepository) func(*rulesService) {
	return func(s *rulesService) { s.ruleRepo = rr }
}

// WithRulesStatusRepo sets the TaskStatusRepository on the rulesService, enabling
// my_permissions.can_transition to be expanded to the project's real statuses when
// no workflow rules config exists.
func WithRulesStatusRepo(sr repository.TaskStatusRepository) func(*rulesService) {
	return func(s *rulesService) { s.statusRepo = sr }
}

// WithRulesAgentGrantRepo sets the AgentWorkspaceGrantRepository on the
// rulesService, enabling GetTeamDirectory to list GUEST agents — those whose
// home workspace is elsewhere but hold an active agent_workspace_grants
// connection into this one (task U3). Without it, GetTeamDirectory
// falls back to its pre-U3 behavior: home agents only, via agentRepo.List's
// agents.workspace_id filter, which is exactly the gap this option closes.
func WithRulesAgentGrantRepo(r repository.AgentWorkspaceGrantRepository) func(*rulesService) {
	return func(s *rulesService) { s.agentGrantRepo = r }
}

// WithRulesMemberEvents wires public events for member roles changed by team imports.
func WithRulesMemberEvents(events PublicEventDispatcher) func(*rulesService) {
	return func(s *rulesService) { s.events = events }
}

// applyRulesOptions applies functional options to a rulesService.
func applyRulesOptions(s *rulesService, opts []func(*rulesService)) {
	for _, opt := range opts {
		opt(s)
	}
}

// NewRulesServiceWithOptions creates a rulesService with optional functional options.
func NewRulesServiceWithOptions(
	wsRuleRepo repository.WorkspaceRuleConfigRepository,
	projRuleRepo repository.ProjectRuleConfigRepository,
	violationRepo repository.RuleViolationLogRepository,
	agentRepo repository.AgentRepository,
	memberRepo repository.WorkspaceMemberRepository,
	workspaceRepo repository.WorkspaceRepository,
	projectRepo repository.ProjectRepository,
	opts ...func(*rulesService),
) RulesService {
	s := &rulesService{
		wsRuleRepo:    wsRuleRepo,
		projRuleRepo:  projRuleRepo,
		violationRepo: violationRepo,
		agentRepo:     agentRepo,
		memberRepo:    memberRepo,
		workspaceRepo: workspaceRepo,
		projectRepo:   projectRepo,
	}
	applyRulesOptions(s, opts)
	return s
}

// --------------------------------------------------------------------------
// Team Directory
// --------------------------------------------------------------------------

// GetTeamDirectory returns the team directory for a workspace, listing agents and human members.
func (s *rulesService) GetTeamDirectory(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectory, error) {
	ws, err := s.workspaceRepo.GetByID(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("get workspace: %w", err)
	}
	if ws == nil {
		return nil, fmt.Errorf("workspace not found")
	}

	// Get home agents with current task counts (use max page size to get all agents).
	agentFilter := repository.AgentFilter{}
	agentPg := pagination.Params{Page: 1, PageSize: pagination.MaxPageSize}
	agentPage, err := s.agentRepo.List(ctx, workspaceID, agentFilter, agentPg)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}

	// activeCategories are the status categories that count as current work.
	activeCategories := []string{
		string(domain.StatusCategoryTodo),
		string(domain.StatusCategoryInProgress),
	}

	seen := make(map[uuid.UUID]bool, len(agentPage.Items))
	agents := make([]domain.TeamDirectoryAgent, 0, len(agentPage.Items))
	for i := range agentPage.Items {
		a := &agentPage.Items[i]
		agents = append(agents, s.buildTeamDirectoryAgent(ctx, workspaceID, a, true, activeCategories))
		seen[a.ID] = true
	}

	guests, err := s.listGuestDirectoryAgents(ctx, workspaceID, seen, activeCategories)
	if err != nil {
		return nil, err
	}
	agents = append(agents, guests...)

	// Get human members with their profile data.
	members, err := s.memberRepo.List(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}

	humans := make([]domain.TeamDirectoryHuman, 0, len(members))
	for _, m := range members {
		humans = append(humans, domain.TeamDirectoryHuman{
			ID:   m.User.ID,
			Name: m.User.Name,
			// The @-handle, so the renderers can tell a mention of a person from
			// an @ in prose — see TeamDirectoryHuman.Username.
			Username:           m.User.Username,
			Email:              m.User.Email,
			AvatarURL:          m.User.AvatarURL,
			Role:               m.Role,
			Capabilities:       memberCapabilities(m.Capabilities),
			ResponsibilityZone: m.ResponsibilityZone,
			Availability:       m.Availability,
			Projects:           []string{},
		})
	}

	return &domain.TeamDirectory{
		Workspace: ws.Name,
		Agents:    agents,
		Humans:    humans,
	}, nil
}

// memberCapabilities keeps the directory's capabilities an array: a member
// value read without the column (nil) renders as [] rather than null.
func memberCapabilities(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`[]`)
	}
	return raw
}

// listGuestDirectoryAgents returns the GUEST agents of a workspace: home
// workspace is elsewhere, but an active agent_workspace_grants connection
// reaches into THIS workspace (task U3). agentRepo.List and
// ListWithProjects filter on agents.workspace_id and can never see these —
// agent_workspace_grants is the only place that does, same asymmetry
// Found on the authentication side. seen holds the ids already
// listed as home agents and is extended with the guests returned.
func (s *rulesService) listGuestDirectoryAgents(ctx context.Context, workspaceID uuid.UUID, seen map[uuid.UUID]bool, activeCategories []string) ([]domain.TeamDirectoryAgent, error) {
	if s.agentGrantRepo == nil {
		return nil, nil
	}
	grants, err := s.agentGrantRepo.ListActiveByWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("list active agent workspace grants: %w", err)
	}
	var guests []domain.TeamDirectoryAgent
	for _, g := range grants {
		if seen[g.AgentID] {
			// A home agent should never also carry a distinct grant row
			// into its own home workspace under the current invite flow,
			// but if the data ever disagrees, the home listing is the
			// fuller, authoritative record — do not add a second,
			// guest-flavored duplicate of it.
			continue
		}
		agent, aerr := s.agentRepo.GetByID(ctx, g.AgentID)
		if aerr != nil {
			return nil, fmt.Errorf("get guest agent %s: %w", g.AgentID, aerr)
		}
		if agent == nil {
			// A grant outliving the agent it points at is not a known
			// reachable state, but skipping one ghost row is cheaper than
			// failing the whole directory over it.
			continue
		}
		guests = append(guests, s.buildTeamDirectoryAgent(ctx, workspaceID, agent, false, activeCategories))
		seen[g.AgentID] = true
	}
	return guests, nil
}

// buildTeamDirectoryAgent turns a domain.Agent into its team-directory
// representation for workspaceID, tagging IsHome so a guest (task
// U3 — home workspace is elsewhere, reached here via an active
// agent_workspace_grants connection) reads as distinguishable from a native
// member rather than silently identical to one, per that task's AC3.
func (s *rulesService) buildTeamDirectoryAgent(ctx context.Context, workspaceID uuid.UUID, a *domain.Agent, isHome bool, activeCategories []string) domain.TeamDirectoryAgent {
	currentTasks := 0
	if s.ruleRepo != nil {
		if cnt, err := s.ruleRepo.CountTasksByAssigneeAndCategory(ctx, workspaceID, a.ID, string(domain.AssigneeTypeAgent), activeCategories); err == nil {
			currentTasks = cnt
		}
	}
	parentID, supervisorID := a.ParentAgentID, a.SupervisorUserID
	if !isHome {
		// Both point into the agent's HOME workspace; a guest listing must
		// not carry foreign ids (a user id of another workspace).
		parentID, supervisorID = nil, nil
	}
	return domain.TeamDirectoryAgent{
		ID:                 a.ID,
		Name:               a.Name,
		Slug:               a.Slug,
		Status:             a.Status,
		AgentType:          a.AgentType,
		Model:              a.Model,
		ShortTag:           a.ShortTag,
		ParentAgentID:      parentID,
		SupervisorUserID:   supervisorID,
		Role:               a.Role,
		Capabilities:       a.Capabilities,
		ResponsibilityZone: a.ResponsibilityZone,
		EscalationTo:       derefRawMessage(a.EscalationTo),
		AcceptsFrom:        a.AcceptsFrom,
		MaxConcurrentTasks: a.MaxConcurrentTasks,
		WorkingHours:       a.WorkingHours,
		ProfileDescription: a.ProfileDescription,
		CurrentTasks:       currentTasks,
		Projects:           []string{},
		LastHeartbeat:      a.LastHeartbeat,
		HeartbeatStatus:    a.HeartbeatStatus,
		HeartbeatMessage:   a.HeartbeatMessage,
		IsStale:            a.IsHeartbeatStale(),
		ComputedStatus:     a.ComputedStatus(presence.IsConnected(a.ID)),
		LastSeenAt:         a.LastHeartbeat,
		IsHome:             isHome,
	}
}

// GetTeamDirectoryTree returns the team directory in hierarchical format with project affiliations.
func (s *rulesService) GetTeamDirectoryTree(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectoryTree, error) {
	ws, err := s.workspaceRepo.GetByID(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("get workspace: %w", err)
	}
	if ws == nil {
		return nil, fmt.Errorf("workspace not found")
	}

	// Get agents with project affiliations in one query.
	agentsWithProjects, err := s.agentRepo.ListWithProjects(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("list agents with projects: %w", err)
	}

	// activeCategories are the status categories that count as current work.
	activeCategories := []string{
		string(domain.StatusCategoryTodo),
		string(domain.StatusCategoryInProgress),
	}

	// Build TeamDirectoryAgent list from the joint result.
	dirAgents := make([]domain.TeamDirectoryAgent, 0, len(agentsWithProjects))
	for _, a := range agentsWithProjects {
		currentTasks := 0
		if s.ruleRepo != nil {
			var cnt int
			cnt, err = s.ruleRepo.CountTasksByAssigneeAndCategory(ctx, workspaceID, a.ID, string(domain.AssigneeTypeAgent), activeCategories)
			if err == nil {
				currentTasks = cnt
			}
		}
		projects := a.Projects
		if projects == nil {
			projects = []string{}
		}
		dirAgents = append(dirAgents, domain.TeamDirectoryAgent{
			ID:                 a.ID,
			Name:               a.Name,
			Slug:               a.Slug,
			Status:             a.Status,
			AgentType:          a.AgentType,
			Model:              a.Model,
			ShortTag:           a.ShortTag,
			ParentAgentID:      a.ParentAgentID,
			SupervisorUserID:   a.SupervisorUserID,
			Role:               a.Role,
			Capabilities:       a.Capabilities,
			ResponsibilityZone: a.ResponsibilityZone,
			EscalationTo:       derefRawMessage(a.EscalationTo),
			AcceptsFrom:        a.AcceptsFrom,
			MaxConcurrentTasks: a.MaxConcurrentTasks,
			WorkingHours:       a.WorkingHours,
			ProfileDescription: a.ProfileDescription,
			CurrentTasks:       currentTasks,
			Projects:           projects,
			LastHeartbeat:      a.LastHeartbeat,
			HeartbeatStatus:    a.HeartbeatStatus,
			HeartbeatMessage:   a.HeartbeatMessage,
			IsStale:            a.IsHeartbeatStale(),
			ComputedStatus:     a.ComputedStatus(presence.IsConnected(a.ID)),
			LastSeenAt:         a.LastHeartbeat,
			// ListWithProjects only sees home agents (agents.workspace_id);
			// guests are appended below from agent_workspace_grants.
			IsHome: true,
		})
	}

	// Get human members with project affiliations.
	humansWithProjects, err := s.memberRepo.ListWithProjects(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("list members with projects: %w", err)
	}

	humans := make([]domain.TeamDirectoryHuman, 0, len(humansWithProjects))
	for _, hwp := range humansWithProjects {
		projects := hwp.Projects
		if projects == nil {
			projects = []string{}
		}
		humans = append(humans, domain.TeamDirectoryHuman{
			ID:                 hwp.User.ID,
			Name:               hwp.User.Name,
			Username:           hwp.User.Username,
			Email:              hwp.User.Email,
			AvatarURL:          hwp.User.AvatarURL,
			Role:               hwp.Role,
			Capabilities:       memberCapabilities(hwp.Capabilities),
			ResponsibilityZone: hwp.ResponsibilityZone,
			Availability:       hwp.Availability,
			Projects:           projects,
		})
	}

	// Guests (invited via agent_workspace_grants) belong in the tree too, or
	// the Team page cannot show them. They are tagged is_home=false.
	seen := make(map[uuid.UUID]bool, len(dirAgents))
	for i := range dirAgents {
		seen[dirAgents[i].ID] = true
	}
	guests, err := s.listGuestDirectoryAgents(ctx, workspaceID, seen, activeCategories)
	if err != nil {
		return nil, err
	}
	dirAgents = append(dirAgents, guests...)

	agentTree := buildAgentTree(dirAgents)

	return &domain.TeamDirectoryTree{
		Workspace: ws.Name,
		AgentTree: agentTree,
		Humans:    humans,
	}, nil
}

// buildAgentTree converts a flat list of agents into a hierarchical tree.
// Agents without a parent (or whose parent is not found) become root nodes.
func buildAgentTree(agents []domain.TeamDirectoryAgent) []domain.TeamDirectoryAgentNode {
	nodeMap := make(map[uuid.UUID]*domain.TeamDirectoryAgentNode, len(agents))
	for i := range agents {
		n := &domain.TeamDirectoryAgentNode{
			TeamDirectoryAgent: agents[i],
			Children:           []domain.TeamDirectoryAgentNode{},
		}
		nodeMap[agents[i].ID] = n
	}

	var roots []*domain.TeamDirectoryAgentNode
	for i := range agents {
		node := nodeMap[agents[i].ID]
		if agents[i].ParentAgentID != nil {
			if parent, ok := nodeMap[*agents[i].ParentAgentID]; ok {
				parent.Children = append(parent.Children, *node)
				continue
			}
		}
		roots = append(roots, node)
	}

	// Re-read children from the map (they may have been updated).
	result := make([]domain.TeamDirectoryAgentNode, 0, len(roots))
	for _, r := range roots {
		result = append(result, buildNodeFromMap(r.ID, nodeMap))
	}
	return result
}

// buildNodeFromMap recursively reconstructs a node and all its children from the map.
func buildNodeFromMap(id uuid.UUID, nodeMap map[uuid.UUID]*domain.TeamDirectoryAgentNode) domain.TeamDirectoryAgentNode {
	node := *nodeMap[id]
	built := make([]domain.TeamDirectoryAgentNode, 0, len(node.Children))
	for _, child := range node.Children {
		built = append(built, buildNodeFromMap(child.ID, nodeMap))
	}
	node.Children = built
	return node
}

// UpdateAgentProfile updates the profile fields of an agent.
func (s *rulesService) UpdateAgentProfile(ctx context.Context, agentID uuid.UUID, profile domain.AgentProfileUpdate) error {
	agent, err := s.agentRepo.GetByID(ctx, agentID)
	if err != nil {
		return fmt.Errorf("get agent: %w", err)
	}
	if agent == nil {
		return fmt.Errorf("agent not found")
	}

	// Apply profile fields. Every field is optional (pointer or nil-able
	// RawMessage) — a field absent from the request leaves the existing value
	// untouched instead of zeroing it out (see domain.AgentProfileUpdate doc).
	if profile.Role != nil {
		agent.Role = *profile.Role
	}
	if profile.Capabilities != nil {
		agent.Capabilities = profile.Capabilities
	}
	if profile.MentionWakes != nil {
		agent.MentionWakes = *profile.MentionWakes
	}
	if profile.ResponsibilityZone != nil {
		agent.ResponsibilityZone = *profile.ResponsibilityZone
	}
	if profile.EscalationTo != nil {
		escBytes, err := json.Marshal(*profile.EscalationTo)
		if err != nil {
			return fmt.Errorf("marshal escalation_to: %w", err)
		}
		raw := json.RawMessage(escBytes)
		agent.EscalationTo = &raw
	}
	if profile.AcceptsFrom != nil {
		agent.AcceptsFrom = profile.AcceptsFrom
	}
	if profile.MaxConcurrentTasks != nil {
		agent.MaxConcurrentTasks = *profile.MaxConcurrentTasks
	}
	if profile.WorkingHours != nil {
		agent.WorkingHours = *profile.WorkingHours
	}
	if profile.ProfileDescription != nil {
		agent.ProfileDescription = *profile.ProfileDescription
	}
	agent.UpdatedAt = time.Now()

	return s.agentRepo.Update(ctx, agent)
}

// --------------------------------------------------------------------------
// Assignment Rules
// --------------------------------------------------------------------------

// GetWorkspaceAssignmentRules returns the workspace-level assignment rules config.
func (s *rulesService) GetWorkspaceAssignmentRules(ctx context.Context, workspaceID uuid.UUID) (*domain.AssignmentRulesConfig, error) {
	rule, err := s.wsRuleRepo.GetByType(ctx, workspaceID, domain.RuleConfigTypeAssignment)
	if err != nil {
		return nil, fmt.Errorf("get workspace assignment rules: %w", err)
	}
	if rule == nil {
		return &domain.AssignmentRulesConfig{}, nil
	}
	var cfg domain.AssignmentRulesConfig
	if err := json.Unmarshal(rule.Config, &cfg); err != nil {
		return nil, fmt.Errorf("parse assignment rules config: %w", err)
	}
	return &cfg, nil
}

// SetWorkspaceAssignmentRules upserts the workspace-level assignment rules config.
func (s *rulesService) SetWorkspaceAssignmentRules(ctx context.Context, workspaceID uuid.UUID, config domain.AssignmentRulesConfig) error {
	data, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshal assignment rules config: %w", err)
	}
	rule := &domain.WorkspaceRuleConfig{
		ID:          uuid.New(),
		WorkspaceID: workspaceID,
		RuleType:    domain.RuleConfigTypeAssignment,
		Config:      data,
	}
	return s.wsRuleRepo.Upsert(ctx, rule)
}

// GetEffectiveAssignmentRules returns merged assignment rules for a project
// (project overrides workspace, with source annotations).
func (s *rulesService) GetEffectiveAssignmentRules(ctx context.Context, projectID uuid.UUID) (*domain.EffectiveAssignmentRules, error) {
	proj, err := s.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	if proj == nil {
		return nil, fmt.Errorf("project not found")
	}

	// Get workspace rules.
	wsRule, err := s.wsRuleRepo.GetByType(ctx, proj.WorkspaceID, domain.RuleConfigTypeAssignment)
	if err != nil {
		return nil, fmt.Errorf("get workspace assignment rules: %w", err)
	}

	// Get project rules.
	projRule, err := s.projRuleRepo.GetByType(ctx, projectID, domain.RuleConfigTypeAssignment)
	if err != nil {
		return nil, fmt.Errorf("get project assignment rules: %w", err)
	}

	effective := &domain.EffectiveAssignmentRules{}

	// Start with workspace config.
	if wsRule != nil {
		var wsCfg domain.AssignmentRulesConfig
		if err := json.Unmarshal(wsRule.Config, &wsCfg); err == nil {
			if wsCfg.DefaultAssignee != "" {
				effective.DefaultAssignee = &domain.EffectiveAssignmentRule{Value: wsCfg.DefaultAssignee, Source: "workspace"}
			}
			if len(wsCfg.ByType) > 0 {
				effective.ByType = make(map[string]domain.EffectiveAssignmentRule)
				for k, v := range wsCfg.ByType {
					effective.ByType[k] = domain.EffectiveAssignmentRule{Value: v, Source: "workspace"}
				}
			}
			if len(wsCfg.ByPriority) > 0 {
				effective.ByPriority = make(map[string]domain.EffectiveAssignmentRule)
				for k, v := range wsCfg.ByPriority {
					effective.ByPriority[k] = domain.EffectiveAssignmentRule{Value: v, Source: "workspace"}
				}
			}
			if len(wsCfg.FallbackChain) > 0 {
				effective.FallbackChain = wsCfg.FallbackChain
			}
		}
	}

	// Project overrides workspace.
	if projRule != nil {
		var projCfg domain.AssignmentRulesConfig
		if err := json.Unmarshal(projRule.Config, &projCfg); err == nil {
			if projCfg.DefaultAssignee != "" {
				effective.DefaultAssignee = &domain.EffectiveAssignmentRule{Value: projCfg.DefaultAssignee, Source: "project"}
			}
			if len(projCfg.ByType) > 0 {
				if effective.ByType == nil {
					effective.ByType = make(map[string]domain.EffectiveAssignmentRule)
				}
				for k, v := range projCfg.ByType {
					effective.ByType[k] = domain.EffectiveAssignmentRule{Value: v, Source: "project"}
				}
			}
			if len(projCfg.ByPriority) > 0 {
				if effective.ByPriority == nil {
					effective.ByPriority = make(map[string]domain.EffectiveAssignmentRule)
				}
				for k, v := range projCfg.ByPriority {
					effective.ByPriority[k] = domain.EffectiveAssignmentRule{Value: v, Source: "project"}
				}
			}
			if len(projCfg.FallbackChain) > 0 {
				effective.FallbackChain = projCfg.FallbackChain
			}
		}
	}

	return effective, nil
}

// SetProjectAssignmentRules upserts the project-level assignment rules config.
func (s *rulesService) SetProjectAssignmentRules(ctx context.Context, projectID uuid.UUID, config domain.AssignmentRulesConfig) error {
	data, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshal assignment rules config: %w", err)
	}
	rule := &domain.ProjectRuleConfig{
		ID:              uuid.New(),
		ProjectID:       projectID,
		RuleType:        domain.RuleConfigTypeAssignment,
		Config:          data,
		EnforcementMode: domain.RuleConfigEnforcementAdvisory,
	}
	return s.projRuleRepo.Upsert(ctx, rule)
}

// --------------------------------------------------------------------------
// Workflow Rules
// --------------------------------------------------------------------------

// GetProjectWorkflowRules returns the project workflow rules, optionally enriched
// with the caller's computed permissions.
func (s *rulesService) GetProjectWorkflowRules(ctx context.Context, projectID uuid.UUID, callerAgentID *uuid.UUID) (*domain.WorkflowRulesResponse, error) {
	projRule, err := s.projRuleRepo.GetByType(ctx, projectID, domain.RuleConfigTypeWorkflow)
	if err != nil {
		return nil, fmt.Errorf("get project workflow rules: %w", err)
	}

	resp := &domain.WorkflowRulesResponse{}

	if projRule != nil {
		var cfg domain.WorkflowRulesConfig
		if err := json.Unmarshal(projRule.Config, &cfg); err != nil {
			return nil, fmt.Errorf("parse workflow rules config: %w", err)
		}
		resp.WorkflowRulesConfig = cfg
	}

	// Compute my_permissions if a caller agent was provided.
	if callerAgentID != nil {
		agent, err := s.agentRepo.GetByID(ctx, *callerAgentID)
		if err == nil && agent != nil {
			var projectStatuses []domain.TaskStatus
			if s.statusRepo != nil {
				projectStatuses, _ = s.statusRepo.ListByProject(ctx, projectID)
			}
			resp.MyPermissions = computeAgentPermissions(agent, resp.WorkflowRulesConfig, projectStatuses)
		}
	}

	return resp, nil
}

// SetProjectWorkflowRules upserts the project workflow rules config.
func (s *rulesService) SetProjectWorkflowRules(ctx context.Context, projectID uuid.UUID, config domain.WorkflowRulesConfig) error {
	var known map[string]bool
	if s.statusRepo == nil {
		// Without a status source targets cannot be checked; refuse them
		// rather than persist unchecked keys.
		known = map[string]bool{}
	} else {
		sts, err := s.statusRepo.ListByProject(ctx, projectID)
		if err != nil {
			return fmt.Errorf("list project statuses: %w", err)
		}
		known = make(map[string]bool, len(sts))
		for _, st := range sts {
			known[st.Slug] = true
		}
	}
	if err := validateAllowedActorsByTarget(config, known); err != nil {
		return err
	}

	enforcementMode := config.EnforcementMode
	if enforcementMode == "" {
		enforcementMode = domain.RuleConfigEnforcementAdvisory
	}

	data, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshal workflow rules config: %w", err)
	}
	rule := &domain.ProjectRuleConfig{
		ID:              uuid.New(),
		ProjectID:       projectID,
		RuleType:        domain.RuleConfigTypeWorkflow,
		Config:          data,
		EnforcementMode: enforcementMode,
	}
	return s.projRuleRepo.Upsert(ctx, rule)
}

// --------------------------------------------------------------------------
// Violations
// --------------------------------------------------------------------------

// ListViolations returns recent violation log entries for the workspace.
func (s *rulesService) ListViolations(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.RuleViolationLog, error) {
	return s.violationRepo.ListByWorkspace(ctx, workspaceID, limit)
}

// LogViolation persists a rule violation log entry.
func (s *rulesService) LogViolation(ctx context.Context, v *domain.RuleViolationLog) error {
	if s.violationRepo == nil {
		return nil // journal not wired (minimal service doubles)
	}
	if v.ID == uuid.Nil {
		v.ID = uuid.New()
	}
	return s.violationRepo.Create(ctx, v)
}

// --------------------------------------------------------------------------
// Internal helpers
// --------------------------------------------------------------------------

// computeAgentPermissions calculates what a given agent is allowed to do
// based on workflow rules policies.
//
// An empty cfg.Transitions means no workflow rules row exists for the project —
// evaluateTransitionGate treats that as allow-all (backward-compatible). This must
// report the same thing: an empty CanTransition map reads as "blocked from every
// status" to a caller, which is the opposite of what actually gets enforced.
// projectStatuses lets the empty-config path populate can_transition with every
// real status in the project rather than leaving it empty.
func computeAgentPermissions(agent *domain.Agent, cfg domain.WorkflowRulesConfig, projectStatuses []domain.TaskStatus) *domain.MyPermissions {
	perms := &domain.MyPermissions{
		MyRole:        agent.Role,
		MyName:        agent.Name,
		CanTransition: make(map[string]bool),
	}

	if len(cfg.Transitions) == 0 {
		// No transitions configured for this project — checkTransitionGate
		// treats this as allow-all (backward-compatible), so my_permissions must
		// say the same instead of an empty map that reads as "blocked everywhere".
		for _, st := range projectStatuses {
			perms.CanTransition[st.Slug] = true
		}
	} else {
		// Check each status transition for this agent.
		// AllowedActors restricts by actor type ("agent", "user", "system", "*").
		// Empty AllowedActors = allow-all, consistent with the enforcement gate.
		for status, transition := range cfg.Transitions {
			ok := isAgentAllowedByActors(transition.AllowedActors)
			// A per-target entry may open a move the base list closes.
			for _, a := range transition.AllowedActorsByTarget {
				if isAgentAllowedByActors(a) {
					ok = true
				}
			}
			perms.CanTransition[status] = ok
		}
	}

	// Policies with no matching entry have no enforcement anywhere in the
	// codebase (create_tasks/delete_tasks/reassign are advisory-only) — default
	// to true (no restriction) rather than false, which misleadingly reads as an
	// active permission wall.
	perms.CanCreateTasks = true
	perms.CanDeleteTasks = true
	perms.CanReassign = true
	if cfg.Policies != nil {
		if policy, ok := cfg.Policies["create_tasks"]; ok {
			perms.CanCreateTasks = isActorAllowed(agent, policy.Allowed)
		}
		if policy, ok := cfg.Policies["delete_tasks"]; ok {
			perms.CanDeleteTasks = isActorAllowed(agent, policy.Allowed)
		}
		if policy, ok := cfg.Policies["reassign"]; ok {
			perms.CanReassign = isActorAllowed(agent, policy.Allowed)
		}
	}

	return perms
}

// isAgentAllowedByActors reports whether an agent-type actor is permitted by AllowedActors.
// Empty slice means allow-all (no restriction), consistent with the enforcement gate.
// Supported patterns: "*" (any actor type), "agent", "user", "system".
func isAgentAllowedByActors(allowedActors []string) bool {
	if len(allowedActors) == 0 {
		return true
	}
	for _, p := range allowedActors {
		// Task-relative patterns depend on the concrete task; report them as
		// possible (true) rather than a blanket "blocked".
		if p == "*" || p == string(domain.ActorTypeAgent) || isConditionalActorPattern(p) {
			return true
		}
	}
	return false
}

// isActorAllowed checks if an agent matches any of the allowed actor patterns.
// Patterns: "*" (any), "role:developer", "agent:name", "assigned".
func isActorAllowed(agent *domain.Agent, allowed []string) bool {
	for _, pattern := range allowed {
		if pattern == "*" {
			return true
		}
		if len(pattern) > 5 && pattern[:5] == "role:" {
			if agent.Role == pattern[5:] {
				return true
			}
		}
		if len(pattern) > 6 && pattern[:6] == "agent:" {
			if agent.Name == pattern[6:] || agent.Slug == pattern[6:] {
				return true
			}
		}
	}
	return false
}

// --------------------------------------------------------------------------
// Sprint 21 — Workflow Templates
// --------------------------------------------------------------------------

// GetWorkflowTemplates returns all workspace-level workflow templates.
func (s *rulesService) GetWorkflowTemplates(ctx context.Context, workspaceID uuid.UUID) (map[string]domain.WorkflowRulesConfig, error) {
	rule, err := s.wsRuleRepo.GetByType(ctx, workspaceID, domain.RuleConfigTypeWorkflowTemplate)
	if err != nil {
		return nil, fmt.Errorf("get workflow templates rule: %w", err)
	}
	if rule == nil {
		return map[string]domain.WorkflowRulesConfig{}, nil
	}
	var templates map[string]domain.WorkflowRulesConfig
	if err := json.Unmarshal(rule.Config, &templates); err != nil {
		return nil, fmt.Errorf("parse workflow templates config: %w", err)
	}
	return templates, nil
}

// SetWorkflowTemplates upserts the workspace-level workflow templates config.
func (s *rulesService) SetWorkflowTemplates(ctx context.Context, workspaceID uuid.UUID, templates map[string]domain.WorkflowRulesConfig) error {
	data, err := json.Marshal(templates)
	if err != nil {
		return fmt.Errorf("marshal workflow templates config: %w", err)
	}
	rule := &domain.WorkspaceRuleConfig{
		ID:          uuid.New(),
		WorkspaceID: workspaceID,
		RuleType:    domain.RuleConfigTypeWorkflowTemplate,
		Config:      data,
	}
	return s.wsRuleRepo.Upsert(ctx, rule)
}

// --------------------------------------------------------------------------
// Sprint 21 — Config Import/Export
// --------------------------------------------------------------------------

// ExportConfig assembles the full workspace config and returns it as YAML bytes.
func (s *rulesService) ExportConfig(ctx context.Context, workspaceID uuid.UUID) ([]byte, error) {
	ws, err := s.workspaceRepo.GetByID(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("get workspace: %w", err)
	}
	if ws == nil {
		return nil, fmt.Errorf("workspace not found")
	}

	cfg := domain.MeshConfig{
		Workspace: ws.Slug,
		Version:   1,
	}

	// Team.
	dir, err := s.GetTeamDirectory(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("get team directory: %w", err)
	}
	teamCfg := domain.TeamConfig{}
	for _, a := range dir.Agents {
		ac := domain.TeamAgentConfig{
			Name:               a.Name,
			Role:               a.Role,
			ResponsibilityZone: a.ResponsibilityZone,
			MaxConcurrentTasks: a.MaxConcurrentTasks,
			WorkingHours:       a.WorkingHours,
			Description:        a.ProfileDescription,
		}
		// Unmarshal capabilities and accepts_from into string slices.
		if len(a.Capabilities) > 0 {
			_ = json.Unmarshal(a.Capabilities, &ac.Capabilities)
		}
		if len(a.AcceptsFrom) > 0 {
			_ = json.Unmarshal(a.AcceptsFrom, &ac.AcceptsFrom)
		}
		// EscalationTo stored as a JSON string or array.
		if len(a.EscalationTo) > 0 {
			var escalation string
			if jsonErr := json.Unmarshal(a.EscalationTo, &escalation); jsonErr == nil {
				ac.EscalationTo = escalation
			}
		}
		teamCfg.Agents = append(teamCfg.Agents, ac)
	}
	for _, h := range dir.Humans {
		hc := domain.TeamHumanConfig{
			Name:               h.Name,
			Role:               h.Role,
			ResponsibilityZone: h.ResponsibilityZone,
			Availability:       h.Availability,
		}
		if len(h.Capabilities) > 0 {
			_ = json.Unmarshal(h.Capabilities, &hc.Capabilities)
		}
		teamCfg.Humans = append(teamCfg.Humans, hc)
	}
	if len(teamCfg.Agents) > 0 || len(teamCfg.Humans) > 0 {
		cfg.Team = &teamCfg
	}

	// Assignment rules.
	assignmentCfg, err := s.GetWorkspaceAssignmentRules(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("get assignment rules: %w", err)
	}
	if assignmentCfg != nil && (assignmentCfg.DefaultAssignee != "" || len(assignmentCfg.ByType) > 0 || len(assignmentCfg.ByPriority) > 0 || len(assignmentCfg.FallbackChain) > 0) {
		cfg.AssignmentRules = assignmentCfg
	}

	// Workflow templates.
	templates, err := s.GetWorkflowTemplates(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("get workflow templates: %w", err)
	}
	if len(templates) > 0 {
		cfg.WorkflowTemplates = templates
	}

	return yaml.Marshal(cfg)
}

// ImportConfig parses a YAML MeshConfig and applies team, assignment rules, and workflow templates.
func (s *rulesService) ImportConfig(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.ImportResult, error) {
	var meshCfg domain.MeshConfig
	if err := yaml.Unmarshal(yamlData, &meshCfg); err != nil {
		return nil, fmt.Errorf("parse mesh config YAML: %w", err)
	}

	result := &domain.ImportResult{
		Warnings: []string{},
	}

	// Apply team section.
	if meshCfg.Team != nil {
		teamResult, err := s.importTeamConfig(ctx, workspaceID, meshCfg.Team)
		if err != nil {
			return nil, fmt.Errorf("import team: %w", err)
		}
		result.Team = teamResult
	}

	// Apply assignment rules section.
	if meshCfg.AssignmentRules != nil {
		if err := s.SetWorkspaceAssignmentRules(ctx, workspaceID, *meshCfg.AssignmentRules); err != nil {
			return nil, fmt.Errorf("set assignment rules: %w", err)
		}
		result.AssignmentRules = &domain.ImportRulesResult{Updated: true}
	}

	// Apply workflow templates section.
	if len(meshCfg.WorkflowTemplates) > 0 {
		existing, err := s.GetWorkflowTemplates(ctx, workspaceID)
		if err != nil {
			return nil, fmt.Errorf("get existing workflow templates: %w", err)
		}
		created, updated := 0, 0
		for name, tpl := range meshCfg.WorkflowTemplates {
			if _, exists := existing[name]; exists {
				updated++
			} else {
				created++
			}
			existing[name] = tpl
		}
		if err := s.SetWorkflowTemplates(ctx, workspaceID, existing); err != nil {
			return nil, fmt.Errorf("set workflow templates: %w", err)
		}
		result.WorkflowTemplates = &domain.ImportTemplatesResult{Created: created, Updated: updated}
	}

	return result, nil
}

// ImportTeam parses a YAML TeamConfig and applies it to the workspace.
func (s *rulesService) ImportTeam(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.TeamImportResult, error) {
	var teamCfg domain.TeamConfig
	if err := yaml.Unmarshal(yamlData, &teamCfg); err != nil {
		return nil, fmt.Errorf("parse team YAML: %w", err)
	}
	return s.importTeamConfig(ctx, workspaceID, &teamCfg)
}

// importTeamConfig applies a TeamConfig to the workspace by looking up agents/humans by name
// and updating their profile fields.
func (s *rulesService) importTeamConfig(ctx context.Context, workspaceID uuid.UUID, teamCfg *domain.TeamConfig) (*domain.TeamImportResult, error) {
	result := &domain.TeamImportResult{}

	// Process agents: look up each agent by name within the workspace, then update profile.
	for _, ac := range teamCfg.Agents {
		filter := repository.AgentFilter{Search: ac.Name}
		pg := pagination.Params{Page: 1, PageSize: 50}
		page, err := s.agentRepo.List(ctx, workspaceID, filter, pg)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("agent %q: list error: %v", ac.Name, err))
			continue
		}
		// Find the exact name match from the search results.
		var matchedAgent *domain.Agent
		for i := range page.Items {
			if page.Items[i].Name == ac.Name || page.Items[i].Slug == ac.Name {
				matchedAgent = &page.Items[i]
				break
			}
		}
		if matchedAgent == nil {
			result.Errors = append(result.Errors, fmt.Sprintf("agent %q: not found in workspace", ac.Name))
			continue
		}

		// Marshal capabilities and accepts_from slices back to JSON.
		// EscalationTo is already a plain string — no marshalling needed.
		capJSON, _ := json.Marshal(ac.Capabilities)
		acceptsJSON, _ := json.Marshal(ac.AcceptsFrom)

		profile := domain.AgentProfileUpdate{
			Role:               &ac.Role,
			Capabilities:       capJSON,
			ResponsibilityZone: &ac.ResponsibilityZone,
			EscalationTo:       &ac.EscalationTo,
			AcceptsFrom:        acceptsJSON,
			MaxConcurrentTasks: &ac.MaxConcurrentTasks,
			WorkingHours:       &ac.WorkingHours,
			ProfileDescription: &ac.Description,
		}
		if err := s.UpdateAgentProfile(ctx, matchedAgent.ID, profile); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("agent %q: update error: %v", ac.Name, err))
			continue
		}
		result.AgentsUpdated++
	}

	// Process humans: look up each human by display name in the workspace members list.
	members, err := s.memberRepo.List(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("list workspace members: %w", err)
	}
	// Build a name→member index.
	memberByName := make(map[string]domain.WorkspaceMemberWithUser, len(members))
	for _, m := range members {
		memberByName[m.User.Name] = m
	}

	for _, hc := range teamCfg.Humans {
		m, ok := memberByName[hc.Name]
		if !ok {
			result.Errors = append(result.Errors, fmt.Sprintf("human %q: not found in workspace members", hc.Name))
			continue
		}
		// Update the workspace member role if provided.
		if hc.Role != "" && hc.Role != m.Role {
			if err := s.memberRepo.UpdateRole(ctx, workspaceID, m.User.ID, hc.Role); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("human %q: update role error: %v", hc.Name, err))
				continue
			}
			publishWorkspaceMemberEvent(ctx, s.events, extensions.EventWorkspaceMemberUpdated, workspaceID, m.User.ID, hc.Role)
		}
		// Profile fields: like the role, an empty value in the YAML means
		// "not given" and keeps what is stored.
		var profile domain.MemberProfileUpdate
		if hc.ResponsibilityZone != "" {
			profile.ResponsibilityZone = &hc.ResponsibilityZone
		}
		if hc.Availability != "" {
			profile.Availability = &hc.Availability
		}
		if hc.Capabilities != nil {
			capJSON, _ := json.Marshal(hc.Capabilities)
			profile.Capabilities = capJSON
		}
		if profile.ResponsibilityZone != nil || profile.Availability != nil || profile.Capabilities != nil {
			if _, err := s.memberRepo.UpdateProfile(ctx, workspaceID, m.User.ID, profile); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("human %q: update profile error: %v", hc.Name, err))
				continue
			}
		}
		result.HumansUpdated++
	}

	return result, nil
}

// derefRawMessage safely dereferences a *json.RawMessage, returning nil if the pointer is nil.
func derefRawMessage(p *json.RawMessage) json.RawMessage {
	if p == nil {
		return nil
	}
	return *p
}
