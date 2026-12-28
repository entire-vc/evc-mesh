package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func quotaRole(t *testing.T, db *sqlx.DB, role string) *sqlx.DB {
	t.Helper()
	// Roles are cluster-wide, including across parallel package tests.
	role += "_" + uuid.NewString()[:8]

	var name string
	require.NoError(t, db.Get(&name, "SELECT current_database()"))
	u, err := url.Parse(os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	u.Path = "/" + name
	password := uuid.NewString()
	u.User = url.UserPassword(role, password)
	quotedRole := pq.QuoteIdentifier(role)
	_, err = db.Exec("CREATE ROLE " + quotedRole + " LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD " + pq.QuoteLiteral(password)) // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query -- Test DDL quotes the role identifier and generated password with lib/pq.
	require.NoError(t, err)
	t.Cleanup(func() {
		_, cleanupErr := db.Exec("DROP OWNED BY " + quotedRole + "; DROP ROLE " + quotedRole) // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query -- Test cleanup uses the quoted role identifier.
		require.NoError(t, cleanupErr)
	})
	_, err = db.Exec("GRANT USAGE ON SCHEMA public TO " + quotedRole + "; GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO " + quotedRole) // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query -- Test grants use the quoted role identifier.
	require.NoError(t, err)
	pool, err := sqlx.Connect("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetMaxOpenConns(1)
	var restricted bool
	require.NoError(t, pool.Get(&restricted, "SELECT NOT rolsuper AND NOT rolbypassrls FROM pg_roles WHERE rolname=current_user"))
	require.True(t, restricted)
	return pool
}

func TestWorkspaceQuotaForceRLS(t *testing.T) {
	db := observerHTTPTestDB(t)
	system := quotaRole(t, db, "mesh_runtime")
	tenant := quotaRole(t, db, "mesh_app")
	ctx := t.Context()
	t.Setenv("MESH_DEFAULT_MAX_AGENTS_PER_WORKSPACE", "10")
	t.Setenv("MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE", "100")
	cfg := config.Load().Quota
	quotas := postgres.NewQuotaRepo(tenant).WithSystemDB(system)
	quota := service.NewQuotaService(quotas, cfg)
	ws := postgres.NewWorkspaceRepo(system)
	agents := postgres.NewAgentRepo(system).WithTenantDB(tenant)
	grants := postgres.NewAgentWorkspaceGrantRepo(system)
	agentService := service.NewAgentService(agents, nil, ws, nil)
	grantService := service.NewAgentWorkspaceGrantService(grants, agents, ws, nil)
	projects := service.NewProjectService(postgres.NewProjectRepo(system).WithTenantDB(tenant), postgres.NewTaskStatusRepo(system), nil)
	for _, svc := range []any{agentService, grantService, projects} {
		svc.(interface{ SetQuotaService(service.QuotaService) }).SetQuotaService(quota)
	}
	register := NewAgentHandler(agentService).Register
	invite := NewAgentWorkspaceGrantHandler(grantService).Invite
	project := NewProjectHandler(projects)
	a, b := uuid.New(), uuid.New()
	_, err := db.Exec("INSERT INTO workspaces(id,name,slug,owner_id) VALUES ($1,'alpha','alpha',$3),($2,'beta','beta',$3)", a, b, uuid.New())
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO workspace_quotas(workspace_id,max_agents) VALUES ($1,1)", b)
	require.NoError(t, err)
	var forced int
	require.NoError(t, db.Get(&forced, "SELECT count(*) FROM pg_class WHERE oid IN ('agents'::regclass,'agent_workspace_grants'::regclass,'projects'::regclass) AND relforcerowsecurity"))
	require.Equal(t, 3, forced)
	call := func(ws, proj uuid.UUID, h echo.HandlerFunc, body string, status int, resource string, limit int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req.WithContext(repository.WithWorkspaceID(ctx, ws)), rec)
		c.SetParamNames("ws_id", "proj_id")
		c.SetParamValues(ws.String(), proj.String())
		require.NoError(t, h(c))
		require.Equal(t, status, rec.Code)
		if status == http.StatusPaymentRequired {
			var failure apierror.Error
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &failure))
			require.Equal(t, "quota_exceeded", failure.ErrorCode)
			require.Equal(t, resource, failure.Context["resource"])
			require.Equal(t, float64(limit), failure.Context["current"])
			require.Equal(t, float64(limit), failure.Context["limit"])
		}
	}
	counts := func(ws uuid.UUID, home, connections, usage, limit int) {
		t.Helper()
		var n, m int
		require.NoError(t, db.QueryRow("SELECT (SELECT count(*) FROM agents WHERE workspace_id=$1),(SELECT count(*) FROM agent_workspace_grants WHERE workspace_id=$1)", ws).Scan(&n, &m))
		t.Logf("workspace %s home=%d grants=%d", ws, n, m)
		require.Equal(t, home, n)
		require.Equal(t, connections, m)
		snapshot, snapshotErr := quota.GetWorkspaceLimits(ctx, ws)
		require.NoError(t, snapshotErr)
		require.Equal(t, usage, snapshot.Usage.Agents)
		require.Equal(t, limit, *snapshot.Limits.MaxAgents)
	}
	registerBody := func(name string) string { return fmt.Sprintf(`{"name":%q,"agent_type":"custom"}`, name) }
	call(b, uuid.Nil, register, registerBody("neighbor"), 201, "", 0)
	counts(b, 1, 1, 1, 1)
	var guest uuid.UUID
	require.NoError(t, db.Get(&guest, "SELECT id FROM agents WHERE workspace_id=$1", b))
	for i := 1; i <= 10; i++ {
		call(a, uuid.Nil, register, registerBody(fmt.Sprintf("agent-%d", i)), 201, "", 0)
	}
	counts(a, 10, 10, 10, 10)
	call(a, uuid.Nil, register, registerBody("eleventh"), 402, domain.QuotaResourceAgents, 10)
	counts(a, 10, 10, 10, 10)
	call(b, uuid.Nil, register, registerBody("blocked"), 402, domain.QuotaResourceAgents, 1)
	counts(b, 1, 1, 1, 1)
	inviteBody := fmt.Sprintf(`{"agent_id":%q,"role":"member"}`, guest)
	call(a, uuid.Nil, invite, inviteBody, 402, domain.QuotaResourceAgents, 10)
	counts(a, 10, 10, 10, 10)
	_, err = db.Exec("UPDATE agents SET deleted_at=now() WHERE workspace_id=$1 AND slug='agent-10'", a)
	require.NoError(t, err)
	counts(a, 10, 10, 9, 10)
	call(a, uuid.Nil, invite, inviteBody, 201, "", 0)
	counts(a, 10, 11, 10, 10)
	call(a, uuid.Nil, register, registerBody("blocked-by-guest"), 402, domain.QuotaResourceAgents, 10)
	counts(a, 10, 11, 10, 10)
	counts(b, 1, 1, 1, 1)
	var visible int
	require.NoError(t, system.Get(&visible, "SELECT count(*) FROM agents"))
	require.Zero(t, visible)
	require.NoError(t, postgres.WithExplicitWorkspaceTx(ctx, tenant, a, func(ctx context.Context, tx *sqlx.Tx) error {
		var activeGrant bool
		if readErr := tx.GetContext(ctx, &activeGrant, "SELECT EXISTS(SELECT 1 FROM agent_workspace_grants WHERE agent_id=$1 AND revoked_at IS NULL)", guest); readErr != nil {
			return readErr
		}
		require.True(t, activeGrant)
		var needsSlot bool
		if readErr := tx.GetContext(ctx, &needsSlot, "SELECT mesh_agent_needs_slot($1,$2)", a, guest); readErr != nil {
			return readErr
		}
		require.True(t, needsSlot)
		return tx.GetContext(ctx, &visible, "SELECT count(*) FROM agents WHERE id=$1", guest)
	}))
	require.Equal(t, 1, visible)
	var grantID uuid.UUID
	require.NoError(t, db.Get(&grantID, "SELECT id FROM agent_workspace_grants WHERE workspace_id=$1 AND agent_id=$2", a, guest))
	revoked, err := grants.Revoke(ctx, grantID, a)
	require.NoError(t, err)
	require.True(t, revoked)
	counts(a, 10, 11, 9, 10)
	call(a, uuid.Nil, invite, inviteBody, 200, "", 0)
	counts(a, 10, 11, 10, 10)
	_, err = db.Exec("UPDATE agents SET deleted_at=now() WHERE id=$1", guest)
	require.NoError(t, err)
	counts(a, 10, 11, 9, 10)
	counts(b, 1, 1, 0, 1)

	archived := uuid.New()
	_, err = db.Exec(`INSERT INTO projects(id,workspace_id,name,slug) SELECT gen_random_uuid(),$1,'project-'||i,'project-'||i FROM generate_series(1,100) i`, a)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO projects(id,workspace_id,name,slug,is_archived) VALUES ($2,$1,'archive','archive',true)`, a, archived)
	require.NoError(t, err)
	call(a, uuid.Nil, project.Create, `{"name":"overflow"}`, 402, domain.QuotaResourceProjects, 100)
	call(a, archived, project.Unarchive, "", 402, domain.QuotaResourceProjects, 100)
	var total, active int
	require.NoError(t, db.QueryRow("SELECT count(*), count(*) FILTER (WHERE NOT is_archived) FROM projects WHERE workspace_id=$1", a).Scan(&total, &active))
	require.Equal(t, 101, total)
	require.Equal(t, 100, active)
	var stillArchived bool
	require.NoError(t, db.Get(&stillArchived, "SELECT is_archived FROM projects WHERE id=$1", archived))
	require.True(t, stillArchived)

	// A live project reader and its grant consume no agent slots in either workspace.
	reader := uuid.New()
	_, err = db.Exec(`INSERT INTO agents(id,workspace_id,name,slug,api_key_hash,api_key_prefix,reader_project_id)
		VALUES ($1,$2,'reader','reader','test','reader',$3)`, reader, a, archived)
	require.NoError(t, err)
	call(b, uuid.Nil, invite, fmt.Sprintf(`{"agent_id":%q,"role":"viewer"}`, reader), 201, "", 0)
	counts(a, 11, 11, 9, 10)
	counts(b, 1, 2, 0, 1)
}
