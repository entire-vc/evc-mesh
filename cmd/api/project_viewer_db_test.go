package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/handler"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// Object storage is the only external service replaced in this fixture.
type projectViewerDocStore map[string][]byte

func (s projectViewerDocStore) Upload(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s[key] = data
	return nil
}

func (s projectViewerDocStore) Download(_ context.Context, key string) (io.ReadCloser, error) {
	data, ok := s[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s projectViewerDocStore) Delete(_ context.Context, key string) error {
	delete(s, key)
	return nil
}

func TestAgentProjectViewer_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL required; run make test-pkg PKG=./cmd/api")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	users, workspaces := postgres.NewUserRepo(db), postgres.NewWorkspaceRepo(db)
	members, projectMembers := postgres.NewWorkspaceMemberRepo(db), postgres.NewProjectMemberRepo(db).WithTenantDB(db)
	projects, tasks := postgres.NewProjectRepo(db), postgres.NewTaskRepo(db)
	statuses, dependencies := postgres.NewTaskStatusRepo(db), postgres.NewTaskDependencyRepo(db)
	documents, docComments := postgres.NewDocumentRepo(db), postgres.NewDocumentCommentRepo(db)
	activity := postgres.NewActivityLogRepo(db)
	authSvc := auth.NewService(users, postgres.NewRefreshTokenRepo(db), workspaces, members, "project-viewer-test-secret")
	agentSvc := service.NewAgentService(postgres.NewAgentRepo(db), activity, workspaces, users)
	agentSvc.(service.AgentServiceConfigurable).SetAgentWorkspaceGrantRepo(postgres.NewAgentWorkspaceGrantRepo(db))
	ownerUser, _, err := authSvc.Register(ctx, uuid.NewString()+"@example.test", "Correct-Horse-Battery-Staple-1", "Viewer workspace")
	require.NoError(t, err)
	ws, err := workspaces.ListForUser(ctx, ownerUser.ID)
	require.NoError(t, err)
	require.Len(t, ws, 1)
	wsID := ws[0].ID
	agent, err := agentSvc.Register(ctx, service.RegisterAgentInput{
		WorkspaceID: wsID, Name: "Viewer test agent", AgentType: domain.AgentTypeCustom,
	})
	require.NoError(t, err)
	var grantRole string
	require.NoError(t, db.Get(&grantRole, `SELECT role FROM agent_workspace_grants WHERE agent_id=$1 AND workspace_id=$2`, agent.Agent.ID, wsID))
	require.Equal(t, "member", grantRole)

	makeProject := func() *domain.Project {
		t.Helper()
		p := &domain.Project{ID: uuid.New(), WorkspaceID: wsID, Name: "Project viewer test",
			Slug: "viewer-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
		require.NoError(t, projects.Create(ctx, p))
		require.NoError(t, statuses.Create(ctx, &domain.TaskStatus{ID: uuid.New(), ProjectID: p.ID,
			Name: "Todo", Slug: "todo", Color: "#64748b", Category: domain.StatusCategoryTodo, IsDefault: true}))
		require.NoError(t, projectMembers.Create(ctx, &domain.ProjectMember{ID: uuid.New(), ProjectID: p.ID,
			AgentID: &agent.Agent.ID, Role: domain.ProjectRoleMember}))
		return p
	}
	projectA, projectB := makeProject(), makeProject()
	t.Setenv("MESH_PROJECT_SLUG_ALIASES", "viewer-test="+projectA.Slug)

	e := echo.New()
	e.HTTPErrorHandler = handler.NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1", mw.DualAuth(authSvc, agentSvc, nil), mw.AgentReadOnlyGuard(),
		mw.ProjectReaderGuard(func(ctx context.Context, c echo.Context) ([]uuid.UUID, bool, error) {
			return mw.RequestProjects(ctx, db, c)
		}),
		mw.WorkspaceRLS(db, projects), mw.RequireWorkspaceMemberScoped(db), mw.RequireTaskProjectMember(db))
	store := projectViewerDocStore{}
	docSvc := service.NewDocumentService(documents, store, projects, docComments)
	taskSvc := service.NewTaskService(tasks, statuses, dependencies, activity, service.WithProjectRepo(projects))
	commentSvc := service.NewCommentService(postgres.NewCommentRepo(db), tasks, activity)
	memorySvc := service.NewMemoryService(postgres.NewMemoryRepo(db), postgres.NewMemoryEdgesRepo(db), nil,
		service.MemoryWithProjectRepo(projects), service.MemoryWithTaskRepo(tasks))
	deps := &apiDeps{
		cfg: &config.Config{}, db: db, api: api,
		workspaceMemberRepo: members, agentService: agentSvc, taskRepo: tasks,
		taskService: taskSvc, commentService: commentSvc,
		taskHandler: handler.NewTaskHandler(taskSvc), commentHandler: handler.NewCommentHandler(commentSvc, taskSvc),
		depHandler: handler.NewDependencyHandler(service.NewTaskDependencyService(dependencies, tasks, activity, projects), taskSvc),
		projAccess: mw.RequireProjectMemberWithRepo(projectMembers), wsAccess: mw.RequireWorkspaceMember(db),
		rbac: func(p mw.Permission) echo.MiddlewareFunc { return mw.RequirePermission(p, members) },
		connectorRBAC: func(p mw.Permission) echo.MiddlewareFunc {
			return mw.RequireConnectorPermission(p, members, nil)
		},
		vcsIntegrationResolver: service.NewVCSIntegrationResolver(postgres.NewIntegrationRepo(db), service.VCSEnvFallback{}),
		idempotent:             mw.Idempotency(postgres.NewIdempotencyRepo(db), 16<<20),
		documentHandler:        handler.NewDocumentHandler(docSvc),
		documentCommentHandler: handler.NewDocumentCommentHandler(service.NewDocumentCommentService(docComments, documents, docSvc)),
		memoryHandler:          handler.NewMemoryHandler(memorySvc, members),
		eventHandler:           handler.NewEventHandler(service.NewEventBusService(postgres.NewEventBusMessageRepo(db), activity)),
		ruleHandler:            handler.NewRuleHandler(service.NewRuleService(postgres.NewRuleRepo(db), activity)),
		bodyWS:                 mw.RequireBodyWorkspace(db),
	}
	registerDocumentRoutes(deps)
	registerTaskRoutes(deps)
	registerMemoryRoutes(deps)
	registerEventRoutes(deps)
	registerGovernanceRoutes(deps)

	do := func(t *testing.T, status int, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("X-Agent-Key", agent.APIKey)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, "%s %s: %s", method, path, rec.Body.String())
		return rec
	}
	readID := func(t *testing.T, rec *httptest.ResponseRecorder) uuid.UUID {
		t.Helper()
		var result struct{ ID uuid.UUID }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.NotEqual(t, uuid.Nil, result.ID)
		return result.ID
	}
	docBody := `{"title":"Project document","slug":"document","body":"Original markdown"}`
	taskBody := `{"title":"Project task"}`
	aPath, bPath := "/projects/"+projectA.ID.String(), "/projects/"+projectB.ID.String()
	aDoc := readID(t, do(t, 201, http.MethodPost, aPath+"/documents", docBody))
	aTask := readID(t, do(t, 201, http.MethodPost, aPath+"/tasks", taskBody))
	aDocPath, aTaskPath := "/documents/"+aDoc.String(), "/tasks/"+aTask.String()
	aComment := readID(t, do(t, 201, http.MethodPost, aDocPath+"/comments", `{"body":"Original comment"}`))
	mem := do(t, 200, http.MethodPost, "/memories", fmt.Sprintf(
		`{"key":"keep-existing","content":"Original memory","scope":"project","project_id":%q,"reason":"viewer test"}`, projectA.ID))
	var memory struct{ Memory domain.Memory }
	require.NoError(t, json.Unmarshal(mem.Body.Bytes(), &memory))
	require.NotEqual(t, uuid.Nil, memory.Memory.ID)
	_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE project_id=$1 AND agent_id=$2`, projectA.ID, agent.Agent.ID)
	require.NoError(t, err)

	snapshot := func(t *testing.T) string {
		t.Helper()
		var state string
		require.NoError(t, db.Get(&state, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(d ORDER BY d.id) FROM documents d WHERE d.project_id=$1),
			(SELECT jsonb_agg(t ORDER BY t.id) FROM tasks t WHERE t.project_id=$1),
			(SELECT jsonb_agg(c ORDER BY c.id) FROM document_comments c WHERE c.document_id=$2),
			(SELECT jsonb_agg(c ORDER BY c.id) FROM comments c WHERE c.task_id=$3),
			(SELECT jsonb_agg(m ORDER BY m.id) FROM memories m WHERE m.project_id=$1),
			(SELECT jsonb_agg(r ORDER BY r.id) FROM memory_revisions r WHERE r.memory_id=$4),
			(SELECT jsonb_agg(e ORDER BY e.id) FROM event_bus_messages e WHERE e.project_id=$1 OR e.task_id=$3),
			(SELECT jsonb_agg(r ORDER BY r.id) FROM rules r WHERE r.project_id=$1)
		)::text`, projectA.ID, aDoc, aTask, memory.Memory.ID))
		return state
	}
	before := snapshot(t)
	readDoc := func(t *testing.T, id uuid.UUID, path, wantBody string, wantVersion int) {
		t.Helper()
		rec := do(t, 200, http.MethodGet, path+"?include_body=true", "")
		var doc struct {
			ID      uuid.UUID
			Body    string
			Version int
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
		require.Equal(t, id, doc.ID)
		require.Equal(t, wantBody, doc.Body)
		require.Equal(t, wantVersion, doc.Version)
	}
	for _, mode := range []string{"report", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(mw.EnvProjectRecordAccess, mode)
			readDoc(t, aDoc, aDocPath, "Original markdown", 1)
			require.Equal(t, aTask, readID(t, do(t, 200, http.MethodGet, aTaskPath, "")))
			for _, path := range []string{aPath + "/documents", aPath + "/tasks", aPath + "/knowledge"} {
				do(t, 200, http.MethodGet, path, "")
			}
			for _, tc := range []struct{ method, path, body string }{
				{http.MethodPatch, aDocPath, `{"body":"Denied replacement"}`},
				{http.MethodDelete, aDocPath, ""},
				{http.MethodPost, aPath + "/documents", `{"title":"Denied document","slug":"denied","body":"Denied"}`},
				{http.MethodPost, aDocPath + "/comments", `{"body":"Denied comment"}`},
				{http.MethodPatch, "/document-comments/" + aComment.String(), `{"body":"Denied update"}`},
				{http.MethodPost, aPath + "/tasks", `{"title":"Denied task"}`},
				{http.MethodPost, bPath + "/tasks", fmt.Sprintf(`{"title":"Denied subtask","parent_task_id":%q}`, aTask)},
				{http.MethodPatch, aTaskPath, `{"title":"Denied title"}`},
				{http.MethodPost, aTaskPath + "/comments", `{"body":"Denied comment"}`},
				{http.MethodPost, aPath + "/knowledge", `{"key":"denied-knowledge","value":"Denied"}`},
				{http.MethodPost, "/memories", fmt.Sprintf(`{"key":"keep-existing","content":"Denied update","scope":"project","project_id":%q,"reason":"test"}`, projectA.ID)},
				{http.MethodPost, "/memories", fmt.Sprintf(`{"key":"denied-task","content":"Denied","scope":"project","source_task_id":%q,"reason":"test"}`, aTask)},
				{http.MethodPost, "/memories", fmt.Sprintf(`{"key":"denied-tag","content":"Denied","scope":"project","tags":[%q],"reason":"test"}`, "project:viewer-test")},
				{http.MethodPost, "/memories/import", fmt.Sprintf("memories:\n  - key: denied-import\n    content: Denied\n    scope: project\n    project_id: %s\n", projectA.ID)},
				{http.MethodDelete, "/memories/" + memory.Memory.ID.String(), ""},
				{http.MethodPost, aPath + "/events", `{"subject":"Denied"}`},
				{http.MethodPost, bPath + "/events", fmt.Sprintf(`{"subject":"Denied","task_id":%q}`, aTask)},
				{http.MethodPost, aPath + "/rules", `{"name":"Denied"}`},
				{http.MethodPost, "/rules/evaluate", fmt.Sprintf(`{"action":"move","project_id":%q,"workspace_id":%q}`, projectA.ID, wsID)},
				{http.MethodPost, "/rules/evaluate", fmt.Sprintf(`{"action":"move","task_id":%q,"workspace_id":%q}`, aTask, wsID)},
			} {
				rec := do(t, 403, tc.method, tc.path, tc.body)
				require.Contains(t, rec.Body.String(), "project viewer is read-only")
			}
			require.Equal(t, before, snapshot(t))
			readDoc(t, aDoc, aDocPath, "Original markdown", 1)
		})
	}

	t.Setenv(mw.EnvProjectRecordAccess, "enforce")
	bDoc := readID(t, do(t, 201, http.MethodPost, bPath+"/documents", docBody))
	bTask := readID(t, do(t, 201, http.MethodPost, bPath+"/tasks", taskBody))
	bDocPath, bTaskPath := "/documents/"+bDoc.String(), "/tasks/"+bTask.String()
	readDoc(t, bDoc, bDocPath, "Original markdown", 1)
	do(t, 200, http.MethodPatch, bDocPath, `{"body":"Persisted markdown"}`)
	readDoc(t, bDoc, bDocPath, "Persisted markdown", 2)
	do(t, 200, http.MethodPatch, bTaskPath, `{"title":"Persisted task title"}`)
	require.Contains(t, do(t, 200, http.MethodGet, bTaskPath, "").Body.String(), "Persisted task title")
	dep := readID(t, do(t, 201, http.MethodPost, bTaskPath+"/dependencies", fmt.Sprintf(`{"depends_on_task_id":%q}`, aTask)))
	var blocker uuid.UUID
	require.NoError(t, db.Get(&blocker, `SELECT depends_on_task_id FROM task_dependencies WHERE id=$1`, dep))
	require.Equal(t, aTask, blocker)
	waitTask := readID(t, do(t, 201, http.MethodPost, bPath+"/tasks", `{"title":"Wait source task"}`))
	waitPath := "/tasks/" + waitTask.String()
	do(t, 200, http.MethodPost, waitPath+"/checkout", `{}`)
	do(t, 201, http.MethodPost, waitPath+"/wait", fmt.Sprintf(`{"on":"card","target_task_id":%q,"target_condition":"task_done"}`, aTask))
	require.NoError(t, db.Get(&blocker, `SELECT target_task_id FROM task_waits WHERE task_id=$1`, waitTask))
	require.Equal(t, aTask, blocker)
}
