package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// TaskStatusRepo implements repository.TaskStatusRepository with PostgreSQL.
type TaskStatusRepo struct {
	db       *sqlx.DB
	tenantDB *sqlx.DB
}

// NewTaskStatusRepo creates a new TaskStatusRepo.
func NewTaskStatusRepo(db *sqlx.DB) *TaskStatusRepo {
	return &TaskStatusRepo{db: db}
}

// WithTenantDB configures the workspace-scoped pool for standalone operations.
func (r *TaskStatusRepo) WithTenantDB(db *sqlx.DB) *TaskStatusRepo {
	r.tenantDB = db
	return r
}

func (r *TaskStatusRepo) runWrite(ctx context.Context, fn func(context.Context, *sqlx.Tx) error) error {
	if tx := ambientTxFromContext(ctx); tx != nil {
		return fn(ctx, tx)
	}
	if wsID, ok := repository.WorkspaceIDFromContext(ctx); ok && wsID != uuid.Nil && r.tenantDB != nil && r.tenantDB != r.db {
		return WithWorkspaceTx(ctx, r.tenantDB, fn)
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // best-effort rollback
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// taskStatusSelectCols is every column domain.TaskStatus scans, listed
// explicitly — see agentSelectCols in agent_repo.go for why `SELECT *` is
// unsafe: sqlx refuses to scan a column with no matching struct field, so an
// additive migration to this table breaks every read until redeployed.
const taskStatusSelectCols = `id, project_id, name, slug, color, position, category, is_default, auto_transition`

func (r *TaskStatusRepo) Create(ctx context.Context, status *domain.TaskStatus) error {
	return r.runWrite(ctx, func(ctx context.Context, tx *sqlx.Tx) error {
		if lockErr := lockStatusProject(ctx, tx, status.ProjectID); lockErr != nil {
			return lockErr
		}
		if status.IsDefault {
			if clearErr := clearProjectDefault(ctx, tx, status.ProjectID); clearErr != nil {
				return clearErr
			}
		}
		const q = `
			INSERT INTO task_statuses (id, project_id, name, slug, color, position, category, is_default, auto_transition)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`
		autoTrans := status.AutoTransition
		if autoTrans == nil {
			autoTrans = json.RawMessage(`{}`)
		}
		_, err := tx.ExecContext(ctx, q,
			status.ID, status.ProjectID, status.Name, status.Slug,
			status.Color, status.Position, status.Category,
			status.IsDefault, autoTrans,
		)
		return err
	})
}

// Serialize default changes on the parent, including creates in an empty project.
// Clearing and setting occur in one transaction so readers never see a gap.
func lockStatusProject(ctx context.Context, tx *sqlx.Tx, projectID uuid.UUID) error {
	var id uuid.UUID
	if err := tx.GetContext(ctx, &id, `SELECT id FROM projects WHERE id=$1 FOR UPDATE`, projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apierror.NotFound("Project")
		}
		return err
	}
	return nil
}

func clearProjectDefault(ctx context.Context, tx *sqlx.Tx, projectID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `UPDATE task_statuses SET is_default=FALSE WHERE project_id=$1 AND is_default`, projectID)
	return err
}

func (r *TaskStatusRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
	const q = `SELECT ` + taskStatusSelectCols + ` FROM task_statuses WHERE id = $1`
	var status domain.TaskStatus
	if err := runAmbientTenantQuery(ctx, r.db, r.tenantDB, func(ctx context.Context, db dbQueryer) error {
		return db.GetContext(ctx, &status, q, id)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &status, nil
}

func (r *TaskStatusRepo) Update(ctx context.Context, status *domain.TaskStatus, defaultChange ...bool) error {
	var isDefault bool
	err := r.runWrite(ctx, func(ctx context.Context, tx *sqlx.Tx) error {
		if lockErr := lockStatusProject(ctx, tx, status.ProjectID); lockErr != nil {
			return lockErr
		}
		// The service read may precede a concurrent transfer. Re-read under the
		// project lock so an ordinary edit cannot restore a stale default flag.
		if readErr := tx.GetContext(ctx, &isDefault, `SELECT is_default FROM task_statuses WHERE id=$1 AND project_id=$2 FOR UPDATE`, status.ID, status.ProjectID); readErr != nil {
			if errors.Is(readErr, sql.ErrNoRows) {
				return apierror.NotFound("TaskStatus")
			}
			return readErr
		}
		if len(defaultChange) > 0 {
			if !defaultChange[0] && isDefault {
				return apierror.ValidationError(map[string]string{
					"is_default": "Choose another default status before removing the current default.",
				})
			}
			isDefault = defaultChange[0]
			if isDefault {
				if clearErr := clearProjectDefault(ctx, tx, status.ProjectID); clearErr != nil {
					return clearErr
				}
			}
		}
		const q = `
			UPDATE task_statuses
			SET name = $2, slug = $3, color = $4, position = $5, category = $6, is_default = $7, auto_transition = $8
			WHERE id = $1
		`
		autoTrans := status.AutoTransition
		if autoTrans == nil {
			autoTrans = json.RawMessage(`{}`)
		}
		res, err := tx.ExecContext(ctx, q,
			status.ID, status.Name, status.Slug, status.Color,
			status.Position, status.Category, isDefault, autoTrans,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return apierror.NotFound("TaskStatus")
		}
		return nil
	})
	if err == nil {
		status.IsDefault = isDefault
	}
	return err
}

func (r *TaskStatusRepo) Delete(ctx context.Context, id uuid.UUID) error {
	const q = `DELETE FROM task_statuses WHERE id = $1`
	err := runAmbientTenantQuery(ctx, r.db, r.tenantDB, func(ctx context.Context, db dbQueryer) error {
		res, err := db.ExecContext(ctx, q, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return apierror.NotFound("TaskStatus")
		}
		return nil
	})
	if err != nil {
		// CountByStatus excludes soft-deleted tasks. The FK also protects those
		// rows, workflow targets and a task inserted after the usage check.
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return &apierror.Error{Code: http.StatusBadRequest, ErrorCode: apierror.CodeTaskStatusReferenced, Message: "cannot delete status that is still referenced by tasks or workflow rules"}
		}
		return err
	}
	return nil
}

func (r *TaskStatusRepo) ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error) {
	const q = `SELECT ` + taskStatusSelectCols + ` FROM task_statuses WHERE project_id = $1 ORDER BY position ASC`
	var statuses []domain.TaskStatus
	if err := runAmbientTenantQuery(ctx, r.db, r.tenantDB, func(ctx context.Context, db dbQueryer) error {
		return db.SelectContext(ctx, &statuses, q, projectID)
	}); err != nil {
		return nil, err
	}
	if statuses == nil {
		statuses = []domain.TaskStatus{}
	}
	return statuses, nil
}

func (r *TaskStatusRepo) GetDefaultForProject(ctx context.Context, projectID uuid.UUID) (*domain.TaskStatus, error) {
	const q = `SELECT ` + taskStatusSelectCols + ` FROM task_statuses WHERE project_id = $1 AND is_default = TRUE LIMIT 1`
	var status domain.TaskStatus
	if err := runAmbientTenantQuery(ctx, r.db, r.tenantDB, func(ctx context.Context, db dbQueryer) error {
		return db.GetContext(ctx, &status, q, projectID)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &status, nil
}

// Reorder updates the position of each status in the given order.
// statusIDs[0] gets position 0, statusIDs[1] gets position 1, etc.
func (r *TaskStatusRepo) Reorder(ctx context.Context, projectID uuid.UUID, statusIDs []uuid.UUID) error {
	return r.runWrite(ctx, func(ctx context.Context, tx *sqlx.Tx) error {
		// Lock rows to prevent concurrent reorder.
		const lockQ = `SELECT id FROM task_statuses WHERE project_id = $1 FOR UPDATE`
		var ids []uuid.UUID
		if err := tx.SelectContext(ctx, &ids, lockQ, projectID); err != nil {
			return err
		}

		const q = `UPDATE task_statuses SET position = $1 WHERE id = $2 AND project_id = $3`
		for i, id := range statusIDs {
			res, err := tx.ExecContext(ctx, q, i, id, projectID)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				return apierror.NotFound(fmt.Sprintf("TaskStatus %s", id))
			}
		}

		return nil
	})
}
