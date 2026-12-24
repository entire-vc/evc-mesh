package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// Observer audit records are permanent. Use an isolated disposable database so
// these HTTP tests cannot contaminate the suite's empty-schema downgrade tests.
func observerHTTPTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL via make test-pkg")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	name := "observer_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pq.QuoteIdentifier(name)
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.ExecContext(context.Background(), "DROP DATABASE "+quoted+" WITH (FORCE)")
		require.NoError(t, dropErr)
	})
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, parseErr := url.Parse(dsn)
		require.NoError(t, parseErr)
		u.Path = "/" + name
		dsn = u.String()
	} else {
		dsn += " dbname=" + name
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, db.DB, os.DirFS("../../migrations"))
	require.NoError(t, err)
	_, err = provider.Up(t.Context())
	require.NoError(t, err)
	return db
}

func TestResultObserverGrant_HTTP_DB(t *testing.T) {
	db := observerHTTPTestDB(t)
	ctx := t.Context()
	workspaces := postgres.NewWorkspaceRepo(db)
	ws := &domain.Workspace{ID: uuid.New(), Name: "observer HTTP", Slug: "observer-" + uuid.NewString()[:8], OwnerID: uuid.New()}
	require.NoError(t, workspaces.Create(ctx, ws))
	agents := service.NewAgentService(postgres.NewAgentRepo(db), postgres.NewActivityLogRepo(db), workspaces, postgres.NewUserRepo(db))
	agents.(service.AgentServiceConfigurable).SetAgentWorkspaceGrantRepo(postgres.NewAgentWorkspaceGrantRepo(db))
	publisher, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: ws.ID, Name: "publisher", AgentType: "custom"})
	require.NoError(t, err)
	consumer, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: ws.ID, Name: "consumer", AgentType: "custom"})
	require.NoError(t, err)
	project := func(name string, agent uuid.UUID) uuid.UUID {
		t.Helper()
		p := &domain.Project{ID: uuid.New(), WorkspaceID: ws.ID, Name: name, Slug: name, DefaultAssigneeType: domain.DefaultAssigneeNone}
		require.NoError(t, postgres.NewProjectRepo(db).Create(ctx, p))
		s := &domain.TaskStatus{ID: uuid.New(), ProjectID: p.ID, Name: "Open", Slug: "open", Color: "#000000", Category: domain.StatusCategoryInProgress, IsDefault: true}
		require.NoError(t, postgres.NewTaskStatusRepo(db).Create(ctx, s))
		require.NoError(t, postgres.NewProjectMemberRepo(db).Create(ctx, &domain.ProjectMember{ID: uuid.New(), ProjectID: p.ID, AgentID: &agent, Role: domain.RoleMember, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
		task := &domain.Task{ID: uuid.New(), ProjectID: p.ID, StatusID: s.ID, Title: name, AssigneeID: &agent, AssigneeType: domain.AssigneeTypeAgent,
			Priority: domain.PriorityMedium, CreatedBy: agent, CreatedByType: domain.ActorTypeAgent}
		require.NoError(t, postgres.NewTaskRepo(db).Create(ctx, task, nil))
		return task.ID
	}
	source, receiver := project("source", publisher.Agent.ID), project("receiver", consumer.Agent.ID)
	e := echo.New()
	e.HTTPErrorHandler = NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(mw.DualAuth(nil, agents, nil))
	// These variants start with a real authenticated key, then substitute only
	// the authentication boundary's context. Repositories/services stay real.
	api.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			switch c.Request().Header.Get("X-Test-Principal") {
			case "viewer":
				c.Set(mw.ContextKeyWorkspaceRole, domain.RoleViewer)
			case "oauth":
				c.Set(mw.ContextKeyOAuthConnectorUserID, uuid.New())
			case "extension":
				c.Set(mw.ContextKeyAuthType, mw.AuthTypeExtension)
			case "chat":
				c.Set(mw.ContextKeyChatSession, &service.ChatSessionPrincipal{})
			case "pat":
				c.Set(mw.ContextKeyUserPAT, &domain.UserAPIToken{})
			case "workspace":
				c.Set(mw.ContextKeyAgentAuthWorkspaceID, uuid.New())
			}
			return next(c)
		}
	})
	api.Use(mw.AgentReadOnlyGuard())
	api.Use(mw.WorkspaceRLS(db, postgres.NewProjectRepo(db)))
	api.Use(mw.RequireWorkspaceMemberScoped(db))
	api.Use(mw.RequireTaskProjectMember(db))
	rbac := func(perm mw.Permission) echo.MiddlewareFunc {
		return mw.RequirePermission(perm, postgres.NewWorkspaceMemberRepo(db))
	}
	grants := NewResultObserverGrantHandler(postgres.NewResultObserverGrantRepo(db), nil)
	reads := NewTypedOutcomeHandler(service.NewTypedOutcomeService(postgres.NewTaskWaitRepo(db), postgres.NewTurnOutcomeRepo(db)), nil)
	turns := NewTurnCommandHandler(service.NewTurnCommandService(postgres.NewTurnCommandRepo(db), postgres.NewVCSLinkRepo(db), nil, nil), nil)
	api.POST("/tasks/:task_id/result-observer-grants", grants.Create, rbac(mw.PermUpdateTask))
	api.GET("/tasks/:task_id/result-observer-grants/:observer_grant_id", grants.Get)
	api.DELETE("/tasks/:task_id/result-observer-grants/:observer_grant_id", grants.Revoke, rbac(mw.PermUpdateTask))
	api.POST("/tasks/:task_id/wait", turns.WaitFor, rbac(mw.PermUpdateTask))
	api.GET("/tasks/:task_id/wait", reads.GetActiveWait)
	api.GET("/tasks/:task_id/turn-outcomes", reads.ListTurnOutcomes)
	api.POST("/tasks/:task_id/waits/:wait_id/resolve", reads.ResolveWait, rbac(mw.PermUpdateTask))
	api.POST("/tasks/:task_id/next", turns.ContinueNext, rbac(mw.PermUpdateTask))
	request := func(key, mode, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, "/api/v1/tasks/"+path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Agent-Key", key)
		req.Header.Set("X-Test-Principal", mode)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	checkout := func() {
		t.Helper()
		_, err := db.Exec(`UPDATE tasks SET checked_out_by=$2,checkout_expires=now()+interval '1 hour',checkout_token=gen_random_uuid(),checkout_acquired_at=now() WHERE id=$1`, receiver, consumer.Agent.ID)
		require.NoError(t, err)
	}
	count := func() int {
		t.Helper()
		var n int
		require.NoError(t, db.Get(&n, `SELECT (SELECT count(*) FROM task_waits)+(SELECT count(*) FROM turn_outcomes)+(SELECT count(*) FROM comments)+(SELECT count(*) FROM result_observer_grants)`))
		return n
	}
	bound := map[string]any{"target_task_id": source, "result_name": "HTTP exact", "result_head_sha": strings.Repeat("a", 40), "result_preview_ref": "https://preview.example/http", "result_publisher_id": publisher.Agent.ID}
	waitBody := map[string]any{"on": "result"}
	createBody := map[string]any{"receiver_task_id": receiver, "consumer_agent_id": consumer.Agent.ID}
	for k, v := range bound {
		waitBody[k] = v
		if k != "target_task_id" {
			createBody[k] = v
		}
	}
	checkout()
	before := count()
	red := request(consumer.APIKey, "", http.MethodPost, receiver.String()+"/wait", waitBody)
	require.Equal(t, http.StatusUnprocessableEntity, red.Code, red.Body.String())
	require.Equal(t, before, count())
	for _, mode := range []string{"viewer", "oauth", "extension", "chat", "pat", "workspace"} {
		rec := request(publisher.APIKey, mode, http.MethodPost, source.String()+"/result-observer-grants", createBody)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
		require.Equal(t, before, count(), mode)
	}
	created := request(publisher.APIKey, "", http.MethodPost, source.String()+"/result-observer-grants", createBody)
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	var grant domain.ResultObserverGrant
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &grant))
	require.NotEqual(t, uuid.Nil, grant.ID)
	require.Equal(t, "no-store", created.Header().Get("Cache-Control"))
	require.NotContains(t, created.Body.String(), "project_id")
	sourceRead := request(consumer.APIKey, "", http.MethodGet, source.String()+"/turn-outcomes", nil)
	require.Equal(t, http.StatusForbidden, sourceRead.Code, sourceRead.Body.String())
	sourceWrite := request(consumer.APIKey, "", http.MethodPost, source.String()+"/next", map[string]any{"note": "forbidden source write"})
	require.Equal(t, http.StatusForbidden, sourceWrite.Code, sourceWrite.Body.String())
	for _, task := range []uuid.UUID{source, receiver} {
		key := publisher.APIKey
		if task == receiver {
			key = consumer.APIKey
		}
		rec := request(key, "", http.MethodGet, task.String()+"/result-observer-grants/"+grant.ID.String(), nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	before = count()
	for _, mode := range []string{"viewer", "oauth", "extension", "chat", "pat", "workspace"} {
		rec := request(consumer.APIKey, mode, http.MethodGet, receiver.String()+"/result-observer-grants/"+grant.ID.String(), nil)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
		rec = request(publisher.APIKey, mode, http.MethodDelete, source.String()+"/result-observer-grants/"+grant.ID.String(), nil)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
		rec = request(consumer.APIKey, mode, http.MethodPost, receiver.String()+"/wait", waitBody)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
		require.Equal(t, before, count(), mode)
	}
	registered := request(consumer.APIKey, "", http.MethodPost, receiver.String()+"/wait", waitBody)
	require.Equal(t, http.StatusCreated, registered.Code, registered.Body.String())
	var w domain.TaskWait
	require.NoError(t, db.Get(&w, `SELECT `+`id,task_id,agent_id,session_id,result_observer_grant_id`+` FROM task_waits WHERE task_id=$1`, receiver))
	require.Equal(t, &grant.ID, w.ResultObserverGrantID)
	path := receiver.String() + "/wait?wait_id=" + w.ID.String()
	pending := request(consumer.APIKey, "", http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, pending.Code, pending.Body.String())
	require.Contains(t, pending.Body.String(), `"outcome":"pending"`)
	require.NotContains(t, pending.Body.String(), "result_observer_grant_id")
	for _, outcome := range []string{"approved", "rejected"} {
		meta, err := json.Marshal(map[string]any{"mesh_named_result": map[string]any{"version": 1, "outcome": outcome, "head_sha": bound["result_head_sha"], "preview_ref": bound["result_preview_ref"], "source_url": "https://decision.example/http"}})
		require.NoError(t, err)
		require.NoError(t, postgres.NewArtifactRepo(db).Create(ctx, &domain.Artifact{ID: uuid.New(), TaskID: source, Name: "HTTP exact", ArtifactType: domain.ArtifactTypeData, MimeType: "text/plain", StorageKey: "fixture/" + uuid.NewString(), SizeBytes: 1, Metadata: meta, UploadedBy: publisher.Agent.ID, UploadedByType: domain.UploaderTypeAgent, CreatedAt: time.Now()}))
	}
	snapshot := request(consumer.APIKey, "", http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, snapshot.Code, snapshot.Body.String())
	var receipt domain.TaskWait
	require.NoError(t, json.Unmarshal(snapshot.Body.Bytes(), &receipt))
	require.NotNil(t, receipt.ResultSnapshot)
	require.Equal(t, "conflict", receipt.ResultSnapshot.Outcome)
	claim := map[string]any{"version": 1, "intent_id": uuid.New(), "receiver_session_id": nil, "binding": bound, "expected_revision": receipt.ResultSnapshot.Revision}
	resolve := map[string]any{"resolution": "invalid", "cause": "exact conflict", "result_claim": claim}
	resolvePath := receiver.String() + "/waits/" + w.ID.String() + "/resolve"
	for _, mode := range []string{"viewer", "oauth", "extension", "chat", "pat", "workspace"} {
		rec := request(consumer.APIKey, mode, http.MethodGet, path, nil)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
		rec = request(consumer.APIKey, mode, http.MethodPost, resolvePath, resolve)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code, rec.Body.String())
	}
	sealed := request(consumer.APIKey, "", http.MethodPost, resolvePath, resolve)
	require.Equal(t, http.StatusOK, sealed.Code, sealed.Body.String())
	require.Contains(t, sealed.Body.String(), `"result_manifest":`)
	// A second project member cannot obtain a sealed conflict receipt through
	// the generic invalid/cause idempotency path, even if it is a controller.
	var receiverProject uuid.UUID
	require.NoError(t, db.Get(&receiverProject, `SELECT project_id FROM tasks WHERE id=$1`, receiver))
	require.NoError(t, postgres.NewProjectMemberRepo(db).Create(ctx, &domain.ProjectMember{ID: uuid.New(), ProjectID: receiverProject, AgentID: &publisher.Agent.ID, Role: domain.RoleMember, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	foreign := request(publisher.APIKey, "", http.MethodPost, resolvePath, map[string]any{"resolution": "invalid", "cause": "another reader"})
	require.Equal(t, http.StatusNotFound, foreign.Code, foreign.Body.String())
	foreign = request(publisher.APIKey, "", http.MethodGet, path, nil)
	require.Equal(t, http.StatusNotFound, foreign.Code, foreign.Body.String())
	revoked := request(publisher.APIKey, "", http.MethodDelete, source.String()+"/result-observer-grants/"+grant.ID.String(), nil)
	require.Equal(t, http.StatusOK, revoked.Code, revoked.Body.String())
	var revokedGrant domain.ResultObserverGrant
	require.NoError(t, json.Unmarshal(revoked.Body.Bytes(), &revokedGrant))
	require.NotNil(t, revokedGrant.RevokedAt)
	retry := request(consumer.APIKey, "", http.MethodPost, resolvePath, resolve)
	require.Equal(t, http.StatusOK, retry.Code, retry.Body.String())
	require.Contains(t, retry.Body.String(), `"resolved":false`)
	checkout()
	before = count()
	red = request(consumer.APIKey, "", http.MethodPost, receiver.String()+"/wait", waitBody)
	require.Equal(t, http.StatusUnprocessableEntity, red.Code, red.Body.String())
	require.Equal(t, before, count())
	// Ordinary source isolation holds throughout. The consumer can still write
	// its own project (the Spark constraint that workspace viewer would break).
	sourceRead = request(consumer.APIKey, "", http.MethodGet, source.String()+"/turn-outcomes", nil)
	require.Equal(t, http.StatusForbidden, sourceRead.Code, sourceRead.Body.String())
	sourceWrite = request(consumer.APIKey, "", http.MethodPost, source.String()+"/next", map[string]any{"note": "forbidden source write"})
	require.Equal(t, http.StatusForbidden, sourceWrite.Code, sourceWrite.Body.String())
	write := request(consumer.APIKey, "", http.MethodPost, receiver.String()+"/next", map[string]any{"note": "receiver project writes still work"})
	require.Equal(t, http.StatusOK, write.Code, write.Body.String())
	var persisted string
	require.NoError(t, db.Get(&persisted, `SELECT note FROM turn_outcomes WHERE task_id=$1 AND kind='next'`, receiver))
	require.Equal(t, "receiver project writes still work", persisted)
	t.Log("native keys + real workspace/project/RBAC guards: red/green observer HTTP flow, conflict seal/recovery/revoke, credential denials, source isolation and receiver writes persisted")
}
