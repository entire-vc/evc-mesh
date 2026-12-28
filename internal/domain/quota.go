package domain

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Quota resource names reported in 402 quota_exceeded responses.
const (
	QuotaResourceWorkspaces    = "workspaces"
	QuotaResourceUsers         = "users"
	QuotaResourceAgents        = "agents"
	QuotaResourceProjects      = "projects"
	QuotaResourceTotalProjects = "total_projects"
	QuotaResourceStorageBytes  = "storage_bytes"
	QuotaResourceTasks         = "tasks"
	QuotaResourceDocs          = "docs"
	QuotaResourceMemories      = "memories"
)

// OptionalNullable distinguishes an omitted JSON field (Present=false), an
// explicit JSON null (Present=true, Value=nil), and a concrete value.
type OptionalNullable[T any] struct {
	Present bool
	Value   *T
}

// UnmarshalJSON tracks field presence and explicit null values.
func (o *OptionalNullable[T]) UnmarshalJSON(data []byte) error {
	o.Present = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// WorkspaceQuota stores per-workspace quota overrides and lifecycle state.
type WorkspaceQuota struct {
	WorkspaceID      uuid.UUID  `json:"workspace_id" db:"workspace_id"`
	MaxUsers         *int       `json:"max_users" db:"max_users"`
	MaxAgents        *int       `json:"max_agents" db:"max_agents"`
	MaxProjects      *int       `json:"max_projects" db:"max_projects"`
	MaxTotalProjects *int       `json:"max_total_projects" db:"max_total_projects"`
	MaxStorageBytes  *int64     `json:"max_storage_bytes" db:"max_storage_bytes"`
	MaxTasks         *int       `json:"max_tasks" db:"max_tasks"`
	MaxDocs          *int       `json:"max_docs" db:"max_docs"`
	MaxMemories      *int       `json:"max_memories" db:"max_memories"`
	ReadOnlyMode     bool       `json:"read_only_mode" db:"read_only_mode"`
	ReadOnlyReason   *string    `json:"read_only_reason" db:"read_only_reason"`
	ExpiresAt        *time.Time `json:"expires_at" db:"expires_at"`
	LastActivityAt   time.Time  `json:"last_activity_at" db:"last_activity_at"`
	UpdatedBy        string     `json:"updated_by" db:"updated_by"`
	UpdatedAt        time.Time  `json:"updated_at" db:"updated_at"`
}

// UserQuota stores per-user quota overrides.
type UserQuota struct {
	UserID             uuid.UUID `json:"user_id" db:"user_id"`
	MaxOwnedWorkspaces *int      `json:"max_owned_workspaces" db:"max_owned_workspaces"`
	UpdatedBy          string    `json:"updated_by" db:"updated_by"`
	UpdatedAt          time.Time `json:"updated_at" db:"updated_at"`
}

// ReadOnlyState is the read-only gate status checked on workspace mutations.
type ReadOnlyState struct {
	ReadOnly bool
	Reason   string
}

// WorkspaceQuotaUsage contains current canonical resource usage for a workspace.
type WorkspaceQuotaUsage struct {
	Users          int   `json:"users"`
	PendingInvites int   `json:"pending_invites"`
	Agents         int   `json:"agents"`
	ActiveProjects int   `json:"active_projects"`
	TotalProjects  int   `json:"total_projects"`
	StorageBytes   int64 `json:"storage_bytes"`
	Tasks          int   `json:"tasks"`
	Docs           int   `json:"docs"`
	Memories       int   `json:"memories"`
}

// WorkspaceQuotaLimits contains effective positive limits; nil means unlimited.
type WorkspaceQuotaLimits struct {
	MaxUsers         *int   `json:"max_users"`
	MaxAgents        *int   `json:"max_agents"`
	MaxProjects      *int   `json:"max_projects"`
	MaxTotalProjects *int   `json:"max_total_projects"`
	MaxStorageBytes  *int64 `json:"max_storage_bytes"`
	MaxTasks         *int   `json:"max_tasks"`
	MaxDocs          *int   `json:"max_docs"`
	MaxMemories      *int   `json:"max_memories"`
}

// WorkspaceQuotaOverrides exposes stored overrides (null means inherit default).
type WorkspaceQuotaOverrides struct {
	MaxUsers           *int   `json:"max_users"`
	MaxAgents          *int   `json:"max_agents"`
	MaxProjects        *int   `json:"max_projects"`
	MaxTotalProjects   *int   `json:"max_total_projects"`
	MaxStorageBytes    *int64 `json:"max_storage_bytes"`
	MaxTasks           *int   `json:"max_tasks"`
	MaxDocs            *int   `json:"max_docs"`
	MaxMemories        *int   `json:"max_memories"`
	MaxOwnedWorkspaces *int   `json:"max_owned_workspaces"`
}

// WorkspaceLimitsSnapshot is the response payload for GET /workspaces/:ws_id/limits
// and PUT /admin/workspaces/:ws_id/limits.
type WorkspaceLimitsSnapshot struct {
	WorkspaceID       uuid.UUID               `json:"workspace_id"`
	PlanID            string                  `json:"plan_id"`
	BillingCustomerID string                  `json:"billing_customer_id,omitempty"`
	Usage             WorkspaceQuotaUsage     `json:"usage"`
	Limits            WorkspaceQuotaLimits    `json:"limits"`
	Overrides         WorkspaceQuotaOverrides `json:"overrides"`
	ReadOnlyMode      bool                    `json:"read_only_mode"`
	ReadOnlyReason    *string                 `json:"read_only_reason"`
	ExpiresAt         *time.Time              `json:"expires_at"`
	LastActivityAt    *time.Time              `json:"last_activity_at"`
	UpgradeURL        string                  `json:"upgrade_url"`
}

// UpdateWorkspaceLimitsRequest is the partial update payload for
// PUT /admin/workspaces/:ws_id/limits.
type UpdateWorkspaceLimitsRequest struct {
	BillingPlanID      OptionalNullable[string]    `json:"billing_plan_id"`
	BillingCustomerID  OptionalNullable[string]    `json:"billing_customer_id"`
	MaxUsers           OptionalNullable[int]       `json:"max_users"`
	MaxAgents          OptionalNullable[int]       `json:"max_agents"`
	MaxProjects        OptionalNullable[int]       `json:"max_projects"`
	MaxTotalProjects   OptionalNullable[int]       `json:"max_total_projects"`
	MaxStorageBytes    OptionalNullable[int64]     `json:"max_storage_bytes"`
	MaxTasks           OptionalNullable[int]       `json:"max_tasks"`
	MaxDocs            OptionalNullable[int]       `json:"max_docs"`
	MaxMemories        OptionalNullable[int]       `json:"max_memories"`
	MaxOwnedWorkspaces OptionalNullable[int]       `json:"max_owned_workspaces"`
	ReadOnlyMode       *bool                       `json:"read_only_mode"`
	ReadOnlyReason     OptionalNullable[string]    `json:"read_only_reason"`
	ExpiresAt          OptionalNullable[time.Time] `json:"expires_at"`
}

// AdminWorkspaceFilter filters GET /admin/workspaces.
type AdminWorkspaceFilter struct {
	PlanID        string
	OwnerID       *uuid.UUID
	ReadOnlyMode  *bool
	ExpiresBefore *time.Time
	Search        string
	Limit         int
	Offset        int
}

// OwnerIdentity identifies a workspace owner across external identity providers.
type OwnerIdentity struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	Email   string `json:"email,omitempty"`
}

// AdminWorkspaceSummary is one item in GET /admin/workspaces.
type AdminWorkspaceSummary struct {
	ID                uuid.UUID       `json:"id"`
	Name              string          `json:"name"`
	Slug              string          `json:"slug"`
	OwnerID           uuid.UUID       `json:"owner_id"`
	BillingPlanID     string          `json:"billing_plan_id"`
	BillingCustomerID string          `json:"billing_customer_id"`
	CreatedAt         time.Time       `json:"created_at"`
	LastActivityAt    time.Time       `json:"last_activity_at"`
	ReadOnlyMode      bool            `json:"read_only_mode"`
	ReadOnlyReason    *string         `json:"read_only_reason"`
	ExpiresAt         *time.Time      `json:"expires_at"`
	OwnerIdentities   []OwnerIdentity `json:"owner_identities"`
}
