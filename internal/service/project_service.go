package service

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// defaultStatuses defines the task statuses created automatically for every new project:
// one per category. Triage holds tasks that need routing; Cancelled is terminal.
var defaultStatuses = []struct {
	Name      string
	Slug      string
	Color     string
	Category  domain.StatusCategory
	IsDefault bool
	Position  int
}{
	{Name: "Triage", Slug: "triage", Color: "#EF4444", Category: domain.StatusCategoryTriage, IsDefault: false, Position: 0},
	{Name: "Backlog", Slug: "backlog", Color: "#6B7280", Category: domain.StatusCategoryBacklog, IsDefault: false, Position: 1},
	{Name: "Todo", Slug: "todo", Color: "#3B82F6", Category: domain.StatusCategoryTodo, IsDefault: true, Position: 2},
	{Name: "In Progress", Slug: "in_progress", Color: "#F59E0B", Category: domain.StatusCategoryInProgress, IsDefault: false, Position: 3},
	{Name: "Review", Slug: "review", Color: "#8B5CF6", Category: domain.StatusCategoryReview, IsDefault: false, Position: 4},
	{Name: "Done", Slug: "done", Color: "#10B981", Category: domain.StatusCategoryDone, IsDefault: false, Position: 5},
	{Name: "Cancelled", Slug: "cancelled", Color: "#9CA3AF", Category: domain.StatusCategoryCancelled, IsDefault: false, Position: 6},
}

type projectService struct {
	projectRepo       repository.ProjectRepository
	statusRepo        repository.TaskStatusRepository
	activityRepo      repository.ActivityLogRepository
	projectMemberRepo repository.ProjectMemberRepository
	autoTransRuleRepo repository.AutoTransitionRuleRepository
	// events receives project.created / project.updated; nil = not dispatched.
	events   PublicEventDispatcher
	quotaSvc QuotaService
}

// SetQuotaService wires optional quota enforcement into project creation and unarchiving.
func (s *projectService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// PublicEventDispatcher fans a public extension event out to the workspace's
// webhooks and extension subscriptions. WebhookService satisfies it.
type PublicEventDispatcher interface {
	Dispatch(ctx context.Context, workspaceID uuid.UUID, eventType string, payload any)
}

// SetEventDispatcher wires the dispatcher for project.created and project.updated.
// It is a setter, not an option, because the webhook service is built after the
// project service in cmd/api/main.go.
func (s *projectService) SetEventDispatcher(d PublicEventDispatcher) { s.events = d }

// publish dispatches a project event. The payload carries the ids an extension
// needs to build its external_ref (mesh:<instance_url>:<id>) without a read-back.
func (s *projectService) publish(ctx context.Context, event string, p *domain.Project) {
	if s.events == nil {
		return
	}
	go s.events.Dispatch(context.WithoutCancel(ctx), p.WorkspaceID, event, map[string]any{
		"workspace_id": p.WorkspaceID, "project_id": p.ID, "slug": p.Slug, "name": p.Name, "is_archived": p.IsArchived,
	})
}

// NewProjectService returns a new ProjectService backed by the given repositories.
func NewProjectService(
	projectRepo repository.ProjectRepository,
	statusRepo repository.TaskStatusRepository,
	activityRepo repository.ActivityLogRepository,
	opts ...ProjectServiceOption,
) ProjectService {
	s := &projectService{
		projectRepo:  projectRepo,
		statusRepo:   statusRepo,
		activityRepo: activityRepo,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ProjectServiceOption is a functional option for projectService.
type ProjectServiceOption func(*projectService)

// WithProjectMemberRepo injects the project member repository for auto-adding creators.
func WithProjectMemberRepo(repo repository.ProjectMemberRepository) ProjectServiceOption {
	return func(s *projectService) { s.projectMemberRepo = repo }
}

// WithAutoTransRuleRepo injects the auto-transition rule repository for creating default rules.
func WithAutoTransRuleRepo(r repository.AutoTransitionRuleRepository) ProjectServiceOption {
	return func(s *projectService) { s.autoTransRuleRepo = r }
}

// Create validates and persists a new project, then creates the default task statuses.
func (s *projectService) Create(ctx context.Context, project *domain.Project) error {
	if strings.TrimSpace(project.Name) == "" {
		return apierror.ValidationError(map[string]string{
			"name": "name is required",
		})
	}

	if project.Slug == "" {
		project.Slug = slugify(project.Name)
	}

	if !slugPattern.MatchString(project.Slug) {
		return apierror.ValidationError(map[string]string{
			"slug": "slug must be lowercase alphanumeric with hyphens only",
		})
	}

	if project.ID == uuid.Nil {
		project.ID = uuid.New()
	}

	now := timeNow()
	project.CreatedAt = now
	project.UpdatedAt = now

	create := func(txCtx context.Context) error {
		if err := s.projectRepo.Create(txCtx, project); err != nil {
			return err
		}
		return s.createDefaultWorkflow(txCtx, project.ID, now)
	}
	var err error
	switch {
	case s.quotaSvc != nil:
		err = s.quotaSvc.WithCreateProjectQuota(ctx, project.WorkspaceID, project.IsArchived, create)
	default:
		if txRepo, ok := s.projectRepo.(repository.ProjectCreateTransactor); ok {
			err = txRepo.RunProjectCreate(ctx, project.WorkspaceID, create)
		} else {
			err = create(ctx)
		}
	}
	if err != nil {
		return err
	}

	// Creator membership remains best effort after the workflow commits.
	ctx = repository.WithWorkspaceID(ctx, project.WorkspaceID)
	// Auto-add the creator as a project member with admin role.
	if s.projectMemberRepo != nil {
		actorID, actorType := actorctx.FromContext(ctx)
		if actorID != uuid.Nil {
			now := time.Now()
			member := &domain.ProjectMember{
				ID:        uuid.New(),
				ProjectID: project.ID,
				Role:      domain.ProjectRoleAdmin,
				CreatedAt: now,
				UpdatedAt: now,
			}
			switch actorType {
			case domain.ActorTypeUser:
				member.UserID = &actorID
			case domain.ActorTypeAgent:
				member.AgentID = &actorID
			}
			if err := s.projectMemberRepo.Create(ctx, member); err != nil {
				slog.Warn("project: failed to auto-add creator to project_members", "project_id", project.ID, "error", err)
				// Non-fatal: project is created, membership can be added manually.
			} else if member.UserID != nil {
				publishProjectMemberEvent(ctx, s.events, extensions.EventProjectMemberAdded, project.WorkspaceID, project.ID, *member.UserID, member.Role)
			}
		}
	}

	s.publish(ctx, "project.created", project)
	return nil
}

func (s *projectService) createDefaultWorkflow(ctx context.Context, projectID uuid.UUID, now time.Time) error {
	var reviewID, todoID uuid.UUID
	for _, ds := range defaultStatuses {
		status := &domain.TaskStatus{
			ID:        uuid.New(),
			ProjectID: projectID,
			Name:      ds.Name,
			Slug:      ds.Slug,
			Color:     ds.Color,
			Category:  ds.Category,
			IsDefault: ds.IsDefault,
			Position:  ds.Position,
		}
		if err := s.statusRepo.Create(ctx, status); err != nil {
			return err
		}
		switch status.Category {
		case domain.StatusCategoryReview:
			reviewID = status.ID
		case domain.StatusCategoryTodo:
			todoID = status.ID
		}
	}
	if s.autoTransRuleRepo == nil {
		return nil
	}
	for _, rule := range []struct {
		trigger domain.AutoTransitionTrigger
		target  uuid.UUID
	}{
		{domain.TriggerAllSubtasksDone, reviewID},
		{domain.TriggerBlockingDepResolved, todoID},
	} {
		if err := s.autoTransRuleRepo.Create(ctx, &domain.AutoTransitionRule{
			ID:             uuid.New(),
			ProjectID:      projectID,
			Trigger:        rule.trigger,
			TargetStatusID: rule.target,
			IsEnabled:      true,
			CreatedAt:      now,
			UpdatedAt:      now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// GetByID retrieves a project by its ID.
func (s *projectService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Project, error) {
	project, err := s.projectRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apierror.NotFound("Project")
	}
	return project, nil
}

// Update validates that the project exists and persists changes.
func (s *projectService) Update(ctx context.Context, project *domain.Project) error {
	existing, err := s.projectRepo.GetByID(ctx, project.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Project")
	}

	project.UpdatedAt = timeNow()
	if err := s.projectRepo.Update(ctx, project); err != nil {
		return err
	}
	s.publish(ctx, "project.updated", project)
	return nil
}

// Archive sets is_archived=true on the project.
func (s *projectService) Archive(ctx context.Context, id uuid.UUID) error {
	project, err := s.projectRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if project == nil {
		return apierror.NotFound("Project")
	}

	project.IsArchived = true
	project.UpdatedAt = timeNow()
	if err := s.projectRepo.Update(ctx, project); err != nil {
		return err
	}
	s.publish(ctx, "project.updated", project)
	return nil
}

// Unarchive sets is_archived=false on the project.
func (s *projectService) Unarchive(ctx context.Context, id uuid.UUID) error {
	project, err := s.projectRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if project == nil {
		return apierror.NotFound("Project")
	}

	var updated domain.Project
	if s.quotaSvc != nil {
		needUpdate := false
		if err := s.quotaSvc.WithUnarchiveProjectQuotaIf(ctx, project.WorkspaceID, func(txCtx context.Context) (bool, error) {
			// Re-read is_archived inside the workspace lock to eliminate TOCTOU.
			fresh, getErr := s.projectRepo.GetByID(txCtx, id)
			if getErr != nil {
				return false, getErr
			}
			if fresh == nil {
				return false, apierror.NotFound("Project")
			}
			updated = *fresh
			if !fresh.IsArchived {
				return false, nil
			}
			needUpdate = true
			updated.IsArchived = false
			updated.UpdatedAt = timeNow()
			return true, nil
		}, func(txCtx context.Context) error {
			if !needUpdate {
				return nil
			}
			return s.projectRepo.Update(txCtx, &updated)
		}); err != nil {
			return err
		}
		if !needUpdate {
			return nil
		}
	} else {
		updated = *project
		updated.IsArchived = false
		updated.UpdatedAt = timeNow()
		if err := s.projectRepo.Update(ctx, &updated); err != nil {
			return err
		}
	}
	*project = updated
	s.publish(ctx, "project.updated", project)
	return nil
}

// Delete soft-deletes the project together with its tasks and documents.
// Unlike Archive it is not reversible from the API: the row is gone from every
// read, and its slug is freed for reuse.
func (s *projectService) Delete(ctx context.Context, id uuid.UUID) error {
	return s.projectRepo.Delete(ctx, id)
}

// List returns a paginated list of projects for the given workspace.
func (s *projectService) List(ctx context.Context, workspaceID uuid.UUID, filter repository.ProjectFilter, pg pagination.Params) (*pagination.Page[domain.Project], error) {
	pg.Normalize()
	return s.projectRepo.List(ctx, workspaceID, filter, pg)
}
