package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type fakeAdminChecker struct {
	allow map[uuid.UUID]bool
	err   error
}

func (f fakeAdminChecker) IsInstanceAdmin(_ context.Context, uid uuid.UUID) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.allow[uid], nil
}

type fakeQuotaService struct {
	snapshot    *domain.WorkspaceLimitsSnapshot
	lastUpdate  domain.UpdateWorkspaceLimitsRequest
	lastActor   string
	lastFilter  domain.AdminWorkspaceFilter
	items       []domain.AdminWorkspaceSummary
	total       int
	returnError error
}

func (f *fakeQuotaService) AllowWorkspaceCreate() bool { return true }
func (f *fakeQuotaService) AllowWorkspaceDelete() bool { return true }
func (f *fakeQuotaService) WithCreateWorkspaceQuota(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) CheckWorkspaceDelete(context.Context) error { return nil }
func (f *fakeQuotaService) WithAddUserQuota(ctx context.Context, _ uuid.UUID, _ string, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithAddAgentQuota(ctx context.Context, _ uuid.UUID, _ bool, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithCreateProjectQuota(ctx context.Context, _ uuid.UUID, _ bool, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithUnarchiveProjectQuota(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithUnarchiveProjectQuotaIf(ctx context.Context, _ uuid.UUID, shouldCheck func(context.Context) (bool, error), fn func(context.Context) error) error {
	if shouldCheck != nil {
		if _, err := shouldCheck(ctx); err != nil {
			return err
		}
	}
	return fn(ctx)
}
func (f *fakeQuotaService) WithStorageQuotaForTask(ctx context.Context, _ uuid.UUID, _ int64, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithStorageQuotaForWorkspace(ctx context.Context, _ uuid.UUID, _ int64, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) CheckStorageQuotaPrecheck(_ context.Context, _ uuid.UUID, _ int64) error {
	return f.returnError
}
func (f *fakeQuotaService) WithCreateTaskQuota(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithCreateDocQuota(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) CheckDocQuotaPrecheck(_ context.Context, _ uuid.UUID) error {
	return f.returnError
}
func (f *fakeQuotaService) WithCreateMemoryQuota(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeQuotaService) WithMemoryWriteQuota(ctx context.Context, _ uuid.UUID, isNew func(context.Context) (bool, error), fn func(context.Context) error) error {
	if isNew != nil {
		if _, err := isNew(ctx); err != nil {
			return err
		}
	}
	return fn(ctx)
}
func (f *fakeQuotaService) GetWorkspaceLimits(_ context.Context, _ uuid.UUID) (*domain.WorkspaceLimitsSnapshot, error) {
	if f.returnError != nil {
		return nil, f.returnError
	}
	return f.snapshot, nil
}
func (f *fakeQuotaService) UpdateWorkspaceLimits(_ context.Context, _ uuid.UUID, req domain.UpdateWorkspaceLimitsRequest, actor string) (*domain.WorkspaceLimitsSnapshot, error) {
	f.lastUpdate = req
	f.lastActor = actor
	if f.returnError != nil {
		return nil, f.returnError
	}
	return f.snapshot, nil
}
func (f *fakeQuotaService) ListAdminWorkspaces(_ context.Context, filter domain.AdminWorkspaceFilter) ([]domain.AdminWorkspaceSummary, int, error) {
	f.lastFilter = filter
	return f.items, f.total, f.returnError
}
func (f *fakeQuotaService) GetReadOnlyState(context.Context, uuid.UUID) (domain.ReadOnlyState, error) {
	return domain.ReadOnlyState{}, nil
}
func (f *fakeQuotaService) TouchLastActivity(context.Context, uuid.UUID) error { return nil }

func TestQuotaHandler_AdminAuth_ConstantTimeTokenAndFailClosed(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	userRepo := newAuthTestUserRepo()
	authSvc := auth.NewService(userRepo, newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "test-jwt-secret-abcdef")
	adminUser, adminTokens, err := authSvc.Register(context.Background(), "admin@example.com", "StrongPass123!", "Admin")
	require.NoError(t, err)
	_, regularTokens, err := authSvc.Register(context.Background(), "user@example.com", "StrongPass123!", "User")
	require.NoError(t, err)

	qSvc := &fakeQuotaService{snapshot: &domain.WorkspaceLimitsSnapshot{WorkspaceID: wsID, PlanID: "pro"}}
	admins := fakeAdminChecker{allow: map[uuid.UUID]bool{adminUser.ID: true}}

	call := func(h *QuotaHandler, authHeader, agentKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/workspaces", http.NoBody)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if agentKey != "" {
			req.Header.Set("X-Agent-Key", agentKey)
		}
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		err := h.AdminAuth()(h.ListAdminWorkspaces)(c)
		require.NoError(t, err)
		return rec
	}

	// Empty token fails closed.
	emptyTokenH := NewQuotaHandler(qSvc, authSvc, admins, "")
	assert.Equal(t, http.StatusUnauthorized, call(emptyTokenH, "", "").Code)
	assert.Equal(t, http.StatusUnauthorized, call(emptyTokenH, "Bearer anything", "").Code)
	assert.Equal(t, http.StatusForbidden, call(emptyTokenH, "", "agk_acme_secret").Code)

	// Configured token: wrong token -> 401, valid token -> 200.
	h := NewQuotaHandler(qSvc, authSvc, admins, "super-secret-admin-token")
	assert.Equal(t, http.StatusUnauthorized, call(h, "Bearer wrong-token", "").Code)
	assert.Equal(t, http.StatusOK, call(h, "Bearer super-secret-admin-token", "").Code)

	// JWT auth: non-admin -> 403, admin -> 200.
	assert.Equal(t, http.StatusForbidden, call(h, "Bearer "+regularTokens.AccessToken, "").Code)
	assert.Equal(t, http.StatusOK, call(h, "Bearer "+adminTokens.AccessToken, "").Code)
}

func TestQuotaHandler_UpdateAdminWorkspaceLimits_PreservesNullOverride(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	qSvc := &fakeQuotaService{snapshot: &domain.WorkspaceLimitsSnapshot{WorkspaceID: wsID, PlanID: "starter"}}
	h := NewQuotaHandler(qSvc, nil, nil, "tok")

	body := bytes.NewBufferString(`{"billing_plan_id":"starter","max_users":3,"max_agents":null}`)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/workspaces/"+wsID.String()+"/limits", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("ws_id")
	c.SetParamValues(wsID.String())

	require.NoError(t, h.AdminAuth()(h.UpdateAdminWorkspaceLimits)(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "admin_token", qSvc.lastActor)
	assert.True(t, qSvc.lastUpdate.MaxUsers.Present)
	require.NotNil(t, qSvc.lastUpdate.MaxUsers.Value)
	assert.Equal(t, 3, *qSvc.lastUpdate.MaxUsers.Value)
	assert.True(t, qSvc.lastUpdate.MaxAgents.Present)
	assert.Nil(t, qSvc.lastUpdate.MaxAgents.Value)
}

func TestHandleError_PreservesWrappedQuotaExceeded(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	wrapped := fmt.Errorf("create project: %w", apierror.QuotaExceeded("projects", 10, 10, "free", "https://billing.example.com/up"))
	require.NoError(t, handleError(c, wrapped))
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	var body apierror.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, 402, body.Code)
	assert.Equal(t, "quota_exceeded", body.ErrorCode)
	assert.Equal(t, "projects", body.Context["resource"])
	assert.Equal(t, float64(10), body.Context["current"])
	assert.Equal(t, float64(10), body.Context["limit"])
	assert.Equal(t, "free", body.Context["plan_id"])
	assert.Equal(t, "https://billing.example.com/up", body.Context["upgrade_url"])
}

func TestAuthHandler_Config_IncludesAllowWorkspaceCreate(t *testing.T) {
	e := echo.New()
	userRepo := newAuthTestUserRepo()
	authSvc := auth.NewService(userRepo, newAuthTestRefreshTokenRepo(), nil, nil, "test-jwt-secret-123456")
	h := NewAuthHandler(authSvc)
	h.WithAllowWorkspaceCreate(false)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/config", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	require.NoError(t, h.Config(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	var body AuthConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.True(t, body.RegistrationEnabled)
	assert.False(t, body.AllowWorkspaceCreate)
}

type fakeMemoryReadOnlyChecker struct {
	state domain.ReadOnlyState
	err   error
}

func (f fakeMemoryReadOnlyChecker) GetReadOnlyState(context.Context, uuid.UUID) (domain.ReadOnlyState, error) {
	if f.err != nil {
		return domain.ReadOnlyState{}, f.err
	}
	return f.state, nil
}

type fakeQuotaMemorySvc struct {
	service.MemoryService
	service.MemoryArchiveService
	mem *domain.Memory
}

func (f fakeQuotaMemorySvc) GetByID(context.Context, uuid.UUID) (*domain.Memory, error) {
	return f.mem, nil
}

type fakeMemoryMemberRepo struct {
	repository.WorkspaceMemberRepository
}

func (fakeMemoryMemberRepo) GetRole(context.Context, uuid.UUID, uuid.UUID) (string, error) {
	return domain.RoleOwner, nil
}

func TestQuotaReadOnly_MemoryHandlerBlocksBodyAndIDWrites(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	memID := uuid.New()
	h := NewMemoryHandler(fakeQuotaMemorySvc{mem: &domain.Memory{ID: memID, WorkspaceID: wsID}}, fakeMemoryMemberRepo{})
	h.SetReadOnlyChecker(fakeMemoryReadOnlyChecker{state: domain.ReadOnlyState{ReadOnly: true, Reason: "trial_expired"}})

	// POST /memories (body-scoped workspace_id)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/memories", bytes.NewBufferString(fmt.Sprintf(`{"workspace_id":%q,"key":"k","content":"v"}`, wsID)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set("auth_type", "agent")
	c.Set("workspace_id", wsID)
	require.NoError(t, h.Remember(c))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), apierror.CodeWorkspaceReadOnly)

	// POST /memories/import (query-scoped workspace_id)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/memories/import?workspace_id="+wsID.String(), bytes.NewBufferString("memories: []\n"))
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.Set("auth_type", "agent")
	c.Set("workspace_id", wsID)
	require.NoError(t, h.ImportMemories(c))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), apierror.CodeWorkspaceReadOnly)

	// POST /memories/:id/archive & /unarchive (id-scoped)
	for _, fn := range []func(echo.Context) error{h.Archive, h.Unarchive} {
		req = httptest.NewRequest(http.MethodPost, "/api/v1/memories/"+memID.String()+"/archive", bytes.NewBufferString(`{"reason":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		c = e.NewContext(req, rec)
		c.SetParamNames("id")
		c.SetParamValues(memID.String())
		c.Set("auth_type", "agent")
		c.Set("workspace_id", wsID)
		require.NoError(t, fn(c))
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), apierror.CodeWorkspaceReadOnly)
	}

	// DELETE /memories/:id (id-scoped, human JWT caller without workspace_id in auth context)
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/memories/"+memID.String(), http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetParamNames("id")
	c.SetParamValues(memID.String())
	c.Set("auth_type", "user")
	c.Set("user_id", uuid.New())
	require.NoError(t, h.Delete(c))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), apierror.CodeWorkspaceReadOnly)
}

type fakeUploadTaskBytes struct {
	used int64
}

func (f fakeUploadTaskBytes) TaskBytesUsed(context.Context, uuid.UUID) (int64, error) {
	return f.used, nil
}

type fakeUploadTaskSvc struct {
	taskIDResolver
	id uuid.UUID
}

func (f fakeUploadTaskSvc) ResolveTaskID(context.Context, uuid.UUID, string) (uuid.UUID, error) {
	return f.id, nil
}

func TestUploadSession_StorageQuotaPrecheckBlocksBeforePresign(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	taskID := uuid.New()
	qSvc := &fakeQuotaService{returnError: apierror.QuotaExceeded("storage_bytes", 950, 1000, "free", "https://billing.example.com/up")}
	h := NewUploadSessionHandler(UploadSessionDeps{
		TaskBytes: fakeUploadTaskBytes{used: 0},
		TaskSvc:   fakeUploadTaskSvc{id: taskID},
		Quota:     qSvc,
	})
	body := fmt.Sprintf(`{"name":"big.bin","mime_type":"application/octet-stream","size_bytes":100,"sha256":"%064d"}`, 0)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+taskID.String()+"/artifacts/uploads", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())
	c.Set("workspace_id", wsID)
	require.NoError(t, h.CreateArtifactUpload(c))
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.Contains(t, rec.Body.String(), apierror.CodeQuotaExceeded)
}

func TestQuotaHandler_AdminAuth_ErrorPaths(t *testing.T) {
	e := echo.New()
	userRepo := newAuthTestUserRepo()
	authSvc := auth.NewService(userRepo, newAuthTestRefreshTokenRepo(), &authTestWorkspaceRepo{}, authTestWorkspaceMemberRepo{}, "test-jwt-secret-abcdef")
	_, regularTokens, err := authSvc.Register(context.Background(), "checker@example.com", "StrongPass123!", "Checker")
	require.NoError(t, err)

	call := func(h *QuotaHandler, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/workspaces", http.NoBody)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		require.NoError(t, h.AdminAuth()(h.ListAdminWorkspaces)(c))
		return rec
	}

	// Nil admins checker -> 403.
	hNilAdmins := NewQuotaHandler(&fakeQuotaService{}, authSvc, nil, "tok")
	assert.Equal(t, http.StatusForbidden, call(hNilAdmins, regularTokens.AccessToken).Code)

	// Invalid JWT -> 401.
	assert.Equal(t, http.StatusUnauthorized, call(hNilAdmins, "not-a-valid-jwt").Code)

	// IsInstanceAdmin error -> 500.
	hErr := NewQuotaHandler(&fakeQuotaService{}, authSvc, fakeAdminChecker{err: errors.New("db down")}, "tok")
	assert.Equal(t, http.StatusInternalServerError, call(hErr, regularTokens.AccessToken).Code)
}

func TestQuotaHandler_GetWorkspaceLimits(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	qSvc := &fakeQuotaService{snapshot: &domain.WorkspaceLimitsSnapshot{WorkspaceID: wsID, PlanID: "free"}}
	h := NewQuotaHandler(qSvc, nil, nil, "tok")

	// Bad UUID -> 400.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/bad/limits", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("ws_id")
	c.SetParamValues("bad")
	require.NoError(t, h.GetWorkspaceLimits(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Happy path -> 200.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID.String()+"/limits", http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetParamNames("ws_id")
	c.SetParamValues(wsID.String())
	require.NoError(t, h.GetWorkspaceLimits(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), wsID.String())

	// Service error -> propagated via handleError.
	qSvc.returnError = apierror.NotFound("Workspace")
	req = httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID.String()+"/limits", http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetParamNames("ws_id")
	c.SetParamValues(wsID.String())
	require.NoError(t, h.GetWorkspaceLimits(c))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestQuotaHandler_ListAdminWorkspaces_FiltersAndValidation(t *testing.T) {
	e := echo.New()
	ownerID := uuid.New()
	qSvc := &fakeQuotaService{items: []domain.AdminWorkspaceSummary{{ID: uuid.New(), Slug: "acme"}}, total: 1}
	h := NewQuotaHandler(qSvc, nil, nil, "tok")

	call := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/workspaces"+query, http.NoBody)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		require.NoError(t, h.AdminAuth()(h.ListAdminWorkspaces)(c))
		return rec
	}

	// All valid filters and limit > 200 clamping.
	rec := call("?plan_id=pro&search=acme&owner_id=" + ownerID.String() + "&read_only_mode=true&expires_before=2026-12-31T00:00:00Z&limit=500&offset=10")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "pro", qSvc.lastFilter.PlanID)
	assert.Equal(t, "acme", qSvc.lastFilter.Search)
	require.NotNil(t, qSvc.lastFilter.OwnerID)
	assert.Equal(t, ownerID, *qSvc.lastFilter.OwnerID)
	require.NotNil(t, qSvc.lastFilter.ReadOnlyMode)
	assert.True(t, *qSvc.lastFilter.ReadOnlyMode)
	require.NotNil(t, qSvc.lastFilter.ExpiresBefore)
	assert.Equal(t, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), *qSvc.lastFilter.ExpiresBefore)
	assert.Equal(t, 200, qSvc.lastFilter.Limit)
	assert.Equal(t, 10, qSvc.lastFilter.Offset)

	// limit=0 defaults to 50.
	assert.Equal(t, http.StatusOK, call("?limit=0").Code)
	assert.Equal(t, 50, qSvc.lastFilter.Limit)

	// Invalid query params return 400.
	for _, q := range []string{
		"?owner_id=not-uuid",
		"?read_only_mode=maybe",
		"?expires_before=2026-12-31",
		"?limit=-1",
		"?limit=abc",
		"?offset=-2",
		"?offset=abc",
	} {
		assert.Equal(t, http.StatusBadRequest, call(q).Code, q)
	}

	// Service error propagated.
	qSvc.returnError = apierror.InternalError("boom")
	assert.Equal(t, http.StatusInternalServerError, call("").Code)
}

func TestQuotaHandler_UpdateAdminWorkspaceLimits_ErrorPaths(t *testing.T) {
	e := echo.New()
	wsID := uuid.New()
	qSvc := &fakeQuotaService{}
	h := NewQuotaHandler(qSvc, nil, nil, "tok")

	call := func(id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/workspaces/"+id+"/limits", strings.NewReader(body))
		req.Header.Set("Content-Type", echo.MIMEApplicationJSON)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("ws_id")
		c.SetParamValues(id)
		require.NoError(t, h.AdminAuth()(h.UpdateAdminWorkspaceLimits)(c))
		return rec
	}

	assert.Equal(t, http.StatusBadRequest, call("bad-uuid", `{}`).Code)
	assert.Equal(t, http.StatusBadRequest, call(wsID.String(), `{bad-json`).Code)

	qSvc.returnError = apierror.BadRequest("bad limits")
	assert.Equal(t, http.StatusBadRequest, call(wsID.String(), `{"max_users":1}`).Code)
}

func TestWorkspaceHandler_InstanceAdminCreateAndDelete(t *testing.T) {
	e := echo.New()
	adminID := uuid.New()
	wsID := uuid.New()
	var sawAdmin bool
	mockSvc := &MockWorkspaceService{
		CreateFunc: func(ctx context.Context, _ *domain.Workspace) error {
			sawAdmin = service.IsInstanceAdmin(ctx)
			return nil
		},
		DeleteFunc: func(ctx context.Context, _ uuid.UUID) error {
			sawAdmin = service.IsInstanceAdmin(ctx)
			return nil
		},
	}

	h := NewWorkspaceHandler(mockSvc)
	h.WithInstanceAdminChecker(fakeAdminChecker{allow: map[uuid.UUID]bool{adminID: true}}, false, false)

	// Create as instance admin tags context.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", strings.NewReader(`{"name":"Admin WS","slug":"admin-ws"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set("user_id", adminID)
	require.NoError(t, h.Create(c))
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.True(t, sawAdmin)

	// Delete as instance admin tags context.
	sawAdmin = false
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/workspaces/"+wsID.String(), http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetParamNames("ws_id")
	c.SetParamValues(wsID.String())
	c.Set("user_id", adminID)
	require.NoError(t, h.Delete(c))
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.True(t, sawAdmin)

	// Checker error fails closed on both Create and Delete.
	h.WithInstanceAdminChecker(fakeAdminChecker{err: errors.New("checker down")}, false, false)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", strings.NewReader(`{"name":"Err WS","slug":"err-ws"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.Set("user_id", adminID)
	require.NoError(t, h.Create(c))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/workspaces/"+wsID.String(), http.NoBody)
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetParamNames("ws_id")
	c.SetParamValues(wsID.String())
	c.Set("user_id", adminID)
	require.NoError(t, h.Delete(c))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestMemoryHandler_CheckWorkspaceWritable_NilAndError(t *testing.T) {
	wsID := uuid.New()
	h := NewMemoryHandler(fakeQuotaMemorySvc{}, fakeMemoryMemberRepo{})
	require.NoError(t, h.checkWorkspaceWritable(context.Background(), wsID))

	h.SetReadOnlyChecker(fakeMemoryReadOnlyChecker{err: errors.New("db down")})
	err := h.checkWorkspaceWritable(context.Background(), wsID)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode())
}
