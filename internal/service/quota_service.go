package service

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type instanceAdminCtxKey struct{}

// WithInstanceAdmin marks ctx as belonging to a verified human instance admin.
// Only handlers that verified InstanceAdminChecker should set this to true.
func WithInstanceAdmin(ctx context.Context, isAdmin bool) context.Context {
	return context.WithValue(ctx, instanceAdminCtxKey{}, isAdmin)
}

// IsInstanceAdmin reports whether ctx was tagged as a human instance admin.
func IsInstanceAdmin(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(instanceAdminCtxKey{}).(bool)
	return v
}

// QuotaService enforces instance-default and per-workspace/user quotas
// atomically under row locks, and serves admin/self-service limit views.
type QuotaService interface {
	AllowWorkspaceCreate() bool
	AllowWorkspaceDelete() bool
	WithCreateWorkspaceQuota(ctx context.Context, ownerID uuid.UUID, fn func(txCtx context.Context) error) error
	CheckWorkspaceDelete(ctx context.Context) error
	WithAddUserQuota(ctx context.Context, workspaceID uuid.UUID, email string, fn func(txCtx context.Context) error) error
	WithAddAgentQuota(ctx context.Context, workspaceID uuid.UUID, alreadyCounted bool, fn func(txCtx context.Context) error) error
	WithCreateProjectQuota(ctx context.Context, workspaceID uuid.UUID, isArchived bool, fn func(txCtx context.Context) error) error
	WithUnarchiveProjectQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error
	WithUnarchiveProjectQuotaIf(ctx context.Context, workspaceID uuid.UUID, shouldCheck func(txCtx context.Context) (bool, error), fn func(txCtx context.Context) error) error
	WithStorageQuotaForTask(ctx context.Context, taskID uuid.UUID, incomingBytes int64, fn func(txCtx context.Context) error) error
	WithStorageQuotaForWorkspace(ctx context.Context, workspaceID uuid.UUID, incomingBytes int64, fn func(txCtx context.Context) error) error
	CheckStorageQuotaPrecheck(ctx context.Context, workspaceID uuid.UUID, incomingBytes int64) error
	WithCreateTaskQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error
	WithCreateDocQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error
	CheckDocQuotaPrecheck(ctx context.Context, workspaceID uuid.UUID) error
	WithCreateMemoryQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error
	WithMemoryWriteQuota(ctx context.Context, workspaceID uuid.UUID, isNew func(txCtx context.Context) (bool, error), fn func(txCtx context.Context) error) error
	GetWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID) (*domain.WorkspaceLimitsSnapshot, error)
	UpdateWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID, req domain.UpdateWorkspaceLimitsRequest, actorLabel string) (*domain.WorkspaceLimitsSnapshot, error)
	ListAdminWorkspaces(ctx context.Context, filter domain.AdminWorkspaceFilter) ([]domain.AdminWorkspaceSummary, int, error)
	GetReadOnlyState(ctx context.Context, workspaceID uuid.UUID) (domain.ReadOnlyState, error)
	TouchLastActivity(ctx context.Context, workspaceID uuid.UUID) error
}

type quotaService struct {
	repo repository.QuotaRepository
	cfg  config.QuotaConfig
}

// NewQuotaService constructs a QuotaService backed by repo and instance config.
func NewQuotaService(repo repository.QuotaRepository, cfg config.QuotaConfig) QuotaService {
	return &quotaService{repo: repo, cfg: cfg}
}

func (s *quotaService) AllowWorkspaceCreate() bool { return s.cfg.AllowWorkspaceCreate }
func (s *quotaService) AllowWorkspaceDelete() bool { return s.cfg.AllowWorkspaceDelete }

func effectiveLimitInt(override *int, def int) int {
	if override != nil {
		if *override <= 0 {
			return 0
		}
		return *override
	}
	if def <= 0 {
		return 0
	}
	return def
}

func effectiveLimitInt64(override *int64, def int64) int64 {
	if override != nil {
		if *override <= 0 {
			return 0
		}
		return *override
	}
	if def <= 0 {
		return 0
	}
	return def
}

func intPtrIfPositive(v int) *int {
	if v <= 0 {
		return nil
	}
	n := v
	return &n
}

func int64PtrIfPositive(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	n := v
	return &n
}

func (s *quotaService) WithCreateWorkspaceQuota(ctx context.Context, ownerID uuid.UUID, fn func(txCtx context.Context) error) error {
	if !s.cfg.AllowWorkspaceCreate && !IsInstanceAdmin(ctx) {
		return apierror.WorkspaceCreationDisabled()
	}
	return s.repo.RunWithUserLock(ctx, ownerID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		uq, err := q.GetUserQuota(txCtx, ownerID)
		if err != nil {
			return err
		}
		var override *int
		if uq != nil {
			override = uq.MaxOwnedWorkspaces
		}
		limit := effectiveLimitInt(override, s.cfg.MaxOwnedWorkspacesPerUser)
		if limit > 0 {
			count, err := q.CountOwnedWorkspaces(txCtx, ownerID)
			if err != nil {
				return err
			}
			if count >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceWorkspaces, int64(count), int64(limit), "", s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) CheckWorkspaceDelete(ctx context.Context) error {
	if !s.cfg.AllowWorkspaceDelete && !IsInstanceAdmin(ctx) {
		return apierror.WorkspaceDeletionDisabled()
	}
	return nil
}

func (s *quotaService) WithAddUserQuota(ctx context.Context, workspaceID uuid.UUID, email string, fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int
		if wq != nil {
			// Public invite acceptance bypasses the route guard. Check under the
			// workspace lock before the pending-invite and unlimited shortcuts.
			if wq.ReadOnlyMode {
				var reason string
				if wq.ReadOnlyReason != nil {
					reason = *wq.ReadOnlyReason
				}
				return apierror.WorkspaceReadOnly(reason)
			}
			override = wq.MaxUsers
		}
		limit := effectiveLimitInt(override, s.cfg.DefaultMaxUsersPerWorkspace)
		if limit > 0 {
			if strings.TrimSpace(email) != "" {
				exists, err := q.HasMemberOrPendingInvite(txCtx, workspaceID, email)
				if err != nil {
					return err
				}
				if exists {
					return fn(txCtx)
				}
			}
			active, pending, err := q.CountWorkspaceUsers(txCtx, workspaceID)
			if err != nil {
				return err
			}
			current := active + pending
			if current >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceUsers, int64(current), int64(limit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) WithAddAgentQuota(ctx context.Context, workspaceID uuid.UUID, alreadyCounted bool, fn func(txCtx context.Context) error) error {
	if alreadyCounted {
		return fn(ctx)
	}
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int
		if wq != nil {
			override = wq.MaxAgents
		}
		limit := effectiveLimitInt(override, s.cfg.DefaultMaxAgentsPerWorkspace)
		if limit > 0 {
			count, err := q.CountWorkspaceAgents(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if count >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceAgents, int64(count), int64(limit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) WithCreateProjectQuota(ctx context.Context, workspaceID uuid.UUID, isArchived bool, fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var maxActiveOverride, maxTotalOverride *int
		if wq != nil {
			maxActiveOverride = wq.MaxProjects
			maxTotalOverride = wq.MaxTotalProjects
		}
		activeLimit := effectiveLimitInt(maxActiveOverride, s.cfg.DefaultMaxProjectsPerWorkspace)
		totalLimit := effectiveLimitInt(maxTotalOverride, s.cfg.DefaultMaxTotalProjectsPerWorkspace)
		if activeLimit > 0 || totalLimit > 0 {
			active, total, err := q.CountWorkspaceProjects(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if !isArchived && activeLimit > 0 && active >= activeLimit {
				return apierror.QuotaExceeded(domain.QuotaResourceProjects, int64(active), int64(activeLimit), planID, s.cfg.UpgradeURL)
			}
			if totalLimit > 0 && total >= totalLimit {
				return apierror.QuotaExceeded(domain.QuotaResourceTotalProjects, int64(total), int64(totalLimit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) WithUnarchiveProjectQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error {
	return s.WithUnarchiveProjectQuotaIf(ctx, workspaceID, nil, fn)
}

func (s *quotaService) WithUnarchiveProjectQuotaIf(ctx context.Context, workspaceID uuid.UUID, shouldCheck func(txCtx context.Context) (bool, error), fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		if shouldCheck != nil {
			check, err := shouldCheck(txCtx)
			if err != nil {
				return err
			}
			if !check {
				return fn(txCtx)
			}
		}
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int
		if wq != nil {
			override = wq.MaxProjects
		}
		limit := effectiveLimitInt(override, s.cfg.DefaultMaxProjectsPerWorkspace)
		if limit > 0 {
			active, _, err := q.CountWorkspaceProjects(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if active >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceProjects, int64(active), int64(limit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) WithStorageQuotaForTask(ctx context.Context, taskID uuid.UUID, incomingBytes int64, fn func(txCtx context.Context) error) error {
	wsID, err := s.repo.ResolveTaskWorkspace(ctx, taskID)
	if err != nil {
		return err
	}
	return s.WithStorageQuotaForWorkspace(ctx, wsID, incomingBytes, fn)
}

func (s *quotaService) WithStorageQuotaForWorkspace(ctx context.Context, workspaceID uuid.UUID, incomingBytes int64, fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int64
		if wq != nil {
			override = wq.MaxStorageBytes
		}
		limit := effectiveLimitInt64(override, s.cfg.DefaultMaxStorageBytes)
		if limit > 0 {
			used, err := q.SumWorkspaceStorageBytes(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if used >= limit || incomingBytes > limit-used {
				return apierror.QuotaExceeded(domain.QuotaResourceStorageBytes, used, limit, planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

// CheckStorageQuotaPrecheck performs a non-locking workspace storage quota
// check (used by two-step upload session creation; the authoritative locked
// check still runs on confirm).
func (s *quotaService) CheckStorageQuotaPrecheck(ctx context.Context, workspaceID uuid.UUID, incomingBytes int64) error {
	meta, usage, err := s.repo.GetWorkspaceSnapshot(ctx, workspaceID)
	if err != nil {
		return err
	}
	var override *int64
	if meta.Quota != nil {
		override = meta.Quota.MaxStorageBytes
	}
	limit := effectiveLimitInt64(override, s.cfg.DefaultMaxStorageBytes)
	if limit > 0 && (usage.StorageBytes >= limit || incomingBytes > limit-usage.StorageBytes) {
		return apierror.QuotaExceeded(domain.QuotaResourceStorageBytes, usage.StorageBytes, limit, meta.BillingPlanID, s.cfg.UpgradeURL)
	}
	return nil
}

func (s *quotaService) WithCreateTaskQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int
		if wq != nil {
			override = wq.MaxTasks
		}
		limit := effectiveLimitInt(override, s.cfg.DefaultMaxTasksPerWorkspace)
		if limit > 0 {
			count, err := q.CountWorkspaceTasks(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if count >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceTasks, int64(count), int64(limit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) WithCreateDocQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int
		if wq != nil {
			override = wq.MaxDocs
		}
		limit := effectiveLimitInt(override, s.cfg.DefaultMaxDocsPerWorkspace)
		if limit > 0 {
			count, err := q.CountWorkspaceDocs(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if count >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceDocs, int64(count), int64(limit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

// CheckDocQuotaPrecheck performs a non-locking workspace document quota check
// before uploading a document body to object storage. The authoritative locked
// check still runs inside WithCreateDocQuota around document creation.
func (s *quotaService) CheckDocQuotaPrecheck(ctx context.Context, workspaceID uuid.UUID) error {
	meta, usage, err := s.repo.GetWorkspaceSnapshot(ctx, workspaceID)
	if err != nil {
		return err
	}
	var override *int
	if meta.Quota != nil {
		override = meta.Quota.MaxDocs
	}
	limit := effectiveLimitInt(override, s.cfg.DefaultMaxDocsPerWorkspace)
	if limit > 0 && usage.Docs >= limit {
		return apierror.QuotaExceeded(domain.QuotaResourceDocs, int64(usage.Docs), int64(limit), meta.BillingPlanID, s.cfg.UpgradeURL)
	}
	return nil
}

func (s *quotaService) WithCreateMemoryQuota(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context) error) error {
	return s.WithMemoryWriteQuota(ctx, workspaceID, nil, fn)
}

func (s *quotaService) WithMemoryWriteQuota(ctx context.Context, workspaceID uuid.UUID, isNew func(txCtx context.Context) (bool, error), fn func(txCtx context.Context) error) error {
	return s.repo.RunWithWorkspaceLock(ctx, workspaceID, func(txCtx context.Context, q repository.QuotaTxReader) error {
		if isNew != nil {
			creating, err := isNew(txCtx)
			if err != nil {
				return err
			}
			if !creating {
				return fn(txCtx)
			}
		}
		planID, wq, err := q.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		var override *int
		if wq != nil {
			override = wq.MaxMemories
		}
		limit := effectiveLimitInt(override, s.cfg.DefaultMaxMemoriesPerWorkspace)
		if limit > 0 {
			count, err := q.CountWorkspaceMemories(txCtx, workspaceID)
			if err != nil {
				return err
			}
			if count >= limit {
				return apierror.QuotaExceeded(domain.QuotaResourceMemories, int64(count), int64(limit), planID, s.cfg.UpgradeURL)
			}
		}
		return fn(txCtx)
	})
}

func (s *quotaService) GetWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID) (*domain.WorkspaceLimitsSnapshot, error) {
	return s.getWorkspaceLimits(ctx, workspaceID, false)
}

func (s *quotaService) getWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID, includeBillingCustomerID bool) (*domain.WorkspaceLimitsSnapshot, error) {
	meta, usage, err := s.repo.GetWorkspaceSnapshot(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	wq := meta.Quota
	var (
		oUsers, oAgents, oProj, oTotalProj, oTasks, oDocs, oMem *int
		oStorage                                                *int64
		readOnly                                                bool
		readOnlyReason                                          *string
		expiresAt                                               *time.Time
	)
	if wq != nil {
		oUsers = wq.MaxUsers
		oAgents = wq.MaxAgents
		oProj = wq.MaxProjects
		oTotalProj = wq.MaxTotalProjects
		oStorage = wq.MaxStorageBytes
		oTasks = wq.MaxTasks
		oDocs = wq.MaxDocs
		oMem = wq.MaxMemories
		readOnly = wq.ReadOnlyMode
		readOnlyReason = wq.ReadOnlyReason
		expiresAt = wq.ExpiresAt
	}
	billingCustomerID := ""
	if includeBillingCustomerID {
		billingCustomerID = meta.BillingCustomerID
	}
	return &domain.WorkspaceLimitsSnapshot{
		WorkspaceID:       meta.WorkspaceID,
		PlanID:            meta.BillingPlanID,
		BillingCustomerID: billingCustomerID,
		Usage:             usage,
		Limits: domain.WorkspaceQuotaLimits{
			MaxUsers:         intPtrIfPositive(effectiveLimitInt(oUsers, s.cfg.DefaultMaxUsersPerWorkspace)),
			MaxAgents:        intPtrIfPositive(effectiveLimitInt(oAgents, s.cfg.DefaultMaxAgentsPerWorkspace)),
			MaxProjects:      intPtrIfPositive(effectiveLimitInt(oProj, s.cfg.DefaultMaxProjectsPerWorkspace)),
			MaxTotalProjects: intPtrIfPositive(effectiveLimitInt(oTotalProj, s.cfg.DefaultMaxTotalProjectsPerWorkspace)),
			MaxStorageBytes:  int64PtrIfPositive(effectiveLimitInt64(oStorage, s.cfg.DefaultMaxStorageBytes)),
			MaxTasks:         intPtrIfPositive(effectiveLimitInt(oTasks, s.cfg.DefaultMaxTasksPerWorkspace)),
			MaxDocs:          intPtrIfPositive(effectiveLimitInt(oDocs, s.cfg.DefaultMaxDocsPerWorkspace)),
			MaxMemories:      intPtrIfPositive(effectiveLimitInt(oMem, s.cfg.DefaultMaxMemoriesPerWorkspace)),
		},
		Overrides: domain.WorkspaceQuotaOverrides{
			MaxUsers:           oUsers,
			MaxAgents:          oAgents,
			MaxProjects:        oProj,
			MaxTotalProjects:   oTotalProj,
			MaxStorageBytes:    oStorage,
			MaxTasks:           oTasks,
			MaxDocs:            oDocs,
			MaxMemories:        oMem,
			MaxOwnedWorkspaces: meta.OwnerMaxWorkspaces,
		},
		ReadOnlyMode:   readOnly,
		ReadOnlyReason: readOnlyReason,
		ExpiresAt:      expiresAt,
		LastActivityAt: meta.LastActivityAt,
		UpgradeURL:     s.cfg.UpgradeURL,
	}, nil
}

func validateUpdateLimitsRequest(req domain.UpdateWorkspaceLimitsRequest) error {
	fields := make(map[string]string)
	checkInt := func(name string, f domain.OptionalNullable[int]) {
		if f.Present && f.Value != nil && *f.Value < 0 {
			fields[name] = name + " must be non-negative"
		}
	}
	checkInt("max_users", req.MaxUsers)
	checkInt("max_agents", req.MaxAgents)
	checkInt("max_projects", req.MaxProjects)
	checkInt("max_total_projects", req.MaxTotalProjects)
	checkInt("max_tasks", req.MaxTasks)
	checkInt("max_docs", req.MaxDocs)
	checkInt("max_memories", req.MaxMemories)
	checkInt("max_owned_workspaces", req.MaxOwnedWorkspaces)
	if req.MaxStorageBytes.Present && req.MaxStorageBytes.Value != nil && *req.MaxStorageBytes.Value < 0 {
		fields["max_storage_bytes"] = "max_storage_bytes must be non-negative"
	}
	if req.ReadOnlyReason.Present && req.ReadOnlyReason.Value != nil && len(*req.ReadOnlyReason.Value) > 64 {
		fields["read_only_reason"] = "read_only_reason must be at most 64 characters"
	}
	if req.BillingPlanID.Present && req.BillingPlanID.Value != nil && len(*req.BillingPlanID.Value) > 50 {
		fields["billing_plan_id"] = "billing_plan_id must be at most 50 characters"
	}
	if req.BillingCustomerID.Present && req.BillingCustomerID.Value != nil && len(*req.BillingCustomerID.Value) > 100 {
		fields["billing_customer_id"] = "billing_customer_id must be at most 100 characters"
	}
	if len(fields) > 0 {
		return apierror.ValidationError(fields)
	}
	return nil
}

func (s *quotaService) UpdateWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID, req domain.UpdateWorkspaceLimitsRequest, actorLabel string) (*domain.WorkspaceLimitsSnapshot, error) {
	if err := validateUpdateLimitsRequest(req); err != nil {
		return nil, err
	}
	if len(actorLabel) > 128 {
		actorLabel = actorLabel[:128]
	}
	if err := s.repo.UpdateWorkspaceLimits(ctx, workspaceID, req, actorLabel); err != nil {
		return nil, err
	}
	return s.getWorkspaceLimits(ctx, workspaceID, true)
}

func (s *quotaService) ListAdminWorkspaces(ctx context.Context, filter domain.AdminWorkspaceFilter) ([]domain.AdminWorkspaceSummary, int, error) {
	return s.repo.ListAdminWorkspaces(ctx, filter)
}

func (s *quotaService) GetReadOnlyState(ctx context.Context, workspaceID uuid.UUID) (domain.ReadOnlyState, error) {
	return s.repo.GetReadOnlyState(ctx, workspaceID)
}

func (s *quotaService) TouchLastActivity(ctx context.Context, workspaceID uuid.UUID) error {
	return s.repo.TouchLastActivity(ctx, workspaceID)
}
