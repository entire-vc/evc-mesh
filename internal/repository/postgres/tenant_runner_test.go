package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

func newDualMockDBs(t *testing.T) (sysDB *sqlx.DB, sysMock sqlmock.Sqlmock, tenantDB *sqlx.DB, tenantMock sqlmock.Sqlmock) {
	t.Helper()
	rawSys, sm, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawSys.Close() })

	rawTenant, tm, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawTenant.Close() })

	return sqlx.NewDb(rawSys, "postgres"), sm, sqlx.NewDb(rawTenant, "postgres"), tm
}

func expectWorkspaceTx(mock sqlmock.Sqlmock, wsID uuid.UUID) {
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config\('app\.current_workspace_id', \$1, true\)`).
		WithArgs(wsID.String()).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

func projectMockRows(p domain.Project) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "workspace_id", "name", "description", "slug", "icon",
		"settings", "default_assignee_type", "is_archived", "created_at", "updated_at", "deleted_at",
	}).AddRow(
		p.ID, p.WorkspaceID, p.Name, p.Description, p.Slug, p.Icon,
		p.Settings, p.DefaultAssigneeType, p.IsArchived, p.CreatedAt, p.UpdatedAt, nil,
	)
}

func taskMockRows(task domain.Task) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "project_id", "status_id", "title", "description", "priority", "created_at", "updated_at",
	}).AddRow(
		task.ID, task.ProjectID, task.StatusID, task.Title, task.Description, task.Priority, task.CreatedAt, task.UpdatedAt,
	)
}

func TestTenantRunner_GuardsAndFallbacks(t *testing.T) {
	sysDB, sysMock, tenantDB, tenantMock := newDualMockDBs(t)
	wsCtxID := uuid.New()
	wsExplicitID := uuid.New()
	ctxWithWS := repository.WithWorkspaceID(context.Background(), wsCtxID)

	t.Run("nil callback fails closed", func(t *testing.T) {
		require.ErrorIs(t, runTenantQuery(ctxWithWS, sysDB, tenantDB, nil), errNilTxCallback)
		require.ErrorIs(t, runExplicitWorkspaceQuery(ctxWithWS, sysDB, tenantDB, wsExplicitID, nil), errNilTxCallback)
	})

	t.Run("nil systemDB fails closed on fallback", func(t *testing.T) {
		cb := func(context.Context, dbQueryer) error { return nil }
		require.ErrorIs(t, runTenantQuery(context.Background(), nil, nil, cb), errNilDatabaseHandle)
		require.ErrorIs(t, runTenantQuery(context.Background(), nil, tenantDB, cb), errNilDatabaseHandle)
		require.ErrorIs(t, runExplicitWorkspaceQuery(context.Background(), nil, nil, wsExplicitID, cb), errNilDatabaseHandle)
		require.ErrorIs(t, runExplicitWorkspaceQuery(context.Background(), nil, tenantDB, uuid.Nil, cb), errNilDatabaseHandle)
	})

	t.Run("nil or shared tenantDB uses systemDB directly", func(t *testing.T) {
		for _, tdb := range []*sqlx.DB{nil, sysDB} {
			sysMock.ExpectQuery(`SELECT 1`).WillReturnRows(sqlmock.NewRows([]string{"one"}).AddRow(1))
			err := runTenantQuery(ctxWithWS, sysDB, tdb, func(qCtx context.Context, q dbQueryer) error {
				var v int
				return q.GetContext(qCtx, &v, `SELECT 1`)
			})
			require.NoError(t, err)
			require.NoError(t, sysMock.ExpectationsWereMet())

			sysMock.ExpectQuery(`SELECT 2`).WillReturnRows(sqlmock.NewRows([]string{"two"}).AddRow(2))
			err = runExplicitWorkspaceQuery(ctxWithWS, sysDB, tdb, wsExplicitID, func(qCtx context.Context, q dbQueryer) error {
				var v int
				return q.GetContext(qCtx, &v, `SELECT 2`)
			})
			require.NoError(t, err)
			require.NoError(t, sysMock.ExpectationsWereMet())
		}
	})

	t.Run("missing context workspace falls back to systemDB in runTenantQuery", func(t *testing.T) {
		sysMock.ExpectQuery(`SELECT 3`).WillReturnRows(sqlmock.NewRows([]string{"three"}).AddRow(3))
		//nolint:staticcheck // SA1012: intentionally exercising nil context handling
		err := runTenantQuery(nil, sysDB, tenantDB, func(qCtx context.Context, q dbQueryer) error {
			var v int
			return q.GetContext(qCtx, &v, `SELECT 3`)
		})
		require.NoError(t, err)
		require.NoError(t, sysMock.ExpectationsWereMet())
		require.NoError(t, tenantMock.ExpectationsWereMet())
	})

	t.Run("runExplicitWorkspaceQuery prefers ctx workspace over explicit arg and falls back when ctx lacks workspace", func(t *testing.T) {
		expectWorkspaceTx(tenantMock, wsCtxID)
		tenantMock.ExpectQuery(`SELECT 4`).WillReturnRows(sqlmock.NewRows([]string{"four"}).AddRow(4))
		tenantMock.ExpectCommit()

		err := runExplicitWorkspaceQuery(ctxWithWS, sysDB, tenantDB, wsExplicitID, func(qCtx context.Context, q dbQueryer) error {
			var v int
			return q.GetContext(qCtx, &v, `SELECT 4`)
		})
		require.NoError(t, err)
		require.NoError(t, tenantMock.ExpectationsWereMet())

		expectWorkspaceTx(tenantMock, wsExplicitID)
		tenantMock.ExpectQuery(`SELECT 5`).WillReturnRows(sqlmock.NewRows([]string{"five"}).AddRow(5))
		tenantMock.ExpectCommit()

		//nolint:staticcheck // SA1012: intentionally exercising nil context handling
		err = runExplicitWorkspaceQuery(nil, sysDB, tenantDB, wsExplicitID, func(qCtx context.Context, q dbQueryer) error {
			var v int
			return q.GetContext(qCtx, &v, `SELECT 5`)
		})
		require.NoError(t, err)
		require.NoError(t, tenantMock.ExpectationsWereMet())
	})

	t.Run("nil repo receivers tolerate WithTenantDB safely", func(t *testing.T) {
		var nilProj *ProjectRepo
		var nilTask *TaskRepo
		var nilDoc *DocumentRepo
		assert.Nil(t, nilProj.WithTenantDB(tenantDB))
		assert.Nil(t, nilTask.WithTenantDB(tenantDB))
		assert.Nil(t, nilDoc.WithTenantDB(tenantDB))
	})
}

func TestProjectRepo_WithTenantDB_RoutesWorkspaceScopedReads(t *testing.T) {
	sysDB, sysMock, tenantDB, tenantMock := newDualMockDBs(t)
	repo := NewProjectRepo(sysDB).WithTenantDB(tenantDB)

	wsID := uuid.New()
	projID := uuid.New()
	userID := uuid.New()
	now := time.Now().UTC()
	ctxA := repository.WithWorkspaceID(context.Background(), wsID)
	proj := domain.Project{
		ID:          projID,
		WorkspaceID: wsID,
		Name:        "Alpha",
		Slug:        "alpha",
		Settings:    json.RawMessage(`{}`),
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	// GetByID with workspace ctx runs on tenantDB inside WithWorkspaceTx.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM projects WHERE id = \$1 AND deleted_at IS NULL`).
		WithArgs(projID).
		WillReturnRows(projectMockRows(proj))
	tenantMock.ExpectCommit()
	got, err := repo.GetByID(ctxA, projID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, projID, got.ID)

	// GetByID with sql.ErrNoRows returns (nil, nil) and commits cleanly.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM projects WHERE id = \$1 AND deleted_at IS NULL`).
		WithArgs(projID).
		WillReturnError(sql.ErrNoRows)
	tenantMock.ExpectCommit()
	got, err = repo.GetByID(ctxA, projID)
	require.NoError(t, err)
	assert.Nil(t, got)

	// GetByID without workspace ctx falls back to systemDB.
	sysMock.ExpectQuery(`FROM projects WHERE id = \$1 AND deleted_at IS NULL`).
		WithArgs(projID).
		WillReturnRows(projectMockRows(proj))
	got, err = repo.GetByID(context.Background(), projID)
	require.NoError(t, err)
	require.NotNil(t, got)

	// GetBySlug runs on tenantDB inside WithWorkspaceTx (including ErrNoRows and query errors).
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM projects WHERE workspace_id = \$1 AND slug = \$2 AND deleted_at IS NULL`).
		WithArgs(wsID, "alpha").
		WillReturnRows(projectMockRows(proj))
	tenantMock.ExpectCommit()
	got, err = repo.GetBySlug(ctxA, wsID, "alpha")
	require.NoError(t, err)
	require.NotNil(t, got)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM projects WHERE workspace_id = \$1 AND slug = \$2 AND deleted_at IS NULL`).
		WithArgs(wsID, "missing").
		WillReturnError(sql.ErrNoRows)
	tenantMock.ExpectCommit()
	got, err = repo.GetBySlug(ctxA, wsID, "missing")
	require.NoError(t, err)
	assert.Nil(t, got)

	// ListForUserInWorkspace runs on tenantDB inside WithWorkspaceTx.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`JOIN project_members pm ON pm\.project_id = p\.id`).
		WithArgs(wsID, userID).
		WillReturnRows(projectMockRows(proj))
	tenantMock.ExpectCommit()
	list, err := repo.ListForUserInWorkspace(ctxA, wsID, userID)
	require.NoError(t, err)
	require.Len(t, list, 1)

	// List runs count + data queries inside one WithWorkspaceTx on tenantDB.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(\*\) FROM projects p`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM projects p WHERE p\.workspace_id = \$1`).
		WithArgs(wsID).
		WillReturnRows(projectMockRows(proj))
	tenantMock.ExpectCommit()
	page, err := repo.List(ctxA, wsID, repository.ProjectFilter{}, pagination.Params{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, 1, page.TotalCount)

	// List error rolls back tx and propagates error.
	boom := errors.New("count failed")
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(\*\) FROM projects p`).WillReturnError(boom)
	tenantMock.ExpectRollback()
	_, err = repo.List(ctxA, wsID, repository.ProjectFilter{}, pagination.Params{Page: 1, PageSize: 20})
	require.ErrorIs(t, err, boom)

	require.NoError(t, sysMock.ExpectationsWereMet())
	require.NoError(t, tenantMock.ExpectationsWereMet())
}

func TestTaskRepo_WithTenantDB_RoutesWorkspaceScopedReads(t *testing.T) {
	sysDB, sysMock, tenantDB, tenantMock := newDualMockDBs(t)
	repo := NewTaskRepo(sysDB).WithTenantDB(tenantDB)

	wsID := uuid.New()
	projID := uuid.New()
	statusID := uuid.New()
	taskID := uuid.New()
	now := time.Now().UTC()
	ctxA := repository.WithWorkspaceID(context.Background(), wsID)

	task := domain.Task{
		ID:        taskID,
		ProjectID: projID,
		StatusID:  statusID,
		Title:     "Task 1",
		Priority:  domain.PriorityMedium,
		CreatedAt: now,
		UpdatedAt: now,
	}

	// GetByID: found, not found, fallback without workspace ctx.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM tasks WHERE id = \$1 AND deleted_at IS NULL`).
		WithArgs(taskID).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	got, err := repo.GetByID(ctxA, taskID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, taskID, got.ID)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM tasks WHERE id = \$1 AND deleted_at IS NULL`).
		WithArgs(taskID).
		WillReturnError(sql.ErrNoRows)
	tenantMock.ExpectCommit()
	got, err = repo.GetByID(ctxA, taskID)
	require.NoError(t, err)
	assert.Nil(t, got)

	sysMock.ExpectQuery(`FROM tasks WHERE id = \$1 AND deleted_at IS NULL`).
		WithArgs(taskID).
		WillReturnRows(taskMockRows(task))
	got, err = repo.GetByID(context.Background(), taskID)
	require.NoError(t, err)
	require.NotNil(t, got)

	// GetByShortID: found, not found.
	prefix := taskID.String()[:8]
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM tasks WHERE id::text LIKE \$1 AND deleted_at IS NULL LIMIT 2`).
		WithArgs(prefix + "%").
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	got, err = repo.GetByShortID(ctxA, prefix)
	require.NoError(t, err)
	require.NotNil(t, got)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM tasks WHERE id::text LIKE \$1 AND deleted_at IS NULL LIMIT 2`).
		WithArgs(prefix + "%").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	tenantMock.ExpectCommit()
	_, err = repo.GetByShortID(ctxA, prefix)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 404, apiErr.Code)

	// Search.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(t\.id\) FROM tasks t INNER JOIN projects p`).
		WithArgs(wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM tasks t INNER JOIN projects p ON p\.id = t\.project_id`).
		WithArgs(wsID, 20, 0).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	searchPage, err := repo.Search(ctxA, wsID, repository.TaskFilter{}, pagination.Params{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, searchPage.Items, 1)

	// List normal pagination.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(\*\) FROM tasks`).
		WithArgs(projID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM tasks WHERE project_id = \$1`).
		WithArgs(projID).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	listPage, err := repo.List(ctxA, projID, repository.TaskFilter{}, pagination.Params{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, listPage.Items, 1)

	// List snapshot creation (2 tasks -> saves snapshot in same tx).
	task2 := task
	task2.ID = uuid.New()
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM tasks WHERE project_id = \$1`).
		WithArgs(projID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "project_id", "status_id", "title", "priority", "created_at", "updated_at"}).
			AddRow(task.ID, projID, statusID, "Task 1", domain.PriorityMedium, now, now).
			AddRow(task2.ID, projID, statusID, "Task 2", domain.PriorityMedium, now, now))
	tenantMock.ExpectExec(`DELETE FROM task_list_snapshots`).WillReturnResult(sqlmock.NewResult(0, 0))
	tenantMock.ExpectExec(`INSERT INTO task_list_snapshots`).WillReturnResult(sqlmock.NewResult(0, 1))
	tenantMock.ExpectCommit()
	snapPage, err := repo.List(ctxA, projID, repository.TaskFilter{}, pagination.Params{Page: 1, PageSize: 1, Snapshot: true})
	require.NoError(t, err)
	require.NotEmpty(t, snapPage.NextCursor)

	// List snapshot cursor continuation (expired -> 410).
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM task_list_snapshots`).WillReturnError(sql.ErrNoRows)
	tenantMock.ExpectCommit()
	_, err = repo.List(ctxA, projID, repository.TaskFilter{}, pagination.Params{Page: 1, PageSize: 1, Cursor: uuid.NewString() + ":0"})
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 410, apiErr.Code)

	// ListByAssignee with Limit > 0.
	assigneeID := uuid.New()
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(\*\) FROM tasks`).
		WithArgs(assigneeID, domain.AssigneeTypeAgent, wsID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM tasks WHERE assignee_id = \$1`).
		WithArgs(assigneeID, domain.AssigneeTypeAgent, wsID, 10).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	assigned, total, err := repo.ListByAssignee(ctxA, wsID, assigneeID, domain.AssigneeTypeAgent, repository.AssigneeTaskFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, assigned, 1)

	// ListSubtasks, CountByStatus, CountByStatusCategory, ListByStatusCategory, ListByUserActive, ListOpenByRecurringScheduleID.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`WHERE parent_task_id = \$1 AND deleted_at IS NULL`).
		WithArgs(taskID).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	subs, err := repo.ListSubtasks(ctxA, taskID)
	require.NoError(t, err)
	require.Len(t, subs, 1)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT status_id, COUNT\(\*\) as cnt`).
		WithArgs(projID).
		WillReturnRows(sqlmock.NewRows([]string{"status_id", "cnt"}).AddRow(statusID, 3))
	tenantMock.ExpectCommit()
	counts, err := repo.CountByStatus(ctxA, projID)
	require.NoError(t, err)
	assert.Equal(t, 3, counts[statusID])

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT ts\.category, COUNT\(t\.id\) AS cnt`).
		WithArgs(projID).
		WillReturnRows(sqlmock.NewRows([]string{"category", "cnt"}).AddRow(domain.StatusCategoryTodo, 2))
	tenantMock.ExpectCommit()
	catCounts, err := repo.CountByStatusCategory(ctxA, projID)
	require.NoError(t, err)
	assert.Equal(t, 2, catCounts[domain.StatusCategoryTodo])

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(t\.id\)`).
		WithArgs(wsID, domain.StatusCategoryTodo).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM tasks t`).
		WithArgs(wsID, domain.StatusCategoryTodo, 20, 0).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	catPage, err := repo.ListByStatusCategory(ctxA, wsID, domain.StatusCategoryTodo, pagination.Params{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, catPage.Items, 1)

	userID := uuid.New()
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(t\.id\)`).
		WithArgs(wsID, userID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM tasks t`).
		WithArgs(wsID, userID, 20, 0).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	userPage, err := repo.ListByUserActive(ctxA, wsID, userID, pagination.Params{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, userPage.Items, 1)

	schedID := uuid.New()
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`WHERE t\.recurring_schedule_id = \$1`).
		WithArgs(schedID, taskID).
		WillReturnRows(taskMockRows(task))
	tenantMock.ExpectCommit()
	openRec, err := repo.ListOpenByRecurringScheduleID(ctxA, schedID, taskID)
	require.NoError(t, err)
	require.Len(t, openRec, 1)

	require.NoError(t, sysMock.ExpectationsWereMet())
	require.NoError(t, tenantMock.ExpectationsWereMet())
}

func TestDocumentRepo_WithTenantDB_RoutesWorkspaceScopedReads(t *testing.T) {
	sysDB, sysMock, tenantDB, tenantMock := newDualMockDBs(t)
	repo := NewDocumentRepo(sysDB).WithTenantDB(tenantDB)

	wsID := uuid.New()
	ctxA := repository.WithWorkspaceID(context.Background(), wsID)
	doc := sampleDocument()

	// GetByID: found & fallback without ctx.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM documents d WHERE d\.id = \$1 AND d\.deleted_at IS NULL`).
		WithArgs(doc.ID).
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	got, err := repo.GetByID(ctxA, doc.ID)
	require.NoError(t, err)
	require.NotNil(t, got)

	sysMock.ExpectQuery(`FROM documents d WHERE d\.id = \$1 AND d\.deleted_at IS NULL`).
		WithArgs(doc.ID).
		WillReturnRows(documentRows(doc))
	got, err = repo.GetByID(context.Background(), doc.ID)
	require.NoError(t, err)
	require.NotNil(t, got)

	// GetByIDInWorkspace: found & ErrNoRows.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`JOIN projects p ON d\.project_id = p\.id`).
		WithArgs(doc.ID, wsID).
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	got, err = repo.GetByIDInWorkspace(ctxA, doc.ID, wsID)
	require.NoError(t, err)
	require.NotNil(t, got)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`JOIN projects p ON d\.project_id = p\.id`).
		WithArgs(doc.ID, wsID).
		WillReturnError(sql.ErrNoRows)
	tenantMock.ExpectCommit()
	got, err = repo.GetByIDInWorkspace(ctxA, doc.ID, wsID)
	require.NoError(t, err)
	assert.Nil(t, got)

	// ListByProject runs count + select inside one tx.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT COUNT\(\*\) FROM documents`).
		WithArgs(doc.ProjectID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	tenantMock.ExpectQuery(`FROM documents d`).
		WithArgs(doc.ProjectID).
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	page, err := repo.ListByProject(ctxA, doc.ProjectID, pagination.Params{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)

	// GetByPathInProject runs walk + leaf fetch inside one tx.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`WITH RECURSIVE seg`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "depth"}).AddRow(doc.ID, 1))
	tenantMock.ExpectQuery(`FROM documents d WHERE d\.id = \$1`).
		WithArgs(doc.ID).
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	byPath, depth, err := repo.GetByPathInProject(ctxA, doc.ProjectID, []string{"runbook"})
	require.NoError(t, err)
	require.NotNil(t, byPath)
	assert.Equal(t, 1, depth)

	// GetByPathAlias, FindLiveBySlug, PathOf, HasAncestor, SubtreeInProject, GetBySourceInProject, ListLiveCopiesByShare, SearchInProject.
	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM document_path_aliases a`).
		WithArgs(doc.ProjectID, "old/path").
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	aliasDoc, err := repo.GetByPathAlias(ctxA, doc.ProjectID, "old/path")
	require.NoError(t, err)
	require.NotNil(t, aliasDoc)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT doc_id AS id, path FROM up`).
		WithArgs(doc.ProjectID, "runbook", 10).
		WillReturnRows(sqlmock.NewRows([]string{"id", "path"}).AddRow(doc.ID, "runbook"))
	tenantMock.ExpectCommit()
	hits, err := repo.FindLiveBySlug(ctxA, doc.ProjectID, "runbook", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`SELECT path FROM up WHERE parent_id IS NULL`).
		WithArgs(doc.ID).
		WillReturnRows(sqlmock.NewRows([]string{"path"}).AddRow("runbook"))
	tenantMock.ExpectCommit()
	pStr, err := repo.PathOf(ctxA, doc.ID)
	require.NoError(t, err)
	assert.Equal(t, "runbook", pStr)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`WITH RECURSIVE ancestors`).
		WithArgs(doc.ID, *doc.ParentID).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	tenantMock.ExpectCommit()
	hasAnc, err := repo.HasAncestor(ctxA, doc.ID, *doc.ParentID)
	require.NoError(t, err)
	assert.True(t, hasAnc)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`WITH RECURSIVE subtree`).
		WithArgs(doc.ID, doc.ProjectID).
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	subDocs, err := repo.SubtreeInProject(ctxA, doc.ID, doc.ProjectID)
	require.NoError(t, err)
	require.Len(t, subDocs, 1)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`d\.source_share = \$2 AND d\.source_path = \$3`).
		WithArgs(doc.ProjectID, "share-1", "a.md").
		WillReturnError(sql.ErrNoRows)
	tenantMock.ExpectCommit()
	srcDoc, err := repo.GetBySourceInProject(ctxA, doc.ProjectID, "share-1", "a.md")
	require.NoError(t, err)
	assert.Nil(t, srcDoc)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`d\.source_share = \$2 AND d\.deleted_at IS NULL`).
		WithArgs(doc.ProjectID, "share-1").
		WillReturnRows(documentRows(doc))
	tenantMock.ExpectCommit()
	copies, err := repo.ListLiveCopiesByShare(ctxA, doc.ProjectID, "share-1")
	require.NoError(t, err)
	require.Len(t, copies, 1)

	expectWorkspaceTx(tenantMock, wsID)
	tenantMock.ExpectQuery(`FROM documents d\s+JOIN projects p ON d\.project_id = p\.id`).
		WithArgs(doc.ProjectID, wsID, "q", 10, searchHeadlineWindow, searchMarkStart, searchMarkEnd).
		WillReturnRows(sqlmock.NewRows([]string{"id", "project_id", "title", "slug", "snippet", "rank"}).
			AddRow(doc.ID, doc.ProjectID, doc.Title, doc.Slug, searchMarkStart+"q"+searchMarkEnd, 0.9))
	tenantMock.ExpectCommit()
	sHits, err := repo.SearchInProject(ctxA, doc.ProjectID, wsID, "q", 10)
	require.NoError(t, err)
	require.Len(t, sHits, 1)

	require.NoError(t, sysMock.ExpectationsWereMet())
	require.NoError(t, tenantMock.ExpectationsWereMet())
}
