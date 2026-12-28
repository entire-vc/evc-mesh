package service

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// slugPattern matches a valid slug: lowercase alphanumeric and hyphens,
// must start and end with an alphanumeric character.
var slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type workspaceService struct {
	workspaceRepo       repository.WorkspaceRepository
	workspaceMemberRepo repository.WorkspaceMemberRepository
	activityRepo        repository.ActivityLogRepository
	quotaSvc            QuotaService
}

// SetQuotaService wires optional quota enforcement into workspace creation and deletion.
func (s *workspaceService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// NewWorkspaceService returns a new WorkspaceService backed by the given repositories.
func NewWorkspaceService(
	workspaceRepo repository.WorkspaceRepository,
	activityRepo repository.ActivityLogRepository,
	memberRepos ...repository.WorkspaceMemberRepository,
) WorkspaceService {
	s := &workspaceService{
		workspaceRepo: workspaceRepo,
		activityRepo:  activityRepo,
	}
	if len(memberRepos) > 0 {
		s.workspaceMemberRepo = memberRepos[0]
	}
	return s
}

// Create validates and persists a new workspace.
func (s *workspaceService) Create(ctx context.Context, workspace *domain.Workspace) error {
	if strings.TrimSpace(workspace.Name) == "" {
		return apierror.ValidationError(map[string]string{
			"name": "name is required",
		})
	}

	// A workspace with no owner is unrecoverable through the API: every
	// permission check in this codebase resolves a caller's role via
	// workspace_members, and OwnerID==Nil means that auto-add-membership step
	// below never runs — the workspace exists but nothing can read, write, or
	// delete it (a real orphan reached exactly this way,
	// repaired by hand). The handler already refuses the one caller class that
	// used to produce this (agents have no user_id to fall back to), but
	// enforcing it here too means a future second caller of this method can't
	// reintroduce the same ghost by skipping that check.
	if workspace.OwnerID == uuid.Nil {
		return apierror.ValidationError(map[string]string{
			"owner_id": "a workspace must have an owner",
		})
	}

	if workspace.Slug == "" {
		workspace.Slug = slugify(workspace.Name)
	}

	if !slugPattern.MatchString(workspace.Slug) {
		return apierror.ValidationError(map[string]string{
			"slug": "slug must be lowercase alphanumeric with hyphens only",
		})
	}

	if workspace.ID == uuid.Nil {
		workspace.ID = uuid.New()
	}

	now := timeNow()
	workspace.CreatedAt = now
	workspace.UpdatedAt = now

	if s.quotaSvc != nil {
		if err := s.quotaSvc.WithCreateWorkspaceQuota(ctx, workspace.OwnerID, func(txCtx context.Context) error {
			return s.workspaceRepo.Create(txCtx, workspace)
		}); err != nil {
			return err
		}
	} else if err := s.workspaceRepo.Create(ctx, workspace); err != nil {
		return err
	}

	// Auto-add the creator as workspace owner.
	if workspace.OwnerID != uuid.Nil && s.workspaceMemberRepo != nil {
		now := time.Now()
		member := &domain.WorkspaceMember{
			ID:          uuid.New(),
			WorkspaceID: workspace.ID,
			UserID:      workspace.OwnerID,
			Role:        domain.RoleOwner,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := s.workspaceMemberRepo.Create(ctx, member); err != nil {
			slog.Warn("workspace: failed to add creator as member", "workspace_id", workspace.ID, "error", err)
			// Non-fatal: workspace is created, membership can be added manually.
		}
	}

	return nil
}

// GetByID retrieves a workspace by its ID.
func (s *workspaceService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Workspace, error) {
	ws, err := s.workspaceRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, apierror.NotFound("Workspace")
	}
	return ws, nil
}

// GetBySlug retrieves a workspace by its slug.
func (s *workspaceService) GetBySlug(ctx context.Context, slug string) (*domain.Workspace, error) {
	ws, err := s.workspaceRepo.GetBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, apierror.NotFound("Workspace")
	}
	return ws, nil
}

// Update validates that the workspace exists and persists changes.
func (s *workspaceService) Update(ctx context.Context, workspace *domain.Workspace) error {
	existing, err := s.workspaceRepo.GetByID(ctx, workspace.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Workspace")
	}

	workspace.UpdatedAt = timeNow()
	return s.workspaceRepo.Update(ctx, workspace)
}

// Delete removes a workspace after verifying it exists.
func (s *workspaceService) Delete(ctx context.Context, id uuid.UUID) error {
	if s.quotaSvc != nil {
		if err := s.quotaSvc.CheckWorkspaceDelete(ctx); err != nil {
			return err
		}
	}
	existing, err := s.workspaceRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Workspace")
	}
	return s.workspaceRepo.Delete(ctx, id)
}

// ListByOwner returns all workspaces owned by the given user.
func (s *workspaceService) ListByOwner(ctx context.Context, ownerID uuid.UUID) ([]domain.Workspace, error) {
	return s.workspaceRepo.ListByOwner(ctx, ownerID)
}

// ListForUser returns all workspaces visible to the given user: the ones they
// are a member of plus the ones they own.
func (s *workspaceService) ListForUser(ctx context.Context, userID uuid.UUID) ([]domain.Workspace, error) {
	return s.workspaceRepo.ListForUser(ctx, userID)
}
