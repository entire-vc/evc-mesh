package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// activityEnrichedSelect provides columns for activity log queries including
// actor_name resolved via correlated subquery (same pattern as task assignee_name).
const activityEnrichedSelect = `SELECT a.id, a.workspace_id, a.entity_type, a.entity_id,
	a.action, a.actor_id, a.actor_type, a.changes, a.created_at,
 a.event_id, a.source, a.reason, a.session_id, a.correlation_id, a.old_version, a.new_version, a.lease_generation, a.previous_holder, a.trigger_task_id,
	CASE
		WHEN a.actor_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = a.actor_id AND deleted_at IS NULL)
		WHEN a.actor_type = 'user' THEN
			(SELECT display_name FROM users WHERE id = a.actor_id)
		WHEN a.actor_type = 'extension' THEN
			(SELECT COALESCE(NULLIF(ea.display_name, ''), ea.extension_id) FROM extension_actors ea WHERE ea.actor_id = a.actor_id)
		ELSE NULL
	END AS actor_name,
	-- "Agent X on behalf of Y (chat)": the user a chat-session agent acted for.
	-- Only our own writer puts initiated_by_user_id into changes; the regex keeps
	-- a malformed value from failing the whole list on the uuid cast.
	CASE WHEN a.changes->>'initiated_by_user_id' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
		(SELECT display_name FROM users WHERE id = (a.changes->>'initiated_by_user_id')::uuid)
	END AS initiated_by_name`

// ActivityLogRepo implements repository.ActivityLogRepository with PostgreSQL.
type ActivityLogRepo struct {
	db *sqlx.DB
}

// NewActivityLogRepo creates a new ActivityLogRepo.
func NewActivityLogRepo(db *sqlx.DB) *ActivityLogRepo {
	return &ActivityLogRepo{db: db}
}

func (r *ActivityLogRepo) Create(ctx context.Context, entry *domain.ActivityLog) error {
	return insertActivityLog(ctx, r.db, entry)
}

func insertActivityLog(ctx context.Context, exec sqlx.ExecerContext, entry *domain.ActivityLog) error {
	const q = `
		INSERT INTO activity_log (id, workspace_id, entity_type, entity_id, action, actor_id, actor_type, changes, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`
	// An unset time would be stored as 0001-01-01: the entry would sort before
	// every other event and its order against siblings would be undefined.
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	changes := entry.Changes
	if changes == nil {
		changes = json.RawMessage(`{}`)
	}
	// "Agent X on behalf of Y (chat)": the verified chat attribution rides in changes.
	changes = actorctx.AnnotateRawChanges(ctx, changes)
	_, err := exec.ExecContext(ctx, q,
		entry.ID, entry.WorkspaceID, entry.EntityType, entry.EntityID,
		entry.Action, entry.ActorID, entry.ActorType, changes, entry.CreatedAt,
	)
	return err
}

func (r *ActivityLogRepo) List(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error) {
	pg.Normalize()

	args := []interface{}{workspaceID} // $1
	conditions := []string{"a.workspace_id = $1"}
	argIdx := 2

	if filter.EntityType != nil {
		conditions = append(conditions, fmt.Sprintf("a.entity_type = $%d", argIdx))
		args = append(args, *filter.EntityType)
		argIdx++
	}
	if filter.EntityID != nil {
		conditions = append(conditions, fmt.Sprintf("a.entity_id = $%d", argIdx))
		args = append(args, *filter.EntityID)
		argIdx++
	}
	if filter.ActorID != nil {
		conditions = append(conditions, fmt.Sprintf("a.actor_id = $%d", argIdx))
		args = append(args, *filter.ActorID)
		argIdx++
	}
	if filter.ActorType != nil {
		conditions = append(conditions, fmt.Sprintf("a.actor_type = $%d", argIdx))
		args = append(args, *filter.ActorType)
		argIdx++
	}
	if filter.Action != nil {
		conditions = append(conditions, fmt.Sprintf("a.action = $%d", argIdx))
		args = append(args, *filter.Action)
		argIdx++
	}
	if filter.From != nil {
		conditions = append(conditions, fmt.Sprintf("a.created_at >= $%d", argIdx))
		args = append(args, *filter.From)
		argIdx++
	}
	if filter.To != nil {
		conditions = append(conditions, fmt.Sprintf("a.created_at <= $%d", argIdx))
		args = append(args, *filter.To)
		argIdx++
	}
	_ = argIdx // suppress ineffassign after last conditional block

	where := "WHERE " + joinAnd(conditions)

	// Count
	countQ := fmt.Sprintf(`SELECT COUNT(*) FROM activity_log a %s`, where)
	var totalCount int
	if err := r.db.GetContext(ctx, &totalCount, countQ, args...); err != nil {
		return nil, err
	}

	// Data
	dataQ := fmt.Sprintf(activityEnrichedSelect+` FROM activity_log a %s ORDER BY a.created_at DESC %s`, where, paginationClause(pg))
	var entries []domain.ActivityLog
	if err := r.db.SelectContext(ctx, &entries, dataQ, args...); err != nil {
		return nil, err
	}

	return pagination.NewPage(entries, totalCount, pg), nil
}

// Export returns all matching activity log entries up to the given limit without pagination.
// It re-uses the same dynamic WHERE-clause builder as List.
func (r *ActivityLogRepo) Export(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, limit int) ([]domain.ActivityLog, error) {
	args := []interface{}{workspaceID} // $1
	conditions := []string{"a.workspace_id = $1"}
	argIdx := 2

	if filter.EntityType != nil {
		conditions = append(conditions, fmt.Sprintf("a.entity_type = $%d", argIdx))
		args = append(args, *filter.EntityType)
		argIdx++
	}
	if filter.EntityID != nil {
		conditions = append(conditions, fmt.Sprintf("a.entity_id = $%d", argIdx))
		args = append(args, *filter.EntityID)
		argIdx++
	}
	if filter.ActorID != nil {
		conditions = append(conditions, fmt.Sprintf("a.actor_id = $%d", argIdx))
		args = append(args, *filter.ActorID)
		argIdx++
	}
	if filter.ActorType != nil {
		conditions = append(conditions, fmt.Sprintf("a.actor_type = $%d", argIdx))
		args = append(args, *filter.ActorType)
		argIdx++
	}
	if filter.Action != nil {
		conditions = append(conditions, fmt.Sprintf("a.action = $%d", argIdx))
		args = append(args, *filter.Action)
		argIdx++
	}
	if filter.From != nil {
		conditions = append(conditions, fmt.Sprintf("a.created_at >= $%d", argIdx))
		args = append(args, *filter.From)
		argIdx++
	}
	if filter.To != nil {
		conditions = append(conditions, fmt.Sprintf("a.created_at <= $%d", argIdx))
		args = append(args, *filter.To)
		argIdx++
	}
	_ = argIdx // suppress unused variable warning after last conditional block

	where := "WHERE " + joinAnd(conditions)
	dataQ := fmt.Sprintf(
		activityEnrichedSelect+` FROM activity_log a %s ORDER BY a.created_at DESC LIMIT $%d`,
		where, len(args)+1,
	)
	args = append(args, limit)

	var entries []domain.ActivityLog
	if err := r.db.SelectContext(ctx, &entries, dataQ, args...); err != nil {
		return nil, err
	}
	return entries, nil
}

// ListByTask returns a paginated list of activity log entries for a specific task.
func (r *ActivityLogRepo) ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error) {
	pg.Normalize()

	const countQ = `SELECT COUNT(*) FROM activity_log a WHERE a.entity_type = 'task' AND a.entity_id = $1`
	var totalCount int
	if err := r.db.GetContext(ctx, &totalCount, countQ, taskID); err != nil {
		return nil, err
	}

	dataQ := fmt.Sprintf(
		activityEnrichedSelect+` FROM activity_log a WHERE a.entity_type = 'task' AND a.entity_id = $1 ORDER BY a.created_at DESC %s`,
		paginationClause(pg),
	)
	var entries []domain.ActivityLog
	if err := r.db.SelectContext(ctx, &entries, dataQ, taskID); err != nil {
		return nil, err
	}

	return pagination.NewPage(entries, totalCount, pg), nil
}
