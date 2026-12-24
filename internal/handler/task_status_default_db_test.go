package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// Exercise the HTTP DTO, service merge and real transactional persistence together.
func TestTaskStatusDefault_HTTP_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is required; run make test-pkg PKG=./internal/handler")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	uid := uuid.New()
	user := &domain.User{ID: uid, Email: uid.String() + "@example.com", Username: uid.String(), Name: "Default status editor", PasswordHash: "x", IsActive: true}
	require.NoError(t, postgres.NewUserRepo(db).Create(ctx, user))
	owner := *user
	owner.ID, owner.Email, owner.Username = uuid.New(), uuid.NewString()+"@example.com", uuid.NewString()
	require.NoError(t, postgres.NewUserRepo(db).Create(ctx, &owner))
	ws := &domain.Workspace{ID: uuid.New(), Name: "Default status regression", Slug: uuid.NewString(), OwnerID: owner.ID}
	require.NoError(t, postgres.NewWorkspaceRepo(db).Create(ctx, ws))
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM workspaces WHERE id=$1`, ws.ID)
		_, _ = db.Exec(`DELETE FROM users WHERE id IN ($1,$2)`, uid, owner.ID)
	})
	now := time.Now()
	project := &domain.Project{ID: uuid.New(), WorkspaceID: ws.ID, Name: "Default status", Slug: "default-status", Settings: []byte(`{}`), DefaultAssigneeType: domain.DefaultAssigneeNone, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, postgres.NewProjectRepo(db).Create(ctx, project))
	_, err = db.Exec(`INSERT INTO workspace_members (id,workspace_id,user_id,role) VALUES ($1,$2,$3,'member')`, uuid.New(), ws.ID, uid)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO project_members (id,project_id,workspace_id,user_id,role) VALUES ($1,$2,$3,$4,'member')`, uuid.New(), project.ID, ws.ID, uid)
	require.NoError(t, err)
	repo := postgres.NewTaskStatusRepo(db)
	todo := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Color: "#123456", Name: "Todo", Slug: "todo", Category: domain.StatusCategoryTodo, IsDefault: true}
	inbox := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Color: "#654321", Name: "Inbox", Slug: "inbox", Category: domain.StatusCategoryTriage, AutoTransition: []byte(`{"on_enter":"preserve-me"}`)}
	require.NoError(t, repo.Create(ctx, todo))
	require.NoError(t, repo.Create(ctx, inbox))
	ruleRepo := postgres.NewAutoTransitionRuleRepo(db)
	require.NoError(t, ruleRepo.Create(ctx, &domain.AutoTransitionRule{
		ProjectID: project.ID, Trigger: domain.TriggerBlockingDepResolved,
		TargetStatusID: todo.ID, IsEnabled: true,
	}))
	rulesBefore, err := ruleRepo.List(ctx, project.ID)
	require.NoError(t, err)
	h := NewTaskStatusHandler(service.NewTaskStatusService(repo, postgres.NewTaskRepo(db), postgres.NewActivityLogRepo(db)))
	e := echo.New()
	// Authentication is the external boundary; authorization below uses real DB membership.
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			actor := uid
			if raw := c.Request().Header.Get("X-Test-User"); raw != "" {
				actor = uuid.MustParse(raw)
			}
			c.Set(mw.ContextKeyUserID, actor)
			return next(c)
		}
	})
	e.Use(mw.WorkspaceRLS(db, postgres.NewProjectRepo(db)))
	e.Use(mw.RequireWorkspaceMemberScoped(db))
	projectAccess := mw.RequireProjectMember(db)
	e.GET("/api/v1/projects/:proj_id/statuses", h.List, projectAccess)
	e.POST("/api/v1/projects/:proj_id/statuses", h.Create, projectAccess)
	e.PATCH("/api/v1/projects/:proj_id/statuses/:status_id", h.Update, projectAccess)
	taskRepo := postgres.NewTaskRepo(db)
	taskHandler := NewTaskHandler(service.NewTaskService(taskRepo, repo, postgres.NewTaskDependencyRepo(db), postgres.NewActivityLogRepo(db), service.WithProjectRepo(postgres.NewProjectRepo(db))))
	e.POST("/api/v1/projects/:proj_id/tasks", taskHandler.Create, projectAccess)
	base := "/api/v1/projects/" + project.ID.String() + "/statuses"
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	patch := func(id uuid.UUID, body string) *httptest.ResponseRecorder {
		return call(http.MethodPatch, base+"/"+id.String(), body)
	}
	assertDefault := func(want uuid.UUID) {
		t.Helper()
		rec := call(http.MethodGet, base, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var statuses []domain.TaskStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &statuses))
		var defaults []uuid.UUID
		for _, st := range statuses {
			if st.IsDefault {
				defaults = append(defaults, st.ID)
			}
		}
		require.Equal(t, []uuid.UUID{want}, defaults)
		stored, getErr := repo.GetDefaultForProject(ctx, project.ID)
		require.NoError(t, getErr)
		require.NotNil(t, stored)
		require.Equal(t, want, stored.ID)
	}
	assertDefault(todo.ID) // positive control
	createTask := func(title string, want uuid.UUID) uuid.UUID {
		t.Helper()
		rec := call(http.MethodPost, "/api/v1/projects/"+project.ID.String()+"/tasks", `{"title":"`+title+`"}`)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var task domain.Task
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &task))
		require.Equal(t, want, task.StatusID)
		stored, getErr := taskRepo.GetByID(ctx, task.ID)
		require.NoError(t, getErr)
		require.Equal(t, want, stored.StatusID)
		return task.ID
	}
	existingTask := createTask("Existing Todo task", todo.ID)

	t.Run("transfer repeat omitted field and standalone unset", func(t *testing.T) {
		for range 2 {
			rec := patch(inbox.ID, `{"is_default":true}`)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var saved domain.TaskStatus
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
			require.True(t, saved.IsDefault)
			assertDefault(inbox.ID)
		}
		createdTask := createTask("New Inbox task", inbox.ID)
		rec := patch(inbox.ID, `{"color":"#123456"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertDefault(inbox.ID)
		rec = patch(inbox.ID, `{"is_default":false}`)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Choose another default status")
		assertDefault(inbox.ID)
		rec = patch(todo.ID, `{"is_default":true}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertDefault(todo.ID)
		for id, want := range map[uuid.UUID]uuid.UUID{existingTask: todo.ID, createdTask: inbox.ID} {
			storedTask, getErr := taskRepo.GetByID(ctx, id)
			require.NoError(t, getErr)
			require.Equal(t, want, storedTask.StatusID, "transferring default never moves existing tasks")
		}
		stored, getErr := repo.GetByID(ctx, inbox.ID)
		require.NoError(t, getErr)
		require.JSONEq(t, string(inbox.AutoTransition), string(stored.AutoTransition))
		require.Equal(t, domain.StatusCategoryTriage, stored.Category)
		rulesAfter, ruleErr := ruleRepo.List(ctx, project.ID)
		require.NoError(t, ruleErr)
		require.Equal(t, rulesBefore, rulesAfter, "default transfer preserves explicit transition targets")
	})

	t.Run("stale ordinary edit cannot restore old default", func(t *testing.T) {
		stale, getErr := repo.GetByID(ctx, todo.ID)
		require.NoError(t, getErr)
		require.True(t, stale.IsDefault)
		rec := patch(inbox.ID, `{"is_default":true}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		stale.Color = "#abcdef"
		require.NoError(t, repo.Update(ctx, stale))
		require.False(t, stale.IsDefault)
		assertDefault(inbox.ID)
		rec = patch(todo.ID, `{"is_default":false}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rec = patch(todo.ID, `{"is_default":true}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("nonmember and mismatched project cannot transfer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPatch, base+"/"+inbox.ID.String(), strings.NewReader(`{"is_default":true}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("X-Test-User", uuid.NewString())
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assertDefault(todo.ID)
		other := *project
		other.ID, other.Slug = uuid.New(), "other-default-status"
		require.NoError(t, postgres.NewProjectRepo(db).Create(ctx, &other))
		rec = call(http.MethodPatch, "/api/v1/projects/"+other.ID.String()+"/statuses/"+inbox.ID.String(), `{"is_default":true}`)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
		assertDefault(todo.ID)
	})

	t.Run("failed write rolls back transfer", func(t *testing.T) {
		rec := patch(inbox.ID, `{"is_default":true,"slug":"todo"}`)
		require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
		assertDefault(todo.ID)
	})

	t.Run("concurrent requests leave exactly one default", func(t *testing.T) {
		start := make(chan struct{})
		responses := make(chan *httptest.ResponseRecorder, 12)
		var wg sync.WaitGroup
		for i := range 12 {
			id := todo.ID
			if i%2 == 0 {
				id = inbox.ID
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				responses <- patch(id, `{"is_default":true}`)
			}()
		}
		close(start)
		wg.Wait()
		close(responses)
		for rec := range responses {
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}
		stored, getErr := repo.GetDefaultForProject(ctx, project.ID)
		require.NoError(t, getErr)
		require.NotNil(t, stored)
		assertDefault(stored.ID)
	})

	t.Run("create form transfers default and honors slug", func(t *testing.T) {
		rec := call(http.MethodPost, base, `{"color":"#123456","name":"Intake","slug":"custom-intake","category":"triage","is_default":true}`)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var saved domain.TaskStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
		require.Equal(t, "custom-intake", saved.Slug)
		require.True(t, saved.IsDefault)
		assertDefault(saved.ID)
		rec = call(http.MethodPost, base, `{"color":"#123456","name":"Duplicate","slug":"custom-intake","category":"triage","is_default":true}`)
		require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
		assertDefault(saved.ID)
	})
}
