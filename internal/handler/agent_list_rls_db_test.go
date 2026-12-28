package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

func TestAgentListForceRLS(t *testing.T) {
	db := observerHTTPTestDB(t)
	system := quotaRole(t, db, "mesh_runtime")
	tenant := quotaRole(t, db, "mesh_app")
	ctx := t.Context()
	var forced int
	require.NoError(t, db.Get(&forced, "SELECT count(*) FROM pg_class WHERE oid IN ('agents'::regclass,'agent_workspace_grants'::regclass) AND relrowsecurity AND relforcerowsecurity"))
	require.Equal(t, 2, forced)

	jwtSecret := uuid.NewString()
	authFor := func(pool *sqlx.DB) *auth.Service {
		return auth.NewService(postgres.NewUserRepo(pool), postgres.NewRefreshTokenRepo(pool),
			postgres.NewWorkspaceRepo(pool), postgres.NewWorkspaceMemberRepo(pool), jwtSecret)
	}
	fixtureAuth := authFor(db)
	type owner struct {
		workspace uuid.UUID
		token     string
	}
	createOwner := func(name string) owner {
		t.Helper()
		user, tokens, err := fixtureAuth.Register(ctx, name+"@example.com", "Long-test-password-1!", name)
		require.NoError(t, err)
		var workspace uuid.UUID
		require.NoError(t, db.Get(&workspace, "SELECT id FROM workspaces WHERE owner_id=$1", user.ID))
		return owner{workspace: workspace, token: tokens.AccessToken}
	}
	a, d, other := createOwner("alpha"), createOwner("delta"), createOwner("other")

	agents := postgres.NewAgentRepo(system).WithTenantDB(tenant)
	workspaces := postgres.NewWorkspaceRepo(system)
	grants := postgres.NewAgentWorkspaceGrantRepo(system)
	agentService := service.NewAgentService(agents, nil, workspaces, postgres.NewUserRepo(system))
	grantService := service.NewAgentWorkspaceGrantService(grants, agents, workspaces, nil)
	quota := service.NewQuotaService(postgres.NewQuotaRepo(tenant).WithSystemDB(system), config.Load().Quota)
	agentService.(interface{ SetQuotaService(service.QuotaService) }).SetQuotaService(quota)
	grantService.(interface{ SetQuotaService(service.QuotaService) }).SetQuotaService(quota)

	e := echo.New()
	e.HTTPErrorHandler = NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(mw.DualAuth(authFor(system), agentService, nil))
	api.Use(mw.WorkspaceRLS(system, postgres.NewProjectRepo(system).WithTenantDB(tenant)))
	api.Use(mw.RequireWorkspaceMemberScoped(system))
	members := postgres.NewWorkspaceMemberRepo(system)
	agentHandler := NewAgentHandler(agentService)
	api.GET("/workspaces/:ws_id/agents", agentHandler.List)
	api.POST("/workspaces/:ws_id/agents", agentHandler.Register, mw.RequirePermission(mw.PermRegisterAgent, members))
	api.POST("/workspaces/:ws_id/agent-grants", NewAgentWorkspaceGrantHandler(grantService).Invite, mw.RequirePermission(mw.PermManageMembers, members))

	request := func(actor owner, target uuid.UUID, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/workspaces/"+target.String()+path, strings.NewReader(body))
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+actor.token)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code)
		return rec
	}
	register := func(actor owner, name string) uuid.UUID {
		t.Helper()
		rec := request(actor, actor.workspace, http.MethodPost, "/agents", fmt.Sprintf(`{"name":%q,"agent_type":"custom"}`, name), http.StatusCreated)
		var payload service.RegisterAgentOutput
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		require.NotNil(t, payload.Agent)
		require.NotEqual(t, uuid.Nil, payload.Agent.ID)
		return payload.Agent.ID
	}
	list := func(actor owner, expected ...uuid.UUID) {
		t.Helper()
		rec := request(actor, actor.workspace, http.MethodGet, "/agents", "", http.StatusOK)
		var page pagination.Page[domain.Agent]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
		require.Equal(t, len(expected), page.TotalCount, "GET agents response: %s", rec.Body.String())
		require.NotNil(t, page.Items)
		ids := make([]uuid.UUID, 0, len(page.Items))
		for _, agent := range page.Items {
			ids = append(ids, agent.ID)
		}
		require.ElementsMatch(t, expected, ids)
	}
	homeA, homeD, homeOther := register(a, "Alpha agent"), register(d, "Delta agent"), register(other, "Other agent")
	list(a, homeA)
	list(d, homeD)
	request(a, d.workspace, http.MethodGet, "/agents", "", http.StatusForbidden)
	request(d, a.workspace, http.MethodGet, "/agents", "", http.StatusForbidden)

	rec := request(a, a.workspace, http.MethodPost, "/agent-grants", fmt.Sprintf(`{"agent_id":%q,"role":"member"}`, homeD), http.StatusCreated)
	var grant inviteAgentGrantResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grant))
	require.Equal(t, homeD, grant.AgentID)
	require.Equal(t, a.workspace, grant.WorkspaceID)
	list(a, homeA, homeD)
	list(d, homeD)
	list(other, homeOther)

	// Both count and items use the same scoped SQL, including on a short page.
	rec = request(a, a.workspace, http.MethodGet, "/agents?page_size=1", "", http.StatusOK)
	var page pagination.Page[domain.Agent]
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Equal(t, 2, page.TotalCount)
	require.Len(t, page.Items, 1)
	require.True(t, page.HasMore)

	// A single restricted pool must bind the workspace too.
	agents.WithTenantDB(system)
	list(a, homeA, homeD)
	list(d, homeD)
	list(other, homeOther)
	agents.WithTenantDB(tenant)

	// Explicit workspace lookups also work without HTTP middleware.
	bySlug, err := agents.GetBySlug(ctx, d.workspace, "delta-agent")
	require.NoError(t, err)
	require.NotNil(t, bySlug)
	require.Equal(t, homeD, bySlug.ID)
	homes, err := agents.ListByNameFold(ctx, d.workspace, "DELTA AGENT", 2)
	require.NoError(t, err)
	require.Len(t, homes, 1)
	require.Equal(t, homeD, homes[0].ID)
	withProjects, err := agents.ListWithProjects(ctx, a.workspace)
	require.NoError(t, err)
	require.Len(t, withProjects, 1)
	require.Equal(t, homeA, withProjects[0].ID)
	found, err := agents.SearchByPrefix(ctx, a.workspace, "Delta", 5)
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, homeD, found[0].ID)
	byPrefix, err := agents.GetByAPIKeyPrefix(ctx, d.workspace, bySlug.APIKeyPrefix)
	require.NoError(t, err)
	require.NotNil(t, byPrefix)
	require.Equal(t, homeD, byPrefix.ID)

	// A guest is visible to SELECT but remains outside the tenant's write scope.
	require.NoError(t, postgres.WithExplicitWorkspaceTx(ctx, tenant, a.workspace, func(ctx context.Context, tx *sqlx.Tx) error {
		var visible uuid.UUID
		if readErr := tx.GetContext(ctx, &visible, "SELECT id FROM agents WHERE id=$1", homeD); readErr != nil {
			return readErr
		}
		require.Equal(t, homeD, visible)
		for _, query := range []string{"UPDATE agents SET name='changed' WHERE id=$1", "DELETE FROM agents WHERE id=$1"} {
			result, execErr := tx.ExecContext(ctx, query, homeD)
			require.NoError(t, execErr)
			affected, countErr := result.RowsAffected()
			require.NoError(t, countErr)
			require.Zero(t, affected)
		}
		return nil
	}))

	err = postgres.WithExplicitWorkspaceTx(ctx, tenant, a.workspace, func(ctx context.Context, tx *sqlx.Tx) error {
		_, insertErr := tx.ExecContext(ctx, `INSERT INTO agents (id,workspace_id,name,slug,api_key_hash,api_key_prefix)
			VALUES ($1,$2,'foreign','foreign','test','foreign')`, uuid.New(), d.workspace)
		return insertErr
	})
	var violation *pq.Error
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "42501", string(violation.Code))

	require.NoError(t, grantService.RevokeGrant(ctx, a.workspace, grant.ID))
	list(a, homeA)
	list(d, homeD)
	list(other, homeOther)
}
