package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/netutil"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// installCtx builds a POST .../install request for a Spark catalog id, targeting
// the workspace named in the body.
func installCtx(wsID uuid.UUID) (echo.Context, *httptest.ResponseRecorder) {
	e := echo.New()
	body := fmt.Sprintf(`{"workspace_id":%q}`, wsID)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/spark/agents/cat-1/install", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/api/v1/spark/agents/:agent_id/install")
	c.SetParamNames("agent_id")
	c.SetParamValues("cat-1")
	return c, rec
}

// TestSparkInstall_RequiresRegisterAgentPermission pins the check the Spark routes
// have to make for themselves. They are the only routes exempt from
// RequireWorkspaceMemberScoped — :agent_id there is a catalog id in an external
// marketplace, not an agents.id — and Install takes its target workspace from the
// request body, where no middleware can see it. Without this check any
// authenticated stranger could register an agent into someone else's workspace
// and be handed its API key in the 201.
//
// A nil sparkClient is safe here: every case must be refused before the catalog
// is contacted, so reaching it would panic and fail the test loudly.
func TestSparkInstall_RequiresRegisterAgentPermission(t *testing.T) {
	victimWS := uuid.New()
	owner := uuid.New()
	plainMember := uuid.New()
	stranger := uuid.New()

	repo := &mockWorkspaceMemberRepo{members: map[string]string{
		fmt.Sprintf("%s/%s", victimWS, owner):       "owner",
		fmt.Sprintf("%s/%s", victimWS, plainMember): "member",
	}}
	h := NewSparkHandler(nil, nil, repo)

	tests := []struct {
		name    string
		auth    func(echo.Context)
		wantMsg string
	}{
		{
			name:    "unrelated user",
			auth:    func(c echo.Context) { asUser(c, stranger) },
			wantMsg: "not a workspace member",
		},
		{
			name: "member without the register-agent permission",
			auth: func(c echo.Context) { asUser(c, plainMember) },
			// A member of the workspace, but registering agents is owner/admin.
			wantMsg: "insufficient permissions",
		},
		{
			name:    "agent key",
			auth:    func(c echo.Context) { asAgent(c, uuid.New(), victimWS) },
			wantMsg: "agents cannot perform this action",
		},
		{
			name:    "no identity at all",
			auth:    func(echo.Context) {},
			wantMsg: "user context required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := installCtx(victimWS)
			tc.auth(c)

			require.NoError(t, h.Install(c))
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.wantMsg)
			assert.NotContains(t, rec.Body.String(), "agk_", "no agent key may be handed out")
		})
	}
}

// TestSparkInstall_MisconfiguredRepoFailsClosed: a handler wired without a member
// repository must refuse, not install. Wiring mistakes should cost the Spark
// integration, never another tenant's workspace.
func TestSparkInstall_MisconfiguredRepoFailsClosed(t *testing.T) {
	h := NewSparkHandler(nil, nil, nil)
	c, rec := installCtx(uuid.New())
	asUser(c, uuid.New())

	require.NoError(t, h.Install(c))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "workspace access denied")
}

// TestSparkInstall_RejectsMissingOrMalformedWorkspace keeps the membership check
// from being reachable with a workspace id the caller never really named.
func TestSparkInstall_RejectsMissingOrMalformedWorkspace(t *testing.T) {
	h := NewSparkHandler(nil, nil, &mockWorkspaceMemberRepo{})
	e := echo.New()

	for name, body := range map[string]string{
		"missing":   `{}`,
		"malformed": `{"workspace_id":"not-a-uuid"}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetParamNames("agent_id")
			c.SetParamValues("cat-1")
			asUser(c, uuid.New())

			require.NoError(t, h.Install(c))
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

type sparkTestWorkspaceRepo struct {
	repository.WorkspaceRepository
	workspaces map[uuid.UUID]*domain.Workspace
}

func (r *sparkTestWorkspaceRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Workspace, error) {
	return r.workspaces[id], nil
}

func TestSparkHandler_FoundingOwnerWithoutMembershipRow(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/cat-1") {
			_, _ = w.Write([]byte(`{"id":"cat-1","type":"codex","title":"Catalog Agent","slug":"catalog-agent","version":"1.0.0","author_name":"Maintainer"}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"cat-1","type":"codex","title":"Catalog Agent","slug":"catalog-agent"}]}`))
	}))
	t.Cleanup(catalog.Close)

	wsID := uuid.New()
	ownerID := uuid.New()
	strangerID := uuid.New()

	integRepo := newFakeSparkIntegrationRepo()
	integRepo.put(wsID, domain.IntegrationConfig{
		Provider: domain.IntegrationProviderSpark,
		IsActive: true,
		Config:   sparkHandlerCfg(catalog.URL),
	})
	resolver := newSparkResolver(integRepo, "", false)

	wsRepo := &sparkTestWorkspaceRepo{
		workspaces: map[uuid.UUID]*domain.Workspace{
			wsID: {ID: wsID, OwnerID: ownerID},
		},
	}

	agentSvc := &MockAgentService{
		RegisterFunc: func(_ context.Context, input service.RegisterAgentInput) (*service.RegisterAgentOutput, error) {
			return &service.RegisterAgentOutput{
				Agent:  &domain.Agent{ID: uuid.New(), WorkspaceID: input.WorkspaceID, Name: input.Name},
				APIKey: "agk_test_secret",
			}, nil
		},
	}

	// Empty memberRepo: founding owner has no explicit workspace_members row.
	h := NewSparkHandler(resolver, agentSvc, &mockWorkspaceMemberRepo{}).WithWorkspaceRepo(wsRepo)

	t.Run("read endpoints admit founding owner and refuse non-member stranger", func(t *testing.T) {
		ownerRec := doSparkGET(t, h, h.Search, "/?workspace_id="+wsID.String(), func(c echo.Context) { asUser(c, ownerID) })
		assert.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())

		strangerRec := doSparkGET(t, h, h.Search, "/?workspace_id="+wsID.String(), func(c echo.Context) { asUser(c, strangerID) })
		assert.Equal(t, http.StatusForbidden, strangerRec.Code, strangerRec.Body.String())
	})

	t.Run("read endpoints work when memberRepo is nil and wsRepo identifies owner", func(t *testing.T) {
		ownerOnly := NewSparkHandler(resolver, agentSvc, nil).WithWorkspaceRepo(wsRepo)
		ownerRec := doSparkGET(t, ownerOnly, ownerOnly.Popular, "/?workspace_id="+wsID.String(), func(c echo.Context) { asUser(c, ownerID) })
		assert.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())

		strangerRec := doSparkGET(t, ownerOnly, ownerOnly.Popular, "/?workspace_id="+wsID.String(), func(c echo.Context) { asUser(c, strangerID) })
		assert.Equal(t, http.StatusForbidden, strangerRec.Code, strangerRec.Body.String())
	})

	t.Run("install admits founding owner without membership row and refuses stranger", func(t *testing.T) {
		cOwner, recOwner := installCtx(wsID)
		asUser(cOwner, ownerID)
		require.NoError(t, h.Install(cOwner))
		assert.Equal(t, http.StatusCreated, recOwner.Code, recOwner.Body.String())

		cStranger, recStranger := installCtx(wsID)
		asUser(cStranger, strangerID)
		require.NoError(t, h.Install(cStranger))
		assert.Equal(t, http.StatusForbidden, recStranger.Code, recStranger.Body.String())
		assert.NotContains(t, recStranger.Body.String(), "agk_")
	})

	t.Run("explicit membership row role overrides owner fallback on install", func(t *testing.T) {
		lowerMemberRepo := &mockWorkspaceMemberRepo{
			members: map[string]string{
				fmt.Sprintf("%s/%s", wsID, ownerID): domain.RoleMember,
			},
		}
		hLower := NewSparkHandler(resolver, agentSvc, lowerMemberRepo).WithWorkspaceRepo(wsRepo)
		c, rec := installCtx(wsID)
		asUser(c, ownerID)
		require.NoError(t, hLower.Install(c))
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "insufficient permissions")
	})
}
