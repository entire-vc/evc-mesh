package middleware_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/handler"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// Real agent keys, authorization middleware, services and Postgres: the
// repository's addressee check alone cannot catch a refusal before the handler.
func TestAnswerDecision_CrossProject_RealPostgres(t *testing.T) {
	db := readerDB(t)
	ctx := context.Background()
	users, workspaces := postgres.NewUserRepo(db), postgres.NewWorkspaceRepo(db)
	projects := postgres.NewProjectRepo(db)
	agents := service.NewAgentService(postgres.NewAgentRepo(db), postgres.NewActivityLogRepo(db), workspaces, users)
	agents.(service.AgentServiceConfigurable).SetAgentWorkspaceGrantRepo(postgres.NewAgentWorkspaceGrantRepo(db))
	makeWorkspace := func() uuid.UUID {
		t.Helper()
		id := uuid.New()
		user := &domain.User{ID: uuid.New(), Email: id.String() + "@example.test", Username: "u-" + id.String(), Name: "Decision test", PasswordHash: "fixture", IsActive: true}
		require.NoError(t, users.Create(ctx, user))
		require.NoError(t, workspaces.Create(ctx, &domain.Workspace{ID: id, Name: "Decision test", Slug: "decision-" + id.String(), OwnerID: user.ID}))
		return id
	}
	ws, otherWS := makeWorkspace(), makeWorkspace()
	register := func(workspace uuid.UUID, name string) *service.RegisterAgentOutput {
		t.Helper()
		out, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: workspace, Name: name, AgentType: domain.AgentTypeCustom})
		require.NoError(t, err)
		return out
	}
	asker := register(ws, "Asker")
	addressee := register(ws, "Addressee")
	stranger := register(ws, "Stranger")
	foreign := register(otherWS, "Foreign")
	makeTask := func(workspace uuid.UUID) (uuid.UUID, uuid.UUID) {
		t.Helper()
		project, status, task := uuid.New(), uuid.New(), uuid.New()
		_, err := db.Exec(`INSERT INTO projects (id,workspace_id,name,slug) VALUES ($1,$2,'Decision project',$3)`, project, workspace, project.String())
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO task_statuses (id,project_id,name,slug,category) VALUES ($1,$2,'Todo','todo','todo')`, status, project)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO tasks (id,project_id,status_id,title,task_number,created_by) VALUES ($1,$2,$3,'Decision task',1,$4)`, task, project, status, uuid.New())
		require.NoError(t, err)
		return project, task
	}
	project, task := makeTask(ws)
	ownProject, ownTask := makeTask(ws)
	_, foreignTask := makeTask(otherWS)
	for _, membership := range []struct{ project, agent uuid.UUID }{{project, asker.Agent.ID}, {ownProject, addressee.Agent.ID}} {
		_, err := db.Exec(`INSERT INTO project_members (id,workspace_id,project_id,agent_id,role) VALUES ($1,$2,$3,$4,'member')`, uuid.New(), ws, membership.project, membership.agent)
		require.NoError(t, err)
	}
	request := func(taskID, from, to uuid.UUID) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, err := db.Exec(`INSERT INTO decision_requests (id,task_id,from_agent_id,to_agent_id,question) VALUES ($1,$2,$3,$4,'Which protocol?')`, id, taskID, from, to)
		require.NoError(t, err)
		return id
	}
	requestID := request(task, asker.Agent.ID, addressee.Agent.ID)
	// Even if a row names this exact addressee across tenants, it is forbidden.
	foreignRequest := request(foreignTask, foreign.Agent.ID, addressee.Agent.ID)
	waitID := uuid.New()
	_, err := db.Exec(`INSERT INTO task_waits (id,task_id,agent_id,kind,decision_request_id) VALUES ($1,$2,$3,'decision',$4)`, waitID, task, asker.Agent.ID, requestID)
	require.NoError(t, err)

	tasks := service.NewTaskService(postgres.NewTaskRepo(db), postgres.NewTaskStatusRepo(db), nil, postgres.NewActivityLogRepo(db), service.WithProjectRepo(projects))
	commands := handler.NewTypedOutcomeCommandHandler(tasks.(service.TypedOutcomeCommands), tasks)
	taskHandler := handler.NewTaskHandler(tasks)
	e := echo.New()
	e.HTTPErrorHandler = handler.NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(middleware.DualAuth(nil, agents, nil))
	api.Use(middleware.AgentReadOnlyGuard())
	api.Use(middleware.WorkspaceRLS(db, projects))
	api.Use(middleware.RequireWorkspaceMemberScoped(db))
	api.Use(middleware.RequireTaskProjectMember(db))
	members := postgres.NewWorkspaceMemberRepo(db)
	api.POST("/decision-requests/:decision_request_id/answer", commands.AnswerDecision, middleware.RequirePermission(middleware.PermAddComment, members))
	api.GET("/tasks/:task_id", taskHandler.GetByID)
	api.PATCH("/tasks/:task_id", taskHandler.Update, middleware.RequirePermission(middleware.PermUpdateTask, members))
	api.GET("/projects/:proj_id/tasks", taskHandler.List, middleware.RequireProjectMember(db))
	api.POST("/projects/:proj_id/tasks", taskHandler.Create, middleware.RequireProjectMember(db), middleware.RequirePermission(middleware.PermCreateTask, members))
	do := func(method, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		if key != "" {
			req.Header.Set("X-Agent-Key", key)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	answerPath := func(id uuid.UUID) string { return fmt.Sprintf("/decision-requests/%s/answer", id) }
	checkProjectClosed := func() {
		t.Helper()
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodGet, "/tasks/" + task.String(), ""},
			{http.MethodPatch, "/tasks/" + task.String(), `{"title":"forbidden"}`},
			{http.MethodGet, fmt.Sprintf("/projects/%s/tasks", project), ""},
			{http.MethodPost, fmt.Sprintf("/projects/%s/tasks", project), `{"title":"forbidden"}`},
		} {
			rec := do(tc.method, tc.path, addressee.APIKey, tc.body)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s %s: %s", tc.method, tc.path, rec.Body.String())
		}
		var count int
		require.NoError(t, db.Get(&count, `SELECT count(*) FROM project_members WHERE project_id=$1 AND agent_id=$2`, project, addressee.Agent.ID))
		require.Zero(t, count, "answering grants no project membership")
	}
	// Positive control for the same key and the same ordinary task route.
	rec := do(http.MethodGet, "/tasks/"+ownTask.String(), addressee.APIKey, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "Decision task")
	checkProjectClosed()
	checkUnanswered := func() {
		t.Helper()
		var state string
		var comments, resolved int
		require.NoError(t, db.Get(&state, `SELECT state FROM decision_requests WHERE id=$1`, requestID))
		require.Equal(t, "open", state)
		require.NoError(t, db.Get(&comments, `SELECT count(*) FROM comments WHERE task_id=$1`, task))
		require.Zero(t, comments)
		require.NoError(t, db.Get(&resolved, `SELECT count(*) FROM task_waits WHERE id=$1 AND resolved_at IS NOT NULL`, waitID))
		require.Zero(t, resolved)
	}
	for _, tc := range []struct {
		name, key string
		request   uuid.UUID
		status    int
	}{
		{"unauthenticated", "", requestID, http.StatusUnauthorized},
		{"wrong addressee outside project", stranger.APIKey, requestID, http.StatusForbidden},
		{"wrong addressee inside project", asker.APIKey, requestID, http.StatusForbidden},
		{"foreign workspace caller", foreign.APIKey, requestID, http.StatusForbidden},
		{"addressed request in foreign workspace", addressee.APIKey, foreignRequest, http.StatusForbidden},
		{"unknown request", addressee.APIKey, uuid.New(), http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			denied := do(http.MethodPost, answerPath(tc.request), tc.key, `{"answer":"v2"}`)
			require.Equal(t, tc.status, denied.Code, denied.Body.String())
			checkUnanswered()
		})
	}

	rec = do(http.MethodPost, answerPath(requestID), addressee.APIKey, `{"answer":"Use protocol v2."}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var result domain.AnswerDecisionResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.NotNil(t, result.Request)
	require.Equal(t, requestID, result.Request.ID)
	require.Equal(t, domain.DecisionAnswered, result.Request.State)
	require.NotNil(t, result.Request.AnsweredAt)
	require.Equal(t, &result.CommentID, result.Request.AnswerCommentID)
	var saved struct {
		State      string    `db:"state"`
		Resolution string    `db:"resolution"`
		Author     uuid.UUID `db:"author_id"`
		Task       uuid.UUID `db:"task_id"`
		Body       string    `db:"body"`
		Command    string    `db:"command"`
		Answers    string    `db:"answers"`
	}
	require.NoError(t, db.Get(&saved, `SELECT d.state,w.resolution,c.author_id,c.task_id,c.body,c.metadata->>'command' AS command,c.metadata->>'answers' AS answers
		FROM decision_requests d JOIN comments c ON c.id=d.answer_comment_id JOIN task_waits w ON w.decision_request_id=d.id WHERE d.id=$1 AND w.id=$2`, requestID, waitID))
	require.Equal(t, "answered", saved.State)
	require.Equal(t, "met", saved.Resolution)
	require.Equal(t, addressee.Agent.ID, saved.Author)
	require.Equal(t, task, saved.Task)
	require.Contains(t, saved.Body, "Use protocol v2.")
	require.Equal(t, "answer_decision", saved.Command)
	require.Equal(t, requestID.String(), saved.Answers)

	rec = do(http.MethodPost, answerPath(requestID), addressee.APIKey, `{"answer":"again"}`)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var comments int
	require.NoError(t, db.Get(&comments, `SELECT count(*) FROM comments WHERE task_id=$1`, task))
	require.Equal(t, 1, comments, "a repeated answer writes nothing")
	checkProjectClosed()
	_, err = db.Exec(`INSERT INTO project_members (id,workspace_id,project_id,agent_id,role) VALUES ($1,$2,$3,$4,'viewer')`, uuid.New(), ws, project, addressee.Agent.ID)
	require.NoError(t, err)
	viewerRequest := request(task, asker.Agent.ID, addressee.Agent.ID)
	rec = do(http.MethodPost, answerPath(viewerRequest), addressee.APIKey, `{"answer":"Viewer can answer the addressed decision."}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var state string
	require.NoError(t, db.Get(&state, `SELECT state FROM decision_requests WHERE id=$1`, viewerRequest))
	require.Equal(t, "answered", state)
	rec = do(http.MethodPatch, "/tasks/"+task.String(), addressee.APIKey, `{"title":"unchanged"}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "project viewer is read-only")
	t.Log("same-workspace addressee: 200 + typed answer + wait met; wrong addressee/tenant/project access: 403; repeat: 409; no membership granted")
}
