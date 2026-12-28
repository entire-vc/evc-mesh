package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/integration/teamrelay"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type fakeQuotaRepo struct {
	mu              sync.Mutex
	userQuotas      map[uuid.UUID]*domain.UserQuota
	wsQuotas        map[uuid.UUID]*domain.WorkspaceQuota
	wsPlans         map[uuid.UUID]string
	ownedWorkspaces map[uuid.UUID]int
	activeMembers   map[uuid.UUID]int
	pendingInvites  map[uuid.UUID]int
	knownEmails     map[uuid.UUID]map[string]bool
	agents          map[uuid.UUID]int
	activeProjects  map[uuid.UUID]int
	totalProjects   map[uuid.UUID]int
	storageBytes    map[uuid.UUID]int64
	tasks           map[uuid.UUID]int
	docs            map[uuid.UUID]int
	memories        map[uuid.UUID]int
	taskWS          map[uuid.UUID]uuid.UUID
	lastUpdate      domain.UpdateWorkspaceLimitsRequest
	lastActor       string
	errOn           string
}

func newFakeQuotaRepo() *fakeQuotaRepo {
	return &fakeQuotaRepo{
		userQuotas:      map[uuid.UUID]*domain.UserQuota{},
		wsQuotas:        map[uuid.UUID]*domain.WorkspaceQuota{},
		wsPlans:         map[uuid.UUID]string{},
		ownedWorkspaces: map[uuid.UUID]int{},
		activeMembers:   map[uuid.UUID]int{},
		pendingInvites:  map[uuid.UUID]int{},
		knownEmails:     map[uuid.UUID]map[string]bool{},
		agents:          map[uuid.UUID]int{},
		activeProjects:  map[uuid.UUID]int{},
		totalProjects:   map[uuid.UUID]int{},
		storageBytes:    map[uuid.UUID]int64{},
		tasks:           map[uuid.UUID]int{},
		docs:            map[uuid.UUID]int{},
		memories:        map[uuid.UUID]int{},
		taskWS:          map[uuid.UUID]uuid.UUID{},
	}
}

func (f *fakeQuotaRepo) RunWithUserLock(ctx context.Context, _ uuid.UUID, fn func(context.Context, repository.QuotaTxReader) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fn(ctx, f)
}

func (f *fakeQuotaRepo) RunWithWorkspaceLock(ctx context.Context, _ uuid.UUID, fn func(context.Context, repository.QuotaTxReader) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fn(ctx, f)
}

func (f *fakeQuotaRepo) ResolveTaskWorkspace(_ context.Context, taskID uuid.UUID) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	wsID, ok := f.taskWS[taskID]
	if !ok {
		return uuid.Nil, apierror.NotFound("Task")
	}
	return wsID, nil
}

func (f *fakeQuotaRepo) maybeErr(op string) error {
	if f.errOn == op {
		return errors.New("boom:" + op)
	}
	return nil
}

func (f *fakeQuotaRepo) GetUserQuota(_ context.Context, userID uuid.UUID) (*domain.UserQuota, error) {
	if err := f.maybeErr("GetUserQuota"); err != nil {
		return nil, err
	}
	return f.userQuotas[userID], nil
}

func (f *fakeQuotaRepo) CountOwnedWorkspaces(_ context.Context, userID uuid.UUID) (int, error) {
	if err := f.maybeErr("CountOwnedWorkspaces"); err != nil {
		return 0, err
	}
	return f.ownedWorkspaces[userID], nil
}

func (f *fakeQuotaRepo) GetWorkspacePlanAndQuota(_ context.Context, wsID uuid.UUID) (string, *domain.WorkspaceQuota, error) {
	if err := f.maybeErr("GetWorkspacePlanAndQuota"); err != nil {
		return "", nil, err
	}
	return f.wsPlans[wsID], f.wsQuotas[wsID], nil
}

func (f *fakeQuotaRepo) CountWorkspaceUsers(_ context.Context, wsID uuid.UUID) (members, pendingInvites int, err error) {
	if err := f.maybeErr("CountWorkspaceUsers"); err != nil {
		return 0, 0, err
	}
	return f.activeMembers[wsID], f.pendingInvites[wsID], nil
}

func (f *fakeQuotaRepo) HasMemberOrPendingInvite(_ context.Context, wsID uuid.UUID, email string) (bool, error) {
	if err := f.maybeErr("HasMemberOrPendingInvite"); err != nil {
		return false, err
	}
	if f.knownEmails[wsID] == nil {
		return false, nil
	}
	return f.knownEmails[wsID][email], nil
}

func (f *fakeQuotaRepo) CountWorkspaceAgents(_ context.Context, wsID uuid.UUID) (int, error) {
	if err := f.maybeErr("CountWorkspaceAgents"); err != nil {
		return 0, err
	}
	return f.agents[wsID], nil
}

func (f *fakeQuotaRepo) CountWorkspaceProjects(_ context.Context, wsID uuid.UUID) (active, total int, err error) {
	if err := f.maybeErr("CountWorkspaceProjects"); err != nil {
		return 0, 0, err
	}
	return f.activeProjects[wsID], f.totalProjects[wsID], nil
}

func (f *fakeQuotaRepo) SumWorkspaceStorageBytes(_ context.Context, wsID uuid.UUID) (int64, error) {
	if err := f.maybeErr("SumWorkspaceStorageBytes"); err != nil {
		return 0, err
	}
	return f.storageBytes[wsID], nil
}

func (f *fakeQuotaRepo) CountWorkspaceTasks(_ context.Context, wsID uuid.UUID) (int, error) {
	if err := f.maybeErr("CountWorkspaceTasks"); err != nil {
		return 0, err
	}
	return f.tasks[wsID], nil
}

func (f *fakeQuotaRepo) CountWorkspaceDocs(_ context.Context, wsID uuid.UUID) (int, error) {
	if err := f.maybeErr("CountWorkspaceDocs"); err != nil {
		return 0, err
	}
	return f.docs[wsID], nil
}

func (f *fakeQuotaRepo) CountWorkspaceMemories(_ context.Context, wsID uuid.UUID) (int, error) {
	if err := f.maybeErr("CountWorkspaceMemories"); err != nil {
		return 0, err
	}
	return f.memories[wsID], nil
}

func (f *fakeQuotaRepo) GetWorkspaceSnapshot(_ context.Context, wsID uuid.UUID) (*repository.WorkspaceQuotaMeta, domain.WorkspaceQuotaUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.maybeErr("GetWorkspaceSnapshot"); err != nil {
		return nil, domain.WorkspaceQuotaUsage{}, err
	}
	now := time.Now().UTC()
	meta := &repository.WorkspaceQuotaMeta{
		WorkspaceID:       wsID,
		BillingPlanID:     f.wsPlans[wsID],
		BillingCustomerID: "cus_secret_123",
		Quota:             f.wsQuotas[wsID],
		LastActivityAt:    &now,
	}
	usage := domain.WorkspaceQuotaUsage{
		Users:          f.activeMembers[wsID],
		PendingInvites: f.pendingInvites[wsID],
		Agents:         f.agents[wsID],
		ActiveProjects: f.activeProjects[wsID],
		TotalProjects:  f.totalProjects[wsID],
		StorageBytes:   f.storageBytes[wsID],
		Tasks:          f.tasks[wsID],
		Docs:           f.docs[wsID],
		Memories:       f.memories[wsID],
	}
	return meta, usage, nil
}

func (f *fakeQuotaRepo) GetReadOnlyState(_ context.Context, wsID uuid.UUID) (domain.ReadOnlyState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.wsQuotas[wsID]
	if q == nil {
		return domain.ReadOnlyState{}, nil
	}
	reason := ""
	if q.ReadOnlyReason != nil {
		reason = *q.ReadOnlyReason
	}
	return domain.ReadOnlyState{ReadOnly: q.ReadOnlyMode, Reason: reason}, nil
}

func (f *fakeQuotaRepo) TouchLastActivity(context.Context, uuid.UUID) error { return nil }

func (f *fakeQuotaRepo) UpdateWorkspaceLimits(_ context.Context, wsID uuid.UUID, req domain.UpdateWorkspaceLimitsRequest, actorLabel string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.maybeErr("UpdateWorkspaceLimits"); err != nil {
		return err
	}
	f.lastUpdate = req
	f.lastActor = actorLabel
	q := f.wsQuotas[wsID]
	if q == nil {
		q = &domain.WorkspaceQuota{WorkspaceID: wsID}
		f.wsQuotas[wsID] = q
	}
	if req.BillingPlanID.Present && req.BillingPlanID.Value != nil {
		f.wsPlans[wsID] = *req.BillingPlanID.Value
	}
	if req.MaxAgents.Present {
		q.MaxAgents = req.MaxAgents.Value
	}
	return nil
}

func (f *fakeQuotaRepo) ListAdminWorkspaces(context.Context, domain.AdminWorkspaceFilter) ([]domain.AdminWorkspaceSummary, int, error) {
	return nil, 0, nil
}

func intP(v int) *int       { return &v }
func int64P(v int64) *int64 { return &v }

func TestQuotaService_ConcurrentCreateAtLimitMinusOne(t *testing.T) {
	repo := newFakeQuotaRepo()
	wsID := uuid.New()
	repo.wsPlans[wsID] = "free"
	repo.agents[wsID] = 9
	svc := NewQuotaService(repo, config.QuotaConfig{
		AllowWorkspaceCreate:         true,
		AllowWorkspaceDelete:         true,
		DefaultMaxAgentsPerWorkspace: 10,
		UpgradeURL:                   "https://billing.example.com/upgrade",
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- svc.WithAddAgentQuota(context.Background(), wsID, false, func(context.Context) error {
				repo.agents[wsID]++
				return nil
			})
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	okCount := 0
	quotaCount := 0
	for err := range errs {
		if err == nil {
			okCount++
			continue
		}
		var apiErr *apierror.Error
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
		assert.Equal(t, apierror.CodeQuotaExceeded, apiErr.ErrorCode)
		assert.Equal(t, domain.QuotaResourceAgents, apiErr.Context["resource"])
		assert.Equal(t, int64(10), apiErr.Context["current"])
		assert.Equal(t, int64(10), apiErr.Context["limit"])
		assert.Equal(t, "free", apiErr.Context["plan_id"])
		assert.Equal(t, "https://billing.example.com/upgrade", apiErr.Context["upgrade_url"])
		quotaCount++
	}
	assert.Equal(t, 1, okCount)
	assert.Equal(t, 1, quotaCount)
	assert.Equal(t, 10, repo.agents[wsID])
}

func TestQuotaService_WorkspacePolicyAndOverrideZeroUnlimited(t *testing.T) {
	repo := newFakeQuotaRepo()
	ownerID := uuid.New()
	repo.ownedWorkspaces[ownerID] = 5
	svc := NewQuotaService(repo, config.QuotaConfig{
		AllowWorkspaceCreate:      false,
		AllowWorkspaceDelete:      false,
		MaxOwnedWorkspacesPerUser: 1,
	})

	err := svc.WithCreateWorkspaceQuota(context.Background(), ownerID, func(context.Context) error { return nil })
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode())
	assert.Equal(t, apierror.CodeWorkspaceCreationDisabled, apiErr.ErrorCode)

	adminCtx := WithInstanceAdmin(context.Background(), true)
	err = svc.WithCreateWorkspaceQuota(adminCtx, ownerID, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, domain.QuotaResourceWorkspaces, apiErr.Context["resource"])

	repo.userQuotas[ownerID] = &domain.UserQuota{UserID: ownerID, MaxOwnedWorkspaces: intP(0)}
	require.NoError(t, svc.WithCreateWorkspaceQuota(adminCtx, ownerID, func(context.Context) error { return nil }))

	err = svc.CheckWorkspaceDelete(context.Background())
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, apierror.CodeWorkspaceDeletionDisabled, apiErr.ErrorCode)
	require.NoError(t, svc.CheckWorkspaceDelete(adminCtx))
}

func TestQuotaService_StorageOverflowSafe(t *testing.T) {
	repo := newFakeQuotaRepo()
	wsID := uuid.New()
	taskID := uuid.New()
	repo.taskWS[taskID] = wsID
	repo.storageBytes[wsID] = 900
	repo.wsQuotas[wsID] = &domain.WorkspaceQuota{WorkspaceID: wsID, MaxStorageBytes: int64P(1000)}
	svc := NewQuotaService(repo, config.QuotaConfig{})

	err := svc.WithStorageQuotaForTask(context.Background(), taskID, 101, func(context.Context) error { return nil })
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, domain.QuotaResourceStorageBytes, apiErr.Context["resource"])

	require.NoError(t, svc.WithStorageQuotaForTask(context.Background(), taskID, 100, func(context.Context) error { return nil }))
}

func TestQuotaService_OptionalNullableUnmarshalAndValidation(t *testing.T) {
	var req domain.UpdateWorkspaceLimitsRequest
	require.NoError(t, json.Unmarshal([]byte(`{"max_agents":null,"max_users":5}`), &req))
	assert.True(t, req.MaxAgents.Present)
	assert.Nil(t, req.MaxAgents.Value)
	assert.True(t, req.MaxUsers.Present)
	require.NotNil(t, req.MaxUsers.Value)
	assert.Equal(t, 5, *req.MaxUsers.Value)
	assert.False(t, req.MaxTasks.Present)

	svc := NewQuotaService(newFakeQuotaRepo(), config.QuotaConfig{})
	var bad domain.UpdateWorkspaceLimitsRequest
	require.NoError(t, json.Unmarshal([]byte(`{"max_tasks":-2}`), &bad))
	_, err := svc.UpdateWorkspaceLimits(context.Background(), uuid.New(), bad, "admin_token")
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode())
}

func TestInviteService_AcceptInviteDeltaZeroAndCreateInviteBlockedAtCap(t *testing.T) {
	wsID := uuid.New()
	inviteRepo := &minimalInviteRepo{}
	userRepo := NewMockUserRepository()
	memberRepo := NewMockWorkspaceMemberRepository()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, Name: "Acme", Slug: "acme"}))

	hashSvc := auth.NewService(userRepo, minimalRefreshTokenRepo{}, wsRepo, memberRepo, testAuthJWTSecret)
	_, _, err := hashSvc.Register(context.Background(), "third@example.com", "StrongPass123!", "Third")
	require.NoError(t, err)

	qRepo := newFakeQuotaRepo()
	qRepo.activeMembers[wsID] = 2
	qRepo.pendingInvites[wsID] = 1
	qRepo.knownEmails[wsID] = map[string]bool{"third@example.com": true}
	qSvc := NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxUsersPerWorkspace: 3})

	invSvc := NewInviteService(inviteRepo, userRepo, memberRepo, wsRepo, noopEmailService{}, hashSvc, "https://mesh.example.com")
	invSvc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(qSvc)

	// Fresh 4th email is blocked at 2 active + 1 pending = 3/3.
	_, err = invSvc.CreateInvite(context.Background(), CreateInviteInput{
		WorkspaceID: wsID,
		Email:       "fourth@example.com",
		Role:        domain.RoleMember,
	})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, domain.QuotaResourceUsers, apiErr.Context["resource"])

	// Re-inviting already-pending email is delta 0 -> allowed.
	res, err := invSvc.CreateInvite(context.Background(), CreateInviteInput{
		WorkspaceID: wsID,
		Email:       "third@example.com",
		Role:        domain.RoleMember,
	})
	require.NoError(t, err)

	input := AcceptInviteInput{
		Token:    res.Invite.Token,
		Password: "StrongPass123!",
		Name:     "Third",
	}
	// A pending invite reserves a seat but cannot bypass read-only mode.
	reason := "trial_expired"
	qRepo.wsQuotas[wsID] = &domain.WorkspaceQuota{ReadOnlyMode: true, ReadOnlyReason: &reason}
	_, _, err = invSvc.AcceptInvite(context.Background(), input)
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusForbidden, apiErr.StatusCode())
	assert.Equal(t, apierror.CodeWorkspaceReadOnly, apiErr.ErrorCode)
	assert.Equal(t, reason, apiErr.Context["reason"])
	assert.Nil(t, res.Invite.AcceptedAt)
	user, err := userRepo.GetByEmail(context.Background(), res.Invite.Email)
	require.NoError(t, err)
	member, err := memberRepo.GetByWorkspaceAndUser(context.Background(), wsID, user.ID)
	require.NoError(t, err)
	assert.Nil(t, member)

	// The same invite still converts pending -> active at 3/3 after reopening.
	qRepo.wsQuotas[wsID].ReadOnlyMode = false
	_, _, err = invSvc.AcceptInvite(context.Background(), input)
	require.NoError(t, err)
}

func TestProjectService_UnarchiveBlockedAtActiveLimit(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	projRepo := NewMockProjectRepository()
	proj := &domain.Project{
		ID:          projID,
		WorkspaceID: wsID,
		Name:        "Archived",
		Slug:        "archived",
		IsArchived:  true,
	}
	require.NoError(t, projRepo.Create(context.Background(), proj))

	qRepo := newFakeQuotaRepo()
	qRepo.activeProjects[wsID] = 100
	qRepo.totalProjects[wsID] = 101
	qSvc := NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxProjectsPerWorkspace: 100})

	svc := NewProjectService(projRepo, NewMockTaskStatusRepository(), nil)
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(qSvc)

	err := svc.Unarchive(context.Background(), projID)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, domain.QuotaResourceProjects, apiErr.Context["resource"])
	got, err := projRepo.GetByID(context.Background(), projID)
	require.NoError(t, err)
	assert.True(t, got.IsArchived)

	// Unarchiving an already-active project does not consume another slot.
	proj.IsArchived = false
	require.NoError(t, projRepo.Update(context.Background(), proj))
	require.NoError(t, svc.Unarchive(context.Background(), projID))
}

func TestAgentGrantService_ReactivateExternalGrantBlockedAtLimit(t *testing.T) {
	homeWS := uuid.New()
	guestWS := uuid.New()
	agentID := uuid.New()
	revokedAt := time.Now().Add(-time.Hour)

	agentRepo := NewMockAgentRepository()
	require.NoError(t, agentRepo.Create(context.Background(), &domain.Agent{ID: agentID, WorkspaceID: homeWS, Name: "Bot", Slug: "bot"}))
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: guestWS, Name: "Guest", Slug: "guest"}))
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: homeWS, Name: "Home", Slug: "home"}))

	grantRepo := newFakeGrantRepo()
	grantRepo.grants[grantKey(agentID, guestWS)] = &domain.AgentWorkspaceGrant{
		ID:          uuid.New(),
		AgentID:     agentID,
		WorkspaceID: guestWS,
		Role:        domain.RoleMember,
		RevokedAt:   &revokedAt,
	}
	grantRepo.grants[grantKey(agentID, homeWS)] = &domain.AgentWorkspaceGrant{
		ID:          uuid.New(),
		AgentID:     agentID,
		WorkspaceID: homeWS,
		Role:        domain.RoleMember,
		RevokedAt:   &revokedAt,
	}

	qRepo := newFakeQuotaRepo()
	qRepo.agents[guestWS] = 10
	qRepo.agents[homeWS] = 10
	qSvc := NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxAgentsPerWorkspace: 10})

	svc := NewAgentWorkspaceGrantService(grantRepo, agentRepo, wsRepo, nil)
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(qSvc)

	_, err := svc.InviteAgent(context.Background(), guestWS, agentID, domain.RoleMember, uuid.Nil)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, domain.QuotaResourceAgents, apiErr.Context["resource"])

	// Home-workspace agent is already counted under agents.workspace_id -> delta 0.
	res, err := svc.InviteAgent(context.Background(), homeWS, agentID, domain.RoleMember, uuid.Nil)
	require.NoError(t, err)
	assert.True(t, res.Reactivated)
}

func grantKey(agentID, wsID uuid.UUID) string { return agentID.String() + ":" + wsID.String() }

type fakeGrantRepo struct {
	repository.AgentWorkspaceGrantRepository
	grants map[string]*domain.AgentWorkspaceGrant
}

func newFakeGrantRepo() *fakeGrantRepo {
	return &fakeGrantRepo{grants: map[string]*domain.AgentWorkspaceGrant{}}
}

func (r *fakeGrantRepo) Create(_ context.Context, g *domain.AgentWorkspaceGrant) error {
	r.grants[grantKey(g.AgentID, g.WorkspaceID)] = g
	return nil
}
func (r *fakeGrantRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.AgentWorkspaceGrant, error) {
	for _, g := range r.grants {
		if g.ID == id {
			return g, nil
		}
	}
	return nil, nil
}
func (r *fakeGrantRepo) GetByAgentAndWorkspace(_ context.Context, agentID, wsID uuid.UUID) (*domain.AgentWorkspaceGrant, error) {
	return r.grants[grantKey(agentID, wsID)], nil
}
func (r *fakeGrantRepo) ListByWorkspaceAndPrefix(_ context.Context, _ uuid.UUID, _ string) ([]domain.AgentWorkspaceGrant, error) {
	return nil, nil
}
func (r *fakeGrantRepo) ListActiveByWorkspace(_ context.Context, _ uuid.UUID) ([]domain.AgentWorkspaceGrantWithAgent, error) {
	return nil, nil
}
func (r *fakeGrantRepo) ListActiveByAgent(_ context.Context, _ uuid.UUID) ([]domain.AgentWorkspaceGrantWithWorkspace, error) {
	return nil, nil
}
func (r *fakeGrantRepo) Revoke(_ context.Context, _, _ uuid.UUID) (bool, error) { return false, nil }
func (r *fakeGrantRepo) Reactivate(_ context.Context, id uuid.UUID, role, prefix, hash string, invitedBy *uuid.UUID) error {
	for _, g := range r.grants {
		if g.ID != id {
			continue
		}
		g.Role = role
		g.APIKeyPrefix = prefix
		g.APIKeyHash = hash
		g.InvitedBy = invitedBy
		g.RevokedAt = nil
	}
	return nil
}
func (r *fakeGrantRepo) UpdateRoleWithAudit(context.Context, uuid.UUID, uuid.UUID, string, uuid.UUID, domain.ActorType) (*repository.GrantRoleUpdate, error) {
	return &repository.GrantRoleUpdate{}, nil
}
func (r *fakeGrantRepo) SetAPIKeySHA256(context.Context, uuid.UUID, string, string) error {
	return nil
}
func (r *fakeGrantRepo) IsRevoked(context.Context, uuid.UUID) (bool, error) { return false, nil }

func TestQuotaService_GetWorkspaceLimits_OmitsBillingCustomerID(t *testing.T) {
	repo := newFakeQuotaRepo()
	wsID := uuid.New()
	svc := NewQuotaService(repo, config.QuotaConfig{})

	memberSnap, err := svc.GetWorkspaceLimits(context.Background(), wsID)
	require.NoError(t, err)
	assert.Empty(t, memberSnap.BillingCustomerID)
	assert.Nil(t, memberSnap.ExpiresAt)

	adminSnap, err := svc.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{}, "admin_token")
	require.NoError(t, err)
	assert.Equal(t, "cus_secret_123", adminSnap.BillingCustomerID)
}

func TestProjectService_Unarchive_ReReadsIsArchivedInsideLock(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	projRepo := NewMockProjectRepository()
	proj := &domain.Project{ID: projID, WorkspaceID: wsID, Name: "Archived", Slug: "archived", IsArchived: true}
	require.NoError(t, projRepo.Create(context.Background(), proj))

	// Flip is_archived to false right before the lock callback runs (simulating
	// a concurrent unarchive beating us to the workspace lock).
	baseRepo := newFakeQuotaRepo()
	baseRepo.activeProjects[wsID] = 100
	lockRepo := &hookedLockQuotaRepo{
		fakeQuotaRepo: baseRepo,
		beforeWSLock: func() {
			p := *proj
			p.IsArchived = false
			_ = projRepo.Update(context.Background(), &p)
		},
	}
	svc := NewProjectService(projRepo, NewMockTaskStatusRepository(), nil)
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(NewQuotaService(lockRepo, config.QuotaConfig{DefaultMaxProjectsPerWorkspace: 100}))

	require.NoError(t, svc.Unarchive(context.Background(), projID))
}

type hookedLockQuotaRepo struct {
	*fakeQuotaRepo
	beforeWSLock func()
}

func (h *hookedLockQuotaRepo) RunWithWorkspaceLock(ctx context.Context, wsID uuid.UUID, fn func(context.Context, repository.QuotaTxReader) error) error {
	if h.beforeWSLock != nil {
		h.beforeWSLock()
	}
	return h.fakeQuotaRepo.RunWithWorkspaceLock(ctx, wsID, fn)
}

func TestMemoryService_RememberReChecksExistingAndExtractImportOnlyCountNew(t *testing.T) {
	wsID := uuid.New()
	existingID := uuid.New()
	memRepo := &mockMemoryRepo{}
	var raceFound atomic.Bool
	memRepo.getByKeyFn = func(_ context.Context, _ uuid.UUID, _, _ *uuid.UUID, key string, _ domain.MemoryScope) (*domain.Memory, error) {
		if key == "existing-key" && raceFound.Load() {
			return &domain.Memory{ID: existingID, WorkspaceID: wsID, Key: key, Scope: domain.ScopeWorkspace}, nil
		}
		return nil, nil
	}
	var upserted []string
	memRepo.upsertFn = func(_ context.Context, mem *domain.Memory) error {
		upserted = append(upserted, mem.Key)
		return nil
	}

	baseRepo := newFakeQuotaRepo()
	baseRepo.memories[wsID] = 1
	lockRepo := &hookedLockQuotaRepo{
		fakeQuotaRepo: baseRepo,
		beforeWSLock: func() {
			// Concurrent writer inserted "existing-key" before we took the lock.
			raceFound.Store(true)
		},
	}
	qSvc := NewQuotaService(lockRepo, config.QuotaConfig{DefaultMaxMemoriesPerWorkspace: 1})
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, Name: "Acme", Slug: "acme"}))
	svc := NewMemoryService(memRepo, nil, nil, MemoryWithWorkspaceRepo(wsRepo))
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(qSvc)

	// Remember sees existing=nil outside the lock, then existing!=nil inside the lock -> updates instead of 402!
	res, err := svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "existing-key", Content: "updated", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	assert.Equal(t, "updated", res.Outcome)

	// ExtractFromEvent: existing key allowed at cap, new key rejected with 402.
	require.NoError(t, svc.ExtractFromEvent(context.Background(), &domain.EventBusMessage{
		ID: uuid.New(), WorkspaceID: wsID, Subject: "update",
	}, &domain.MemoryHint{Persist: true, Key: "existing-key", Scope: domain.ScopeWorkspace}))

	err = svc.ExtractFromEvent(context.Background(), &domain.EventBusMessage{
		ID: uuid.New(), WorkspaceID: wsID, Subject: "new-entry",
	}, &domain.MemoryHint{Persist: true, Key: "brand-new", Scope: domain.ScopeWorkspace})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())

	// ImportMemories: existing key imported (count=1), then brand-new key stops with 402.
	yamlDoc := "memories:\n  - key: existing-key\n    content: updated-yaml\n    scope: workspace\n  - key: brand-new\n    content: blocked\n    scope: workspace\n"
	count, err := svc.ImportMemories(context.Background(), wsID, []byte(yamlDoc))
	assert.Equal(t, 1, count)
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, []string{"existing-key", "existing-key", "existing-key"}, upserted)
}

func TestTaskService_CreateSubtask_EnforcesTaskQuota(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	statusID := uuid.New()
	parentID := uuid.New()
	projRepo := NewMockProjectRepository()
	require.NoError(t, projRepo.Create(context.Background(), &domain.Project{ID: projID, WorkspaceID: wsID, Name: "P", Slug: "p"}))
	statusRepo := NewMockTaskStatusRepository()
	require.NoError(t, statusRepo.Create(context.Background(), &domain.TaskStatus{ID: statusID, ProjectID: projID, Name: "Todo", Category: domain.StatusCategoryTodo}))
	taskRepo := NewMockTaskRepository()
	require.NoError(t, taskRepo.Create(context.Background(), &domain.Task{ID: parentID, ProjectID: projID, StatusID: statusID, Title: "Parent", Priority: domain.PriorityMedium}, nil))

	qRepo := newFakeQuotaRepo()
	qRepo.tasks[wsID] = 5
	svc := NewTaskService(taskRepo, statusRepo, NewMockTaskDependencyRepository(), NewMockActivityLogRepository(), WithProjectRepo(projRepo))
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxTasksPerWorkspace: 5}))

	_, err := svc.CreateSubtask(context.Background(), parentID, CreateSubtaskInput{Title: "Child", StatusID: &statusID, Priority: domain.PriorityMedium})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, domain.QuotaResourceTasks, apiErr.Context["resource"])
}

type countingDocStore struct {
	uploads int
}

func (s *countingDocStore) Upload(context.Context, string, io.Reader, int64, string) error {
	s.uploads++
	return nil
}
func (s *countingDocStore) Download(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (s *countingDocStore) Delete(context.Context, string) error { return nil }

func TestDocumentService_Create_PrechecksQuotaBeforeS3Upload(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	projRepo := NewMockProjectRepository()
	require.NoError(t, projRepo.Create(context.Background(), &domain.Project{ID: projID, WorkspaceID: wsID, Name: "P", Slug: "p"}))
	store := &countingDocStore{}
	qRepo := newFakeQuotaRepo()
	qRepo.docs[wsID] = 2

	svc := NewDocumentService(&quotaFakeDocRepo{}, store, projRepo, nil)
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxDocsPerWorkspace: 2}))

	_, err := svc.Create(context.Background(), CreateDocumentInput{
		ProjectID: projID, Title: "Over Quota", Body: "hello", CreatedBy: uuid.New(), CreatedByType: domain.ActorTypeUser,
	})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, 0, store.uploads)
}

type quotaFakeDocRepo struct {
	repository.DocumentRepository
	created int
	copies  int
}

func (r *quotaFakeDocRepo) Create(context.Context, *domain.Document) error {
	r.created++
	return nil
}
func (r *quotaFakeDocRepo) CreateExternalCopy(context.Context, *domain.Document) error {
	r.copies++
	return nil
}

func TestTeamRelayMountService_QuotaEnforcedOnFolderAndCopy(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	projRepo := NewMockProjectRepository()
	require.NoError(t, projRepo.Create(context.Background(), &domain.Project{ID: projID, WorkspaceID: wsID, Name: "P", Slug: "p"}))
	docRepo := &quotaFakeDocRepo{}
	store := &countingDocStore{}
	qRepo := newFakeQuotaRepo()
	qRepo.docs[wsID] = 1
	qSvc := NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxDocsPerWorkspace: 1})

	svc := NewTeamRelayMountService(docRepo, store, nil, nil, WithRelayURLResolver(nil, projRepo)).(*teamRelayMountService)
	svc.SetQuotaService(qSvc)

	_, err := svc.createFolderPlaceholder(context.Background(), projID, nil, "docs", "Docs")
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, 0, store.uploads)
	assert.Equal(t, 0, docRepo.created)

	err = svc.createCopyDocument(context.Background(), projID, nil, "README.md", teamrelay.SyncIndexEntry{Path: "README.md"}, &relaySettings{}, nil)
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode())
	assert.Equal(t, 0, store.uploads)
	assert.Equal(t, 0, docRepo.copies)
}

func TestInviteService_AcceptInvite_RevokedOrExpiredReturns400(t *testing.T) {
	wsID := uuid.New()
	inviteRepo := &conditionalMinimalInviteRepo{
		invite: &domain.WorkspaceInvite{
			ID: uuid.New(), WorkspaceID: wsID, Email: "late@example.com", Role: domain.RoleMember,
			Token: "tok-1", ExpiresAt: time.Now().Add(time.Hour),
		},
		acceptErr: apierror.BadRequest("invite is invalid or has expired"),
	}
	userRepo := NewMockUserRepository()
	memberRepo := NewMockWorkspaceMemberRepository()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, Name: "Acme", Slug: "acme"}))
	authSvc := auth.NewService(userRepo, minimalRefreshTokenRepo{}, wsRepo, memberRepo, testAuthJWTSecret)
	qSvc := NewQuotaService(newFakeQuotaRepo(), config.QuotaConfig{DefaultMaxUsersPerWorkspace: 3})
	invSvc := NewInviteService(inviteRepo, userRepo, memberRepo, wsRepo, noopEmailService{}, authSvc, "https://mesh.example.com")
	invSvc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(qSvc)

	_, _, err := invSvc.AcceptInvite(context.Background(), AcceptInviteInput{
		Token: "tok-1", Password: "StrongPass123!", Name: "Late",
	})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode())
	u, _ := userRepo.GetByEmail(context.Background(), "late@example.com")
	assert.Nil(t, u, "user must not be created when conditional invite Accept fails")
}

type conditionalMinimalInviteRepo struct {
	invite    *domain.WorkspaceInvite
	acceptErr error
}

func (r *conditionalMinimalInviteRepo) Create(context.Context, *domain.WorkspaceInvite) error {
	return nil
}
func (r *conditionalMinimalInviteRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.WorkspaceInvite, error) {
	if r.invite != nil && r.invite.ID == id {
		return r.invite, nil
	}
	return nil, nil
}
func (r *conditionalMinimalInviteRepo) GetByToken(_ context.Context, tok string) (*domain.WorkspaceInvite, error) {
	if r.invite != nil && r.invite.Token == tok {
		return r.invite, nil
	}
	return nil, nil
}
func (r *conditionalMinimalInviteRepo) ListByWorkspace(context.Context, uuid.UUID) ([]domain.WorkspaceInvite, error) {
	return nil, nil
}
func (r *conditionalMinimalInviteRepo) Accept(context.Context, uuid.UUID) error { return r.acceptErr }
func (r *conditionalMinimalInviteRepo) Delete(context.Context, uuid.UUID) error { return nil }
func (r *conditionalMinimalInviteRepo) DeleteExpired(context.Context) (int64, error) {
	return 0, nil
}

func TestQuotaService_HelpersPoliciesAndAllResourceBranches(t *testing.T) {
	assert.False(t, IsInstanceAdmin(context.TODO()))
	assert.Equal(t, 0, effectiveLimitInt(intP(-1), 5))
	assert.Equal(t, 0, effectiveLimitInt(nil, -1))
	assert.Equal(t, int64(0), effectiveLimitInt64(int64P(-1), 5))
	assert.Equal(t, int64(0), effectiveLimitInt64(nil, -1))
	assert.Equal(t, int64(7), effectiveLimitInt64(int64P(7), 5))
	assert.Nil(t, intPtrIfPositive(0))
	require.NotNil(t, intPtrIfPositive(4))
	assert.Equal(t, 4, *intPtrIfPositive(4))
	assert.Nil(t, int64PtrIfPositive(0))
	require.NotNil(t, int64PtrIfPositive(8))
	assert.Equal(t, int64(8), *int64PtrIfPositive(8))

	repo := newFakeQuotaRepo()
	wsID := uuid.New()
	ownerID := uuid.New()
	taskID := uuid.New()
	repo.taskWS[taskID] = wsID
	repo.wsPlans[wsID] = "starter"
	svc := NewQuotaService(repo, config.QuotaConfig{
		AllowWorkspaceCreate:                true,
		AllowWorkspaceDelete:                false,
		DefaultMaxUsersPerWorkspace:         2,
		DefaultMaxAgentsPerWorkspace:        2,
		DefaultMaxProjectsPerWorkspace:      2,
		DefaultMaxTotalProjectsPerWorkspace: 3,
		DefaultMaxStorageBytes:              100,
		DefaultMaxTasksPerWorkspace:         2,
		DefaultMaxDocsPerWorkspace:          2,
		DefaultMaxMemoriesPerWorkspace:      2,
	})
	assert.True(t, svc.AllowWorkspaceCreate())
	assert.False(t, svc.AllowWorkspaceDelete())

	// WithAddUserQuota: empty email, existing email, cap exceeded, repo errors.
	repo.activeMembers[wsID] = 2
	repo.knownEmails[wsID] = map[string]bool{"known@example.com": true}
	require.NoError(t, svc.WithAddUserQuota(context.Background(), wsID, "known@example.com", func(context.Context) error { return nil }))
	err := svc.WithAddUserQuota(context.Background(), wsID, "", func(context.Context) error { return nil })
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceUsers, apiErr.Context["resource"])
	repo.wsQuotas[wsID] = &domain.WorkspaceQuota{
		WorkspaceID:      wsID,
		MaxUsers:         intP(5),
		MaxAgents:        intP(5),
		MaxProjects:      intP(5),
		MaxTotalProjects: intP(5),
		MaxStorageBytes:  int64P(500),
		MaxTasks:         intP(5),
		MaxDocs:          intP(5),
		MaxMemories:      intP(5),
	}
	require.NoError(t, svc.WithAddUserQuota(context.Background(), wsID, "new@example.com", func(context.Context) error { return nil }))

	// WithAddAgentQuota: alreadyCounted skips lock/check; override applies.
	require.NoError(t, svc.WithAddAgentQuota(context.Background(), wsID, true, func(context.Context) error { return nil }))
	require.NoError(t, svc.WithAddAgentQuota(context.Background(), wsID, false, func(context.Context) error { return nil }))

	// WithCreateProjectQuota: active cap, total cap, archived bypasses active cap.
	repo.wsQuotas[wsID] = nil
	repo.activeProjects[wsID] = 2
	repo.totalProjects[wsID] = 2
	err = svc.WithCreateProjectQuota(context.Background(), wsID, false, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceProjects, apiErr.Context["resource"])
	require.NoError(t, svc.WithCreateProjectQuota(context.Background(), wsID, true, func(context.Context) error { return nil }))
	repo.totalProjects[wsID] = 3
	err = svc.WithCreateProjectQuota(context.Background(), wsID, true, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceTotalProjects, apiErr.Context["resource"])

	// WithUnarchiveProjectQuota direct call + shouldCheck error.
	err = svc.WithUnarchiveProjectQuota(context.Background(), wsID, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceProjects, apiErr.Context["resource"])
	sentinel := errors.New("check fail")
	err = svc.WithUnarchiveProjectQuotaIf(context.Background(), wsID, func(context.Context) (bool, error) { return false, sentinel }, func(context.Context) error { return nil })
	assert.ErrorIs(t, err, sentinel)

	// Storage precheck + task resolve error.
	repo.storageBytes[wsID] = 90
	require.NoError(t, svc.CheckStorageQuotaPrecheck(context.Background(), wsID, 10))
	err = svc.CheckStorageQuotaPrecheck(context.Background(), wsID, 11)
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceStorageBytes, apiErr.Context["resource"])
	err = svc.WithStorageQuotaForTask(context.Background(), uuid.New(), 1, func(context.Context) error { return nil })
	assert.Error(t, err)

	// Tasks, docs, memories quotas & prechecks.
	repo.tasks[wsID] = 2
	repo.docs[wsID] = 2
	repo.memories[wsID] = 2
	err = svc.WithCreateTaskQuota(context.Background(), wsID, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceTasks, apiErr.Context["resource"])
	err = svc.WithCreateDocQuota(context.Background(), wsID, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceDocs, apiErr.Context["resource"])
	err = svc.CheckDocQuotaPrecheck(context.Background(), wsID)
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceDocs, apiErr.Context["resource"])
	err = svc.WithCreateMemoryQuota(context.Background(), wsID, func(context.Context) error { return nil })
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, domain.QuotaResourceMemories, apiErr.Context["resource"])
	err = svc.WithMemoryWriteQuota(context.Background(), wsID, func(context.Context) (bool, error) { return false, sentinel }, func(context.Context) error { return nil })
	assert.ErrorIs(t, err, sentinel)

	// Override branches on docs/memories/storage precheck and tasks/docs/memoriesSnapshot.
	repo.wsQuotas[wsID] = &domain.WorkspaceQuota{
		WorkspaceID:      wsID,
		MaxUsers:         intP(5),
		MaxAgents:        intP(5),
		MaxProjects:      intP(5),
		MaxTotalProjects: intP(5),
		MaxStorageBytes:  int64P(500),
		MaxTasks:         intP(5),
		MaxDocs:          intP(5),
		MaxMemories:      intP(5),
	}
	require.NoError(t, svc.WithCreateProjectQuota(context.Background(), wsID, false, func(context.Context) error { return nil }))
	require.NoError(t, svc.WithUnarchiveProjectQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	require.NoError(t, svc.CheckStorageQuotaPrecheck(context.Background(), wsID, 100))
	require.NoError(t, svc.WithCreateTaskQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	require.NoError(t, svc.WithCreateDocQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	require.NoError(t, svc.CheckDocQuotaPrecheck(context.Background(), wsID))
	require.NoError(t, svc.WithCreateMemoryQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	snap, err := svc.GetWorkspaceLimits(context.Background(), wsID)
	require.NoError(t, err)
	require.NotNil(t, snap.Limits.MaxUsers)
	assert.Equal(t, 5, *snap.Limits.MaxUsers)

	// validateUpdateLimitsRequest: negative storage, long strings, actorLabel truncation.
	longReason := strings.Repeat("r", 65)
	longPlan := strings.Repeat("p", 51)
	longCust := strings.Repeat("c", 101)
	_, err = svc.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{
		MaxStorageBytes:   domain.OptionalNullable[int64]{Present: true, Value: int64P(-1)},
		ReadOnlyReason:    domain.OptionalNullable[string]{Present: true, Value: &longReason},
		BillingPlanID:     domain.OptionalNullable[string]{Present: true, Value: &longPlan},
		BillingCustomerID: domain.OptionalNullable[string]{Present: true, Value: &longCust},
	}, "tok")
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode())

	_, err = svc.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{}, strings.Repeat("a", 140))
	require.NoError(t, err)
	assert.Len(t, repo.lastActor, 128)

	// Pass-through methods.
	_, _, err = svc.ListAdminWorkspaces(context.Background(), domain.AdminWorkspaceFilter{})
	require.NoError(t, err)
	_, err = svc.GetReadOnlyState(context.Background(), wsID)
	require.NoError(t, err)
	require.NoError(t, svc.TouchLastActivity(context.Background(), wsID))

	// Error propagation from repo hooks.
	for _, op := range []string{
		"GetUserQuota", "CountOwnedWorkspaces", "GetWorkspacePlanAndQuota",
		"CountWorkspaceUsers", "HasMemberOrPendingInvite", "CountWorkspaceAgents",
		"CountWorkspaceProjects", "SumWorkspaceStorageBytes", "CountWorkspaceTasks",
		"CountWorkspaceDocs", "CountWorkspaceMemories", "GetWorkspaceSnapshot",
		"UpdateWorkspaceLimits",
	} {
		repo.errOn = op
		switch op {
		case "GetUserQuota", "CountOwnedWorkspaces":
			svc2 := NewQuotaService(repo, config.QuotaConfig{AllowWorkspaceCreate: true, MaxOwnedWorkspacesPerUser: 1})
			err = svc2.WithCreateWorkspaceQuota(context.Background(), ownerID, func(context.Context) error { return nil })
		case "GetWorkspacePlanAndQuota", "CountWorkspaceUsers", "HasMemberOrPendingInvite":
			repo.wsQuotas[wsID] = nil
			err = svc.WithAddUserQuota(context.Background(), wsID, "x@example.com", func(context.Context) error { return nil })
		case "CountWorkspaceAgents":
			err = svc.WithAddAgentQuota(context.Background(), wsID, false, func(context.Context) error { return nil })
		case "CountWorkspaceProjects":
			err = svc.WithCreateProjectQuota(context.Background(), wsID, false, func(context.Context) error { return nil })
		case "SumWorkspaceStorageBytes":
			err = svc.WithStorageQuotaForWorkspace(context.Background(), wsID, 1, func(context.Context) error { return nil })
		case "CountWorkspaceTasks":
			err = svc.WithCreateTaskQuota(context.Background(), wsID, func(context.Context) error { return nil })
		case "CountWorkspaceDocs":
			err = svc.WithCreateDocQuota(context.Background(), wsID, func(context.Context) error { return nil })
		case "CountWorkspaceMemories":
			err = svc.WithCreateMemoryQuota(context.Background(), wsID, func(context.Context) error { return nil })
		case "GetWorkspaceSnapshot":
			err = svc.CheckStorageQuotaPrecheck(context.Background(), wsID, 1)
		case "UpdateWorkspaceLimits":
			_, err = svc.UpdateWorkspaceLimits(context.Background(), wsID, domain.UpdateWorkspaceLimitsRequest{}, "tok")
		}
		assert.ErrorContains(t, err, "boom:"+op)
	}
	repo.errOn = ""
	repo.errOn = "GetWorkspacePlanAndQuota"
	assert.Error(t, svc.WithAddAgentQuota(context.Background(), wsID, false, func(context.Context) error { return nil }))
	assert.Error(t, svc.WithCreateProjectQuota(context.Background(), wsID, false, func(context.Context) error { return nil }))
	assert.Error(t, svc.WithUnarchiveProjectQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	assert.Error(t, svc.WithStorageQuotaForWorkspace(context.Background(), wsID, 1, func(context.Context) error { return nil }))
	assert.Error(t, svc.WithCreateTaskQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	assert.Error(t, svc.WithCreateDocQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	assert.Error(t, svc.WithCreateMemoryQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	repo.errOn = "CountWorkspaceProjects"
	assert.Error(t, svc.WithUnarchiveProjectQuota(context.Background(), wsID, func(context.Context) error { return nil }))
	repo.errOn = "GetWorkspaceSnapshot"
	assert.Error(t, svc.CheckDocQuotaPrecheck(context.Background(), wsID))
}

func TestMemoryService_QuotaErrorAndArchivedPaths(t *testing.T) {
	wsID := uuid.New()
	archID := uuid.New()
	sentinel := errors.New("db down")
	memRepo := &mockMemoryRepo{}
	qRepo := newFakeQuotaRepo()
	qSvc := NewQuotaService(qRepo, config.QuotaConfig{DefaultMaxMemoriesPerWorkspace: 10})
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, Name: "Acme", Slug: "acme"}))
	svc := NewMemoryService(memRepo, nil, nil, MemoryWithWorkspaceRepo(wsRepo))
	svc.(interface{ SetQuotaService(QuotaService) }).SetQuotaService(qSvc)

	// Remember hits hand-archived record inside lock -> updates archived memory.
	memRepo.getByKeyFn = func(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, string, domain.MemoryScope) (*domain.Memory, error) {
		return nil, nil
	}
	memRepo.getHandArchivedByKeyFn = func(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, string, domain.MemoryScope) (*domain.Memory, error) {
		return &domain.Memory{ID: archID, WorkspaceID: wsID, Key: "arch", Scope: domain.ScopeWorkspace, Archived: true}, nil
	}
	res, err := svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "arch", Content: "revived", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	assert.Equal(t, "updated", res.Outcome)

	// Remember creates new key when neither active nor archived exists.
	memRepo.getHandArchivedByKeyFn = func(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, string, domain.MemoryScope) (*domain.Memory, error) {
		return nil, nil
	}
	res, err = svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "fresh", Content: "hello", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	assert.Equal(t, "created", res.Outcome)

	// Remember wraps generic upsert error and preserves version conflict / api errors.
	memRepo.upsertFn = func(context.Context, *domain.Memory) error { return sentinel }
	_, err = svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "fresh", Content: "hello", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	assert.ErrorContains(t, err, "memory remember: upsert")

	conflict := &domain.MemoryVersionConflictError{Expected: 1, Actual: 2}
	memRepo.upsertFn = func(context.Context, *domain.Memory) error { return conflict }
	_, err = svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "fresh", Content: "hello", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	assert.ErrorIs(t, err, conflict)

	// ExtractFromEvent and ImportMemories: lookup & non-quota upsert errors.
	memRepo.upsertFn = func(context.Context, *domain.Memory) error { return sentinel }
	err = svc.ExtractFromEvent(context.Background(), &domain.EventBusMessage{
		ID: uuid.New(), WorkspaceID: wsID, Subject: "evt",
	}, &domain.MemoryHint{Persist: true, Key: "evt-key", Scope: domain.ScopeWorkspace})
	assert.ErrorContains(t, err, "memory extract from event: upsert")

	yamlDoc := "memories:\n  - key: bad-upsert\n    content: x\n    scope: workspace\n"
	count, err := svc.ImportMemories(context.Background(), wsID, []byte(yamlDoc))
	assert.NoError(t, err)
	assert.Equal(t, 0, count)

	memRepo.getByKeyFn = func(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, string, domain.MemoryScope) (*domain.Memory, error) {
		return nil, sentinel
	}
	_, err = svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "err-key", Content: "x", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	assert.ErrorContains(t, err, "lookup existing")

	err = svc.ExtractFromEvent(context.Background(), &domain.EventBusMessage{
		ID: uuid.New(), WorkspaceID: wsID, Subject: "evt",
	}, &domain.MemoryHint{Persist: true, Key: "err-key", Scope: domain.ScopeWorkspace})
	assert.ErrorContains(t, err, "lookup existing")

	count, err = svc.ImportMemories(context.Background(), wsID, []byte(yamlDoc))
	assert.NoError(t, err)
	assert.Equal(t, 0, count)

	// Hand-archived lookup error in Remember.
	memRepo.getByKeyFn = func(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, string, domain.MemoryScope) (*domain.Memory, error) {
		return nil, nil
	}
	memRepo.getHandArchivedByKeyFn = func(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, string, domain.MemoryScope) (*domain.Memory, error) {
		return nil, sentinel
	}
	_, err = svc.Remember(context.Background(), &domain.Memory{
		WorkspaceID: wsID, Key: "err-arch", Content: "x", Scope: domain.ScopeWorkspace,
	}, domain.MemoryWriteIntent{})
	assert.ErrorContains(t, err, "lookup archived")
}
