package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// Ensure AgentRepo implements repository.AgentRepository at compile time.
var _ repository.AgentRepository = (*AgentRepo)(nil)

// agentRow is the DB row representation (includes deleted_at that the domain model does not have).
type agentRow struct {
	ID                  uuid.UUID          `db:"id"`
	WorkspaceID         uuid.UUID          `db:"workspace_id"`
	ParentAgentID       *uuid.UUID         `db:"parent_agent_id"`
	SupervisorUserID    *uuid.UUID         `db:"supervisor_user_id"`
	Name                string             `db:"name"`
	Slug                string             `db:"slug"`
	AgentType           domain.AgentType   `db:"agent_type"`
	Model               *string            `db:"model"`
	ShortTag            *string            `db:"short_tag"`
	APIKeyHash          string             `db:"api_key_hash"`
	APIKeySHA256        *string            `db:"api_key_sha256"`
	APIKeyPrefix        string             `db:"api_key_prefix"`
	Capabilities        json.RawMessage    `db:"capabilities"`
	MentionWakes        bool               `db:"mention_wakes"`
	Status              domain.AgentStatus `db:"status"`
	LastHeartbeat       *time.Time         `db:"last_heartbeat"`
	HeartbeatStatus     string             `db:"heartbeat_status"`
	HeartbeatMessage    string             `db:"heartbeat_message"`
	HeartbeatMetadata   json.RawMessage    `db:"heartbeat_metadata"`
	CurrentTaskID       *uuid.UUID         `db:"current_task_id"`
	Settings            json.RawMessage    `db:"settings"`
	TotalTasksCompleted int                `db:"total_tasks_completed"`
	TotalErrors         int                `db:"total_errors"`
	ExternalAgentID     *string            `db:"external_agent_id"`
	Role                string             `db:"role"`
	ResponsibilityZone  string             `db:"responsibility_zone"`
	EscalationTo        *json.RawMessage   `db:"escalation_to"`
	AcceptsFrom         json.RawMessage    `db:"accepts_from"`
	MaxConcurrentTasks  int                `db:"max_concurrent_tasks"`
	WorkingHours        string             `db:"working_hours"`
	ProfileDescription  string             `db:"profile_description"`
	CallbackURL         string             `db:"callback_url"`
	ExpiresAt           *time.Time         `db:"expires_at"`
	LastRotatedAt       *time.Time         `db:"last_rotated_at"`
	CreatedAt           time.Time          `db:"created_at"`
	UpdatedAt           time.Time          `db:"updated_at"`
	DeletedAt           *time.Time         `db:"deleted_at"`
	ReaderProjectID     *uuid.UUID         `db:"reader_project_id"`
}

// agentSelectCols is every column agentRow scans, listed explicitly.
//
// It replaces `SELECT *`, which made this repository break on a schema change
// it did not know about: sqlx refuses to scan a column with no matching struct
// field, so the moment migration 20260817092 added api_key_sha256, ANY binary
// compiled before it started failing every agent lookup — including the API-key
// verification — with "missing destination name". A rollback to such a binary
// is exactly that situation. Naming the columns makes an added column invisible
// to older reads; a REMOVED one still breaks, which is the direction that
// should break.
const agentSelectCols = `
	id, workspace_id, parent_agent_id, supervisor_user_id, name, slug, agent_type,
	api_key_hash, api_key_sha256, api_key_prefix, capabilities, mention_wakes, status,
	last_heartbeat, heartbeat_status, heartbeat_message, heartbeat_metadata,
	current_task_id, settings,
	total_tasks_completed, total_errors, external_agent_id,
	role, responsibility_zone, escalation_to, accepts_from,
	max_concurrent_tasks, working_hours, profile_description,
	callback_url, expires_at, last_rotated_at,
	model, short_tag,
	created_at, updated_at, deleted_at, reader_project_id`

// nullIfEmpty is derefString's inverse on the write side: the domain spells
// "not populated" as "", the column spells it as NULL, and the partial unique
// index on api_key_sha256 depends on the NULL spelling to let many un-populated
// rows coexist.
func nullIfEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// derefString flattens a nullable TEXT column to "". The only nullable string
// on this row is api_key_sha256, where NULL means "fast path not populated yet"
// — a state the domain already spells as the empty string.
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (r *agentRow) toDomain() domain.Agent {
	return domain.Agent{
		ID:                  r.ID,
		WorkspaceID:         r.WorkspaceID,
		ParentAgentID:       r.ParentAgentID,
		SupervisorUserID:    r.SupervisorUserID,
		Name:                r.Name,
		Slug:                r.Slug,
		AgentType:           r.AgentType,
		Model:               r.Model,
		ShortTag:            r.ShortTag,
		ReaderProjectID:     r.ReaderProjectID,
		APIKeyHash:          r.APIKeyHash,
		APIKeySHA256:        derefString(r.APIKeySHA256),
		APIKeyPrefix:        r.APIKeyPrefix,
		Capabilities:        r.Capabilities,
		MentionWakes:        r.MentionWakes,
		Status:              r.Status,
		LastHeartbeat:       r.LastHeartbeat,
		HeartbeatStatus:     r.HeartbeatStatus,
		HeartbeatMessage:    r.HeartbeatMessage,
		HeartbeatMetadata:   r.HeartbeatMetadata,
		CurrentTaskID:       r.CurrentTaskID,
		Settings:            r.Settings,
		TotalTasksCompleted: r.TotalTasksCompleted,
		TotalErrors:         r.TotalErrors,
		ExternalAgentID:     r.ExternalAgentID,
		Role:                r.Role,
		ResponsibilityZone:  r.ResponsibilityZone,
		EscalationTo:        r.EscalationTo,
		AcceptsFrom:         r.AcceptsFrom,
		MaxConcurrentTasks:  r.MaxConcurrentTasks,
		WorkingHours:        r.WorkingHours,
		ProfileDescription:  r.ProfileDescription,
		CallbackURL:         r.CallbackURL,
		ExpiresAt:           r.ExpiresAt,
		LastRotatedAt:       r.LastRotatedAt,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
	}
}

func agentRowsToSlice(rows []agentRow) []domain.Agent {
	result := make([]domain.Agent, len(rows))
	for i := range rows {
		result[i] = rows[i].toDomain()
	}
	return result
}

// AgentRepo implements repository.AgentRepository with PostgreSQL.
type AgentRepo struct {
	db       *sqlx.DB
	tenantDB *sqlx.DB
}

// NewAgentRepo creates a new AgentRepo.
func NewAgentRepo(db *sqlx.DB) *AgentRepo {
	return &AgentRepo{db: db}
}

// WithTenantDB configures workspace-scoped reads. A shared pool still needs a
// transaction-local workspace when it connects as a role subject to FORCE RLS.
func (r *AgentRepo) WithTenantDB(tenantDB *sqlx.DB) *AgentRepo {
	r.tenantDB = tenantDB
	return r
}

func (r *AgentRepo) runWorkspaceQuery(ctx context.Context, workspaceID uuid.UUID, fn func(context.Context, dbQueryer) error) error {
	if r.tenantDB == nil {
		return fn(ctx, r.db)
	}
	return withMembershipTx(ctx, r.tenantDB, workspaceID, func(ctx context.Context, tx *sqlx.Tx) error {
		return fn(ctx, tx)
	})
}

func (r *AgentRepo) Create(ctx context.Context, agent *domain.Agent) error {
	const q = `
		INSERT INTO agents (
			id, workspace_id, parent_agent_id, supervisor_user_id, name, slug, agent_type,
			api_key_hash, api_key_prefix, capabilities, status,
			last_heartbeat, current_task_id, settings,
			total_tasks_completed, total_errors,
			role, responsibility_zone, escalation_to, accepts_from,
			max_concurrent_tasks, working_hours, profile_description,
			callback_url,
			expires_at, last_rotated_at,
			created_at, updated_at,
			api_key_sha256, mention_wakes, model, short_tag,
			reader_project_id
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14,
			$15, $16,
			$17, $18, $19, $20,
			$21, $22, $23,
			$24,
			$25, $26,
			$27, $28,
			$29, $30, $31, $32,
			$33
		)
	`
	capabilities := agent.Capabilities
	if capabilities == nil {
		capabilities = json.RawMessage(`{}`)
	}
	settings := agent.Settings
	if settings == nil {
		settings = json.RawMessage(`{}`)
	}
	acceptsFrom := agent.AcceptsFrom
	if acceptsFrom == nil {
		acceptsFrom = json.RawMessage(`["*"]`)
	}
	_, err := r.db.ExecContext(ctx, q,
		agent.ID, agent.WorkspaceID, agent.ParentAgentID, agent.SupervisorUserID, agent.Name, agent.Slug, agent.AgentType,
		agent.APIKeyHash, agent.APIKeyPrefix, capabilities, agent.Status,
		agent.LastHeartbeat, agent.CurrentTaskID, settings,
		agent.TotalTasksCompleted, agent.TotalErrors,
		agent.Role, agent.ResponsibilityZone, agent.EscalationTo, acceptsFrom,
		agent.MaxConcurrentTasks, agent.WorkingHours, agent.ProfileDescription,
		agent.CallbackURL,
		agent.ExpiresAt, agent.LastRotatedAt,
		agent.CreatedAt, agent.UpdatedAt,
		// NULL rather than "" so the partial unique index treats un-populated
		// rows as distinct instead of colliding on the empty string.
		nullIfEmpty(agent.APIKeySHA256), agent.MentionWakes, agent.Model, agent.ShortTag,
		agent.ReaderProjectID,
	)
	return err
}

// createAgentTx and updateAgentTx run the exact same INSERT/UPDATE as Create
// and Update above, against a transaction instead of r.db directly, so
// CreateWithHomeGrant/RotateHomeGrantKey can share them instead of drifting
// from the non-transactional versions over time.
func createAgentTx(ctx context.Context, tx *sqlx.Tx, agent *domain.Agent) error {
	const q = `
		INSERT INTO agents (
			id, workspace_id, parent_agent_id, supervisor_user_id, name, slug, agent_type,
			api_key_hash, api_key_prefix, capabilities, status,
			last_heartbeat, current_task_id, settings,
			total_tasks_completed, total_errors,
			role, responsibility_zone, escalation_to, accepts_from,
			max_concurrent_tasks, working_hours, profile_description,
			callback_url,
			expires_at, last_rotated_at,
			created_at, updated_at,
			api_key_sha256, mention_wakes, model, short_tag,
			reader_project_id
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14,
			$15, $16,
			$17, $18, $19, $20,
			$21, $22, $23,
			$24,
			$25, $26,
			$27, $28,
			$29, $30, $31, $32,
			$33
		)
	`
	capabilities := agent.Capabilities
	if capabilities == nil {
		capabilities = json.RawMessage(`{}`)
	}
	settings := agent.Settings
	if settings == nil {
		settings = json.RawMessage(`{}`)
	}
	acceptsFrom := agent.AcceptsFrom
	if acceptsFrom == nil {
		acceptsFrom = json.RawMessage(`["*"]`)
	}
	_, err := tx.ExecContext(ctx, q,
		agent.ID, agent.WorkspaceID, agent.ParentAgentID, agent.SupervisorUserID, agent.Name, agent.Slug, agent.AgentType,
		agent.APIKeyHash, agent.APIKeyPrefix, capabilities, agent.Status,
		agent.LastHeartbeat, agent.CurrentTaskID, settings,
		agent.TotalTasksCompleted, agent.TotalErrors,
		agent.Role, agent.ResponsibilityZone, agent.EscalationTo, acceptsFrom,
		agent.MaxConcurrentTasks, agent.WorkingHours, agent.ProfileDescription,
		agent.CallbackURL,
		agent.ExpiresAt, agent.LastRotatedAt,
		agent.CreatedAt, agent.UpdatedAt,
		nullIfEmpty(agent.APIKeySHA256), agent.MentionWakes, agent.Model, agent.ShortTag,
		agent.ReaderProjectID,
	)
	return err
}

func updateAgentTx(ctx context.Context, tx *sqlx.Tx, agent *domain.Agent) error {
	const q = `
		UPDATE agents
		SET parent_agent_id = $2, supervisor_user_id = $3, name = $4, slug = $5, agent_type = $6,
		    api_key_hash = $7, api_key_prefix = $8,
		    capabilities = $9, status = $10,
		    last_heartbeat = $11, current_task_id = $12,
		    settings = $13, total_tasks_completed = $14,
		    total_errors = $15,
		    role = $16, responsibility_zone = $17, escalation_to = $18, accepts_from = $19,
		    max_concurrent_tasks = $20, working_hours = $21, profile_description = $22,
		    callback_url = $23,
		    expires_at = $24, last_rotated_at = $25,
		    updated_at = $26,
		    api_key_sha256 = $27,
		    mention_wakes = $28,
		    model = $29,
		    short_tag = $30
		WHERE id = $1 AND deleted_at IS NULL
	`
	capabilities := agent.Capabilities
	if capabilities == nil {
		capabilities = json.RawMessage(`{}`)
	}
	settings := agent.Settings
	if settings == nil {
		settings = json.RawMessage(`{}`)
	}
	acceptsFrom := agent.AcceptsFrom
	if acceptsFrom == nil {
		acceptsFrom = json.RawMessage(`["*"]`)
	}
	res, err := tx.ExecContext(ctx, q,
		agent.ID, agent.ParentAgentID, agent.SupervisorUserID, agent.Name, agent.Slug, agent.AgentType,
		agent.APIKeyHash, agent.APIKeyPrefix,
		capabilities, agent.Status,
		agent.LastHeartbeat, agent.CurrentTaskID,
		settings, agent.TotalTasksCompleted,
		agent.TotalErrors,
		agent.Role, agent.ResponsibilityZone, agent.EscalationTo, acceptsFrom,
		agent.MaxConcurrentTasks, agent.WorkingHours, agent.ProfileDescription,
		agent.CallbackURL,
		agent.ExpiresAt, agent.LastRotatedAt,
		agent.UpdatedAt,
		nullIfEmpty(agent.APIKeySHA256), agent.MentionWakes, agent.Model, agent.ShortTag,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Agent")
	}
	return nil
}

// CreateWithHomeGrant inserts agent and its home agent_workspace_grants row
// in one transaction — see the interface doc for why atomicity is the point.
func (r *AgentRepo) CreateWithHomeGrant(ctx context.Context, agent *domain.Agent) error {
	tx := ambientTxFromContext(ctx)
	ownsTx := tx == nil
	if ownsTx {
		var err error
		tx, err = r.db.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }() // no-op once committed
	}

	if err := createAgentTx(ctx, tx, agent); err != nil {
		return err
	}

	const grantQ = `
		INSERT INTO agent_workspace_grants
			(id, agent_id, workspace_id, role, api_key_prefix, api_key_hash, api_key_sha256, invited_by, created_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, NULLIF($7, ''), NULL, $6)
	`
	if _, err := tx.ExecContext(ctx, grantQ,
		agent.ID, agent.WorkspaceID, domain.RoleMember, agent.APIKeyPrefix, agent.APIKeyHash, agent.CreatedAt, agent.APIKeySHA256,
	); err != nil {
		return err
	}

	if ownsTx {
		return tx.Commit()
	}
	return nil
}

// RotateHomeGrantKey updates agent's key material and, in the same
// transaction, the key material on its home agent_workspace_grants row (if
// any — see the interface doc for why a zero-row match there is not an
// error).
func (r *AgentRepo) RotateHomeGrantKey(ctx context.Context, agent *domain.Agent) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed

	if err := updateAgentTx(ctx, tx, agent); err != nil {
		return err
	}

	const grantQ = `
		UPDATE agent_workspace_grants
		SET api_key_prefix = $3, api_key_hash = $4, api_key_sha256 = NULLIF($5, '')
		WHERE agent_id = $1 AND workspace_id = $2
	`
	if _, err := tx.ExecContext(ctx, grantQ,
		agent.ID, agent.WorkspaceID, agent.APIKeyPrefix, agent.APIKeyHash, agent.APIKeySHA256,
	); err != nil {
		return err
	}

	// New key material has never logged in: the old key's last-used stamp
	// must not be shown against it.
	if _, err := tx.ExecContext(ctx, `UPDATE agents SET api_key_last_used_at = NULL WHERE id = $1`, agent.ID); err != nil {
		return err
	}

	return tx.Commit()
}

// InviteNeedsSlot resolves only the quota decision for a cross-workspace
// invitation, without returning the agent's profile or credentials.
func (r *AgentRepo) InviteNeedsSlot(ctx context.Context, workspaceID, agentID uuid.UUID) (*bool, error) {
	var needsSlot *bool
	err := workspaceGet(ctx, r.db, workspaceID, &needsSlot, `SELECT mesh_agent_needs_slot($1, $2)`, workspaceID, agentID)
	return needsSlot, err
}

func (r *AgentRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Agent, error) {
	const q = `SELECT ` + agentSelectCols + ` FROM agents WHERE id = $1 AND deleted_at IS NULL`
	var row agentRow
	if err := r.db.GetContext(ctx, &row, q, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a := row.toDomain()
	return &a, nil
}

func (r *AgentRepo) GetByAPIKeyPrefix(ctx context.Context, workspaceID uuid.UUID, prefix string) (*domain.Agent, error) {
	const q = `SELECT ` + agentSelectCols + ` FROM agents WHERE workspace_id = $1 AND api_key_prefix = $2 AND deleted_at IS NULL`
	var row agentRow
	if err := r.runWorkspaceQuery(ctx, workspaceID, func(ctx context.Context, db dbQueryer) error {
		return db.GetContext(ctx, &row, q, workspaceID, prefix)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a := row.toDomain()
	return &a, nil
}

// SetAPIKeySHA256 writes the fast-path digest without touching any other
// column, so it can run on the read path without racing a concurrent update to
// the rest of the row.
func (r *AgentRepo) SetAPIKeySHA256(ctx context.Context, agentID uuid.UUID, digest, expectedBcryptHash string) error {
	const q = `
		UPDATE agents
		SET api_key_sha256 = $2
		WHERE id = $1
		  AND deleted_at IS NULL
		  AND api_key_hash = $3
		  AND api_key_sha256 IS DISTINCT FROM $2
	`
	// No rows affected is the normal outcome of a race (the key was rotated, or
	// another request populated the digest first), not an error.
	_, err := r.db.ExecContext(ctx, q, agentID, digest, expectedBcryptHash)
	return err
}

func (r *AgentRepo) Update(ctx context.Context, agent *domain.Agent) error {
	const q = `
		UPDATE agents
		SET parent_agent_id = $2, supervisor_user_id = $3, name = $4, slug = $5, agent_type = $6,
		    api_key_hash = $7, api_key_prefix = $8,
		    capabilities = $9, status = $10,
		    last_heartbeat = $11, current_task_id = $12,
		    settings = $13, total_tasks_completed = $14,
		    total_errors = $15,
		    role = $16, responsibility_zone = $17, escalation_to = $18, accepts_from = $19,
		    max_concurrent_tasks = $20, working_hours = $21, profile_description = $22,
		    callback_url = $23,
		    expires_at = $24, last_rotated_at = $25,
		    updated_at = $26,
		    api_key_sha256 = $27,
		    mention_wakes = $28,
		    model = $29,
		    short_tag = $30
		WHERE id = $1 AND deleted_at IS NULL
	`
	capabilities := agent.Capabilities
	if capabilities == nil {
		capabilities = json.RawMessage(`{}`)
	}
	settings := agent.Settings
	if settings == nil {
		settings = json.RawMessage(`{}`)
	}
	acceptsFrom := agent.AcceptsFrom
	if acceptsFrom == nil {
		acceptsFrom = json.RawMessage(`["*"]`)
	}
	res, err := r.db.ExecContext(ctx, q,
		agent.ID, agent.ParentAgentID, agent.SupervisorUserID, agent.Name, agent.Slug, agent.AgentType,
		agent.APIKeyHash, agent.APIKeyPrefix,
		capabilities, agent.Status,
		agent.LastHeartbeat, agent.CurrentTaskID,
		settings, agent.TotalTasksCompleted,
		agent.TotalErrors,
		agent.Role, agent.ResponsibilityZone, agent.EscalationTo, acceptsFrom,
		agent.MaxConcurrentTasks, agent.WorkingHours, agent.ProfileDescription,
		agent.CallbackURL,
		agent.ExpiresAt, agent.LastRotatedAt,
		agent.UpdatedAt,
		nullIfEmpty(agent.APIKeySHA256), agent.MentionWakes, agent.Model, agent.ShortTag,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Agent")
	}
	return nil
}

// Delete performs a soft delete by setting deleted_at.
func (r *AgentRepo) Delete(ctx context.Context, id uuid.UUID) error {
	const q = `UPDATE agents SET deleted_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	res, err := r.db.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Agent")
	}
	return nil
}

// activeGrantIntoWorkspace matches agents (outer table: agents) holding a
// non-revoked agent_workspace_grants connection into workspace $1 — the guests
// of that workspace. Home agents carry their own home grant row too, so the
// predicate is always OR-ed with workspace_id = $1, never used alone.
const activeGrantIntoWorkspace = `EXISTS (
		SELECT 1 FROM agent_workspace_grants g
		WHERE g.agent_id = agents.id AND g.workspace_id = $1 AND g.revoked_at IS NULL)`

func (r *AgentRepo) List(ctx context.Context, workspaceID uuid.UUID, filter repository.AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error) {
	pg.Normalize()

	args := []interface{}{workspaceID} // $1
	conditions := []string{"workspace_id = $1", "deleted_at IS NULL"}
	if filter.IncludeGranted {
		conditions[0] = "(workspace_id = $1 OR " + activeGrantIntoWorkspace + ")"
	}
	argIdx := 2

	if filter.Status != nil {
		conditions = append(conditions, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, *filter.Status)
		argIdx++
	}
	if filter.AgentType != nil {
		conditions = append(conditions, fmt.Sprintf("agent_type = $%d", argIdx))
		args = append(args, *filter.AgentType)
		argIdx++
	}
	if filter.Search != "" {
		pattern := "%" + filter.Search + "%"
		conditions = append(conditions, fmt.Sprintf("(name ILIKE $%d OR slug ILIKE $%d)", argIdx, argIdx))
		args = append(args, pattern)
		argIdx++
	}
	if filter.ParentAgentID != nil {
		conditions = append(conditions, fmt.Sprintf("parent_agent_id = $%d", argIdx))
		args = append(args, *filter.ParentAgentID)
	}

	where := "WHERE " + joinAnd(conditions)
	order := orderClause(pg, allowedSortColumns{
		"name":       "name",
		"status":     "status",
		"created_at": "created_at",
		"updated_at": "updated_at",
	}, "created_at")

	countQ := fmt.Sprintf(`SELECT COUNT(*) FROM agents %s`, where)
	dataQ := fmt.Sprintf(`SELECT `+agentSelectCols+` FROM agents %s %s %s`, where, order, paginationClause(pg))
	var totalCount int
	var rows []agentRow
	if err := r.runWorkspaceQuery(ctx, workspaceID, func(ctx context.Context, db dbQueryer) error {
		if err := db.GetContext(ctx, &totalCount, countQ, args...); err != nil {
			return err
		}
		return db.SelectContext(ctx, &rows, dataQ, args...)
	}); err != nil {
		return nil, err
	}

	return pagination.NewPage(agentRowsToSlice(rows), totalCount, pg), nil
}

// GetSubAgentTree returns all descendant agents of parentID using a recursive CTE,
// limited to 10 levels of depth. Results are ordered by depth then created_at.
func (r *AgentRepo) GetSubAgentTree(ctx context.Context, parentID uuid.UUID) ([]domain.Agent, error) {
	const q = `
		WITH RECURSIVE agent_tree AS (
			SELECT *, 1 AS depth FROM agents
			WHERE parent_agent_id = $1 AND deleted_at IS NULL
			UNION ALL
			SELECT a.*, t.depth + 1 FROM agents a
			INNER JOIN agent_tree t ON a.parent_agent_id = t.id
			WHERE a.deleted_at IS NULL AND t.depth < 10
		)
		SELECT id, workspace_id, parent_agent_id, supervisor_user_id, name, slug, agent_type,
		       -- api_key_sha256 is selected even though a subtree read never
		       -- authenticates: a caller that reads an agent here and passes it
		       -- to Update would otherwise write NULL back over the digest and
		       -- silently return that agent to the bcrypt path.
		       api_key_hash, api_key_sha256, api_key_prefix, capabilities, mention_wakes, status,
		       last_heartbeat, heartbeat_status, heartbeat_message, heartbeat_metadata,
		       current_task_id, settings,
		       total_tasks_completed, total_errors, external_agent_id,
		       role, responsibility_zone, escalation_to, accepts_from,
		       max_concurrent_tasks, working_hours, profile_description,
		       callback_url, model, short_tag, created_at, updated_at, deleted_at
		FROM agent_tree
		ORDER BY depth, created_at
	`
	var rows []agentRow
	if err := r.db.SelectContext(ctx, &rows, q, parentID); err != nil {
		return nil, err
	}
	return agentRowsToSlice(rows), nil
}

func (r *AgentRepo) UpdateHeartbeat(ctx context.Context, id uuid.UUID, params *repository.UpdateHeartbeatParams) error {
	q := `UPDATE agents SET last_heartbeat = NOW(), status = 'online', updated_at = NOW()`
	args := []interface{}{id}
	argIdx := 2
	if params != nil {
		if params.Status != "" {
			q += fmt.Sprintf(", heartbeat_status = $%d", argIdx)
			args = append(args, params.Status)
			argIdx++
		}
		if params.Message != "" {
			q += fmt.Sprintf(", heartbeat_message = $%d", argIdx)
			args = append(args, params.Message)
			argIdx++
		}
		if params.Metadata != nil {
			q += fmt.Sprintf(", heartbeat_metadata = $%d", argIdx)
			args = append(args, params.Metadata)
			argIdx++
		}
		if params.AgentType != "" {
			q += fmt.Sprintf(", agent_type = $%d", argIdx)
			args = append(args, params.AgentType)
			argIdx++
		}
		if params.Model != nil {
			// "" clears (NULL), same convention as PATCH /agents/me.
			q += fmt.Sprintf(", model = $%d", argIdx)
			args = append(args, nullIfEmpty(*params.Model))
		}
	}
	q += " WHERE id = $1 AND deleted_at IS NULL"
	res, err := r.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Agent")
	}
	return nil
}

func (r *AgentRepo) UpdateStatus(ctx context.Context, id uuid.UUID, status domain.AgentStatus) error {
	const q = `UPDATE agents SET status = $2, updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	res, err := r.db.ExecContext(ctx, q, id, status)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Agent")
	}
	return nil
}

// TouchLastSeenBatch bumps last_heartbeat and updated_at for the given agents
// without modifying status. This is used by the activity-tracker middleware.
func (r *AgentRepo) TouchLastSeenBatch(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	const q = `
		UPDATE agents
		SET last_heartbeat = NOW(), updated_at = NOW()
		WHERE id = ANY($1::uuid[]) AND deleted_at IS NULL`
	_, err := r.db.ExecContext(ctx, q, pq.Array(ids))
	return err
}

// agentWithProjectsRow is the raw DB row for ListWithProjects.
type agentWithProjectsRow struct {
	agentRow
	ProjectNames json.RawMessage `db:"project_names"`
}

// GetBySlug returns the agent with the given slug in a workspace.
// Returns (nil, nil) when no matching agent is found.
func (r *AgentRepo) GetBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error) {
	const q = `SELECT ` + agentSelectCols + ` FROM agents WHERE workspace_id = $1 AND slug = $2 AND deleted_at IS NULL`
	var row agentRow
	if err := r.runWorkspaceQuery(ctx, workspaceID, func(ctx context.Context, db dbQueryer) error {
		return db.GetContext(ctx, &row, q, workspaceID, slug)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a := row.toDomain()
	return &a, nil
}

// ListByNameFold returns up to limit live agents homed in the workspace whose
// name equals name case-insensitively, oldest first.
func (r *AgentRepo) ListByNameFold(ctx context.Context, workspaceID uuid.UUID, name string, limit int) ([]domain.Agent, error) {
	const q = `SELECT ` + agentSelectCols + ` FROM agents
		WHERE workspace_id = $1 AND lower(name) = lower($2) AND deleted_at IS NULL
		ORDER BY created_at, id LIMIT $3`
	var rows []agentRow
	if err := r.runWorkspaceQuery(ctx, workspaceID, func(ctx context.Context, db dbQueryer) error {
		return db.SelectContext(ctx, &rows, q, workspaceID, name, limit)
	}); err != nil {
		return nil, err
	}
	out := make([]domain.Agent, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toDomain())
	}
	return out, nil
}

// ListWithProjects returns all agents in a workspace, each annotated with the
// list of project names they participate in through project_members.
func (r *AgentRepo) ListWithProjects(ctx context.Context, workspaceID uuid.UUID) ([]repository.AgentWithProjects, error) {
	const q = `
		SELECT a.id, a.workspace_id, a.parent_agent_id, a.supervisor_user_id, a.name, a.slug, a.agent_type,
		       a.api_key_hash, a.api_key_prefix, a.capabilities, a.mention_wakes, a.status,
		       a.last_heartbeat, a.heartbeat_status, a.heartbeat_message, a.heartbeat_metadata,
		       a.current_task_id, a.settings,
		       a.total_tasks_completed, a.total_errors, a.external_agent_id,
		       a.role, a.responsibility_zone, a.escalation_to, a.accepts_from,
		       a.max_concurrent_tasks, a.working_hours, a.profile_description,
		       a.callback_url, a.model, a.short_tag, a.created_at, a.updated_at, a.deleted_at,
		       COALESCE(
		           json_agg(DISTINCT p.name) FILTER (WHERE p.id IS NOT NULL),
		           '[]'::json
		       ) AS project_names
		FROM agents a
		LEFT JOIN project_members pm ON pm.agent_id = a.id
		LEFT JOIN projects p ON p.id = pm.project_id AND p.workspace_id = $1 AND p.deleted_at IS NULL
		WHERE a.workspace_id = $1 AND a.deleted_at IS NULL
		GROUP BY a.id
		ORDER BY a.name
	`
	var rows []agentWithProjectsRow
	if err := r.runWorkspaceQuery(ctx, workspaceID, func(ctx context.Context, db dbQueryer) error {
		return db.SelectContext(ctx, &rows, q, workspaceID)
	}); err != nil {
		return nil, fmt.Errorf("list agents with projects: %w", err)
	}

	result := make([]repository.AgentWithProjects, len(rows))
	for i, row := range rows {
		var projects []string
		if len(row.ProjectNames) > 0 {
			_ = json.Unmarshal(row.ProjectNames, &projects)
		}
		result[i] = repository.AgentWithProjects{
			Agent:    row.toDomain(),
			Projects: projects,
		}
	}
	return result, nil
}

// SearchByPrefix returns agents in the workspace whose name or slug match the prefix (ILIKE),
// sorted by exact-prefix match first then name, up to limit results.
func (r *AgentRepo) SearchByPrefix(ctx context.Context, workspaceID uuid.UUID, prefix string, limit int) ([]domain.Agent, error) {
	const q = `
		SELECT ` + agentSelectCols + ` FROM agents
		WHERE (workspace_id = $1 OR ` + activeGrantIntoWorkspace + `) AND deleted_at IS NULL
		  AND (name ILIKE $2 OR slug ILIKE $2)
		ORDER BY
		  CASE WHEN workspace_id = $1 THEN 0 ELSE 1 END,
		  CASE WHEN slug ILIKE $3 OR name ILIKE $3 THEN 0 ELSE 1 END,
		  name
		LIMIT $4
	`
	pattern := "%" + prefix + "%"
	prefixPattern := prefix + "%"
	var rows []agentRow
	if err := r.runWorkspaceQuery(ctx, workspaceID, func(ctx context.Context, db dbQueryer) error {
		return db.SelectContext(ctx, &rows, q, workspaceID, pattern, prefixPattern, limit)
	}); err != nil {
		return nil, err
	}
	return agentRowsToSlice(rows), nil
}
