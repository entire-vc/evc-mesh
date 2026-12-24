package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// commentEnrichedSelect provides columns and LEFT JOINs for comment queries,
// resolving author_name from agents, users, or extension_actors without per-row
// correlated subqueries.
const commentEnrichedSelect = `SELECT c.id, c.task_id, c.parent_comment_id, c.author_id, c.author_type,
	c.body, c.metadata, c.system_code, c.system_params, c.is_internal, c.created_at, c.updated_at,
	CASE
		WHEN c.author_type = 'agent' THEN a.name
		WHEN c.author_type = 'user' THEN COALESCE(NULLIF(u.display_name, ''), SPLIT_PART(u.email, '@', 1))
		WHEN c.author_type = 'extension' THEN COALESCE(NULLIF(ea.display_name, ''), ea.extension_id)
		ELSE NULL
	END AS author_name
FROM comments c
LEFT JOIN agents a ON c.author_type = 'agent' AND a.id = c.author_id AND a.deleted_at IS NULL
LEFT JOIN users u ON c.author_type = 'user' AND u.id = c.author_id
LEFT JOIN extension_actors ea ON c.author_type = 'extension' AND ea.actor_id = c.author_id`

// CommentRepo implements repository.CommentRepository with PostgreSQL.
type CommentRepo struct {
	db *sqlx.DB
}

// NewCommentRepo creates a new CommentRepo.
func NewCommentRepo(db *sqlx.DB) *CommentRepo {
	return &CommentRepo{db: db}
}

func (r *CommentRepo) Create(ctx context.Context, comment *domain.Comment) error {
	const q = `
		INSERT INTO comments (id, task_id, parent_comment_id, author_id, author_type, body, metadata, system_code, system_params, is_internal, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`
	metadata := comment.Metadata
	if metadata == nil {
		metadata = json.RawMessage(`{}`)
	}
	args := []any{comment.ID, comment.TaskID, comment.ParentCommentID,
		comment.AuthorID, comment.AuthorType, comment.Body,
		metadata, comment.SystemCode, comment.SystemParams, comment.IsInternal,
		comment.CreatedAt, comment.UpdatedAt}
	if comment.Fence == nil && comment.Receipt == nil {
		_, err := r.db.ExecContext(ctx, q, args...)
		return commentWriteError(err)
	}
	// A fenced comment commits only while the caller holds the named lock,
	// checked under the task row lock in the insert's own transaction; a keyed
	// one records its receipt in that transaction too.
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkResultFenceTx(ctx, tx, comment.Fence); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return commentWriteError(err)
	}
	if comment.Receipt != nil {
		// The replay answers like the create does: with the enriched row
		// (author_name), read in the insert's own transaction.
		var snapshot domain.Comment
		if err := tx.GetContext(ctx, &snapshot, commentEnrichedSelect+` WHERE c.id = $1`, comment.ID); err != nil {
			return err
		}
		if err := recordReceiptTx(ctx, tx, comment.Receipt, comment.ID, &snapshot); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func commentWriteError(err error) error {
	var dbErr *pq.Error
	if errors.As(err, &dbErr) && dbErr.Code == "23505" && dbErr.Constraint == "runtime_ops_prechange_ship_duplicate" {
		return runtimeReservationErr(http.StatusConflict, "ops_prechange_ship_duplicate")
	}
	return err
}

func (r *CommentRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Comment, error) {
	const q = commentEnrichedSelect + ` WHERE c.id = $1`
	var comment domain.Comment
	if err := r.db.GetContext(ctx, &comment, q, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &comment, nil
}

func (r *CommentRepo) Update(ctx context.Context, comment *domain.Comment) error {
	const q = `
		UPDATE comments
		SET body = $2, metadata = $3, is_internal = $4, updated_at = $5
		WHERE id = $1
	`
	metadata := comment.Metadata
	if metadata == nil {
		metadata = json.RawMessage(`{}`)
	}
	res, err := r.db.ExecContext(ctx, q,
		comment.ID, comment.Body, metadata, comment.IsInternal, comment.UpdatedAt,
	)
	if err != nil {
		return commentWriteError(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Comment")
	}
	return nil
}

func (r *CommentRepo) Delete(ctx context.Context, id uuid.UUID) error {
	const q = `DELETE FROM comments WHERE id = $1`
	res, err := r.db.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Comment")
	}
	return nil
}

func (r *CommentRepo) ListByTask(ctx context.Context, taskID uuid.UUID, filter repository.CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error) {
	pg.Normalize()

	args := []interface{}{taskID} // $1
	conditions := []string{"c.task_id = $1"}
	argIdx := 2

	if !filter.IncludeInternal {
		conditions = append(conditions, fmt.Sprintf("c.is_internal = $%d", argIdx))
		args = append(args, false)
	}

	where := "WHERE " + joinAnd(conditions)

	// Count
	countQ := fmt.Sprintf(`SELECT COUNT(*) FROM comments c %s`, where)
	var totalCount int
	if err := r.db.GetContext(ctx, &totalCount, countQ, args...); err != nil {
		return nil, err
	}

	// Data -- all comments (top-level + replies) ordered by creation time.
	// sort_by is intentionally not extended beyond created_at: an unknown
	// value falls back to the default column rather than erroring, per the
	// product decision on task 4222c17d (an unrecognized sort_dir is still
	// caught earlier by pagination.Params.Normalize, which clamps it to "asc").
	order := orderClause(pg, allowedSortColumns{"created_at": "c.created_at"}, "c.created_at")
	dataQ := fmt.Sprintf(commentEnrichedSelect+` %s %s %s`, where, order, paginationClause(pg))
	var comments []domain.Comment
	if err := r.db.SelectContext(ctx, &comments, dataQ, args...); err != nil {
		return nil, err
	}

	return pagination.NewPage(comments, totalCount, pg), nil
}

func (r *CommentRepo) ListReplies(ctx context.Context, parentCommentID uuid.UUID) ([]domain.Comment, error) {
	q := commentEnrichedSelect + ` WHERE c.parent_comment_id = $1 ORDER BY c.created_at ASC`
	var comments []domain.Comment
	if err := r.db.SelectContext(ctx, &comments, q, parentCommentID); err != nil {
		return nil, err
	}
	if comments == nil {
		comments = []domain.Comment{}
	}
	return comments, nil
}

// commentViewSelect is the base SELECT for enriched comment view queries (activity feed).
const commentViewSelect = `SELECT
	c.id         AS comment_id,
	c.task_id,
	t.title      AS task_title,
	t.project_id,
	p.name       AS project_name,
	c.body       AS comment_body,
	c.author_id,
	c.author_type AS author_kind,
	-- CommentView.AuthorName is a plain string, so this column must never be
	-- NULL: one unresolvable author failed the scan of the whole page and the
	-- feed answered 500. A feed row is history, so a soft-deleted
	-- agent keeps the name it wrote under; an author with no row at all reads
	-- as '' (the outer COALESCE), as the ELSE arm always did.
	COALESCE(CASE
		WHEN c.author_type = 'agent' THEN
			(SELECT name FROM agents WHERE id = c.author_id)
		WHEN c.author_type = 'user' THEN
			(SELECT COALESCE(NULLIF(u.display_name, ''), SPLIT_PART(u.email, '@', 1)) FROM users u WHERE u.id = c.author_id)
		WHEN c.author_type = 'extension' THEN
			(SELECT COALESCE(NULLIF(ea.display_name, ''), ea.extension_id) FROM extension_actors ea WHERE ea.actor_id = c.author_id)
	END, '') AS author_name,
	c.is_internal,
	c.created_at,
	c.updated_at
FROM comments c
JOIN tasks t ON t.id = c.task_id AND t.deleted_at IS NULL
JOIN projects p ON p.id = t.project_id AND p.deleted_at IS NULL`

// cursorWhere appends the `before`/`before_id` page-boundary condition to where,
// returning the updated where clause and args. With both Before and BeforeID
// set it compares the (created_at, id) tuple, which is immune to ties on
// created_at alone; a lone Before (old-style cursor, issued before this field
// existed) falls back to the original strict-timestamp comparison so an
// already-open client mid-pagination keeps working.
func cursorWhere(where string, args []any, filter repository.CommentViewFilter) (whereOut string, argsOut []any) {
	if filter.Before == nil {
		return where, args
	}
	if filter.BeforeID != nil {
		args = append(args, *filter.Before, *filter.BeforeID)
		where += fmt.Sprintf(` AND (c.created_at, c.id) < ($%d, $%d)`, len(args)-1, len(args))
		return where, args
	}
	args = append(args, *filter.Before)
	where += fmt.Sprintf(` AND c.created_at < $%d`, len(args))
	return where, args
}

// nextCommentCursor derives the next page's cursor from the last row of a
// full page (len(rows) == limit signals more rows may follow).
func nextCommentCursor(rows []domain.CommentView, limit int) *domain.CommentCursor {
	if len(rows) != limit {
		return nil
	}
	last := rows[len(rows)-1]
	return &domain.CommentCursor{CreatedAt: last.CreatedAt, ID: last.CommentID}
}

// authorFeedViewerCond is the per-row project access rule for a list that
// spans workspaces (GET /me/comments), where no request workspace role exists
// to resolve owner/admin up front: the row's project must pass
// projectViewerCond, or, for a human viewer, the user must be owner/admin of
// the row's workspace (the bypass UserMayAccessProject grants). An agent
// passes only through its own project memberships.
func authorFeedViewerCond(v domain.ProjectViewer, args []interface{}) (cond string, outArgs []interface{}) {
	cond, args = projectViewerCond(v, args)
	if v.UserID == nil || v.AllProjects || v.ExtensionConnectionID != nil {
		return cond, args
	}
	args = append(args, *v.UserID)
	n := len(args)
	return fmt.Sprintf(`(%s OR EXISTS (SELECT 1 FROM workspaces w WHERE w.id = p.workspace_id AND w.deleted_at IS NULL AND (w.owner_id = $%d OR EXISTS (SELECT 1 FROM workspace_members wm WHERE wm.workspace_id = w.id AND wm.user_id = $%d AND wm.role IN ('owner','admin')))))`,
		cond, n, n), args
}

// ListByAuthor returns the caller's own comments across workspaces, newest
// first, limited to projects filter.Viewer may still open.
func (r *CommentRepo) ListByAuthor(ctx context.Context, authorID uuid.UUID, filter repository.CommentViewFilter) ([]domain.CommentView, *domain.CommentCursor, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	args := []any{authorID}
	where := `c.author_id = $1 AND c.is_internal = false`

	if filter.WorkspaceID != nil {
		args = append(args, *filter.WorkspaceID)
		where += fmt.Sprintf(` AND p.workspace_id = $%d`, len(args))
	}
	if filter.ProjectID != nil {
		args = append(args, *filter.ProjectID)
		where += fmt.Sprintf(` AND t.project_id = $%d`, len(args))
	}
	var viewer string
	viewer, args = authorFeedViewerCond(filter.Viewer, args)
	where += ` AND ` + viewer
	where, args = cursorWhere(where, args, filter)

	args = append(args, limit)
	q := commentViewSelect + ` WHERE ` + where + fmt.Sprintf(` ORDER BY c.created_at DESC, c.id DESC LIMIT $%d`, len(args))

	var rows []domain.CommentView
	if err := r.db.SelectContext(ctx, &rows, q, args...); err != nil {
		return nil, nil, err
	}
	if rows == nil {
		rows = []domain.CommentView{}
	}

	return rows, nextCommentCursor(rows, limit), nil
}

// ListRecentByWorkspace returns workspace-wide recent comments, newest first,
// limited to projects filter.Viewer may open.
func (r *CommentRepo) ListRecentByWorkspace(ctx context.Context, wsID uuid.UUID, filter repository.CommentViewFilter) ([]domain.CommentView, *domain.CommentCursor, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	args := []any{wsID}
	where := `p.workspace_id = $1`
	if !filter.IncludeInternal {
		where += ` AND c.is_internal = false`
	}
	var viewer string
	viewer, args = projectViewerCond(filter.Viewer, args)
	where += ` AND ` + viewer
	where, args = cursorWhere(where, args, filter)

	args = append(args, limit)
	q := commentViewSelect + ` WHERE ` + where + fmt.Sprintf(` ORDER BY c.created_at DESC, c.id DESC LIMIT $%d`, len(args))

	var rows []domain.CommentView
	if err := r.db.SelectContext(ctx, &rows, q, args...); err != nil {
		return nil, nil, err
	}
	if rows == nil {
		rows = []domain.CommentView{}
	}

	return rows, nextCommentCursor(rows, limit), nil
}

// HasAnyComment returns true when the task has at least one comment.
func (r *CommentRepo) HasAnyComment(ctx context.Context, taskID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM comments WHERE task_id = $1)`, taskID).Scan(&exists)
	return exists, err
}

// HasCommentWithURL returns true when the task has at least one comment whose
// body carries an http(s) URL.
//
// This is the evidence arm of the strict review gate. HasAnyComment cannot serve
// that purpose: fleet convention already requires a comment on every status
// change, so "has a comment" is true on essentially every card by the time it
// reaches review and the gate degenerates into "something happened here once".
// A URL is the cheapest machine-checkable stand-in for "there is something to
// go and look at" — a pipeline, an MR, a deployed page, a log.
//
// It is deliberately a weak proof and not a strong one: it says a link is
// present, never that the link is relevant or that whatever it points at is
// green. Making it stronger would mean fetching it, and a gate that makes
// outbound requests on every move to review is a different and worse thing.
//
// Matching is case-insensitive on the scheme and requires at least one
// non-whitespace character after "//", so a bare "https://" typed in prose does
// not pass.
func (r *CommentRepo) HasCommentWithURL(ctx context.Context, taskID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM comments
			WHERE task_id = $1
			  AND body ~* '(^|[^a-z0-9])https?://[^[:space:]]'
		)`, taskID).Scan(&exists)
	return exists, err
}

// HasRecentCommentBy returns true when the task has a non-internal comment by authorID
// created on or after `since` whose body is at least minLength characters long.
func (r *CommentRepo) HasRecentCommentBy(ctx context.Context, taskID, authorID uuid.UUID, since time.Time, minLength int) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM comments
			WHERE task_id   = $1
			  AND author_id = $2
			  AND created_at >= $3
			  AND char_length(body) >= $4
			  AND is_internal = false
		)`, taskID, authorID, since, minLength).Scan(&exists)
	return exists, err
}

// HasSubstantiveComment returns false when the task's comments are all exact
// duplicates of each other (2+ comments, all sharing one body) — the signature
// left by an automated nudge reposting the same line on a timer — and true
// otherwise (zero comments count as false; one comment of any content counts
// as true). Used by SupersedeRecurringInstances to tell a worked instance from
// one where a recurring nudge was the only activity before rollover.
func (r *CommentRepo) HasSubstantiveComment(ctx context.Context, taskID uuid.UUID) (bool, error) {
	var total, distinctBodies int
	err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT body)
		FROM comments
		WHERE task_id = $1`, taskID).Scan(&total, &distinctBodies)
	if err != nil {
		return false, err
	}
	if total == 0 {
		return false, nil
	}
	if total >= 2 && distinctBodies == 1 {
		return false, nil
	}
	return true, nil
}
