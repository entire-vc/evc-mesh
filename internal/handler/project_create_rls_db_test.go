package handler

import (
	"context"
	"encoding/json"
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
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestProjectCreateForceRLS(t *testing.T) {
	db := observerHTTPTestDB(t)
	system := quotaRole(t, db, "mesh_runtime")
	tenant := quotaRole(t, db, "mesh_app")
	t.Setenv("MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE", "100")
	quota := service.NewQuotaService(postgres.NewQuotaRepo(tenant).WithSystemDB(system), config.Load().Quota)
	projects := postgres.NewProjectRepo(system).WithTenantDB(tenant)
	statuses := postgres.NewTaskStatusRepo(system).WithTenantDB(tenant)
	rules := postgres.NewAutoTransitionRuleRepo(system).WithTenantDB(tenant)
	members := postgres.NewProjectMemberRepo(system).WithTenantDB(tenant)
	newService := func(withQuota bool) service.ProjectService {
		svc := service.NewProjectService(projects, statuses, nil, service.WithAutoTransRuleRepo(rules), service.WithProjectMemberRepo(members))
		if withQuota {
			svc.(interface{ SetQuotaService(service.QuotaService) }).SetQuotaService(quota)
		}
		return svc
	}

	owner, neighbor, a, b := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := db.Exec(`INSERT INTO users(id,email,display_name,password_hash,username)
		VALUES ($1,'project-owner@example.test','Owner','test','project-owner'),
		       ($2,'project-neighbor@example.test','Neighbor','test','project-neighbor')`, owner, neighbor)
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO workspaces(id,name,slug,owner_id) VALUES ($1,'alpha','alpha',$3),($2,'beta','beta',$4)", a, b, owner, neighbor)
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES ($1,$2,$3,'owner'),($4,$5,$6,'member')",
		uuid.New(), a, owner, uuid.New(), b, neighbor)
	require.NoError(t, err)
	var forced int
	require.NoError(t, db.Get(&forced, "SELECT count(*) FROM pg_class WHERE oid IN ('projects'::regclass,'task_statuses'::regclass,'auto_transition_rules'::regclass,'project_members'::regclass) AND relrowsecurity AND relforcerowsecurity"))
	require.Equal(t, 4, forced)

	authSvc := auth.NewService(postgres.NewUserRepo(db), postgres.NewRefreshTokenRepo(db),
		postgres.NewWorkspaceRepo(db), postgres.NewWorkspaceMemberRepo(db), uuid.NewString())
	tokens := make(map[uuid.UUID]string)
	for _, id := range []uuid.UUID{owner, neighbor} {
		user, userErr := postgres.NewUserRepo(db).GetByID(t.Context(), id)
		require.NoError(t, userErr)
		pair, issueErr := authSvc.IssueTokensForUser(t.Context(), user)
		require.NoError(t, issueErr)
		tokens[id] = pair.AccessToken
	}
	makeRouter := func(withQuota bool) *echo.Echo {
		e := echo.New()
		h := NewProjectHandler(newService(withQuota))
		api := e.Group("/api/v1")
		api.Use(mw.DualAuth(authSvc, nil, nil))
		api.Use(mw.WorkspaceRLS(system, projects), mw.RequireWorkspaceMemberScoped(system))
		workspaceMembers := postgres.NewWorkspaceMemberRepo(system)
		api.POST("/workspaces/:ws_id/projects", h.Create, mw.RequirePermission(mw.PermCreateProject, workspaceMembers))
		api.GET("/projects/:proj_id", h.GetByID, mw.RequireProjectMemberWithRepo(members))
		api.POST("/projects/:proj_id/archive", h.Archive, mw.RequireProjectMemberWithRepo(members), mw.RequirePermission(mw.PermDeleteProject, workspaceMembers))
		api.POST("/projects/:proj_id/unarchive", h.Unarchive, mw.RequireProjectMemberWithRepo(members), mw.RequirePermission(mw.PermDeleteProject, workspaceMembers))
		return e
	}
	router := makeRouter(true)
	request := func(router *echo.Echo, method, path, body string, actor uuid.UUID) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(t.Context())
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+tokens[actor])
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	create := func(router *echo.Echo, ws uuid.UUID, name string) *httptest.ResponseRecorder {
		actor := owner
		if ws == b {
			actor = neighbor
		}
		return request(router, http.MethodPost, "/api/v1/workspaces/"+ws.String()+"/projects", `{"name":"`+name+`"}`, actor)
	}
	readCreated := func(rec *httptest.ResponseRecorder, workspace uuid.UUID, slug string) domain.Project {
		t.Helper()
		var rows int
		require.NoError(t, db.Get(&rows, "SELECT count(*) FROM projects WHERE workspace_id=$1 AND slug=$2", workspace, slug))
		require.Equal(t, http.StatusCreated, rec.Code, "persisted projects=%d, body=%s", rows, rec.Body.String())
		require.Equal(t, 1, rows)
		var project domain.Project
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &project))
		require.Equal(t, workspace, project.WorkspaceID)
		require.Equal(t, slug, project.Slug)
		ctx := repository.WithWorkspaceID(t.Context(), workspace)
		saved, projectErr := projects.GetByID(ctx, project.ID)
		require.NoError(t, projectErr)
		require.NotNil(t, saved)
		require.Equal(t, slug, saved.Slug)
		createdStatuses, statusErr := statuses.ListByProject(ctx, project.ID)
		require.NoError(t, statusErr)
		require.Len(t, createdStatuses, 7)
		var slugs []string
		statusBySlug := make(map[string]uuid.UUID)
		for _, status := range createdStatuses {
			slugs = append(slugs, status.Slug)
			statusBySlug[status.Slug] = status.ID
			require.Equal(t, status.Slug == "todo", status.IsDefault)
		}
		require.Equal(t, []string{"triage", "backlog", "todo", "in_progress", "review", "done", "cancelled"}, slugs)
		createdRules, ruleErr := rules.List(ctx, project.ID)
		require.NoError(t, ruleErr)
		require.Len(t, createdRules, 2)
		require.Equal(t, domain.TriggerAllSubtasksDone, createdRules[0].Trigger)
		require.Equal(t, statusBySlug["review"], createdRules[0].TargetStatusID)
		require.Equal(t, domain.TriggerBlockingDepResolved, createdRules[1].Trigger)
		require.Equal(t, statusBySlug["todo"], createdRules[1].TargetStatusID)
		require.True(t, createdRules[0].IsEnabled && createdRules[1].IsEnabled)
		return project
	}
	alpha := readCreated(create(router, a, "alpha-project"), a, "alpha-project")
	beta := readCreated(create(makeRouter(false), b, "beta-project"), b, "beta-project")
	for actor, project := range map[uuid.UUID]domain.Project{owner: alpha, neighbor: beta} {
		var role string
		require.NoError(t, db.Get(&role, "SELECT role FROM project_members WHERE project_id=$1 AND user_id=$2", project.ID, actor))
		require.Equal(t, domain.ProjectRoleAdmin, role)
	}
	for _, pool := range []*sqlx.DB{system, tenant} {
		var visible []uuid.UUID
		require.NoError(t, pool.Select(&visible, "SELECT id FROM projects"))
		require.Empty(t, visible)
		require.NoError(t, postgres.WithExplicitWorkspaceTx(t.Context(), pool, a, func(ctx context.Context, tx *sqlx.Tx) error {
			return tx.SelectContext(ctx, &visible, "SELECT id FROM projects")
		}))
		require.Equal(t, []uuid.UUID{alpha.ID}, visible)
	}
	projectPath := "/api/v1/projects/"
	require.Equal(t, http.StatusOK, request(router, http.MethodGet, projectPath+alpha.ID.String(), "", owner).Code)
	require.Equal(t, http.StatusForbidden, request(router, http.MethodGet, projectPath+beta.ID.String(), "", owner).Code)
	require.Equal(t, http.StatusOK, request(router, http.MethodGet, projectPath+beta.ID.String(), "", neighbor).Code)
	require.Equal(t, http.StatusForbidden, request(router, http.MethodGet, projectPath+alpha.ID.String(), "", neighbor).Code)

	rec := request(router, http.MethodPost, "/api/v1/workspaces/"+b.String()+"/projects", `{"name":"foreign-write"}`, owner)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// The second status fails after one status was written. The second rule
	// fails after all statuses and the first rule were written.
	workflowCounts := func() [3]int {
		t.Helper()
		var counts [3]int
		require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM projects),
			(SELECT count(*) FROM task_statuses), (SELECT count(*) FROM auto_transition_rules)`).Scan(&counts[0], &counts[1], &counts[2]))
		return counts
	}
	initialWorkflowCounts := workflowCounts()
	require.Equal(t, [3]int{2, 14, 4}, initialWorkflowCounts)
	for _, fault := range []struct {
		add, drop string
	}{
		{
			"ALTER TABLE task_statuses ADD CONSTRAINT reject_default_status CHECK (slug <> 'backlog') NOT VALID",
			"ALTER TABLE task_statuses DROP CONSTRAINT reject_default_status",
		},
		{
			"ALTER TABLE auto_transition_rules ADD CONSTRAINT reject_second_rule CHECK (trigger <> 'blocking_dep_resolved') NOT VALID",
			"ALTER TABLE auto_transition_rules DROP CONSTRAINT reject_second_rule",
		},
	} {
		_, err = db.Exec(fault.add)
		require.NoError(t, err)
		for _, tc := range []struct {
			router *echo.Echo
			ws     uuid.UUID
		}{{router, a}, {makeRouter(false), b}} {
			rec := create(tc.router, tc.ws, "reject-project")
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Equal(t, initialWorkflowCounts, workflowCounts())
		}
		_, err = db.Exec(fault.drop)
		require.NoError(t, err)
	}

	// Membership remains best effort even when PostgreSQL rejects the write.
	_, err = db.Exec("ALTER TABLE project_members ADD CONSTRAINT reject_creator CHECK (role <> 'admin') NOT VALID")
	require.NoError(t, err)
	withoutMember := readCreated(create(router, a, "no-membership"), a, "no-membership")
	var membershipCount int
	require.NoError(t, db.Get(&membershipCount, "SELECT count(*) FROM project_members WHERE project_id=$1", withoutMember.ID))
	require.Zero(t, membershipCount)

	_, err = db.Exec("ALTER TABLE project_members DROP CONSTRAINT reject_creator")
	require.NoError(t, err)

	archived := readCreated(create(router, a, "archive"), a, "archive").ID
	archivePath := projectPath + archived.String() + "/archive"
	unarchivePath := projectPath + archived.String() + "/unarchive"
	checkArchived := func(path string, actor uuid.UUID, status int, want bool) {
		t.Helper()
		rec := request(router, http.MethodPost, path, "", actor)
		require.Equal(t, status, rec.Code, rec.Body.String())
		if status == http.StatusOK {
			var project domain.Project
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &project))
			require.Equal(t, archived, project.ID)
			require.Equal(t, want, project.IsArchived)
		}
		var saved bool
		require.NoError(t, db.Get(&saved, "SELECT is_archived FROM projects WHERE id=$1", archived))
		require.Equal(t, want, saved)
	}
	checkArchived(archivePath, neighbor, http.StatusForbidden, false)
	checkArchived(archivePath, owner, http.StatusOK, true)
	checkArchived(unarchivePath, neighbor, http.StatusForbidden, true)
	checkArchived(unarchivePath, owner, http.StatusOK, false)
	checkArchived(archivePath, owner, http.StatusOK, true)
	_, err = db.Exec(`INSERT INTO projects(id,workspace_id,name,slug)
		SELECT gen_random_uuid(),$1,'seed-'||i,'seed-'||i FROM generate_series(1,98) i`, a)
	require.NoError(t, err)
	snapshot := func() []string {
		t.Helper()
		var rows []string
		require.NoError(t, db.Select(&rows, "SELECT to_jsonb(p)::text FROM projects p ORDER BY id"))
		return rows
	}
	before := snapshot()
	require.Len(t, before, 102)
	checkQuota := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusPaymentRequired, rec.Code, rec.Body.String())
		var failure apierror.Error
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &failure))
		require.Equal(t, "quota_exceeded", failure.ErrorCode)
		require.Equal(t, domain.QuotaResourceProjects, failure.Context["resource"])
		require.Equal(t, float64(100), failure.Context["current"])
		require.Equal(t, float64(100), failure.Context["limit"])
		require.Equal(t, before, snapshot())
	}
	checkQuota(create(router, a, "overflow"))
	checkQuota(request(router, http.MethodPost, unarchivePath, "", owner))

	workspaceCtx := repository.WithWorkspaceID(t.Context(), a)
	foreign := beta
	foreign.Name = "foreign-write"
	var notFound *apierror.Error
	require.ErrorAs(t, projects.Update(workspaceCtx, &foreign), &notFound)
	require.Equal(t, "not_found", notFound.ErrorCode)
	require.Equal(t, before, snapshot())

	duplicate := alpha
	duplicate.Slug = withoutMember.Slug
	var conflict *pq.Error
	require.ErrorAs(t, projects.Update(workspaceCtx, &duplicate), &conflict)
	require.Equal(t, "unique_violation", conflict.Code.Name())
	require.Equal(t, before, snapshot())
}
