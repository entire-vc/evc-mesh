package repository

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// WorkspaceQuotaMeta holds workspace-level billing/quota metadata fetched inside
// a read snapshot or transaction.
type WorkspaceQuotaMeta struct {
	WorkspaceID        uuid.UUID
	OwnerID            uuid.UUID
	BillingPlanID      string
	BillingCustomerID  string
	Quota              *domain.WorkspaceQuota
	OwnerMaxWorkspaces *int
	LastActivityAt     *time.Time
}

// QuotaTxReader exposes canonical quota reads executed strictly inside the
// caller's locked database transaction.
type QuotaTxReader interface {
	GetUserQuota(ctx context.Context, userID uuid.UUID) (*domain.UserQuota, error)
	CountOwnedWorkspaces(ctx context.Context, userID uuid.UUID) (int, error)
	GetWorkspacePlanAndQuota(ctx context.Context, workspaceID uuid.UUID) (planID string, q *domain.WorkspaceQuota, err error)
	CountWorkspaceUsers(ctx context.Context, workspaceID uuid.UUID) (activeMembers int, pendingNonMemberInvites int, err error)
	HasMemberOrPendingInvite(ctx context.Context, workspaceID uuid.UUID, email string) (bool, error)
	CountWorkspaceAgents(ctx context.Context, workspaceID uuid.UUID) (int, error)
	CountWorkspaceProjects(ctx context.Context, workspaceID uuid.UUID) (active int, total int, err error)
	SumWorkspaceStorageBytes(ctx context.Context, workspaceID uuid.UUID) (int64, error)
	CountWorkspaceTasks(ctx context.Context, workspaceID uuid.UUID) (int, error)
	CountWorkspaceDocs(ctx context.Context, workspaceID uuid.UUID) (int, error)
	CountWorkspaceMemories(ctx context.Context, workspaceID uuid.UUID) (int, error)
}

// QuotaRepository persists and enforces workspace/user quotas atomically.
type QuotaRepository interface {
	RunWithUserLock(ctx context.Context, userID uuid.UUID, fn func(txCtx context.Context, q QuotaTxReader) error) error
	RunWithWorkspaceLock(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context, q QuotaTxReader) error) error
	ResolveTaskWorkspace(ctx context.Context, taskID uuid.UUID) (uuid.UUID, error)
	GetWorkspaceSnapshot(ctx context.Context, workspaceID uuid.UUID) (*WorkspaceQuotaMeta, domain.WorkspaceQuotaUsage, error)
	GetReadOnlyState(ctx context.Context, workspaceID uuid.UUID) (domain.ReadOnlyState, error)
	TouchLastActivity(ctx context.Context, workspaceID uuid.UUID) error
	UpdateWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID, req domain.UpdateWorkspaceLimitsRequest, actorLabel string) error
	ListAdminWorkspaces(ctx context.Context, filter domain.AdminWorkspaceFilter) ([]domain.AdminWorkspaceSummary, int, error)
}
