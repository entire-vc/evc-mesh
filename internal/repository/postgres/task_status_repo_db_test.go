package postgres

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func taskStatusTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is required; run make test-pkg PKG=./internal/repository/postgres")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func setupTaskStatusTestProject(t *testing.T, db *sqlx.DB) (context.Context, *TaskStatusRepo, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	ws := &domain.Workspace{
		ID:      uuid.New(),
		Name:    "task-status-repo-ws",
		Slug:    "task-status-repo-" + uuid.NewString()[:8],
		OwnerID: uuid.New(),
	}
	require.NoError(t, NewWorkspaceRepo(db).Create(ctx, ws))

	now := time.Now().UTC()
	proj := &domain.Project{
		ID:                  uuid.New(),
		WorkspaceID:         ws.ID,
		Name:                "task-status-repo-proj",
		Slug:                "task-status-repo-p-" + uuid.NewString()[:8],
		Settings:            []byte(`{}`),
		DefaultAssigneeType: domain.DefaultAssigneeNone,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	require.NoError(t, NewProjectRepo(db).Create(ctx, proj))

	t.Cleanup(func() {
		cleanCtx := context.Background()
		_, _ = db.ExecContext(cleanCtx, `DELETE FROM task_statuses WHERE project_id = $1`, proj.ID)
		_, _ = db.ExecContext(cleanCtx, `DELETE FROM projects WHERE id = $1`, proj.ID)
		_, _ = db.ExecContext(cleanCtx, `DELETE FROM workspaces WHERE id = $1`, ws.ID)
	})

	return ctx, NewTaskStatusRepo(db), proj.ID
}

func TestTaskStatusRepo_DefaultCreateAndUpdate_DB(t *testing.T) {
	db := taskStatusTestDB(t)
	ctx, repo, projectID := setupTaskStatusTestProject(t, db)

	todo := &domain.TaskStatus{
		ID:        uuid.New(),
		ProjectID: projectID,
		Name:      "Todo",
		Slug:      "todo",
		Color:     "#112233",
		Position:  0,
		Category:  domain.StatusCategoryTodo,
		IsDefault: true,
	}
	require.NoError(t, repo.Create(ctx, todo))

	def, err := repo.GetDefaultForProject(ctx, projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	assert.Equal(t, todo.ID, def.ID)

	// Creating another default status atomically clears the previous default.
	inbox := &domain.TaskStatus{
		ID:        uuid.New(),
		ProjectID: projectID,
		Name:      "Inbox",
		Slug:      "inbox",
		Color:     "#445566",
		Position:  1,
		Category:  domain.StatusCategoryTriage,
		IsDefault: true,
	}
	require.NoError(t, repo.Create(ctx, inbox))

	def, err = repo.GetDefaultForProject(ctx, projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	assert.Equal(t, inbox.ID, def.ID)

	storedTodo, err := repo.GetByID(ctx, todo.ID)
	require.NoError(t, err)
	require.NotNil(t, storedTodo)
	assert.False(t, storedTodo.IsDefault)

	// Ordinary edit with stale IsDefault=true and omitted defaultChange keeps the DB state.
	todo.Color = "#abcdef"
	require.NoError(t, repo.Update(ctx, todo))
	assert.False(t, todo.IsDefault)
	def, err = repo.GetDefaultForProject(ctx, projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	assert.Equal(t, inbox.ID, def.ID)

	// Standalone unset on current default fails validation without dropping default.
	err = repo.Update(ctx, inbox, false)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Contains(t, apiErr.Validation["is_default"], "Choose another default status")

	// Explicit transfer moves default cleanly back to todo.
	require.NoError(t, repo.Update(ctx, todo, true))
	assert.True(t, todo.IsDefault)
	def, err = repo.GetDefaultForProject(ctx, projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	assert.Equal(t, todo.ID, def.ID)

	storedInbox, err := repo.GetByID(ctx, inbox.ID)
	require.NoError(t, err)
	require.NotNil(t, storedInbox)
	assert.False(t, storedInbox.IsDefault)
}

func TestTaskStatusRepo_Errors_DB(t *testing.T) {
	db := taskStatusTestDB(t)
	ctx, repo, projectID := setupTaskStatusTestProject(t, db)
	_, _, otherProjectID := setupTaskStatusTestProject(t, db)

	t.Run("missing project on create and update", func(t *testing.T) {
		missingProj := uuid.New()
		err := repo.Create(ctx, &domain.TaskStatus{
			ID:        uuid.New(),
			ProjectID: missingProj,
			Name:      "Todo",
			Slug:      "todo",
			Color:     "#112233",
			Category:  domain.StatusCategoryTodo,
		})
		var apiErr *apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)
		assert.Equal(t, "Project not found", apiErr.Message)

		err = repo.Update(ctx, &domain.TaskStatus{
			ID:        uuid.New(),
			ProjectID: missingProj,
			Name:      "Todo",
			Slug:      "todo",
			Color:     "#112233",
			Category:  domain.StatusCategoryTodo,
		})
		var updateErr *apierror.Error
		require.ErrorAs(t, err, &updateErr)
		assert.Equal(t, http.StatusNotFound, updateErr.Code)
		assert.Equal(t, "Project not found", updateErr.Message)
	})

	t.Run("missing or cross-project status on update", func(t *testing.T) {
		otherStatus := &domain.TaskStatus{
			ID:        uuid.New(),
			ProjectID: otherProjectID,
			Name:      "Other",
			Slug:      "other",
			Color:     "#112233",
			Category:  domain.StatusCategoryTodo,
		}
		require.NoError(t, repo.Create(ctx, otherStatus))

		for _, statusID := range []uuid.UUID{uuid.New(), otherStatus.ID} {
			err := repo.Update(ctx, &domain.TaskStatus{
				ID:        statusID,
				ProjectID: projectID,
				Name:      "Missing",
				Slug:      "missing",
				Color:     "#112233",
				Category:  domain.StatusCategoryTodo,
			})
			var apiErr *apierror.Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusNotFound, apiErr.Code)
			assert.Equal(t, "TaskStatus not found", apiErr.Message)
		}
	})

	t.Run("canceled context returns error on transaction begin", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		status := &domain.TaskStatus{
			ID:        uuid.New(),
			ProjectID: projectID,
			Name:      "Canceled",
			Slug:      "canceled",
			Color:     "#112233",
			Category:  domain.StatusCategoryTodo,
		}
		require.ErrorIs(t, repo.Create(canceledCtx, status), context.Canceled)
		require.ErrorIs(t, repo.Update(canceledCtx, status), context.Canceled)
	})
}
