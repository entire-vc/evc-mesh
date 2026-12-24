package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

const maxTaskSnapshotItems = 10000
const maxTaskSnapshotBytes = 64 << 20

// Scope continuations to the authorized principal and the complete normalized
// query. Page number and the legacy revision are deliberately not part of it.
func taskSnapshotKey(ctx context.Context, filter repository.TaskFilter, pg pagination.Params) (string, error) {
	actor, kind := actorctx.FromContext(ctx)
	raw, err := json.Marshal(struct {
		Actor           uuid.UUID
		Kind            domain.ActorType
		Filter          repository.TaskFilter
		Sort, Direction string
		Size            int
	}{actor, kind, filter, pg.SortBy, pg.SortDir, pg.PageSize})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func (r *TaskRepo) saveTaskSnapshot(ctx context.Context, qRunner dbQueryer, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params, items []domain.Task) (*pagination.Page[domain.Task], error) {
	if len(items) > maxTaskSnapshotItems {
		return nil, apierror.Unprocessable("task list snapshot exceeds 10000 cards; narrow the filters", "task_list_snapshot_too_large")
	}
	// At least two rows can be split by a compact client, even on one API page.
	if len(items) < 2 {
		return pagination.NewPage(items, len(items), pg), nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxTaskSnapshotBytes {
		return nil, apierror.Unprocessable("task list snapshot exceeds 64 MiB; narrow the filters", "task_list_snapshot_too_large")
	}
	key, err := taskSnapshotKey(ctx, filter, pg)
	if err != nil {
		return nil, err
	}
	// Bounded cleanup avoids a sweep of an arbitrarily large expired backlog on
	// a request. No task records are changed and no process-local state is used.
	_, err = qRunner.ExecContext(ctx, `DELETE FROM task_list_snapshots WHERE id IN
  (SELECT id FROM task_list_snapshots WHERE expires_at <= now() ORDER BY expires_at LIMIT 100)`)
	if err != nil {
		return nil, err
	}
	id := uuid.New()
	_, err = qRunner.ExecContext(ctx, `INSERT INTO task_list_snapshots(id,project_id,query_key,items) VALUES($1,$2,$3,$4)`, id, projectID, key, string(raw))
	if err != nil {
		return nil, err
	}
	return taskSnapshotPage(id, items[:min(len(items), pg.PageSize)], len(items), 0, pg), nil
}

func taskSnapshotPage(id uuid.UUID, items []domain.Task, total, offset int, pg pagination.Params) *pagination.Page[domain.Task] {
	pg.Page = offset/pg.PageSize + 1
	end := offset + len(items)
	page := pagination.NewPage(items, total, pg)
	page.SnapshotCursor = id.String() + ":" + strconv.Itoa(offset)
	page.HasMore = end < total
	if page.HasMore {
		page.NextCursor = id.String() + ":" + strconv.Itoa(end)
	}
	return page
}

func (r *TaskRepo) readTaskSnapshot(ctx context.Context, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	parts := strings.Split(pg.Cursor, ":")
	if len(parts) != 2 {
		return nil, apierror.BadRequest("invalid task list cursor")
	}
	id, err := uuid.Parse(parts[0])
	if err != nil {
		return nil, apierror.BadRequest("invalid task list cursor")
	}
	offset, err := strconv.Atoi(parts[1])
	if err != nil || offset < 0 || offset > maxTaskSnapshotItems {
		return nil, apierror.BadRequest("invalid task list cursor offset")
	}
	key, err := taskSnapshotKey(ctx, filter, pg)
	if err != nil {
		return nil, err
	}
	// Slice in PostgreSQL: a small continuation must not transfer and decode
	// the entire project's snapshot again on every page.
	var row struct {
		Items json.RawMessage `db:"page_items"`
		Total int             `db:"total_count"`
	}
	var expired bool
	err = runTenantQuery(ctx, r.db, r.tenantDB, func(qCtx context.Context, qRunner dbQueryer) error {
		getErr := qRunner.GetContext(qCtx, &row, `SELECT jsonb_array_length(items) AS total_count,
  jsonb_path_query_array(items, format('$[%s to %s]', $4::int, $5::int)::jsonpath) AS page_items
  FROM task_list_snapshots
  WHERE id=$1 AND project_id=$2 AND query_key=$3 AND expires_at>now()`, id, projectID, key, offset, offset+pg.PageSize-1)
		if errors.Is(getErr, sql.ErrNoRows) {
			expired = true
			return nil
		}
		return getErr
	})
	if err != nil {
		return nil, err
	}
	if expired {
		return nil, &apierror.Error{Code: 410, ErrorCode: "task_list_snapshot_expired", Message: "task list cursor expired or does not match this query; start a new walk without cursor"}
	}
	if offset >= row.Total {
		return nil, apierror.BadRequest("task list cursor offset is beyond the snapshot")
	}
	var items []domain.Task
	if err := json.Unmarshal(row.Items, &items); err != nil {
		return nil, err
	}
	return taskSnapshotPage(id, items, row.Total, offset, pg), nil
}
