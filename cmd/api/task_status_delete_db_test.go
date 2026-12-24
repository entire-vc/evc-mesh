package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/handler"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Exercise the production route registration and authorization chain against
// Postgres: a handler-only test would miss an absent DELETE route entirely.
func TestTaskStatusDelete_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL required; run make test-pkg PKG=./cmd/api")
	}
	db, connectErr := sqlx.Connect("postgres", dsn)
	require.NoError(t, connectErr)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	users, workspaces := postgres.NewUserRepo(db), postgres.NewWorkspaceRepo(db)
	members, projects := postgres.NewWorkspaceMemberRepo(db), postgres.NewProjectRepo(db)
	authSvc := auth.NewService(users, postgres.NewRefreshTokenRepo(db), workspaces, members, "status-delete-test-secret")
	agentSvc := service.NewAgentService(postgres.NewAgentRepo(db), postgres.NewActivityLogRepo(db), workspaces, users)
	register := func() (uuid.UUID, uuid.UUID, string) {
		t.Helper()
		suffix := uuid.NewString()
		u, tokens, err := authSvc.Register(ctx, "status-"+suffix+"@example.test", "Correct-Horse-Battery-Staple-1", "Status test")
		require.NoError(t, err)
		ws, err := workspaces.ListForUser(ctx, u.ID)
		require.NoError(t, err)
		require.NotEmpty(t, ws)
		return u.ID, ws[0].ID, tokens.AccessToken
	}
	owner, wsID, _ := register()
	admin, _, adminToken := register()
	member, _, memberToken := register()
	viewer, _, viewerToken := register()
	_, foreignWS, foreignToken := register()
	for _, actor := range []struct {
		id   uuid.UUID
		role string
	}{{admin, "admin"}, {member, "member"}, {viewer, "viewer"}} {
		_, err := db.ExecContext(ctx, `INSERT INTO workspace_members (id,workspace_id,user_id,role) VALUES ($1,$2,$3,$4)`, uuid.New(), wsID, actor.id, actor.role)
		require.NoError(t, err)
	}
	makeProject := func(ws uuid.UUID) uuid.UUID {
		t.Helper()
		id := uuid.New()
		require.NoError(t, projects.Create(ctx, &domain.Project{ID: id, WorkspaceID: ws, Name: "Status deletion", Slug: "status-" + id.String(), DefaultAssigneeType: domain.DefaultAssigneeNone}))
		return id
	}
	project, otherProject, foreignProject := makeProject(wsID), makeProject(wsID), makeProject(foreignWS)
	for _, user := range []uuid.UUID{member, viewer} {
		_, err := db.ExecContext(ctx, `INSERT INTO project_members (id,workspace_id,project_id,user_id,role) VALUES ($1,$2,$3,$4,'member')`, uuid.New(), wsID, project, user)
		require.NoError(t, err)
	}
	statuses := postgres.NewTaskStatusRepo(db)
	makeStatus := func(proj uuid.UUID, name string, defaultStatus bool) uuid.UUID {
		t.Helper()
		id := uuid.New()
		require.NoError(t, statuses.Create(ctx, &domain.TaskStatus{ID: id, ProjectID: proj, Name: name, Slug: id.String(), Color: "#64748b", Category: domain.StatusCategoryTodo, IsDefault: defaultStatus}))
		return id
	}
	backlog := makeStatus(project, "Backlog", false)
	defaultID := makeStatus(project, "Todo", true)
	busy, deleted, workflow := makeStatus(project, "In Progress", false), makeStatus(project, "Deleted task", false), makeStatus(project, "Workflow target", false)
	other, foreign := makeStatus(otherProject, "Other project", false), makeStatus(foreignProject, "Foreign workspace", false)
	for i, status := range []uuid.UUID{busy, deleted} {
		_, err := db.ExecContext(ctx, `INSERT INTO tasks (id,project_id,status_id,title,task_number,created_by,deleted_at) VALUES ($1,$2,$3,'Keep this task',$4,$5,CASE WHEN $6 THEN now() END)`, uuid.New(), project, status, i+1, owner, i == 1)
		require.NoError(t, err)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO auto_transition_rules (project_id,trigger,target_status_id) VALUES ($1,'all_subtasks_done',$2)`, project, workflow)
	require.NoError(t, err)

	e := echo.New()
	e.HTTPErrorHandler = handler.NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(mw.DualAuth(authSvc, agentSvc, nil))
	api.Use(mw.WorkspaceRLS(db, projects))
	api.Use(mw.RequireWorkspaceMemberScoped(db))
	api.Use(mw.RequireTaskProjectMember(db))
	rbac := func(p mw.Permission) echo.MiddlewareFunc { return mw.RequirePermission(p, members) }
	registerProjectRoutes(&apiDeps{db: db, api: api, rbac: rbac, connectorRBAC: func(p mw.Permission) echo.MiddlewareFunc { return mw.RequireConnectorPermission(p, members, nil) }, statusHandler: handler.NewTaskStatusHandler(service.NewTaskStatusService(statuses, postgres.NewTaskRepo(db), postgres.NewActivityLogRepo(db)))})
	do := func(method string, proj, status uuid.UUID, token string) *httptest.ResponseRecorder {
		path := fmt.Sprintf("/api/v1/projects/%s/statuses", proj)
		if status != uuid.Nil {
			path += "/" + status.String()
		}
		req := httptest.NewRequest(method, path, http.NoBody)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	list := func() []domain.TaskStatus {
		t.Helper()
		rec := do(http.MethodGet, project, uuid.Nil, adminToken)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result []domain.TaskStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		return result
	}
	require.Len(t, list(), 5) // positive control: same real router, same credential
	refusalCodes := map[uuid.UUID]string{
		defaultID: apierror.CodeTaskStatusDefault,
		busy:      apierror.CodeTaskStatusInUse,
		deleted:   apierror.CodeTaskStatusReferenced,
		workflow:  apierror.CodeTaskStatusReferenced,
	}
	for _, tc := range []struct {
		name, token     string
		project, status uuid.UUID
		code            int
		message         string
	}{
		{"unauthenticated", "", project, backlog, 401, ""},
		{"member", memberToken, project, backlog, 403, ""},
		{"viewer", viewerToken, project, backlog, 403, ""},
		{"foreign caller", foreignToken, project, backlog, 403, ""},
		{"inaccessible project", memberToken, otherProject, other, 403, ""},
		{"wrong project", adminToken, project, other, 404, ""},
		{"foreign status", adminToken, project, foreign, 403, ""},
		// WorkspaceRLS deliberately conceals an unresolved status as forbidden.
		{"missing", adminToken, project, uuid.New(), 403, ""},
		{"default", adminToken, project, defaultID, 400, "default status"},
		{"used", adminToken, project, busy, 400, "used by tasks"},
		{"soft deleted task FK", adminToken, project, deleted, 400, "referenced"},
		{"workflow FK", adminToken, project, workflow, 400, "referenced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(http.MethodDelete, tc.project, tc.status, tc.token)
			require.Equal(t, tc.code, rec.Code, rec.Body.String())
			if tc.message != "" {
				require.Contains(t, rec.Body.String(), tc.message)
				var body struct {
					ErrorCode string `json:"error_code"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, refusalCodes[tc.status], body.ErrorCode)
			}
			if tc.name != "missing" {
				status, err := statuses.GetByID(ctx, tc.status)
				require.NoError(t, err)
				require.NotNil(t, status)
			}
		})
	}
	rec := do(http.MethodDelete, project, backlog, adminToken)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.Empty(t, rec.Body.String())
	for _, status := range list() {
		require.NotEqual(t, backlog, status.ID)
	}
	require.Len(t, list(), 4) // fresh HTTP read, as after reload
	var tasks, rules int
	require.NoError(t, db.GetContext(ctx, &tasks, `SELECT count(*) FROM tasks WHERE project_id=$1`, project))
	require.Equal(t, 2, tasks)
	require.NoError(t, db.GetContext(ctx, &rules, `SELECT count(*) FROM auto_transition_rules WHERE project_id=$1`, project))
	require.Equal(t, 1, rules)
}
