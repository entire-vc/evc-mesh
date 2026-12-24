package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// UserRuntimeActor is who calls an operator-level runtime route. It comes from
// authentication middleware, never from request JSON.
type UserRuntimeActor struct {
	UserID    uuid.UUID
	AgentID   uuid.UUID
	Connector bool
}

// UserRuntimeConfig is the operator's "My Runner" document.
type UserRuntimeConfig struct {
	UserID    uuid.UUID       `json:"user_id" db:"user_id"`
	Revision  int64           `json:"revision" db:"revision"`
	Config    json.RawMessage `json:"config" db:"config"`
	UpdatedAt time.Time       `json:"updated_at" db:"updated_at"`
}

// UserRuntimeSave is the body of PUT .../runtime.
type UserRuntimeSave struct {
	IfRevision int64           `json:"if_revision"`
	Config     json.RawMessage `json:"config"`
}

type UserRuntimeHistory struct {
	ID         int64           `json:"id" db:"id"`
	Revision   int64           `json:"revision" db:"revision"`
	Kind       string          `json:"kind" db:"kind"`
	Detail     json.RawMessage `json:"detail" db:"detail"`
	AuthorType string          `json:"author_type" db:"author_type"`
	AuthorID   uuid.UUID       `json:"author_id" db:"author_id"`
	CreatedAt  time.Time       `json:"created_at" db:"created_at"`
}

type UserRuntimeManager struct {
	AgentID   uuid.UUID `json:"agent_id" db:"agent_id"`
	AgentName string    `json:"agent_name" db:"agent_name"`
	GrantedAt time.Time `json:"granted_at" db:"granted_at"`
}

type AgentRuntimeLim struct {
	MaxConcurrentTasks int `json:"max_concurrent_tasks"`
}

// AgentRuntimeView is the answer of GET /agents/me/runtime.
type AgentRuntimeView struct {
	AgentID          uuid.UUID       `json:"agent_id"`
	OperatorUserID   *uuid.UUID      `json:"operator_user_id"`
	Revision         int64           `json:"revision"`
	Profile          json.RawMessage `json:"profile"`
	Resources        json.RawMessage `json:"resources"`
	Limits           AgentRuntimeLim `json:"limits"`
	RuntimeManager   bool            `json:"runtime_manager"`
	OperatorResolved bool            `json:"operator_resolved"`
}

// RuntimeController is the live-or-lapsed lease of the runner that drives an agent.
type RuntimeController struct {
	RunnerID       string    `json:"runner_id"`
	Name           string    `json:"name"`
	Host           string    `json:"host"`
	Version        string    `json:"version"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
	Live           bool      `json:"live"`
}

type ReceivingBindingRef struct {
	ResourceOwnerWorkspaceID uuid.UUID `json:"resource_owner_workspace_id"`
	BindingRef               string    `json:"binding_ref"`
}

// OperatorAgent is one row of GET /me/runtime/agents.
type OperatorAgent struct {
	AgentID            uuid.UUID          `json:"agent_id"`
	Name               string             `json:"name"`
	OperatorUserID     *uuid.UUID         `json:"operator_user_id"`
	MaxConcurrentTasks int                `json:"max_concurrent_tasks"`
	RuntimeManager     bool               `json:"runtime_manager"`
	Controller         *RuntimeController `json:"controller"`
	// Receiving points at the pool owner's binding that admits this agent when the
	// pool belongs to another workspace. It carries no catalog content. Only for the receiving workspace's admin.
	Receiving *ReceivingBindingRef `json:"receiving,omitempty"`
}

type RunnerAgent struct {
	AgentID uuid.UUID `json:"agent_id"`
	Name    string    `json:"name"`
}

// OperatorRunner is one row of GET /me/runtime/runners: the operator's agents
// grouped by the runner that holds their lease.
type OperatorRunner struct {
	RunnerID       string        `json:"runner_id"`
	Name           string        `json:"name"`
	Host           string        `json:"host"`
	Version        string        `json:"version"`
	LeaseExpiresAt time.Time     `json:"lease_expires_at"`
	Live           bool          `json:"live"`
	Agents         []RunnerAgent `json:"agents"`
}

// UserRuntimeRepository manages operator runtime config, managers, limits, and controller views.
type UserRuntimeRepository interface {
	Get(ctx context.Context, actor UserRuntimeActor) (UserRuntimeConfig, error)
	Save(ctx context.Context, actor UserRuntimeActor, in UserRuntimeSave) (UserRuntimeConfig, error)
	GetAsManager(ctx context.Context, actor UserRuntimeActor) (UserRuntimeConfig, error)
	SaveAsManager(ctx context.Context, actor UserRuntimeActor, in UserRuntimeSave) (UserRuntimeConfig, error)
	History(ctx context.Context, actor UserRuntimeActor, limit int) ([]UserRuntimeHistory, error)
	HistoryAsManager(ctx context.Context, actor UserRuntimeActor, limit int) ([]UserRuntimeHistory, error)
	SetLimits(ctx context.Context, actor UserRuntimeActor, agent uuid.UUID, limit int) error
	SetLimitsAsManager(ctx context.Context, actor UserRuntimeActor, agent uuid.UUID, limit int) error
	Managers(ctx context.Context, actor UserRuntimeActor) ([]UserRuntimeManager, error)
	GrantManager(ctx context.Context, actor UserRuntimeActor, agent uuid.UUID) error
	RevokeManager(ctx context.Context, actor UserRuntimeActor, agent uuid.UUID) error
	AgentRuntime(ctx context.Context, actor UserRuntimeActor) (*AgentRuntimeView, error)
	WorkspaceAdmin(ctx context.Context, ws, user uuid.UUID) (bool, error)
	ManagerWorkspace(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID) (uuid.UUID, error)
	OperatorAgents(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID) ([]OperatorAgent, error)
	OperatorAgentsAsManager(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID) ([]OperatorAgent, error)
	OperatorRunners(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID) ([]OperatorRunner, error)
	OperatorRunnersAsManager(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID) ([]OperatorRunner, error)
}

const (
	RepositoryAccessHistoryDefaultLimit = 20
	RepositoryAccessHistoryMaxLimit     = 100
)

// AgentRepositoryAccessPut is the body of PUT /agents/{id}/repository-access.
type AgentRepositoryAccessPut struct {
	ExpectedRevision *int64                 `json:"expected_revision"`
	Repositories     []domain.RepositoryRef `json:"repositories"`
}

// AgentRepositoryAccessAudit is the metadata of the agent_activity_log event
// domain.AgentRepositoryAccessChangedEvent.
type AgentRepositoryAccessAudit struct {
	ActorType       string                 `json:"actor_type"` // user | agent
	ActorID         uuid.UUID              `json:"actor_id"`
	OldRevision     int64                  `json:"old_revision"`
	NewRevision     int64                  `json:"new_revision"`
	OldRepositories []domain.RepositoryRef `json:"old_repositories"`
	NewRepositories []domain.RepositoryRef `json:"new_repositories"`
}

// RepositoryAccessState is one side of a history entry.
type RepositoryAccessState struct {
	Revision     int64                  `json:"revision"`
	Repositories []domain.RepositoryRef `json:"repositories"`
}

// RepositoryAccessActor names who made a change.
type RepositoryAccessActor struct {
	Type string    `json:"type"` // user | agent
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// RepositoryAccessHistoryItem is one write.
type RepositoryAccessHistoryItem struct {
	ID        uuid.UUID              `json:"id"`
	CreatedAt time.Time              `json:"created_at"`
	Actor     RepositoryAccessActor  `json:"actor"`
	Old       *RepositoryAccessState `json:"old"`
	New       RepositoryAccessState  `json:"new"`
}

// RepositoryAccessHistoryPage is GET /agents/{id}/repository-access/history.
type RepositoryAccessHistoryPage struct {
	Items      []RepositoryAccessHistoryItem `json:"items"`
	NextCursor *string                       `json:"next_cursor"`
}

// AgentRepositoryAccessRepository manages per-agent repository access allowlists and audit history.
type AgentRepositoryAccessRepository interface {
	Get(ctx context.Context, agentID uuid.UUID) (*domain.AgentRepositoryAccess, error)
	Put(ctx context.Context, actor UserRuntimeActor, agentID uuid.UUID, in AgentRepositoryAccessPut) (*domain.AgentRepositoryAccess, error)
	History(ctx context.Context, agentID uuid.UUID, limit int, cursor string) (*RepositoryAccessHistoryPage, error)
}
