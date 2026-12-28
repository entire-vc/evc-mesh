package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	pgRepo "github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// ---------------------------------------------------------------------------
// MockWorkspaceRepository
// ---------------------------------------------------------------------------

type MockWorkspaceRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.Workspace
	memberships map[uuid.UUID]map[uuid.UUID]bool // workspaceID -> set of userIDs
	errToReturn error
}

func NewMockWorkspaceRepository() *MockWorkspaceRepository {
	return &MockWorkspaceRepository{
		items:       make(map[uuid.UUID]*domain.Workspace),
		memberships: make(map[uuid.UUID]map[uuid.UUID]bool),
	}
}

// AddMember records a workspace_members row for ListForUser.
func (m *MockWorkspaceRepository) AddMember(workspaceID, userID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.memberships[workspaceID] == nil {
		m.memberships[workspaceID] = make(map[uuid.UUID]bool)
	}
	m.memberships[workspaceID][userID] = true
}

// RemoveMember drops a workspace_members row.
func (m *MockWorkspaceRepository) RemoveMember(workspaceID, userID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.memberships[workspaceID], userID)
}

func (m *MockWorkspaceRepository) Create(_ context.Context, ws *domain.Workspace) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[ws.ID] = ws
	return nil
}

func (m *MockWorkspaceRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Workspace, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	ws, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	return ws, nil
}

func (m *MockWorkspaceRepository) GetBySlug(_ context.Context, slug string) (*domain.Workspace, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ws := range m.items {
		if ws.Slug == slug {
			return ws, nil
		}
	}
	return nil, nil
}

func (m *MockWorkspaceRepository) Update(_ context.Context, ws *domain.Workspace) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[ws.ID] = ws
	return nil
}

func (m *MockWorkspaceRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockWorkspaceRepository) ListByOwner(_ context.Context, ownerID uuid.UUID) ([]domain.Workspace, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Workspace
	for _, ws := range m.items {
		if ws.OwnerID == ownerID {
			result = append(result, *ws)
		}
	}
	return result, nil
}

// ListForUser mirrors the SQL predicate: owner OR member, de-duplicated,
// ordered by created_at then id.
func (m *MockWorkspaceRepository) ListForUser(_ context.Context, userID uuid.UUID) ([]domain.Workspace, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Workspace
	for id, ws := range m.items {
		if ws.OwnerID == userID || m.memberships[id][userID] {
			result = append(result, *ws)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].CreatedAt.Before(result[j].CreatedAt)
		}
		return result[i].ID.String() < result[j].ID.String()
	})
	return result, nil
}

// ---------------------------------------------------------------------------
// MockProjectRepository
// ---------------------------------------------------------------------------

type MockProjectRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.Project
	errToReturn error
	// defaultWorkspace makes an unseeded project id resolve to one tenant instead
	// of to "no such project". Most service tests never create a project row and
	// only care that SOME workspace exists behind the id; the assignee tenancy
	// guard, which refuses when it cannot resolve one, would otherwise fail all of
	// them for a reason none of them are about. A test that needs a SECOND tenant
	// seeds a real project with its own workspace_id, and a test that needs "the
	// project is missing" leaves this unset.
	defaultWorkspace uuid.UUID
}

// WithDefaultWorkspace declares the tenant that unseeded project ids belong to.
func (m *MockProjectRepository) WithDefaultWorkspace(wsID uuid.UUID) *MockProjectRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultWorkspace = wsID
	return m
}

func NewMockProjectRepository() *MockProjectRepository {
	// NOT single-tenant by default: several tests depend on an unseeded id
	// resolving to "no such project" (TestMoveToProject_WithoutProjectRepoFailsClosed,
	// TestProjectService_GetByID). Opt in with WithDefaultWorkspace where a test
	// needs every id to resolve.
	return &MockProjectRepository{items: make(map[uuid.UUID]*domain.Project)}
}

func (m *MockProjectRepository) Create(_ context.Context, p *domain.Project) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[p.ID] = p
	return nil
}

func (m *MockProjectRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Project, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.items[id]
	if !ok {
		if m.defaultWorkspace != uuid.Nil {
			return &domain.Project{ID: id, WorkspaceID: m.defaultWorkspace}, nil
		}
		return nil, nil
	}
	// A project seeded without a workspace_id belongs to the default tenant, the
	// same rule MockAgentRepository applies to agents — otherwise the two mocks
	// disagree about who the default tenant is and every seeded project looks
	// foreign to every unseeded agent.
	if p.WorkspaceID == uuid.Nil && m.defaultWorkspace != uuid.Nil {
		clone := *p
		clone.WorkspaceID = m.defaultWorkspace
		return &clone, nil
	}
	return p, nil
}

func (m *MockProjectRepository) GetBySlug(_ context.Context, workspaceID uuid.UUID, slug string) (*domain.Project, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.items {
		if p.WorkspaceID == workspaceID && p.Slug == slug {
			return p, nil
		}
	}
	return nil, nil
}

func (m *MockProjectRepository) Update(_ context.Context, p *domain.Project) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[p.ID] = p
	return nil
}

func (m *MockProjectRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockProjectRepository) List(_ context.Context, workspaceID uuid.UUID, _ repository.ProjectFilter, pg pagination.Params) (*pagination.Page[domain.Project], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.Project
	for _, p := range m.items {
		if p.WorkspaceID == workspaceID {
			all = append(all, *p)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

// ---------------------------------------------------------------------------
// MockTaskRepository
// ---------------------------------------------------------------------------

type MockTaskRepository struct {
	// runtimeRaw is the tasks.runtime_state column per task (see SetRuntimeState).
	runtimeRaw map[uuid.UUID][]byte
	// LastListByAssigneeWorkspace records the workspace argument of the most recent
	// ListByAssignee call, so a caller can be checked for scoping its own feed read.
	LastListByAssigneeWorkspace uuid.UUID
	// LastListByAssigneeFilter records the filter argument of the most recent
	// ListByAssignee call, so a caller can be checked for pushing its narrowing
	// down to the repository instead of doing it in Go afterwards.
	LastListByAssigneeFilter repository.AssigneeTaskFilter
	// LastCreateActivity records the activity entry passed to the most recent
	// Create call, so a test can assert task_service built the right task.created
	// payload without needing a real Postgres transaction (see TaskRepo.Create's
	// atomicity contract).
	LastCreateActivity *domain.ActivityLog
	// lastTaskQuery records the query of the most recent QueryTasks call.
	lastTaskQuery *repository.TaskQuery
	mu            sync.RWMutex
	items         map[uuid.UUID]*domain.Task
	// gateSource is tasks.human_gate_source: written by ArmHumanGate, dropped by
	// SetHumanGate. Absent = not recorded.
	gateSource map[uuid.UUID]domain.ArmHumanGateSource
	// gateSourceComment is tasks.human_gate_source_comment_id, kept and dropped with
	// gateSource.
	gateSourceComment map[uuid.UUID]uuid.UUID
	errToReturn       error
	// getByIDErr fails ONLY GetByID, leaving every other method working. Added
	// 2026-09-09 because errToReturn fails them all, so a test that
	// sets it and then asserts "the write was refused" passes whether the guard
	// under test exists or not — it was measured passing at origin/main, where
	// the guard does not exist at all. Same shape as MockCommentRepository's
	// listByTaskErr, and for the same reason.
	getByIDErr error
	// getByIDErrFor fails GetByID for SPECIFIC ids only — every other lookup,
	// including other tasks in the same call chain, still serves from the
	// map. A follow-up delivery reads the source card AND the root card
	// through the same method; an outage of one row is the shape that tells
	// those two reads apart (blanket getByIDErr cannot).
	getByIDErrFor map[uuid.UUID]error
	// getByIDMisses makes GetByID answer (nil, nil) for the first N calls on
	// a given ID, then serve the stored task — the "winner's claim row is
	// visible but its card is not yet" window of an internal ticket. Set via
	// DeferGetByID; a test that never calls it gets the plain map read.
	getByIDMisses map[uuid.UUID]int
	// onGetByID, when set, is consulted on EVERY GetByID with its 1-based
	// call number and may fail that one call — a scripted MIXED sequence
	// (empty success, then failure) rather than an all-or-nothing outage.
	// waitForRootCard's last-attempt rule is exactly about that shape: an
	// error map keyed by id cannot say "call 1 fine, call 3 broken".
	onGetByID    func(call int, id uuid.UUID) error
	getByIDCalls int
	// statusCategoryOf, if set, resolves a status ID to its category — used by
	// FindDueBacklogTasks to emulate the real query's join against
	// task_statuses without this mock needing a direct dependency on
	// MockTaskStatusRepository. Tests wire it via WithStatusCategoryLookup.
	statusCategoryOf func(statusID uuid.UUID) domain.StatusCategory
}

func NewMockTaskRepository() *MockTaskRepository {
	return &MockTaskRepository{items: make(map[uuid.UUID]*domain.Task)}
}

// WithStatusCategoryLookup wires a status-category resolver (typically backed by a
// MockTaskStatusRepository seeded in the same test) so status-category-filtered
// mock queries (e.g. FindDueBacklogTasks) behave like the real SQL join.
func (m *MockTaskRepository) WithStatusCategoryLookup(statusRepo *MockTaskStatusRepository) *MockTaskRepository {
	m.statusCategoryOf = func(statusID uuid.UUID) domain.StatusCategory {
		statusRepo.mu.RLock()
		defer statusRepo.mu.RUnlock()
		if s, ok := statusRepo.items[statusID]; ok {
			return s.Category
		}
		return ""
	}
	return m
}

func (m *MockTaskRepository) Create(_ context.Context, t *domain.Task, activity *domain.ActivityLog) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[t.ID] = t
	m.LastCreateActivity = activity
	return nil
}

func (m *MockTaskRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Task, error) {
	m.mu.Lock()
	m.getByIDCalls++
	call := m.getByIDCalls
	hook := m.onGetByID
	m.mu.Unlock()
	if hook != nil {
		if err := hook(call, id); err != nil {
			return nil, err
		}
	}
	if m.getByIDErr != nil {
		return nil, m.getByIDErr
	}
	if e, ok := m.getByIDErrFor[id]; ok {
		return nil, e
	}
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	if m.getByIDMisses[id] > 0 {
		m.getByIDMisses[id]--
		m.mu.Unlock()
		return nil, nil
	}
	// Write lock, not RLock: the resolve below mutates the shared *Task, so two
	// concurrent readers under RLock race on t.RuntimeState.
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	// Resolve in place (pointer identity is relied on elsewhere), like the real
	// repo's toDomain does on every read.
	t.RuntimeState = domain.ResolveRuntimeState(m.runtimeRaw[id], t, time.Now().UTC())
	return t, nil
}

// DeferGetByID scripts the not-yet-visible window: the next misses lookups of
// id return (nil, nil) even though the task is (or will be) in items.
func (m *MockTaskRepository) DeferGetByID(id uuid.UUID, misses int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getByIDMisses == nil {
		m.getByIDMisses = make(map[uuid.UUID]int)
	}
	m.getByIDMisses[id] = misses
}

func (m *MockTaskRepository) Update(_ context.Context, t *domain.Task) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[t.ID] = t
	return nil
}

func (m *MockTaskRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockTaskRepository) List(_ context.Context, projectID uuid.UUID, _ repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.Task
	for _, t := range m.items {
		if t.ProjectID == projectID {
			all = append(all, *t)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

// ListByAssignee records the workspace it was scoped with so a caller can be
// checked for passing one, and otherwise filters on the assignee alone: this mock
// holds no project->workspace mapping, so it CANNOT prove the predicate reaches
// SQL. That proof lives in the integration test against a real database
// (TestCrossWorkspaceAssignee_*); asserting scoping here would only assert that
// the mock filters, which is not the claim.
func (m *MockTaskRepository) ListByAssignee(_ context.Context, workspaceID, assigneeID uuid.UUID, assigneeType domain.AssigneeType, filter repository.AssigneeTaskFilter) ([]domain.Task, int, error) {
	if m.errToReturn != nil {
		return nil, 0, m.errToReturn
	}
	m.mu.Lock()
	m.LastListByAssigneeFilter = filter
	m.mu.Unlock()
	m.mu.Lock()
	m.LastListByAssigneeWorkspace = workspaceID
	m.mu.Unlock()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Task
	for _, t := range m.items {
		if t.AssigneeID != nil && *t.AssigneeID == assigneeID && t.AssigneeType == assigneeType {
			if filter.StatusCategory != nil && m.statusCategoryOf != nil &&
				m.statusCategoryOf(t.StatusID) != *filter.StatusCategory {
				continue
			}
			result = append(result, *t)
		}
	}
	total := len(result)
	if filter.Limit > 0 && len(result) > filter.Limit {
		result = result[:filter.Limit]
	}
	return result, total, nil
}

func (m *MockTaskRepository) ListByUserActive(_ context.Context, _, _ uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	return pagination.NewPage([]domain.Task{}, 0, pg), nil
}

func (m *MockTaskRepository) ListSubtasks(_ context.Context, parentTaskID uuid.UUID) ([]domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Task
	for _, t := range m.items {
		if t.ParentTaskID != nil && *t.ParentTaskID == parentTaskID {
			result = append(result, *t)
		}
	}
	return result, nil
}

func (m *MockTaskRepository) CountByStatus(_ context.Context, projectID uuid.UUID) (map[uuid.UUID]int, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	counts := make(map[uuid.UUID]int)
	for _, t := range m.items {
		if t.ProjectID == projectID {
			counts[t.StatusID]++
		}
	}
	return counts, nil
}

func (m *MockTaskRepository) CountByStatusCategory(_ context.Context, _ uuid.UUID) (map[domain.StatusCategory]int, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	return map[domain.StatusCategory]int{}, nil
}

func (m *MockTaskRepository) QueryTasks(_ context.Context, q repository.TaskQuery, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	m.lastTaskQuery = &q
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	return pagination.NewPage([]domain.Task{}, 0, pg), nil
}

func (m *MockTaskRepository) ListByStatusCategory(_ context.Context, _ uuid.UUID, _ domain.StatusCategory, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	return pagination.NewPage([]domain.Task{}, 0, pg), nil
}

// ListAllBacklogTasks mirrors FindDueBacklogTasks's category-filter pattern
// (via the wired statusCategoryOf resolver) but without the due_date/label narrowing —
// every task currently sitting in a backlog-category status.
func (m *MockTaskRepository) ListAllBacklogTasks(_ context.Context) ([]domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Task
	for _, t := range m.items {
		if m.statusCategoryOf == nil || m.statusCategoryOf(t.StatusID) != domain.StatusCategoryBacklog {
			continue
		}
		out = append(out, *t)
	}
	return out, nil
}

func (m *MockTaskRepository) AtomicCheckout(_ context.Context, taskID, agentID, token uuid.UUID, expiresAt time.Time) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[taskID]
	if !ok {
		return nil
	}
	if t.CheckedOutBy != nil && *t.CheckedOutBy != agentID {
		if t.CheckoutExpires == nil || t.CheckoutExpires.After(timeNow()) {
			return pgRepo.ErrCheckoutConflict
		}
	}
	now := timeNow()
	if t.CheckedOutBy == nil || *t.CheckedOutBy != agentID {
		t.CheckoutAcquiredAt = &now
	}
	t.CheckedOutBy = &agentID
	t.CheckoutToken = &token
	t.CheckoutExpires = &expiresAt
	return nil
}

func (m *MockTaskRepository) ReleaseCheckout(_ context.Context, taskID, _ uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[taskID]
	if !ok {
		return nil
	}
	t.CheckedOutBy = nil
	t.CheckoutToken = nil
	t.CheckoutExpires = nil
	t.CheckoutAcquiredAt = nil
	return nil
}

func (m *MockTaskRepository) ExtendCheckout(_ context.Context, taskID, _ uuid.UUID, newExpires time.Time) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[taskID]
	if !ok {
		return nil
	}
	t.CheckoutExpires = &newExpires
	return nil
}

// ExtendCheckoutsOnHeartbeat is a simplified stand-in for the real per-project
// gated query in postgres/task_repo.go: it extends every live checkout owned
// by agentID unconditionally (the mock has no project_rules to consult), by a
// fixed 30-minute window. Good enough for testing the service-layer caller's
// plumbing (agentService.Heartbeat / taskService.ExtendCheckoutsOnHeartbeat);
// the actual per-project flag gating is covered by a real-Postgres
// integration test instead, since a mock cannot meaningfully fake a
// cross-table JSONB config read.
func (m *MockTaskRepository) ExtendCheckoutsOnHeartbeat(_ context.Context, agentID uuid.UUID) (int64, error) {
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var count int64
	newExpires := timeNow().Add(30 * time.Minute)
	for _, t := range m.items {
		if t.CheckedOutBy != nil && *t.CheckedOutBy == agentID && t.CheckoutExpires != nil {
			t.CheckoutExpires = &newExpires
			count++
		}
	}
	return count, nil
}

func (m *MockTaskRepository) ForceReleaseCheckout(_ context.Context, taskID uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[taskID]
	if !ok {
		return nil
	}
	t.CheckedOutBy = nil
	t.CheckoutToken = nil
	t.CheckoutExpires = nil
	t.CheckoutAcquiredAt = nil
	return nil
}

func (m *MockTaskRepository) ReleaseExpiredCheckouts(_ context.Context) (int64, error) {
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var released int64
	now := time.Now()
	for _, t := range m.items {
		if t.CheckoutExpires == nil || !t.CheckoutExpires.Before(now) {
			continue
		}
		t.CheckedOutBy = nil
		t.CheckoutToken = nil
		t.CheckoutExpires = nil
		t.CheckoutAcquiredAt = nil
		released++
	}
	return released, nil
}

// FindStaleUnleasedInProgress mirrors only the LEASE and STATUS predicates of the
// real query, deliberately not its freshness join.
//
// The production query measures idleness against comments, artifacts and VCS
// links as well as updated_at, because add_comment does not move updated_at. A
// mock cannot express that — it has no comments table — so nothing here should be
// read as evidence about the progress signal. That behaviour is covered against a
// real Postgres in internal/repository/postgres/mid_pipeline_gate_db_test.go,
// with a red control. Tests in this package use this mock to exercise ROUTING
// (park vs return-to-todo), which is where the reaper's own logic lives.
func (m *MockTaskRepository) FindStaleUnleasedInProgress(_ context.Context, olderThan time.Duration) ([]domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := time.Now().Add(-olderThan)
	var out []domain.Task
	for _, t := range m.items {
		if t.CheckedOutBy == nil && t.CheckoutExpires == nil && t.UpdatedAt.Before(cutoff) {
			out = append(out, *t)
		}
	}
	return out, nil
}

func (m *MockTaskRepository) FindExpiredInProgressCheckouts(_ context.Context) ([]domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var out []domain.Task
	for _, t := range m.items {
		if t.CheckoutExpires != nil && t.CheckoutExpires.Before(now) {
			out = append(out, *t)
		}
	}
	return out, nil
}

// FindDueBacklogTasks mirrors the real query AFTER an internal ticket: due_date passed and a
// backlog-category status, with NO label filter. The label condition the mock used to
// carry is gone from the SQL too — keeping it here would have made every promotion test
// pass against a candidate set the database no longer produces.
func (m *MockTaskRepository) FindDueBacklogTasks(_ context.Context) ([]domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var out []domain.Task
	for _, t := range m.items {
		if t.DueDate == nil || t.DueDate.After(now) {
			continue
		}
		if m.statusCategoryOf == nil || m.statusCategoryOf(t.StatusID) != domain.StatusCategoryBacklog {
			continue
		}
		out = append(out, *t)
	}
	return out, nil
}

func (m *MockTaskRepository) MoveToProject(_ context.Context, taskID, targetProjectID, targetStatusID uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[taskID]
	if !ok {
		return fmt.Errorf("task not found")
	}
	t.ProjectID = targetProjectID
	t.StatusID = targetStatusID
	return nil
}

func (m *MockTaskRepository) GetByShortID(_ context.Context, prefix string) (*domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var matches []*domain.Task
	for _, t := range m.items {
		if strings.HasPrefix(t.ID.String(), strings.ToLower(prefix)) {
			matches = append(matches, t)
		}
	}
	if len(matches) == 0 {
		return nil, apierror.NotFound("Task")
	}
	if len(matches) > 1 {
		return nil, apierror.BadRequest("ambiguous short ID")
	}
	return matches[0], nil
}

func (m *MockTaskRepository) Search(_ context.Context, _ uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var items []domain.Task
	for _, t := range m.items {
		if filter.Search == "" || strings.Contains(strings.ToLower(t.Title), strings.ToLower(filter.Search)) {
			items = append(items, *t)
		}
	}
	return pagination.NewPage(items, len(items), pg), nil
}

func (m *MockTaskRepository) ListOpenByRecurringScheduleID(_ context.Context, scheduleID, exceptTaskID uuid.UUID) ([]domain.Task, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Task
	for _, t := range m.items {
		if t.RecurringScheduleID != nil && *t.RecurringScheduleID == scheduleID && t.ID != exceptTaskID {
			result = append(result, *t)
		}
	}
	return result, nil
}

func (m *MockTaskRepository) TouchUpdatedAt(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return apierror.NotFound("Task")
	}
	t.UpdatedAt = time.Now()
	return nil
}

func (m *MockTaskRepository) ArmHumanGate(_ context.Context, in domain.ArmHumanGateInput) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.items[in.TaskID]; ok {
		// Mirrors task_repo.go's ArmHumanGate SQL: armed_at, and the deadline math that
		// reuses the SAME "CASE WHEN human_gate THEN human_gate_armed_at ELSE NOW() END"
		// expression, both read the row's state from BEFORE this call, exactly once — a
		// re-arm must not push either off an already-running clock.
		armedAt := timeNow()
		if t.HumanGate && t.HumanGateArmedAt != nil {
			armedAt = *t.HumanGateArmedAt
		}
		t.HumanGate = true
		t.HumanGateArmedAt = &armedAt
		t.HumanGateClass = in.Class
		if m.gateSource == nil {
			m.gateSource = map[uuid.UUID]domain.ArmHumanGateSource{}
		}
		m.gateSource[in.TaskID] = in.Source
		if m.gateSourceComment == nil {
			m.gateSourceComment = map[uuid.UUID]uuid.UUID{}
		}
		m.gateSourceComment[in.TaskID] = in.SourceCommentID
		author, authorType := in.Author, in.AuthorType
		t.GateAuthor, t.GateAuthorType = &author, &authorType
		if in.Reason != "" {
			reason := in.Reason
			t.GateReason = &reason
		}
		if in.RecommendedDefault != "" {
			def := in.RecommendedDefault
			t.RecommendedDefault = &def
		}
		switch {
		case in.Deadline != nil:
			t.GateDeadline = in.Deadline
		case in.RecommendedDefault == "":
			t.GateDeadline = nil
		default:
			// No class-based exception any more (task 1.4b) — hard and soft
			// both reach this branch once they have a real default and no explicit
			// deadline; see task_repo.go's ArmHumanGate for the real SQL this mirrors.
			computed := armedAt.Add(time.Duration(pgRepo.DefaultGateTimeoutHours) * time.Hour)
			t.GateDeadline = &computed
		}
		m.items[in.TaskID] = t
	}
	return nil
}

func (m *MockTaskRepository) SetHumanGate(_ context.Context, taskID uuid.UUID, value bool) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.items[taskID]; ok {
		t.HumanGate = value
		delete(m.gateSource, taskID)
		delete(m.gateSourceComment, taskID)
		// Mirror the real SQL's clear branch (task_repo.go SetHumanGate): releasing
		// resets the class to hard and drops the ask metadata. Modelled here because a
		// mock that keeps a soft class or a stale recommended_default across a release
		// would let a test pass on behaviour prod does not have — and the field being
		// dropped is the one an internal ticket's timeout sweep acts on.
		if !value {
			t.HumanGateClass = domain.HumanGateClassHard
			t.GateAuthor, t.GateAuthorType = nil, nil
			t.GateReason, t.RecommendedDefault, t.GateDeadline = nil, nil, nil
		}
		m.items[taskID] = t
	}
	return nil
}

func (m *MockTaskRepository) SetHumanGateClass(_ context.Context, taskID uuid.UUID, class domain.HumanGateClass) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.items[taskID]; ok {
		t.HumanGateClass = class
		m.items[taskID] = t
	}
	return nil
}

func (m *MockTaskRepository) FindSoftTimedOutGates(_ context.Context, cutoff time.Time) ([]domain.HumanGateSoftTimeoutCandidate, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.HumanGateSoftTimeoutCandidate
	for _, t := range m.items {
		if !t.HumanGate || t.HumanGateClass != domain.HumanGateClassSoft || t.HumanGateArmedAt == nil {
			continue
		}
		// A gate with a stated deadline is owned exclusively by FindExpiredDefaultGates
		// — see that method's doc in task_repo.go for why the two must not both fire on
		// the same row.
		if t.GateDeadline != nil {
			continue
		}
		if t.HumanGateArmedAt.After(cutoff) {
			continue
		}
		out = append(out, domain.HumanGateSoftTimeoutCandidate{TaskID: t.ID, ArmedAt: *t.HumanGateArmedAt})
	}
	return out, nil
}

func (m *MockTaskRepository) ListMarkerArmedHardGateIDs(_ context.Context, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []uuid.UUID
	for id, t := range m.items {
		if t.HumanGate && t.HumanGateClass == domain.HumanGateClassHard &&
			m.gateSource[id] == domain.ArmHumanGateSourceMarker && id.String() > after.String() {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MockTaskRepository) ReclassifyHumanGateSoft(_ context.Context, taskID, author, marker uuid.UUID, reason, recommendedDefault string) (*time.Time, bool, error) {
	if m.errToReturn != nil {
		return nil, false, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[taskID]
	if !ok || !t.HumanGate || t.HumanGateClass != domain.HumanGateClassHard ||
		m.gateSource[taskID] != domain.ArmHumanGateSourceMarker || m.gateSourceComment[taskID] != marker ||
		t.GateAuthor == nil || *t.GateAuthor != author || t.GateReason == nil || *t.GateReason != reason {
		return nil, false, nil
	}
	t.HumanGateClass = domain.HumanGateClassSoft
	d := recommendedDefault
	t.RecommendedDefault = &d
	// Mirrors the SQL: a gate with no deadline gets armed_at + the default window.
	if t.GateDeadline == nil {
		armedAt := timeNow()
		if t.HumanGateArmedAt != nil {
			armedAt = *t.HumanGateArmedAt
		}
		dl := armedAt.Add(time.Duration(pgRepo.DefaultGateTimeoutHours) * time.Hour)
		t.GateDeadline = &dl
	}
	return t.GateDeadline, true, nil
}

// setGateSource stands in for tasks.human_gate_source on a gate a test seeds directly.
func (m *MockTaskRepository) setGateSource(taskID uuid.UUID, source domain.ArmHumanGateSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gateSource == nil {
		m.gateSource = map[uuid.UUID]domain.ArmHumanGateSource{}
	}
	m.gateSource[taskID] = source
}

func (m *MockTaskRepository) FindExpiredDefaultGates(_ context.Context, now time.Time) ([]domain.HumanGateDefaultTimeoutCandidate, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.HumanGateDefaultTimeoutCandidate
	for _, t := range m.items {
		if !t.HumanGate || t.HumanGateClass == domain.HumanGateClassHard {
			continue
		}
		if t.RecommendedDefault == nil || *t.RecommendedDefault == "" {
			continue
		}
		if t.GateDeadline == nil || t.GateDeadline.After(now) {
			continue
		}
		if t.GateAuthor == nil || t.GateAuthorType == nil || t.HumanGateArmedAt == nil {
			continue
		}
		out = append(out, domain.HumanGateDefaultTimeoutCandidate{
			TaskID:             t.ID,
			RecommendedDefault: *t.RecommendedDefault,
			GateAuthor:         *t.GateAuthor,
			GateAuthorType:     *t.GateAuthorType,
			ArmedAt:            *t.HumanGateArmedAt,
			Deadline:           *t.GateDeadline,
		})
	}
	return out, nil
}

func (m *MockTaskRepository) SetShipped(_ context.Context, taskID uuid.UUID, value bool) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.items[taskID]; ok {
		t.IsShipped = value
		m.items[taskID] = t
	}
	return nil
}

// SetRuntimeState stores the state the way the real repo does (marshalled, so the
// read-time fields are dropped) and GetByID resolves it again via ResolveRuntimeState.
func (m *MockTaskRepository) SetRuntimeState(_ context.Context, taskID uuid.UUID, state *domain.RuntimeState) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runtimeRaw == nil {
		m.runtimeRaw = map[uuid.UUID][]byte{}
	}
	if state == nil {
		delete(m.runtimeRaw, taskID)
		return nil
	}
	raw, err := state.Marshal()
	if err != nil {
		return err
	}
	m.runtimeRaw[taskID] = raw
	return nil
}

func (m *MockTaskRepository) SetDodCheck(_ context.Context, taskID uuid.UUID, gateName, status, _ string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.items[taskID]; ok {
		if t.DodChecks == nil {
			t.DodChecks = domain.DodChecks{}
		}
		t.DodChecks[gateName] = domain.DodCheck{Status: domain.DodCheckStatus(status)}
		m.items[taskID] = t
	}
	return nil
}

// ---------------------------------------------------------------------------
// MockTaskStatusRepository
// ---------------------------------------------------------------------------

type MockTaskStatusRepository struct {
	mu                 sync.RWMutex
	items              map[uuid.UUID]*domain.TaskStatus
	errToReturn        error
	listByProjectCalls int
}

func NewMockTaskStatusRepository() *MockTaskStatusRepository {
	return &MockTaskStatusRepository{items: make(map[uuid.UUID]*domain.TaskStatus)}
}

func (m *MockTaskStatusRepository) Create(_ context.Context, s *domain.TaskStatus) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[s.ID] = s
	return nil
}

func (m *MockTaskStatusRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	return s, nil
}

func (m *MockTaskStatusRepository) Update(_ context.Context, s *domain.TaskStatus, _ ...bool) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[s.ID] = s
	return nil
}

func (m *MockTaskStatusRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockTaskStatusRepository) ListByProject(_ context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	m.listByProjectCalls++
	m.mu.Unlock()

	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.TaskStatus
	for _, s := range m.items {
		if s.ProjectID == projectID {
			result = append(result, *s)
		}
	}
	return result, nil
}

func (m *MockTaskStatusRepository) GetDefaultForProject(_ context.Context, projectID uuid.UUID) (*domain.TaskStatus, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.items {
		if s.ProjectID == projectID && s.IsDefault {
			return s, nil
		}
	}
	return nil, nil
}

func (m *MockTaskStatusRepository) Reorder(_ context.Context, _ uuid.UUID, _ []uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	return nil
}

// ---------------------------------------------------------------------------
// MockTaskDependencyRepository
// ---------------------------------------------------------------------------

type MockTaskDependencyRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.TaskDependency
	errToReturn error
	// deployed holds the blocker task ids DeployedTasks reports as deployed.
	deployed map[uuid.UUID]bool
}

func NewMockTaskDependencyRepository() *MockTaskDependencyRepository {
	return &MockTaskDependencyRepository{items: make(map[uuid.UUID]*domain.TaskDependency), deployed: make(map[uuid.UUID]bool)}
}

func (m *MockTaskDependencyRepository) Create(_ context.Context, dep *domain.TaskDependency) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[dep.ID] = dep
	return nil
}

func (m *MockTaskDependencyRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.TaskDependency, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	dep, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	return dep, nil
}

func (m *MockTaskDependencyRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockTaskDependencyRepository) DeleteIfGeneration(_ context.Context, taskID, id uuid.UUID, gen int64) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dep, ok := m.items[id]
	if !ok || dep.TaskID != taskID {
		return apierror.NotFound("TaskDependency")
	}
	if dep.Generation != gen {
		return domain.ErrStaleDependencyGeneration
	}
	delete(m.items, id)
	return nil
}

func (m *MockTaskDependencyRepository) DeleteIfOwned(_ context.Context, taskID, id uuid.UUID, gen int64, owner uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dep, ok := m.items[id]
	if !ok || dep.TaskID != taskID {
		return apierror.NotFound("TaskDependency")
	}
	if dep.Generation != gen || dep.OwnerWaitID == nil || *dep.OwnerWaitID != owner {
		return domain.ErrStaleDependencyGeneration
	}
	delete(m.items, id)
	return nil
}

func (m *MockTaskDependencyRepository) ListByTask(_ context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.TaskDependency
	for _, dep := range m.items {
		if dep.TaskID == taskID {
			result = append(result, *dep)
		}
	}
	return result, nil
}

func (m *MockTaskDependencyRepository) HasActiveAgentWaiters(_ context.Context, _ uuid.UUID, _ domain.StatusCategory) (bool, error) {
	return false, nil
}

func (m *MockTaskDependencyRepository) ListDependents(_ context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.TaskDependency
	for _, dep := range m.items {
		if dep.DependsOnTaskID == taskID {
			result = append(result, *dep)
		}
	}
	return result, nil
}

func (m *MockTaskDependencyRepository) Exists(_ context.Context, taskID, dependsOnTaskID uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, dep := range m.items {
		if dep.TaskID == taskID && dep.DependsOnTaskID == dependsOnTaskID {
			return true, nil
		}
	}
	return false, nil
}

func (m *MockTaskDependencyRepository) UpdateCondition(_ context.Context, id uuid.UUID, upd domain.DependencyConditionUpdate) (*domain.TaskDependency, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dep, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	// Replace, never mutate: a caller holding the pointer GetByID returned must
	// still see the edge as it was, like a real row read.
	next := *dep
	if upd.ExpectedGeneration != nil && *upd.ExpectedGeneration != next.Generation {
		return nil, domain.ErrStaleDependencyGeneration
	}
	if next.Condition != upd.Condition || next.Criterion != upd.Criterion {
		next.Generation++
		next.EvidenceURL, next.ConditionMetAt, next.EvidenceStatus = nil, nil, domain.EvidenceNone
	}
	next.Condition, next.Criterion = upd.Condition, upd.Criterion
	if e := upd.Evidence; e != nil {
		next.EvidenceURL = nil
		if e.URL != "" {
			u := e.URL
			next.EvidenceURL = &u
		}
		next.ConditionMetAt, next.EvidenceStatus = e.MetAt, e.Status
		next.EvidenceHeadSHA, next.EvidenceLinkID, next.EvidenceActorID = &e.HeadSHA, e.LinkID, e.ActorID
	}
	next.ConditionSatisfied = next.EvidenceSatisfied()
	m.items[id] = &next
	out := next
	return &out, nil
}

// DeployedTasks returns the ids listed in deployed (set by the test).
func (m *MockTaskDependencyRepository) DeployedTasks(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		if m.deployed[id] {
			out[id] = true
		}
	}
	return out, m.errToReturn
}

// catStates lifts a category-only map into the BlockerState map the readers take.
func catStates(cats map[uuid.UUID]domain.StatusCategory) map[uuid.UUID]domain.BlockerState {
	out := make(map[uuid.UUID]domain.BlockerState, len(cats))
	for id, c := range cats {
		out[id] = domain.BlockerState{Category: c}
	}
	return out
}

// ---------------------------------------------------------------------------
// MockCustomFieldDefinitionRepository
// ---------------------------------------------------------------------------

type MockCustomFieldDefinitionRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.CustomFieldDefinition
	errToReturn error
}

func NewMockCustomFieldDefinitionRepository() *MockCustomFieldDefinitionRepository {
	return &MockCustomFieldDefinitionRepository{items: make(map[uuid.UUID]*domain.CustomFieldDefinition)}
}

func (m *MockCustomFieldDefinitionRepository) Create(_ context.Context, f *domain.CustomFieldDefinition) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[f.ID] = f
	return nil
}

func (m *MockCustomFieldDefinitionRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.CustomFieldDefinition, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	return f, nil
}

func (m *MockCustomFieldDefinitionRepository) Update(_ context.Context, f *domain.CustomFieldDefinition) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[f.ID] = f
	return nil
}

func (m *MockCustomFieldDefinitionRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockCustomFieldDefinitionRepository) ListByProject(_ context.Context, projectID uuid.UUID) ([]domain.CustomFieldDefinition, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.CustomFieldDefinition
	for _, f := range m.items {
		if f.ProjectID == projectID {
			result = append(result, *f)
		}
	}
	return result, nil
}

func (m *MockCustomFieldDefinitionRepository) ListVisibleToAgents(_ context.Context, projectID uuid.UUID) ([]domain.CustomFieldDefinition, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.CustomFieldDefinition
	for _, f := range m.items {
		if f.ProjectID == projectID && f.IsVisibleToAgents {
			result = append(result, *f)
		}
	}
	return result, nil
}

func (m *MockCustomFieldDefinitionRepository) Reorder(_ context.Context, _ uuid.UUID, fieldIDs []uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, id := range fieldIDs {
		if f, ok := m.items[id]; ok {
			f.Position = i
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// MockCommentRepository
// ---------------------------------------------------------------------------

type MockCommentRepository struct {
	mu                 sync.RWMutex
	items              map[uuid.UUID]*domain.Comment
	errToReturn        error
	enrichedAuthorName *string // simulates SQL CASE WHEN author_name subquery
	// createFailFor, when set, is consulted BEFORE errToReturn on every Create
	// call. It exists because errToReturn is a blanket switch that fails EVERY
	// call uniformly — useless for a scenario where the comment under test
	// must persist (so the service reaches its own follow-up write) and only
	// THAT follow-up write (e.g. a system notice) fails. Predicate on the
	// comment itself rather than a call counter: a counter is order-dependent
	// and silently wrong the moment an unrelated write is added ahead of it.
	createFailFor func(*domain.Comment) bool
	// listByTaskErr, when set, makes ListByTask fail without touching Create —
	// same reasoning as createFailFor above, mirrored for the read side: a
	// caller (e.g. RepeatOpenInstance) that treats a listing failure as
	// best-effort and still writes afterwards needs Create to keep working.
	listByTaskErr error
}

func NewMockCommentRepository() *MockCommentRepository {
	return &MockCommentRepository{items: make(map[uuid.UUID]*domain.Comment)}
}

func (m *MockCommentRepository) Create(_ context.Context, c *domain.Comment) error {
	if m.createFailFor != nil && m.createFailFor(c) {
		return fmt.Errorf("mock: forced Create failure")
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[c.ID] = c
	return nil
}

func (m *MockCommentRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Comment, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	if m.enrichedAuthorName != nil {
		cp := *c
		cp.AuthorName = m.enrichedAuthorName
		return &cp, nil
	}
	return c, nil
}

func (m *MockCommentRepository) Update(_ context.Context, c *domain.Comment) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[c.ID] = c
	return nil
}

func (m *MockCommentRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockCommentRepository) ListByTask(_ context.Context, taskID uuid.UUID, _ repository.CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error) {
	if m.listByTaskErr != nil {
		return nil, m.listByTaskErr
	}
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.Comment
	for _, c := range m.items {
		if c.TaskID == taskID {
			all = append(all, *c)
		}
	}
	// Real CommentRepo.ListByTask hardcodes ORDER BY created_at ASC regardless of
	// pg.SortDir (see comment_repo.go) — ranging over m.items would return Go's
	// randomized map iteration order instead, which is a different bug for every
	// caller that (correctly, per the real repo) relies on chronological order,
	// not just an inconvenience for one test. Sort here so the mock matches prod.
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.Before(all[j].CreatedAt) })

	// This used to hand back the FULL unsliced set regardless of
	// pg.Page/pg.PageSize, with only Page.HasMore computed from the arithmetic —
	// so a caller that (bug) read only "page 1" still silently saw every comment
	// through this mock, and a caller that (fix) loops until HasMore is false
	// would have kept looping forever, re-reading the same full set each time.
	// Neither shape exercises real pagination, which is exactly what the
	// thread-longer-than-one-page tests for scanHumanGateOwnership need to be
	// real red/green plumbing rather than "the mock skipped the truncation and
	// nobody would ever know." Slice like the real repo's LIMIT/OFFSET.
	pg.Normalize()
	start := pg.Offset()
	if start > len(all) {
		start = len(all)
	}
	end := start + pg.Limit()
	if end > len(all) {
		end = len(all)
	}
	pageItems := append([]domain.Comment(nil), all[start:end]...)
	return pagination.NewPage(pageItems, len(all), pg), nil
}

func (m *MockCommentRepository) ListReplies(_ context.Context, parentCommentID uuid.UUID) ([]domain.Comment, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Comment
	for _, c := range m.items {
		if c.ParentCommentID != nil && *c.ParentCommentID == parentCommentID {
			result = append(result, *c)
		}
	}
	return result, nil
}

func (m *MockCommentRepository) ListByAuthor(_ context.Context, _ uuid.UUID, _ repository.CommentViewFilter) ([]domain.CommentView, *domain.CommentCursor, error) {
	return []domain.CommentView{}, nil, m.errToReturn
}

func (m *MockCommentRepository) ListRecentByWorkspace(_ context.Context, _ uuid.UUID, _ repository.CommentViewFilter) ([]domain.CommentView, *domain.CommentCursor, error) {
	return []domain.CommentView{}, nil, m.errToReturn
}

func (m *MockCommentRepository) HasAnyComment(_ context.Context, taskID uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.items {
		if c.TaskID == taskID {
			return true, nil
		}
	}
	return false, nil
}

// HasCommentWithURL mirrors the postgres regex arm of the strict review gate.
// Kept deliberately close to the SQL: scheme case-insensitive, at least one
// non-space character after "//", and the scheme must not be glued to a
// preceding word character — so "nothttps://x" does not count, same as in SQL.
func (m *MockCommentRepository) HasCommentWithURL(_ context.Context, taskID uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.items {
		if c.TaskID == taskID && mockBodyHasURL(c.Body) {
			return true, nil
		}
	}
	return false, nil
}

var mockURLRe = regexp.MustCompile(`(?i)(^|[^a-z0-9])https?://\S`)

func mockBodyHasURL(body string) bool { return mockURLRe.MatchString(body) }

func (m *MockCommentRepository) HasRecentCommentBy(_ context.Context, taskID, authorID uuid.UUID, since time.Time, minLength int) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.items {
		if c.TaskID != taskID || c.AuthorID != authorID {
			continue
		}
		if c.CreatedAt.Before(since) {
			continue
		}
		if len(c.Body) >= minLength {
			return true, nil
		}
	}
	return false, nil
}

func (m *MockCommentRepository) HasSubstantiveComment(_ context.Context, taskID uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	total := 0
	distinct := make(map[string]struct{})
	for _, c := range m.items {
		if c.TaskID != taskID {
			continue
		}
		total++
		distinct[c.Body] = struct{}{}
	}
	if total == 0 {
		return false, nil
	}
	if total >= 2 && len(distinct) == 1 {
		return false, nil
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// MockArtifactRepository
// ---------------------------------------------------------------------------

type MockArtifactRepository struct {
	mu    sync.RWMutex
	items map[uuid.UUID]*domain.Artifact
	// workspaceOf maps artifact ID → workspace ID for GetByIDInWorkspace checks.
	// If an entry is absent the mock skips workspace filtering (permissive default).
	workspaceOf map[uuid.UUID]uuid.UUID
	// reservations holds room for uploads in flight: id → the task and size.
	reservations map[uuid.UUID]domain.Artifact
	errToReturn  error
}

func NewMockArtifactRepository() *MockArtifactRepository {
	return &MockArtifactRepository{
		items:        make(map[uuid.UUID]*domain.Artifact),
		workspaceOf:  make(map[uuid.UUID]uuid.UUID),
		reservations: make(map[uuid.UUID]domain.Artifact),
	}
}

// SetWorkspace records that artifactID belongs to workspaceID.
// Tests that exercise GetByIDInWorkspace isolation should call this after Create.
func (m *MockArtifactRepository) SetWorkspace(artifactID, workspaceID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workspaceOf[artifactID] = workspaceID
}

func (m *MockArtifactRepository) Create(_ context.Context, a *domain.Artifact) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[a.ID] = a
	return nil
}

func (m *MockArtifactRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Artifact, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	return a, nil
}

func (m *MockArtifactRepository) GetByIDInWorkspace(_ context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	// If workspace mapping is recorded, enforce it.
	if wsID, hasMapping := m.workspaceOf[id]; hasMapping && wsID != workspaceID {
		return nil, nil
	}
	return a, nil
}

func (m *MockArtifactRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockArtifactRepository) UpdateMetadata(_ context.Context, id uuid.UUID, metadata json.RawMessage) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[id]
	if !ok {
		return apierror.NotFound("Artifact")
	}
	a.Metadata = metadata
	return nil
}

// MetadataOf returns the stored artifact's metadata under the mock's mutex, so
// tests can read it safely while the service's background relay goroutine
// writes via UpdateMetadata (avoids a data race under -race).
func (m *MockArtifactRepository) MetadataOf(id uuid.UUID) json.RawMessage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.items[id]; ok && a != nil {
		return a.Metadata
	}
	return nil
}

func (m *MockArtifactRepository) ListByTask(_ context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.Artifact
	for _, a := range m.items {
		if a.TaskID == taskID {
			all = append(all, *a)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

func (m *MockArtifactRepository) ReserveTaskBytes(_ context.Context, reservationID, taskID uuid.UUID, size, maxTaskBytes int64, _ time.Duration) (reserved bool, used int64, err error) {
	if m.errToReturn != nil {
		return false, 0, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.items {
		if existing.TaskID == taskID {
			used += existing.SizeBytes
		}
	}
	for _, held := range m.reservations {
		if held.TaskID == taskID {
			used += held.SizeBytes
		}
	}
	if used+size > maxTaskBytes {
		return false, used, nil
	}
	m.reservations[reservationID] = domain.Artifact{TaskID: taskID, SizeBytes: size}
	return true, used, nil
}

func (m *MockArtifactRepository) CreateFromReservation(_ context.Context, reservationID uuid.UUID, a *domain.Artifact) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, live := m.reservations[reservationID]; !live {
		return repository.ErrArtifactReservationExpired
	}
	m.items[a.ID] = a
	delete(m.reservations, reservationID)
	return nil
}

func (m *MockArtifactRepository) ReleaseReservation(_ context.Context, reservationID uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.reservations, reservationID)
	return nil
}

// ---------------------------------------------------------------------------
// MockAgentRepository
// ---------------------------------------------------------------------------

type MockAgentRepository struct {
	// defaultWorkspace — see WithDefaultWorkspace.
	defaultWorkspace uuid.UUID
	mu               sync.RWMutex
	items            map[uuid.UUID]*domain.Agent
	// grants is the in-memory stand-in for the transactional agent_workspace_grants
	// write CreateWithHomeGrant/RotateHomeGrantKey perform against the real
	// Postgres table — keyed by agent ID since there is at most one home grant
	// per agent (uq_agent_ws_grant). Deliberately NOT shared with
	// MockAgentWorkspaceGrantRepository: in production the two live in the same
	// table by construction (same transaction, same DB), but every existing test
	// wiring a separate grantRepo mock (agent_service_grant_auth_test.go) relies
	// on it holding ONLY what it was explicitly Seed()-ed with, so keeping this
	// bookkeeping local avoids changing what those tests see.
	grants      map[uuid.UUID]*domain.AgentWorkspaceGrant
	errToReturn error
	// grantMirror, when set via WithGrantRepoMirror, additionally receives
	// every home-grant write CreateWithHomeGrant/RotateHomeGrantKey make —
	// the SAME *domain.AgentWorkspaceGrant pointer as the local `grants` map,
	// so a later in-place mutation (RotateHomeGrantKey) is visible through
	// BOTH. Wiring a test's MockAgentWorkspaceGrantRepository here (the same
	// instance passed to agentService.SetAgentWorkspaceGrantRepo) makes
	// Authenticate see the atomic grant write exactly as it would against
	// real Postgres, where both writes land in the one shared table. nil by
	// default, so every test that doesn't call the setter is unaffected.
	grantMirror *MockAgentWorkspaceGrantRepository
}

// WithGrantRepoMirror wires g so CreateWithHomeGrant/RotateHomeGrantKey also
// write into it — see the grantMirror field doc.
func (m *MockAgentRepository) WithGrantRepoMirror(g *MockAgentWorkspaceGrantRepository) *MockAgentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grantMirror = g
	return m
}

func NewMockAgentRepository() *MockAgentRepository {
	// Agents seeded without a workspace_id belong to the single default tenant; an
	// agent seeded WITH one keeps it, which is how a foreign principal is built.
	return &MockAgentRepository{
		items:            make(map[uuid.UUID]*domain.Agent),
		grants:           make(map[uuid.UUID]*domain.AgentWorkspaceGrant),
		defaultWorkspace: testDefaultWorkspaceID,
	}
}

func (m *MockAgentRepository) Create(_ context.Context, a *domain.Agent) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[a.ID] = a
	return nil
}

// WithDefaultWorkspace declares the tenant that agents seeded WITHOUT an explicit
// workspace_id belong to. An agent seeded WITH one keeps it — that is how a test
// builds the foreign principal the tenancy guard must refuse.
func (m *MockAgentRepository) WithDefaultWorkspace(wsID uuid.UUID) *MockAgentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultWorkspace = wsID
	return m
}

func (m *MockAgentRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Agent, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	if a.WorkspaceID == uuid.Nil && m.defaultWorkspace != uuid.Nil {
		clone := *a
		clone.WorkspaceID = m.defaultWorkspace
		return &clone, nil
	}
	return a, nil
}

// SetAPIKeySHA256 mirrors the real repository's guard: the write only lands
// while the bcrypt hash the caller verified against is still the current one.
func (m *MockAgentRepository) SetAPIKeySHA256(_ context.Context, agentID uuid.UUID, digest, expectedBcryptHash string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.items[agentID]; ok && a.APIKeyHash == expectedBcryptHash {
		a.APIKeySHA256 = digest
	}
	return nil
}

func (m *MockAgentRepository) GetByAPIKeyPrefix(_ context.Context, workspaceID uuid.UUID, prefix string) (*domain.Agent, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.items {
		if a.WorkspaceID == workspaceID && a.APIKeyPrefix == prefix {
			return a, nil
		}
	}
	return nil, nil
}

func (m *MockAgentRepository) Update(_ context.Context, a *domain.Agent) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[a.ID] = a
	return nil
}

func (m *MockAgentRepository) Delete(_ context.Context, id uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
	return nil
}

func (m *MockAgentRepository) List(_ context.Context, workspaceID uuid.UUID, _ repository.AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.Agent
	for _, a := range m.items {
		if a.WorkspaceID == workspaceID {
			all = append(all, *a)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

func (m *MockAgentRepository) UpdateHeartbeat(_ context.Context, id uuid.UUID, params *repository.UpdateHeartbeatParams) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.items[id]; ok {
		now := timeNow()
		a.LastHeartbeat = &now
		a.Status = domain.AgentStatusOnline
		if params != nil {
			a.HeartbeatStatus = params.Status
			a.HeartbeatMessage = params.Message
		}
	}
	return nil
}

func (m *MockAgentRepository) UpdateStatus(_ context.Context, id uuid.UUID, status domain.AgentStatus) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.items[id]; ok {
		a.Status = status
	}
	return nil
}

func (m *MockAgentRepository) GetSubAgentTree(_ context.Context, parentID uuid.UUID) ([]domain.Agent, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Agent
	for _, a := range m.items {
		if a.ParentAgentID != nil && *a.ParentAgentID == parentID {
			result = append(result, *a)
		}
	}
	return result, nil
}

func (m *MockAgentRepository) ListWithProjects(_ context.Context, workspaceID uuid.UUID) ([]repository.AgentWithProjects, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []repository.AgentWithProjects
	for _, a := range m.items {
		if a.WorkspaceID == workspaceID {
			result = append(result, repository.AgentWithProjects{Agent: *a, Projects: []string{}})
		}
	}
	return result, nil
}

func (m *MockAgentRepository) TouchLastSeenBatch(_ context.Context, ids []uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if a, ok := m.items[id]; ok {
			a.LastHeartbeat = &now
		}
	}
	return nil
}

func (m *MockAgentRepository) GetBySlug(_ context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.items {
		if a.WorkspaceID == workspaceID && a.Slug == slug {
			return a, nil
		}
	}
	return nil, nil
}

func (m *MockAgentRepository) ListByNameFold(_ context.Context, workspaceID uuid.UUID, name string, limit int) ([]domain.Agent, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.Agent
	for _, a := range m.items {
		if a.WorkspaceID == workspaceID && strings.EqualFold(a.Name, name) {
			out = append(out, *a)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MockAgentRepository) SearchByPrefix(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.Agent, error) {
	return nil, nil
}

// CreateWithHomeGrant mirrors the real repository's atomic write: stores the
// agent AND a home agent_workspace_grants row (see the grants field doc).
func (m *MockAgentRepository) CreateWithHomeGrant(_ context.Context, a *domain.Agent) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	m.items[a.ID] = a
	grant := &domain.AgentWorkspaceGrant{
		ID:           uuid.New(),
		AgentID:      a.ID,
		WorkspaceID:  a.WorkspaceID,
		Role:         domain.RoleMember,
		APIKeyPrefix: a.APIKeyPrefix,
		APIKeyHash:   a.APIKeyHash,
		APIKeySHA256: a.APIKeySHA256,
		CreatedAt:    a.CreatedAt,
	}
	m.grants[a.ID] = grant
	mirror := m.grantMirror
	m.mu.Unlock()
	if mirror != nil {
		// Same pointer as m.grants[a.ID] — a later RotateHomeGrantKey mutates
		// it in place, so the mirror sees the update too without a second
		// write path to keep in sync.
		mirror.Seed(grant)
	}
	return nil
}

// RotateHomeGrantKey mirrors the real repository's atomic write: updates the
// agent AND, if a home grant row exists for it (see the interface doc — a
// legacy agent that was never backfilled has none, and that's not an error),
// its key material.
func (m *MockAgentRepository) RotateHomeGrantKey(_ context.Context, a *domain.Agent) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[a.ID] = a
	if g, ok := m.grants[a.ID]; ok {
		g.APIKeyPrefix = a.APIKeyPrefix
		g.APIKeyHash = a.APIKeyHash
		g.APIKeySHA256 = a.APIKeySHA256
	}
	return nil
}

// HomeGrant returns the in-memory home agent_workspace_grants row
// CreateWithHomeGrant created for agentID, or nil if none was ever created
// (or the agent was seeded directly via Create, bypassing it) — test helper.
func (m *MockAgentRepository) HomeGrant(agentID uuid.UUID) *domain.AgentWorkspaceGrant {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.grants[agentID]
}

// ---------------------------------------------------------------------------
// MockAgentWorkspaceGrantRepository — in-memory agent_workspace_grants (task U2).
// ---------------------------------------------------------------------------

// MockAgentWorkspaceGrantRepository mirrors the real repository's contract:
// GetByWorkspaceAndPrefix must return a REVOKED row (not nil) so the caller
// can tell "revoked" apart from "never connected" — see the interface doc.
type MockAgentWorkspaceGrantRepository struct {
	mu          sync.RWMutex
	items       []*domain.AgentWorkspaceGrant
	errToReturn error
	// slugs lets a test give a granted agent the slug the real JOIN would return.
	slugs map[uuid.UUID]string
	// names does the same for the agent name the JOIN reports.
	names map[uuid.UUID]string
}

func NewMockAgentWorkspaceGrantRepository() *MockAgentWorkspaceGrantRepository {
	return &MockAgentWorkspaceGrantRepository{}
}

// SeedSlug sets the slug the ListActiveByWorkspace JOIN reports for agentID.
func (m *MockAgentWorkspaceGrantRepository) SeedSlug(agentID uuid.UUID, slug string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.slugs == nil {
		m.slugs = map[uuid.UUID]string{}
	}
	m.slugs[agentID] = slug
}

// SeedName sets the agent name the ListActiveByWorkspace JOIN reports for agentID.
func (m *MockAgentWorkspaceGrantRepository) SeedName(agentID uuid.UUID, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.names == nil {
		m.names = map[uuid.UUID]string{}
	}
	m.names[agentID] = name
}

// Seed adds a connection row directly, bypassing any service-layer logic —
// this mock has no create/revoke methods because the real repository (task
// U2's scope) does not need them yet; U3 adds those.
func (m *MockAgentWorkspaceGrantRepository) Seed(g *domain.AgentWorkspaceGrant) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append(m.items, g)
}

func (m *MockAgentWorkspaceGrantRepository) GetByWorkspaceAndPrefix(_ context.Context, workspaceID uuid.UUID, prefix string) (*domain.AgentWorkspaceGrant, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, g := range m.items {
		if g.WorkspaceID == workspaceID && g.APIKeyPrefix == prefix {
			cp := *g
			return &cp, nil
		}
	}
	return nil, nil
}

// SetAPIKeySHA256 mirrors the real guarded UPDATE: it writes only while the
// stored bcrypt hash still equals the one the caller verified against.
func (m *MockAgentWorkspaceGrantRepository) SetAPIKeySHA256(_ context.Context, id uuid.UUID, digest, expectedBcryptHash string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.items {
		if g.ID == id && g.APIKeyHash == expectedBcryptHash {
			g.APIKeySHA256 = digest
		}
	}
	return nil
}

// IsRevoked mirrors the real repository's PK lookup: found+revoked_at set →
// true, found+active → false, not found at all → true (fail-closed, same
// contract as the real repo — see the interface doc).
func (m *MockAgentWorkspaceGrantRepository) IsRevoked(_ context.Context, id uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, g := range m.items {
		if g.ID == id {
			return g.IsRevoked(), nil
		}
	}
	return true, nil
}

// GetState mirrors the real PK lookup: (revoked, role); a missing row is revoked.
func (m *MockAgentWorkspaceGrantRepository) GetState(_ context.Context, id uuid.UUID) (revoked bool, role string, err error) {
	if m.errToReturn != nil {
		return false, "", m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, g := range m.items {
		if g.ID == id {
			return g.IsRevoked(), g.Role, nil
		}
	}
	return true, "", nil
}

// UpdateRoleWithAudit mirrors the real repo's outcome flags (no audit store here).
func (m *MockAgentWorkspaceGrantRepository) UpdateRoleWithAudit(_ context.Context, id, workspaceID uuid.UUID, newRole string, _ uuid.UUID, _ domain.ActorType) (*repository.GrantRoleUpdate, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.items {
		if g.ID != id || g.WorkspaceID != workspaceID {
			continue
		}
		res := &repository.GrantRoleUpdate{Found: true, OldRole: g.Role}
		if g.IsRevoked() {
			res.Revoked = true
			res.Grant = *g
			return res, nil
		}
		if g.Role != newRole {
			g.Role = newRole
			res.Changed = true
		}
		res.Grant = *g
		return res, nil
	}
	return &repository.GrantRoleUpdate{}, nil
}

// SeedRevoke flips revoked_at on the seeded grant with the given id directly,
// bypassing Revoke's (task U3) workspace check and found-reporting — for
// tests that need to revoke a connection AFTER it has already been cached, to
// reproduce the AC4 scenario, without asserting anything about the U3 revoke
// API itself.
func (m *MockAgentWorkspaceGrantRepository) SeedRevoke(id uuid.UUID, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.items {
		if g.ID == id {
			revokedAt := at
			g.RevokedAt = &revokedAt
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Below: task U3 (invite/revoke API) methods.
// ---------------------------------------------------------------------------

func (m *MockAgentWorkspaceGrantRepository) GetByAgentAndWorkspace(_ context.Context, agentID, workspaceID uuid.UUID) (*domain.AgentWorkspaceGrant, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, g := range m.items {
		if g.AgentID == agentID && g.WorkspaceID == workspaceID {
			cp := *g
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *MockAgentWorkspaceGrantRepository) Create(_ context.Context, g *domain.AgentWorkspaceGrant) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *g
	m.items = append(m.items, &cp)
	return nil
}

func (m *MockAgentWorkspaceGrantRepository) Reactivate(_ context.Context, id uuid.UUID, role, apiKeyPrefix, apiKeyHash string, invitedBy *uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.items {
		if g.ID != id {
			continue
		}
		g.Role = role
		g.APIKeyPrefix = apiKeyPrefix
		g.APIKeyHash = apiKeyHash
		g.APIKeySHA256 = ""
		g.InvitedBy = invitedBy
		g.RevokedAt = nil
		return nil
	}
	return nil
}

func (m *MockAgentWorkspaceGrantRepository) Revoke(_ context.Context, id, workspaceID uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.items {
		if g.ID == id && g.WorkspaceID == workspaceID {
			if g.RevokedAt == nil {
				now := time.Now()
				g.RevokedAt = &now
			}
			return true, nil
		}
	}
	return false, nil
}

func (m *MockAgentWorkspaceGrantRepository) ListActiveByWorkspace(_ context.Context, workspaceID uuid.UUID) ([]domain.AgentWorkspaceGrantWithAgent, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.AgentWorkspaceGrantWithAgent
	for _, g := range m.items {
		if g.WorkspaceID == workspaceID && !g.IsRevoked() {
			out = append(out, domain.AgentWorkspaceGrantWithAgent{
				AgentWorkspaceGrant: *g,
				Agent:               domain.AgentBrief{ID: g.AgentID, Name: m.names[g.AgentID], Slug: m.slugs[g.AgentID]},
			})
		}
	}
	return out, nil
}

func (m *MockAgentWorkspaceGrantRepository) ListActiveByAgent(_ context.Context, agentID uuid.UUID) ([]domain.AgentWorkspaceGrantWithWorkspace, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.AgentWorkspaceGrantWithWorkspace
	for _, g := range m.items {
		if g.AgentID == agentID && !g.IsRevoked() {
			out = append(out, domain.AgentWorkspaceGrantWithWorkspace{AgentWorkspaceGrant: *g})
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// MockAgentNotifyService — records NotifyAgent calls for assertion in tests.
// ---------------------------------------------------------------------------

type MockAgentNotifyService struct {
	mu    sync.Mutex
	calls []AgentNotification
}

func NewMockAgentNotifyService() *MockAgentNotifyService {
	return &MockAgentNotifyService{}
}

func (m *MockAgentNotifyService) NotifyAgent(_ context.Context, _ uuid.UUID, event AgentNotification) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, event)
}

func (m *MockAgentNotifyService) Calls() []AgentNotification {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AgentNotification, len(m.calls))
	copy(out, m.calls)
	return out
}

// ---------------------------------------------------------------------------
// MockNotificationService — records Notify calls for assertion in tests.
// Preference/read-state methods are unused by task_service tests and return
// zero values.
// ---------------------------------------------------------------------------

type MockNotificationService struct {
	mu    sync.Mutex
	calls []domain.NotificationEvent
	// prefs is a real store, not a nil return: the watch path decides whether to
	// provision a channel by reading what is already there, so a mock that always
	// answers "no preferences" would make every such test pass for the wrong
	// reason.
	prefs   []domain.NotificationPreference
	prefErr error
}

func NewMockNotificationService() *MockNotificationService {
	return &MockNotificationService{}
}

func (m *MockNotificationService) Notify(_ context.Context, event domain.NotificationEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, event)
}

func (m *MockNotificationService) Calls() []domain.NotificationEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.NotificationEvent, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *MockNotificationService) GetPreferences(_ context.Context, userID uuid.UUID) ([]domain.NotificationPreference, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prefErr != nil {
		return nil, m.prefErr
	}
	var out []domain.NotificationPreference
	for _, p := range m.prefs {
		if p.UserID != nil && *p.UserID == userID {
			out = append(out, p)
		}
	}
	return out, nil
}

// UpsertPreferences matches the production repository's key — one row per
// (workspace, actor, channel) — because a mock that appended instead would hide
// exactly the duplicate-row bug that key exists to prevent.
func (m *MockNotificationService) UpsertPreferences(_ context.Context, pref *domain.NotificationPreference) (*domain.NotificationPreference, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.prefs {
		p := &m.prefs[i]
		if p.WorkspaceID == pref.WorkspaceID && p.Channel == pref.Channel &&
			p.UserID != nil && pref.UserID != nil && *p.UserID == *pref.UserID {
			p.Events = pref.Events
			p.IsEnabled = pref.IsEnabled
			return p, nil
		}
	}
	m.prefs = append(m.prefs, *pref)
	return pref, nil
}

// SeedPreference installs a row the code under test will find.
func (m *MockNotificationService) SeedPreference(p domain.NotificationPreference) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prefs = append(m.prefs, p)
}

// Preferences returns a copy of the store.
func (m *MockNotificationService) Preferences() []domain.NotificationPreference {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.NotificationPreference, len(m.prefs))
	copy(out, m.prefs)
	return out
}

// FailPreferenceReads makes GetPreferences report err.
func (m *MockNotificationService) FailPreferenceReads(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prefErr = err
}

func (m *MockNotificationService) DeletePreference(_ context.Context, _, _ uuid.UUID) error {
	return nil
}

func (m *MockNotificationService) ListUnread(_ context.Context, _ uuid.UUID) ([]domain.Notification, error) {
	return nil, nil
}

func (m *MockNotificationService) CountUnread(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}

func (m *MockNotificationService) MarkRead(_ context.Context, _ uuid.UUID, _ []uuid.UUID) error {
	return nil
}

func (m *MockNotificationService) MarkAllRead(_ context.Context, _ uuid.UUID) error {
	return nil
}

func (m *MockNotificationService) EmailAvailable() bool {
	return false
}

func (m *MockNotificationService) TelegramBotInfo(context.Context, uuid.UUID) (string, bool) {
	return "", false
}

func (m *MockNotificationService) TelegramReachable(context.Context, uuid.UUID) (reachable bool, reason string) {
	return false, ""
}

// ---------------------------------------------------------------------------
// MockAgentService — minimal stub for comment mention tests.
// Only GetBySlug is implemented; all other methods panic.
// ---------------------------------------------------------------------------

type MockAgentService struct {
	mu     sync.RWMutex
	bySlug map[string]*domain.Agent // key: workspaceID.String()+":"+slug
	// errToReturn makes GetBySlug fail. "Nobody by that name" and "the lookup
	// broke" are different answers — the first is a typo the author must be told
	// about, the second is not — and telling them apart needs a mock that can
	// produce both.
	errToReturn error

	registerOutput *RegisterAgentOutput
	registerErr    error

	getByIDOutput *domain.Agent
	getByIDErr    error
	getByIDSet    bool
}

func NewMockAgentService() *MockAgentService {
	return &MockAgentService{bySlug: make(map[string]*domain.Agent)}
}

func (m *MockAgentService) AddAgent(workspaceID uuid.UUID, a *domain.Agent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bySlug[workspaceID.String()+":"+a.Slug] = a
}

func (m *MockAgentService) GetBySlug(_ context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	a := m.bySlug[workspaceID.String()+":"+slug]
	return a, nil
}

// SetRegisterResult configures Register's return value; without it, Register
// still panics — most callers of this mock never exercise it.
func (m *MockAgentService) SetRegisterResult(out *RegisterAgentOutput, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registerOutput, m.registerErr = out, err
}

func (m *MockAgentService) Register(_ context.Context, _ RegisterAgentInput) (*RegisterAgentOutput, error) {
	m.mu.RLock()
	out, err := m.registerOutput, m.registerErr
	m.mu.RUnlock()
	if out == nil && err == nil {
		panic("MockAgentService.Register not implemented")
	}
	return out, err
}

// SetGetByIDResult configures GetByID's return value; without it, GetByID
// still panics — most callers of this mock never exercise it.
func (m *MockAgentService) SetGetByIDResult(a *domain.Agent, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getByIDOutput, m.getByIDErr, m.getByIDSet = a, err, true
}

func (m *MockAgentService) GetByID(_ context.Context, id uuid.UUID) (*domain.Agent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.getByIDSet {
		// Agents registered through AddAgent are found by ID; an unknown ID still
		// panics so a test that never wired the lookup keeps failing loudly.
		for _, a := range m.bySlug {
			if a.ID == id {
				return a, nil
			}
		}
		panic("MockAgentService.GetByID not implemented")
	}
	return m.getByIDOutput, m.getByIDErr
}
func (m *MockAgentService) Update(_ context.Context, _ *domain.Agent) error {
	panic("MockAgentService.Update not implemented")
}
func (m *MockAgentService) Delete(_ context.Context, _ uuid.UUID) error {
	panic("MockAgentService.Delete not implemented")
}
func (m *MockAgentService) List(_ context.Context, _ uuid.UUID, _ repository.AgentFilter, _ pagination.Params) (*pagination.Page[domain.Agent], error) {
	panic("MockAgentService.List not implemented")
}
func (m *MockAgentService) Heartbeat(_ context.Context, _ uuid.UUID, _ *HeartbeatInput) error {
	panic("MockAgentService.Heartbeat not implemented")
}
func (m *MockAgentService) Authenticate(_ context.Context, _, _ string) (*domain.Agent, error) {
	panic("MockAgentService.Authenticate not implemented")
}
func (m *MockAgentService) RotateAPIKey(_ context.Context, _ uuid.UUID) (string, error) {
	panic("MockAgentService.RotateAPIKey not implemented")
}
func (m *MockAgentService) ListSubAgents(_ context.Context, _ uuid.UUID, _ bool) ([]domain.Agent, error) {
	panic("MockAgentService.ListSubAgents not implemented")
}
func (m *MockAgentService) CreateActivityLog(_ context.Context, _ *domain.AgentActivityLog) error {
	panic("MockAgentService.CreateActivityLog not implemented")
}
func (m *MockAgentService) ListActivityLog(_ context.Context, _ uuid.UUID, _ repository.AgentActivityLogFilter, _ pagination.Params) (*pagination.Page[domain.AgentActivityLog], error) {
	panic("MockAgentService.ListActivityLog not implemented")
}
func (m *MockAgentService) TouchLastSeen(_ context.Context, _ uuid.UUID) error {
	panic("MockAgentService.TouchLastSeen not implemented")
}

// ---------------------------------------------------------------------------
// MockEventBusMessageRepository
// ---------------------------------------------------------------------------

type MockEventBusMessageRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.EventBusMessage
	errToReturn error
}

func NewMockEventBusMessageRepository() *MockEventBusMessageRepository {
	return &MockEventBusMessageRepository{items: make(map[uuid.UUID]*domain.EventBusMessage)}
}

func (m *MockEventBusMessageRepository) Create(_ context.Context, msg *domain.EventBusMessage) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[msg.ID] = msg
	return nil
}

func (m *MockEventBusMessageRepository) Upsert(_ context.Context, msg *domain.EventBusMessage) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Upsert: only insert if not already present.
	if _, exists := m.items[msg.ID]; !exists {
		m.items[msg.ID] = msg
	}
	return nil
}

func (m *MockEventBusMessageRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.EventBusMessage, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	msg, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	return msg, nil
}

func (m *MockEventBusMessageRepository) List(_ context.Context, projectID uuid.UUID, _ repository.EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EventBusMessage], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.EventBusMessage
	for _, msg := range m.items {
		if msg.ProjectID == projectID {
			all = append(all, *msg)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

func (m *MockEventBusMessageRepository) ListEnriched(_ context.Context, projectID uuid.UUID, _ repository.EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EnrichedEventBusMessage], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.EnrichedEventBusMessage
	for _, msg := range m.items {
		if msg.ProjectID == projectID {
			all = append(all, domain.EnrichedEventBusMessage{EventBusMessage: *msg})
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

func (m *MockEventBusMessageRepository) DeleteExpired(_ context.Context) (int64, error) {
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}
	return 0, nil
}

// ---------------------------------------------------------------------------
// MockActivityLogRepository
// ---------------------------------------------------------------------------

type MockActivityLogRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.ActivityLog
	errToReturn error
}

func NewMockActivityLogRepository() *MockActivityLogRepository {
	return &MockActivityLogRepository{items: make(map[uuid.UUID]*domain.ActivityLog)}
}

func (m *MockActivityLogRepository) Create(_ context.Context, entry *domain.ActivityLog) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[entry.ID] = entry
	return nil
}

func (m *MockActivityLogRepository) List(_ context.Context, workspaceID uuid.UUID, _ repository.ActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.ActivityLog
	for _, entry := range m.items {
		if entry.WorkspaceID == workspaceID {
			all = append(all, *entry)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

func (m *MockActivityLogRepository) ListByTask(_ context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.ActivityLog
	for _, entry := range m.items {
		if entry.EntityType == "task" && entry.EntityID == taskID {
			all = append(all, *entry)
		}
	}
	return pagination.NewPage(all, len(all), pg), nil
}

func (m *MockActivityLogRepository) Export(_ context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, limit int) ([]domain.ActivityLog, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []domain.ActivityLog
	for _, entry := range m.items {
		if entry.WorkspaceID != workspaceID {
			continue
		}
		if filter.EntityType != nil && entry.EntityType != *filter.EntityType {
			continue
		}
		if filter.Action != nil && entry.Action != *filter.Action {
			continue
		}
		if filter.From != nil && entry.CreatedAt.Before(*filter.From) {
			continue
		}
		if filter.To != nil && entry.CreatedAt.After(*filter.To) {
			continue
		}
		all = append(all, *entry)
		if len(all) >= limit {
			break
		}
	}
	return all, nil
}

// ---------------------------------------------------------------------------
// MockStorageClient
// ---------------------------------------------------------------------------

type MockStorageClient struct {
	mu           sync.RWMutex
	objects      map[string][]byte
	errToReturn  error
	lastFilename string
	// downloads counts calls to Download — how a test proves a size ceiling
	// was enforced BEFORE bodies were fetched, not just that the final result
	// was correctly rejected.
	downloads int
}

func NewMockStorageClient() *MockStorageClient {
	return &MockStorageClient{objects: make(map[string][]byte)}
}

func (m *MockStorageClient) Upload(_ context.Context, key string, reader io.Reader, _ int64, _ string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	m.objects[key] = data
	return nil
}

func (m *MockStorageClient) GetPresignedURL(_ context.Context, key string, expiry time.Duration, _, filename string) (string, error) {
	if m.errToReturn != nil {
		return "", m.errToReturn
	}
	m.mu.Lock()
	m.lastFilename = filename
	m.mu.Unlock()
	return fmt.Sprintf("https://s3.example.com/%s?expiry=%s", key, expiry), nil
}

func (m *MockStorageClient) Delete(_ context.Context, key string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *MockStorageClient) Download(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	m.downloads++
	m.mu.Unlock()
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("object not found: %s", key)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// ---------------------------------------------------------------------------
// MockRulesService — minimal stub that implements RulesService for task tests.
// GetEffectiveAssignmentRules is exercised by applyAutoAssign.
// GetProjectWorkflowRules is exercised by applyReviewAssignee (returns nil by default = no rules).
// All other methods panic to make test gaps immediately obvious.
// ---------------------------------------------------------------------------

type MockRulesService struct {
	effectiveRules *domain.EffectiveAssignmentRules
	workflowRules  *domain.WorkflowRulesResponse
	workflowErr    error
	errToReturn    error
	violations     []domain.RuleViolationLog
}

func NewMockRulesService(rules *domain.EffectiveAssignmentRules) *MockRulesService {
	return &MockRulesService{effectiveRules: rules}
}

func (m *MockRulesService) WithWorkflowRules(r *domain.WorkflowRulesResponse) *MockRulesService {
	m.workflowRules = r
	return m
}

func (m *MockRulesService) GetEffectiveAssignmentRules(_ context.Context, _ uuid.UUID) (*domain.EffectiveAssignmentRules, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	if m.effectiveRules == nil {
		return &domain.EffectiveAssignmentRules{}, nil
	}
	return m.effectiveRules, nil
}

// Remaining RulesService methods — not exercised by task tests.
func (m *MockRulesService) GetTeamDirectory(_ context.Context, _ uuid.UUID) (*domain.TeamDirectory, error) {
	panic("MockRulesService.GetTeamDirectory not implemented")
}
func (m *MockRulesService) GetTeamDirectoryTree(_ context.Context, _ uuid.UUID) (*domain.TeamDirectoryTree, error) {
	panic("MockRulesService.GetTeamDirectoryTree not implemented")
}
func (m *MockRulesService) UpdateAgentProfile(_ context.Context, _ uuid.UUID, _ domain.AgentProfileUpdate) error {
	panic("MockRulesService.UpdateAgentProfile not implemented")
}
func (m *MockRulesService) GetWorkspaceAssignmentRules(_ context.Context, _ uuid.UUID) (*domain.AssignmentRulesConfig, error) {
	panic("MockRulesService.GetWorkspaceAssignmentRules not implemented")
}
func (m *MockRulesService) SetWorkspaceAssignmentRules(_ context.Context, _ uuid.UUID, _ domain.AssignmentRulesConfig) error {
	panic("MockRulesService.SetWorkspaceAssignmentRules not implemented")
}
func (m *MockRulesService) SetProjectAssignmentRules(_ context.Context, _ uuid.UUID, _ domain.AssignmentRulesConfig) error {
	panic("MockRulesService.SetProjectAssignmentRules not implemented")
}
func (m *MockRulesService) GetProjectWorkflowRules(_ context.Context, _ uuid.UUID, _ *uuid.UUID) (*domain.WorkflowRulesResponse, error) {
	return m.workflowRules, m.workflowErr
}
func (m *MockRulesService) SetProjectWorkflowRules(_ context.Context, _ uuid.UUID, _ domain.WorkflowRulesConfig) error {
	panic("MockRulesService.SetProjectWorkflowRules not implemented")
}
func (m *MockRulesService) ListViolations(_ context.Context, _ uuid.UUID, _ int) ([]domain.RuleViolationLog, error) {
	panic("MockRulesService.ListViolations not implemented")
}
func (m *MockRulesService) LogViolation(_ context.Context, v *domain.RuleViolationLog) error {
	m.violations = append(m.violations, *v)
	return nil
}
func (m *MockRulesService) ImportConfig(_ context.Context, _ uuid.UUID, _ []byte) (*domain.ImportResult, error) {
	panic("MockRulesService.ImportConfig not implemented")
}
func (m *MockRulesService) ExportConfig(_ context.Context, _ uuid.UUID) ([]byte, error) {
	panic("MockRulesService.ExportConfig not implemented")
}
func (m *MockRulesService) ImportTeam(_ context.Context, _ uuid.UUID, _ []byte) (*domain.TeamImportResult, error) {
	panic("MockRulesService.ImportTeam not implemented")
}
func (m *MockRulesService) GetWorkflowTemplates(_ context.Context, _ uuid.UUID) (map[string]domain.WorkflowRulesConfig, error) {
	panic("MockRulesService.GetWorkflowTemplates not implemented")
}
func (m *MockRulesService) SetWorkflowTemplates(_ context.Context, _ uuid.UUID, _ map[string]domain.WorkflowRulesConfig) error {
	panic("MockRulesService.SetWorkflowTemplates not implemented")
}

// ---------------------------------------------------------------------------
// MockUserRepository
// ---------------------------------------------------------------------------

// MockUserRepository implements repository.UserRepository. Users are keyed by
// "<workspaceID>/<username>" for GetByUsername lookups and by ID for GetByID.
type MockUserRepository struct {
	mu            sync.RWMutex
	byUsername    map[string]*domain.User
	byID          map[uuid.UUID]*domain.User
	searchResults []domain.User
	errToReturn   error
}

func NewMockUserRepository() *MockUserRepository {
	return &MockUserRepository{
		byUsername: make(map[string]*domain.User),
		byID:       make(map[uuid.UUID]*domain.User),
	}
}

// AddUser registers a user resolvable by GetByUsername in the given workspace and by ID.
func (m *MockUserRepository) AddUser(workspaceID uuid.UUID, u *domain.User) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byUsername[workspaceID.String()+"/"+u.Username] = u
	m.byID[u.ID] = u
}

func (m *MockUserRepository) GetByUsername(_ context.Context, workspaceID uuid.UUID, username string) (*domain.User, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.byUsername[workspaceID.String()+"/"+username]
	if !ok {
		return nil, nil
	}
	return u, nil
}

func (m *MockUserRepository) Create(_ context.Context, u *domain.User) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byID[u.ID] = u
	return nil
}

func (m *MockUserRepository) UsernameExists(_ context.Context, _ string) (bool, error) {
	return false, m.errToReturn
}

func (m *MockUserRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.byID[id]
	if !ok {
		return nil, nil
	}
	return u, nil
}

func (m *MockUserRepository) GetByEmail(_ context.Context, email string) (*domain.User, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, u := range m.byID {
		if u.Email == email {
			return u, nil
		}
	}
	return nil, nil
}

// Update persists a copy rather than the caller's pointer, so a test that
// asserts a write really happened cannot be satisfied by the service having
// mutated the struct GetByID handed it.
func (m *MockUserRepository) Update(_ context.Context, u *domain.User) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored := *u
	m.byID[u.ID] = &stored
	return nil
}

func (m *MockUserRepository) SearchAddableUsers(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.User, error) {
	return m.searchResults, m.errToReturn
}

func (m *MockUserRepository) SearchInWorkspace(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.User, error) {
	return nil, nil
}

func (m *MockUserRepository) GetByUsernameGlobal(_ context.Context, username string) (*domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, u := range m.byID {
		if u.Username == username {
			return u, nil
		}
	}
	return nil, nil
}

func (m *MockUserRepository) Count(_ context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.byID), nil
}

// UpdateEmail mirrors the unique index on lower(email): an address held by a
// different account is refused with repository.ErrEmailTaken.
func (m *MockUserRepository) UpdateEmail(_ context.Context, userID uuid.UUID, email string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, u := range m.byID {
		if id != userID && strings.EqualFold(u.Email, email) {
			return repository.ErrEmailTaken
		}
	}
	u, ok := m.byID[userID]
	if !ok {
		return nil
	}
	stored := *u
	stored.Email = email
	m.byID[userID] = &stored
	return nil
}

func (m *MockUserRepository) UpdatePasswordHash(_ context.Context, userID uuid.UUID, hash string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[userID]
	if !ok {
		return nil
	}
	stored := *u
	stored.PasswordHash = hash
	m.byID[userID] = &stored
	return nil
}

// ---------------------------------------------------------------------------
// MockProjectMemberRepository
// ---------------------------------------------------------------------------

type MockProjectMemberRepository struct {
	mu                 sync.RWMutex
	members            []*domain.ProjectMember
	listByWSUserErr    error
	listByWSAgentErr   error
	createErr          error
	updateRoleAgentErr error
	deleteAgentErr     error
}

// SetListByWorkspaceAndUserErr makes ListByWorkspaceAndUser fail — used to
// exercise a caller's error path without a real broken database.
func (m *MockProjectMemberRepository) SetListByWorkspaceAndUserErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listByWSUserErr = err
}

// SetListByWorkspaceAndAgentErr makes ListByWorkspaceAndAgent fail — used to
// exercise a caller's error path without a real broken database.
func (m *MockProjectMemberRepository) SetListByWorkspaceAndAgentErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listByWSAgentErr = err
}

// SetCreateErr makes every subsequent Create fail — used to exercise a
// caller's error path without a real broken database.
func (m *MockProjectMemberRepository) SetCreateErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createErr = err
}

// SetUpdateRoleAgentErr makes every subsequent UpdateRoleAgent fail — used to
// exercise a caller's error path without a real broken database.
func (m *MockProjectMemberRepository) SetUpdateRoleAgentErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateRoleAgentErr = err
}

// SetDeleteAgentErr makes every subsequent DeleteAgent fail — used to
// exercise a caller's error path without a real broken database.
func (m *MockProjectMemberRepository) SetDeleteAgentErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteAgentErr = err
}

func NewMockProjectMemberRepository() *MockProjectMemberRepository {
	return &MockProjectMemberRepository{}
}

func (m *MockProjectMemberRepository) Create(_ context.Context, pm *domain.ProjectMember) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createErr != nil {
		return m.createErr
	}
	m.members = append(m.members, pm)
	return nil
}

func (m *MockProjectMemberRepository) ExistsMember(_ context.Context, projectID uuid.UUID, userID, agentID *uuid.UUID) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, pm := range m.members {
		if pm.ProjectID != projectID {
			continue
		}
		if userID != nil && pm.UserID != nil && *pm.UserID == *userID {
			return true, nil
		}
		if agentID != nil && pm.AgentID != nil && *pm.AgentID == *agentID {
			return true, nil
		}
	}
	return false, nil
}

func (m *MockProjectMemberRepository) GetByProjectAndUser(_ context.Context, projectID, userID uuid.UUID) (*domain.ProjectMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, pm := range m.members {
		if pm.ProjectID == projectID && pm.UserID != nil && *pm.UserID == userID {
			return pm, nil
		}
	}
	return nil, nil
}

func (m *MockProjectMemberRepository) GetByProjectAndAgent(_ context.Context, projectID, agentID uuid.UUID) (*domain.ProjectMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, pm := range m.members {
		if pm.ProjectID == projectID && pm.AgentID != nil && *pm.AgentID == agentID {
			return pm, nil
		}
	}
	return nil, nil
}

// List returns the members Create()-ed for projectID, wrapped with no
// User/Agent enrichment (no test currently asserts on those fields — they
// stayed nil in the pre-existing always-nil stub too). Real, not a stub:
// AddMember/AddAgentMember both look up their own just-created row through
// this exact method to build their return value, so a stub here made every
// successful add() silently fail with "could not retrieve created member"
// regardless of what the service logic actually did.
func (m *MockProjectMemberRepository) List(_ context.Context, projectID uuid.UUID) ([]domain.ProjectMemberWithUser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.ProjectMemberWithUser
	for _, pm := range m.members {
		if pm.ProjectID != projectID {
			continue
		}
		out = append(out, domain.ProjectMemberWithUser{ProjectMember: *pm})
	}
	return out, nil
}

func (m *MockProjectMemberRepository) UpdateRole(_ context.Context, projectID, userID uuid.UUID, role string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, pm := range m.members {
		if pm.ProjectID == projectID && pm.UserID != nil && *pm.UserID == userID {
			pm.Role = role
			break
		}
	}
	return nil
}

func (m *MockProjectMemberRepository) Delete(_ context.Context, projectID, userID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, pm := range m.members {
		if pm.ProjectID == projectID && pm.UserID != nil && *pm.UserID == userID {
			m.members = append(m.members[:i], m.members[i+1:]...)
			break
		}
	}
	return nil
}

func (m *MockProjectMemberRepository) DeleteAgent(_ context.Context, _, _ uuid.UUID) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.deleteAgentErr
}

func (m *MockProjectMemberRepository) DeleteByWorkspaceAndUser(_ context.Context, _, _ uuid.UUID) ([]domain.ProjectMember, error) {
	return nil, nil
}

// ListByWorkspaceAndUser filters by userID only — this in-memory stand-in
// has no project/workspace join available, and no current caller of it
// spans more than one workspace's projects in the same test.
func (m *MockProjectMemberRepository) ListByWorkspaceAndUser(_ context.Context, _, userID uuid.UUID) ([]domain.ProjectMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.listByWSUserErr != nil {
		return nil, m.listByWSUserErr
	}
	var out []domain.ProjectMember
	for _, pm := range m.members {
		if pm.UserID != nil && *pm.UserID == userID {
			out = append(out, *pm)
		}
	}
	return out, nil
}

// ListByWorkspaceAndAgent is ListByWorkspaceAndUser's connector-agent
// counterpart, same no-workspace-join caveat.
func (m *MockProjectMemberRepository) ListByWorkspaceAndAgent(_ context.Context, _, agentID uuid.UUID) ([]domain.ProjectMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.listByWSAgentErr != nil {
		return nil, m.listByWSAgentErr
	}
	var out []domain.ProjectMember
	for _, pm := range m.members {
		if pm.AgentID != nil && *pm.AgentID == agentID {
			out = append(out, *pm)
		}
	}
	return out, nil
}

// UpdateRoleAgent mutates the in-memory row in place so a resync test can
// observe the corrected role through a follow-up List/ListByWorkspaceAndAgent
// call.
func (m *MockProjectMemberRepository) UpdateRoleAgent(_ context.Context, projectID, agentID uuid.UUID, role string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updateRoleAgentErr != nil {
		return m.updateRoleAgentErr
	}
	for _, pm := range m.members {
		if pm.ProjectID == projectID && pm.AgentID != nil && *pm.AgentID == agentID {
			pm.Role = role
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// fakeTaskMover — minimal TaskService double for comment-triage tests
// ---------------------------------------------------------------------------

// moveCall records a single MoveTask invocation.
type moveCall struct {
	taskID uuid.UUID
	input  MoveTaskInput
}

// fakeTaskMover satisfies the TaskService interface by embedding it (all unused
// methods are nil and would panic if called). Only MoveTask is implemented — it
// records calls so tests can assert the auto-triage move happened.
type humanGateCall struct {
	taskID uuid.UUID
	value  bool
}

type classSetCall struct {
	taskID uuid.UUID
	class  domain.HumanGateClass
}

type fakeTaskMover struct {
	TaskService
	mu           sync.Mutex
	moves        []moveCall
	gateSetCalls []humanGateCall
	// armCalls records the full ArmHumanGateInput of every arm. gateSetCalls above
	// still gets a value:true entry per arm, so the earlier assertions ("the
	// gate was armed / was not armed") keep asserting exactly what they always did —
	// the arming CALL changed shape, the delivery it stands for did not.
	armCalls      []domain.ArmHumanGateInput
	classSetCalls []classSetCall
	err           error
	// triageStrict/triageParkDueHours let a test opt this fake into the
	// triage-entry gate's non-default (strict) behaviour; zero-value (false, 0)
	// matches every pre-existing test's expectation of the old, ungated path.
	triageStrict       bool
	triageParkDueHours int
}

func (f *fakeTaskMover) MoveTask(_ context.Context, taskID uuid.UUID, input MoveTaskInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves = append(f.moves, moveCall{taskID: taskID, input: input})
	return f.err
}

// GetByID: the fake holds no tasks; comment-layer code that re-reads the task after a
// gate release gets "not found" and reports "not moved".
func (f *fakeTaskMover) GetByID(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
	return nil, nil
}

func (f *fakeTaskMover) ArmHumanGate(_ context.Context, in domain.ArmHumanGateInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armCalls = append(f.armCalls, in)
	f.gateSetCalls = append(f.gateSetCalls, humanGateCall{taskID: in.TaskID, value: true})
	if in.Class != "" {
		f.classSetCalls = append(f.classSetCalls, classSetCall{taskID: in.TaskID, class: in.Class})
	}
	return nil
}

func (f *fakeTaskMover) humanGateArmCalls() []domain.ArmHumanGateInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.ArmHumanGateInput(nil), f.armCalls...)
}

func (f *fakeTaskMover) ClearHumanGate(ctx context.Context, taskID uuid.UUID) error {
	return f.SetHumanGate(ctx, taskID, false)
}

func (f *fakeTaskMover) SetHumanGate(_ context.Context, taskID uuid.UUID, value bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gateSetCalls = append(f.gateSetCalls, humanGateCall{taskID: taskID, value: value})
	return nil
}

func (f *fakeTaskMover) SetHumanGateClass(_ context.Context, taskID uuid.UUID, class domain.HumanGateClass) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.classSetCalls = append(f.classSetCalls, classSetCall{taskID: taskID, class: class})
	return nil
}

func (f *fakeTaskMover) TriageEntryGate(_ context.Context, task *domain.Task) (ok, strict bool) {
	if !f.triageStrict {
		return true, false
	}
	return qualifiesForTriage(task), true
}
func (f *fakeTaskMover) TriageEntryStrict(_ context.Context, _ uuid.UUID) bool { return f.triageStrict }
func (f *fakeTaskMover) TriageParkDueHours(_ context.Context, _ uuid.UUID) int {
	if f.triageParkDueHours <= 0 {
		return domain.DefaultTriageParkDueHours
	}
	return f.triageParkDueHours
}

func (f *fakeTaskMover) ShipTask(_ context.Context, _ uuid.UUID, _ bool) error { return nil }
func (f *fakeTaskMover) SetRuntimeState(_ context.Context, _ uuid.UUID, _ *domain.RuntimeState) (*domain.RuntimeState, error) {
	return nil, nil
}
func (f *fakeTaskMover) SetDodCheck(_ context.Context, _ uuid.UUID, _, _, _ string) error {
	return nil
}

func (f *fakeTaskMover) calls() []moveCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]moveCall(nil), f.moves...)
}

func (f *fakeTaskMover) humanGateCalls() []humanGateCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]humanGateCall(nil), f.gateSetCalls...)
}

func (f *fakeTaskMover) classCalls() []classSetCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]classSetCall(nil), f.classSetCalls...)
}

// ---------------------------------------------------------------------------
// MockProjectIntegrationRepository
// ---------------------------------------------------------------------------

type MockProjectIntegrationRepository struct {
	bySlug map[string]*domain.ProjectIntegration
	byKey  map[uuid.UUID]map[string]*domain.ProjectIntegration
	err    error
}

func NewMockProjectIntegrationRepository() *MockProjectIntegrationRepository {
	return &MockProjectIntegrationRepository{
		bySlug: make(map[string]*domain.ProjectIntegration),
		byKey:  make(map[uuid.UUID]map[string]*domain.ProjectIntegration),
	}
}

func (m *MockProjectIntegrationRepository) Get(_ context.Context, projectID uuid.UUID, intType string) (*domain.ProjectIntegration, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.byKey[projectID] == nil {
		return nil, nil
	}
	pi, ok := m.byKey[projectID][intType]
	if !ok {
		return nil, nil
	}
	return pi, nil
}

func (m *MockProjectIntegrationRepository) GetByShareSlug(_ context.Context, shareSlug string) (*domain.ProjectIntegration, error) {
	if m.err != nil {
		return nil, m.err
	}
	pi, ok := m.bySlug[shareSlug]
	if !ok {
		return nil, nil
	}
	return pi, nil
}

func (m *MockProjectIntegrationRepository) Upsert(_ context.Context, pi *domain.ProjectIntegration) error {
	if m.err != nil {
		return m.err
	}
	if m.byKey[pi.ProjectID] == nil {
		m.byKey[pi.ProjectID] = make(map[string]*domain.ProjectIntegration)
	}
	// Mirror the real upsertQuery: an empty AgentKey keeps the stored one.
	if prev := m.byKey[pi.ProjectID][pi.Type]; prev != nil && pi.AgentKey == "" {
		pi.AgentKey = prev.AgentKey
	}
	m.byKey[pi.ProjectID][pi.Type] = pi
	return nil
}

func (m *MockProjectIntegrationRepository) Delete(_ context.Context, projectID uuid.UUID, intType string) error {
	if m.err != nil {
		return m.err
	}
	if m.byKey[projectID] != nil {
		delete(m.byKey[projectID], intType)
	}
	return nil
}

func (m *MockProjectIntegrationRepository) ListByProject(_ context.Context, projectID uuid.UUID) ([]domain.ProjectIntegration, error) {
	if m.err != nil {
		return nil, m.err
	}
	var result []domain.ProjectIntegration
	for _, pi := range m.byKey[projectID] {
		result = append(result, *pi)
	}
	return result, nil
}

func (m *MockProjectIntegrationRepository) ListEnabledByType(_ context.Context, intType string) ([]domain.ProjectIntegration, error) {
	if m.err != nil {
		return nil, m.err
	}
	var result []domain.ProjectIntegration
	for _, byType := range m.byKey {
		if pi, ok := byType[intType]; ok && pi.Enabled {
			result = append(result, *pi)
		}
	}
	return result, nil
}

func (m *MockProjectIntegrationRepository) SetKeyExpiry(_ context.Context, projectID uuid.UUID, intType string, expiresAt *time.Time, source string) error {
	if m.err != nil {
		return m.err
	}
	pi, ok := m.byKey[projectID][intType]
	if !ok {
		return apierror.NotFound("ProjectIntegration")
	}
	pi.KeyExpiresAt = expiresAt
	if expiresAt != nil {
		src := source
		pi.KeyExpirySource = &src
	} else {
		pi.KeyExpirySource = nil
	}
	return nil
}

func (m *MockProjectIntegrationRepository) RecordSyncCheck(_ context.Context, projectID uuid.UUID, intType string, checkedAt time.Time, status, errMsg string) error {
	if m.err != nil {
		return m.err
	}
	pi, ok := m.byKey[projectID][intType]
	if !ok {
		return apierror.NotFound("ProjectIntegration")
	}
	checked := checkedAt
	pi.LastSyncCheckedAt = &checked
	st := status
	pi.LastSyncStatus = &st
	if status == "error" && errMsg != "" {
		msg := errMsg
		pi.LastSyncError = &msg
	} else {
		pi.LastSyncError = nil
	}
	return nil
}

var _ repository.ProjectIntegrationRepository = (*MockProjectIntegrationRepository)(nil)

// ---------------------------------------------------------------------------
// MockVCSLinkRepository
// ---------------------------------------------------------------------------

type MockVCSLinkRepository struct {
	mu          sync.RWMutex
	items       []domain.VCSLink
	errToReturn error
}

func NewMockVCSLinkRepository() *MockVCSLinkRepository {
	return &MockVCSLinkRepository{}
}

func (m *MockVCSLinkRepository) Create(_ context.Context, link *domain.VCSLink) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append(m.items, *link)
	return nil
}

func (m *MockVCSLinkRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.VCSLink, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, l := range m.items {
		if l.ID == id {
			cp := l
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *MockVCSLinkRepository) Delete(_ context.Context, _ uuid.UUID) error {
	return m.errToReturn
}

func (m *MockVCSLinkRepository) ListByTask(_ context.Context, taskID uuid.UUID) ([]domain.VCSLink, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.VCSLink
	for _, l := range m.items {
		if l.TaskID == taskID {
			out = append(out, l)
		}
	}
	return out, nil
}

func (m *MockVCSLinkRepository) Upsert(_ context.Context, link *domain.VCSLink) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, l := range m.items {
		if l.TaskID == link.TaskID && l.Provider == link.Provider && l.LinkType == link.LinkType && l.ExternalID == link.ExternalID {
			// Mirrors real Postgres: ON CONFLICT DO UPDATE never touches
			// id/created_at — preserve them and reflect that back into the
			// caller's link, same contract as VCSLinkRepo.Upsert.
			link.ID = l.ID
			link.CreatedAt = l.CreatedAt
			m.items[i] = *link
			return false, nil
		}
	}
	m.items = append(m.items, *link)
	return true, nil
}

func (m *MockVCSLinkRepository) ConfirmGitLabMR(_ context.Context, taskID, id uuid.UUID, status domain.VCSLinkStatus, headSHA string, mergedAt *time.Time) (*domain.VCSLink, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		l := &m.items[i]
		if l.ID != id || l.TaskID != taskID || l.Provider != domain.VCSProviderGitLab || l.LinkType != domain.VCSLinkTypePR {
			continue
		}
		patch, _ := json.Marshal(map[string]string{domain.VCSLinkMetaHeadSHA: headSHA})
		l.Metadata = mergeFakeMetadata(l.Metadata, patch)
		l.Status = status
		now := time.Now().UTC()
		l.StatusSyncedAt = &now
		if status != domain.VCSLinkStatusMerged {
			l.MergedAt = nil
		} else if l.MergedAt == nil {
			l.MergedAt = mergedAt
		}
		return l, nil
	}
	return nil, nil
}

func (m *MockVCSLinkRepository) SetMergedAt(_ context.Context, id uuid.UUID, at time.Time) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		l := &m.items[i]
		if l.ID != id || at.IsZero() || l.MergedAt != nil || l.Status != domain.VCSLinkStatusMerged {
			continue
		}
		u := at.UTC()
		l.MergedAt = &u
		return true, nil
	}
	return false, nil
}

func (m *MockVCSLinkRepository) ListMergedPRLinksWithoutMergedAt(_ context.Context, afterID uuid.UUID, limit int) ([]domain.VCSLink, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.VCSLink
	for _, l := range m.items {
		if l.LinkType == domain.VCSLinkTypePR && l.Status == domain.VCSLinkStatusMerged && l.MergedAt == nil &&
			l.ID.String() > afterID.String() {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID.String() < out[j].ID.String() })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MockVCSLinkRepository) MergeMetadata(_ context.Context, taskID, id uuid.UUID, patch json.RawMessage) (*domain.VCSLink, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		l := &m.items[i]
		if l.ID != id || l.TaskID != taskID || l.LinkType != domain.VCSLinkTypePR && l.LinkType != domain.VCSLinkTypeCommit {
			continue
		}
		merged := map[string]json.RawMessage{}
		_ = json.Unmarshal(l.Metadata, &merged)
		var p map[string]json.RawMessage
		_ = json.Unmarshal(patch, &p)
		for k, v := range p {
			merged[k] = v
		}
		l.Metadata, _ = json.Marshal(merged)
		cp := *l
		return &cp, nil
	}
	return nil, nil
}

func (m *MockVCSLinkRepository) SetPipelineStatus(_ context.Context, id uuid.UUID, pipelineID int64, status, sha string) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		if m.items[i].ID != id {
			continue
		}
		if m.items[i].PipelineID != nil && *m.items[i].PipelineID > pipelineID {
			return false, nil
		}
		m.items[i].PipelineID, m.items[i].PipelineStatus = &pipelineID, &status
		var meta map[string]interface{}
		_ = json.Unmarshal(m.items[i].Metadata, &meta)
		if meta == nil {
			meta = map[string]interface{}{}
		}
		meta[domain.VCSLinkMetaPipelineSHA] = strings.TrimSpace(sha)
		m.items[i].Metadata, _ = json.Marshal(meta)
		return true, nil
	}
	return false, nil
}

func (m *MockVCSLinkRepository) ListOpenTasksWithMergedPR(_ context.Context, _, _ int) ([]repository.MergedPROpenTask, error) {
	return nil, m.errToReturn
}

func (m *MockVCSLinkRepository) ProjectHasPRLinkToRepo(_ context.Context, _ uuid.UUID, _ string) (bool, error) {
	return false, m.errToReturn
}

func (m *MockVCSLinkRepository) ListByExternalID(_ context.Context, provider domain.VCSProvider, linkType domain.VCSLinkType, externalID string) ([]domain.VCSLink, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.VCSLink
	for _, l := range m.items {
		if l.Provider == provider && l.LinkType == linkType && l.ExternalID == externalID {
			out = append(out, l)
		}
	}
	return out, nil
}

var _ repository.VCSLinkRepository = (*MockVCSLinkRepository)(nil)

// ---------------------------------------------------------------------------
// MockRuleRepository — minimal stub for evaluator unit tests.
// Only CountTasksByAssigneeAndCategory is implemented; all other methods panic.
// ---------------------------------------------------------------------------

type MockRuleRepository struct {
	mu    sync.RWMutex
	count int
	err   error
}

func NewMockRuleRepository(count int) *MockRuleRepository {
	return &MockRuleRepository{count: count}
}

func (m *MockRuleRepository) SetCount(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.count = n
}

func (m *MockRuleRepository) CountTasksByAssigneeAndCategory(_ context.Context, _, _ uuid.UUID, _ string, _ []string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.count, m.err
}

func (m *MockRuleRepository) Create(_ context.Context, _ *domain.Rule) error {
	panic("MockRuleRepository.Create not implemented")
}
func (m *MockRuleRepository) GetByID(_ context.Context, _ uuid.UUID) (*domain.Rule, error) {
	panic("MockRuleRepository.GetByID not implemented")
}
func (m *MockRuleRepository) Update(_ context.Context, _ *domain.Rule) error {
	panic("MockRuleRepository.Update not implemented")
}
func (m *MockRuleRepository) Delete(_ context.Context, _ uuid.UUID) error {
	panic("MockRuleRepository.Delete not implemented")
}
func (m *MockRuleRepository) ListByWorkspace(_ context.Context, _ uuid.UUID, _ bool) ([]domain.Rule, error) {
	panic("MockRuleRepository.ListByWorkspace not implemented")
}
func (m *MockRuleRepository) ListByProject(_ context.Context, _ uuid.UUID, _ bool) ([]domain.Rule, error) {
	panic("MockRuleRepository.ListByProject not implemented")
}
func (m *MockRuleRepository) ListByAgent(_ context.Context, _ uuid.UUID, _ bool) ([]domain.Rule, error) {
	panic("MockRuleRepository.ListByAgent not implemented")
}
func (m *MockRuleRepository) GetEffective(_ context.Context, _ uuid.UUID, _, _ *uuid.UUID) ([]domain.Rule, error) {
	panic("MockRuleRepository.GetEffective not implemented")
}

var _ repository.RuleRepository = (*MockRuleRepository)(nil)

// ---------------------------------------------------------------------------
// MockWorkspaceMembershipReader — the human half of the assignee tenancy guard.
// ---------------------------------------------------------------------------

// MockWorkspaceMembershipReader answers service.WorkspaceMembershipReader.
//
// Default-allow inside defaultWorkspace mirrors what MockProjectRepository does
// for projects: the ordinary service test has no workspace_members fixture and is
// not about membership. A test that needs a user REFUSED names a different
// workspace, or calls Deny.
type MockWorkspaceMembershipReader struct {
	mu          sync.RWMutex
	permissive  bool
	allowed     map[string]bool
	denied      map[string]bool
	errToReturn error
}

// NewMembershipTableReader models an actual workspace_members table: nobody is a
// member until Allow says so.
//
// The first version of this mock returned "true for any user, as long as the
// WORKSPACE is the default one" — which never looked at the user at all, so the
// foreign-user test passed a foreign user and got a cheerful yes. A membership
// mock that ignores the principal cannot fail the test it exists for.
func NewMembershipTableReader() *MockWorkspaceMembershipReader {
	return &MockWorkspaceMembershipReader{
		allowed: make(map[string]bool),
		denied:  make(map[string]bool),
	}
}

// NewPermissiveWorkspaceMembershipReader treats every user as a member of every
// workspace except pairs passed to Deny.
//
// For tests that are about ENROLMENT rather than tenancy and that mint their own
// workspace ids: forcing each of them to also build a membership fixture would be
// noise, and the tenancy rule itself is proven by the tests that use the strict
// reader. The agent half of the guard stays live either way — it reads the agent
// directory, not this.
func NewPermissiveWorkspaceMembershipReader() *MockWorkspaceMembershipReader {
	return &MockWorkspaceMembershipReader{
		permissive: true,
		allowed:    make(map[string]bool),
		denied:     make(map[string]bool),
	}
}

// Allow records a workspace_members row.
func (m *MockWorkspaceMembershipReader) Allow(workspaceID, userID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allowed[workspaceID.String()+"/"+userID.String()] = true
}

// Deny marks one (workspace, user) pair as a non-member.
func (m *MockWorkspaceMembershipReader) Deny(workspaceID, userID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.denied[workspaceID.String()+"/"+userID.String()] = true
}

// FailWith makes every lookup return an error, so a test can prove the guard
// refuses when it cannot read rather than assuming a "no".
func (m *MockWorkspaceMembershipReader) FailWith(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errToReturn = err
}

func (m *MockWorkspaceMembershipReader) IsWorkspaceMember(_ context.Context, workspaceID, userID uuid.UUID) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	if m.denied[workspaceID.String()+"/"+userID.String()] {
		return false, nil
	}
	if m.permissive {
		return true, nil
	}
	return m.allowed[workspaceID.String()+"/"+userID.String()], nil
}

// ---------------------------------------------------------------------------
// MockDocumentRepository
// ---------------------------------------------------------------------------

// MockDocumentRepository is an in-memory repository.DocumentRepository.
//
// workspaceOf maps a project to its tenant so that GetByIDInWorkspace can refuse
// a document belonging to another one — the cross-tenant behaviour is the point
// of several of the tests, so the mock has to be able to get it wrong.
type MockDocumentRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.Document
	workspaceOf map[uuid.UUID]uuid.UUID
	searchText  map[uuid.UUID]string
	// failSearchTextOnly makes SetSearchText fail while every other call
	// succeeds — the shape needed to prove that a failed INDEX write does not
	// fail the document write.
	failSearchTextOnly bool
	errToReturn        error
	createErr          error
	// beforeUpdate runs once, inside Update, before the version is compared. It is
	// how a test lands a competing write in the gap between "the service read the
	// document" and "the service wrote it" without needing real concurrency.
	beforeUpdate func()
	// aliases mirrors document_path_aliases: projectID|path -> document id.
	aliases map[string]uuid.UUID
}

func NewMockDocumentRepository() *MockDocumentRepository {
	return &MockDocumentRepository{
		items:       make(map[uuid.UUID]*domain.Document),
		workspaceOf: make(map[uuid.UUID]uuid.UUID),
	}
}

// WithProjectWorkspace declares which tenant a project belongs to.
func (m *MockDocumentRepository) WithProjectWorkspace(projectID, workspaceID uuid.UUID) *MockDocumentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workspaceOf[projectID] = workspaceID
	return m
}

// Seed inserts a document directly, bypassing Create.
func (m *MockDocumentRepository) Seed(doc *domain.Document) *MockDocumentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := *doc
	m.items[doc.ID] = &copied
	return m
}

func (m *MockDocumentRepository) Create(_ context.Context, doc *domain.Document) error {
	if m.createErr != nil {
		return m.createErr
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := *doc
	m.items[doc.ID] = &copied
	return nil
}

func (m *MockDocumentRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.Document, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	doc, ok := m.items[id]
	if !ok || doc.DeletedAt != nil {
		return nil, nil
	}
	copied := *doc
	return &copied, nil
}

func (m *MockDocumentRepository) GetByIDInWorkspace(_ context.Context, id, workspaceID uuid.UUID) (*domain.Document, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	doc, ok := m.items[id]
	if !ok || doc.DeletedAt != nil {
		return nil, nil
	}
	if m.workspaceOf[doc.ProjectID] != workspaceID {
		return nil, nil
	}
	copied := *doc
	return &copied, nil
}

// Update mirrors the real conditional write: the version compare, the bump and
// the field writes happen together under the lock, so a test can drive two
// interleaved writers and see the same refusal production would give.
//
// beforeUpdate, when set, runs after the row has been read and before it is
// compared — the seam a test uses to land a competing write in the middle of
// this one.
func (m *MockDocumentRepository) Update(_ context.Context, doc *domain.Document, expectedVersion *int, bumpVersion bool) (int, error) {
	// The hook runs before errToReturn is read, so a test can arm a failure that
	// applies to this write only and not to the read that preceded it.
	if m.beforeUpdate != nil {
		hook := m.beforeUpdate
		m.beforeUpdate = nil
		hook()
	}
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.items[doc.ID]
	if !ok || existing.DeletedAt != nil {
		return 0, apierror.NotFound("Document")
	}
	if expectedVersion != nil && existing.Version != *expectedVersion {
		return existing.Version, repository.ErrDocumentVersionMismatch
	}

	newVersion := existing.Version
	if bumpVersion {
		newVersion++
	}
	// Mirrors recordPathAliasesOnMove: a change of parent records the old full
	// path of the document and its live subtree before the write lands.
	if !sameDocParent(existing.ParentID, doc.ParentID) {
		if m.aliases == nil {
			m.aliases = make(map[string]uuid.UUID)
		}
		var record func(id uuid.UUID)
		record = func(id uuid.UUID) {
			m.aliases[existing.ProjectID.String()+"|"+m.pathOfLocked(id)] = id
			for _, d := range m.items {
				if d.ParentID != nil && *d.ParentID == id && d.DeletedAt == nil {
					record(d.ID)
				}
			}
		}
		record(existing.ID)
	}
	copied := *doc
	copied.Version = newVersion
	// Mirrors COALESCE(NULLIF($10, ''), storage_key): the pointer moves only when
	// this write brought a body, never back to whatever the caller had read.
	copied.StorageKey = existing.StorageKey
	if doc.NewStorageKey != "" {
		copied.StorageKey = doc.NewStorageKey
	}
	copied.NewStorageKey = ""
	m.items[doc.ID] = &copied
	return newVersion, nil
}

// GetByPathInProject walks the slug path the same way the recursive CTE does,
// including the part that matters: a soft-deleted document is not a step, at any
// level.
func (m *MockDocumentRepository) GetByPathInProject(_ context.Context, projectID uuid.UUID, segments []string) (*domain.Document, int, error) {
	if m.errToReturn != nil {
		return nil, 0, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var parent *uuid.UUID
	var current *domain.Document
	for depth, slug := range segments {
		current = nil
		for _, d := range m.items {
			if d.ProjectID != projectID || d.DeletedAt != nil || d.Slug != slug {
				continue
			}
			if (parent == nil) != (d.ParentID == nil) {
				continue
			}
			if parent != nil && *parent != *d.ParentID {
				continue
			}
			current = d
			break
		}
		if current == nil {
			return nil, depth, nil
		}
		id := current.ID
		parent = &id
	}
	copied := *current
	return &copied, len(segments), nil
}

func sameDocParent(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// pathOfLocked builds a document's full slug path by walking up its parents.
// Caller holds m.mu.
func (m *MockDocumentRepository) pathOfLocked(id uuid.UUID) string {
	var parts []string
	for cur, ok := m.items[id]; ok; {
		parts = append([]string{cur.Slug}, parts...)
		if cur.ParentID == nil {
			break
		}
		cur, ok = m.items[*cur.ParentID]
	}
	return strings.Join(parts, "/")
}

func (m *MockDocumentRepository) GetByPathAlias(_ context.Context, projectID uuid.UUID, path string) (*domain.Document, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.aliases[projectID.String()+"|"+path]
	if !ok {
		return nil, nil
	}
	d, ok := m.items[id]
	if !ok || d.DeletedAt != nil || d.ProjectID != projectID {
		return nil, nil
	}
	copied := *d
	return &copied, nil
}

func (m *MockDocumentRepository) FindLiveBySlug(_ context.Context, projectID uuid.UUID, slug string, limit int) ([]repository.DocumentPathHit, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var hits []repository.DocumentPathHit
	for _, d := range m.items {
		if d.ProjectID == projectID && d.DeletedAt == nil && d.Slug == slug {
			hits = append(hits, repository.DocumentPathHit{ID: d.ID, Path: m.pathOfLocked(d.ID)})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Path < hits[j].Path })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func (m *MockDocumentRepository) PathOf(_ context.Context, id uuid.UUID) (string, error) {
	if m.errToReturn != nil {
		return "", m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.items[id]
	if !ok || d.DeletedAt != nil {
		return "", nil
	}
	return m.pathOfLocked(id), nil
}

func (m *MockDocumentRepository) SoftDelete(_ context.Context, id uuid.UUID, at time.Time, by uuid.UUID, byType domain.ActorType) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	doc, ok := m.items[id]
	if !ok || doc.DeletedAt != nil {
		return apierror.NotFound("Document")
	}
	// Mirrors the recursive statement in the real repository: the subtree goes
	// with the document, or a child outlives its parent — and every row it touches
	// records who made the change, the delete included.
	stamp := at
	editor, editorType := by, byType
	var markSubtree func(parent uuid.UUID)
	markSubtree = func(parent uuid.UUID) {
		for _, d := range m.items {
			if d.ParentID != nil && *d.ParentID == parent && d.DeletedAt == nil {
				d.DeletedAt = &stamp
				d.UpdatedBy = &editor
				d.UpdatedByType = &editorType
				markSubtree(d.ID)
			}
		}
	}
	doc.DeletedAt = &stamp
	doc.UpdatedBy = &editor
	doc.UpdatedByType = &editorType
	markSubtree(id)
	return nil
}

func (m *MockDocumentRepository) ListByProject(_ context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Document], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var items []domain.Document
	for _, d := range m.items {
		if d.ProjectID == projectID && d.DeletedAt == nil {
			items = append(items, *d)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Position != items[j].Position {
			return items[i].Position < items[j].Position
		}
		return items[i].CreatedAt.Before(items[j].CreatedAt)
	})
	return pagination.NewPage(items, len(items), pg), nil
}

func (m *MockDocumentRepository) HasAncestor(_ context.Context, docID, ancestorID uuid.UUID) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := map[uuid.UUID]bool{}
	cur, ok := m.items[docID]
	for ok && cur != nil && cur.ParentID != nil && !seen[*cur.ParentID] {
		if *cur.ParentID == ancestorID {
			return true, nil
		}
		seen[*cur.ParentID] = true
		cur, ok = m.items[*cur.ParentID]
	}
	return false, nil
}

// SubtreeInProject mirrors DocumentRepo.SubtreeInProject: rootID and its live
// descendants within projectID, depth-first, siblings by (Position, CreatedAt,
// ID) — including the same defense the real recursive CTE has: a child is
// walked to only when ITS OWN project_id also equals projectID, so a row
// seeded directly with a parent_id that points into this tree but a different
// project_id (the shape a test drives with Seed, since Create refuses it)
// never appears in the result.
func (m *MockDocumentRepository) SubtreeInProject(_ context.Context, rootID, projectID uuid.UUID) ([]domain.Document, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	root, ok := m.items[rootID]
	if !ok || root.DeletedAt != nil || root.ProjectID != projectID {
		return nil, nil
	}

	childrenOf := map[uuid.UUID][]*domain.Document{}
	for _, d := range m.items {
		if d.DeletedAt != nil || d.ProjectID != projectID || d.ParentID == nil {
			continue
		}
		childrenOf[*d.ParentID] = append(childrenOf[*d.ParentID], d)
	}
	for parent := range childrenOf {
		siblings := childrenOf[parent]
		sort.Slice(siblings, func(i, j int) bool {
			if siblings[i].Position != siblings[j].Position {
				return siblings[i].Position < siblings[j].Position
			}
			if !siblings[i].CreatedAt.Equal(siblings[j].CreatedAt) {
				return siblings[i].CreatedAt.Before(siblings[j].CreatedAt)
			}
			return siblings[i].ID.String() < siblings[j].ID.String()
		})
		childrenOf[parent] = siblings
	}

	var walk func(*domain.Document, *[]domain.Document)
	walk = func(node *domain.Document, out *[]domain.Document) {
		copied := *node
		*out = append(*out, copied)
		for _, child := range childrenOf[node.ID] {
			walk(child, out)
		}
	}
	var result []domain.Document
	walk(root, &result)
	return result, nil
}

// GetBySourceInProject mirrors uq_documents_source: a match on
// (project_id, source_share, source_path) among live, non-'own' rows.
func (m *MockDocumentRepository) GetBySourceInProject(_ context.Context, projectID uuid.UUID, sourceShare, sourcePath string) (*domain.Document, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, d := range m.items {
		if d.ProjectID != projectID || d.DeletedAt != nil || d.SourceKind == domain.DocumentSourceOwn {
			continue
		}
		if d.SourceShare != nil && *d.SourceShare == sourceShare && d.SourcePath != nil && *d.SourcePath == sourcePath {
			copied := *d
			return &copied, nil
		}
	}
	return nil, nil
}

// ListLiveCopiesByShare mirrors the real query: live non-'own' rows for one
// (project, share), sorted by source path so archive-pass tests can assert a
// deterministic order.
func (m *MockDocumentRepository) ListLiveCopiesByShare(_ context.Context, projectID uuid.UUID, sourceShare string) ([]domain.Document, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.Document
	for _, d := range m.items {
		if d.ProjectID != projectID || d.DeletedAt != nil || d.SourceKind == domain.DocumentSourceOwn {
			continue
		}
		if d.SourceShare != nil && *d.SourceShare == sourceShare {
			copied := *d
			out = append(out, copied)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		pi, pj := "", ""
		if out[i].SourcePath != nil {
			pi = *out[i].SourcePath
		}
		if out[j].SourcePath != nil {
			pj = *out[j].SourcePath
		}
		return pi < pj
	})
	return out, nil
}

// CreateExternalCopy stores a copy row exactly as Create stores an own one —
// the mock doesn't need two code paths just because the real repository does
// (its reason is the INSERT column list, which doesn't exist here).
func (m *MockDocumentRepository) CreateExternalCopy(ctx context.Context, doc *domain.Document) error {
	return m.Create(ctx, doc)
}

// RefreshSyncedCopy is Update's version-bump logic narrowed to the two fields
// a sync check touches, so a test can assert on synced_at/source_sha256
// without also asserting on title/parent_id/position, which this call never
// changes.
func (m *MockDocumentRepository) RefreshSyncedCopy(_ context.Context, id uuid.UUID, sourceSHA256 string, syncedAt time.Time, bumpVersion bool) (int, error) {
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.items[id]
	if !ok || existing.DeletedAt != nil {
		return 0, apierror.NotFound("Document")
	}
	newVersion := existing.Version
	if bumpVersion {
		newVersion++
	}
	sha := sourceSHA256
	existing.SourceSHA256 = &sha
	existing.SyncedAt = &syncedAt
	existing.UpdatedAt = syncedAt
	existing.Version = newVersion
	return newVersion, nil
}

// SetEmbedSyncedSHA256 stamps the embed pass's dedup marker, mirroring the
// postgres repo's own-document refusal so the mock can be used to prove that
// guard too.
func (m *MockDocumentRepository) SetEmbedSyncedSHA256(_ context.Context, id uuid.UUID, sha256 string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.items[id]
	if !ok || existing.DeletedAt != nil || existing.SourceKind == domain.DocumentSourceOwn {
		return apierror.NotFound("Document")
	}
	sha := sha256
	existing.EmbedSyncedSHA256 = &sha
	return nil
}

// ---------------------------------------------------------------------------
// MockDocumentAttachmentRepository
// ---------------------------------------------------------------------------

// MockDocumentAttachmentRepository is an in-memory
// repository.DocumentAttachmentRepository.
//
// documentOf maps an attachment's document to its tenant, the same way
// MockDocumentRepository's workspaceOf maps a project to one: refusing another
// tenant's attachment is the behaviour several tests are about, so the mock has
// to be able to get it wrong.
type MockDocumentAttachmentRepository struct {
	mu          sync.RWMutex
	items       map[uuid.UUID]*domain.DocumentAttachment
	workspaceOf map[uuid.UUID]uuid.UUID
	errToReturn error
	createErr   error
}

func NewMockDocumentAttachmentRepository() *MockDocumentAttachmentRepository {
	return &MockDocumentAttachmentRepository{
		items:       make(map[uuid.UUID]*domain.DocumentAttachment),
		workspaceOf: make(map[uuid.UUID]uuid.UUID),
	}
}

// WithDocumentWorkspace declares which tenant a document belongs to.
func (m *MockDocumentAttachmentRepository) WithDocumentWorkspace(documentID, workspaceID uuid.UUID) *MockDocumentAttachmentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workspaceOf[documentID] = workspaceID
	return m
}

func (m *MockDocumentAttachmentRepository) Create(_ context.Context, att *domain.DocumentAttachment) error {
	if m.createErr != nil {
		return m.createErr
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := *att
	m.items[att.ID] = &copied
	return nil
}

func (m *MockDocumentAttachmentRepository) GetByIDInWorkspace(_ context.Context, id, workspaceID uuid.UUID) (*domain.DocumentAttachment, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	att, ok := m.items[id]
	if !ok || att.DeletedAt != nil {
		return nil, nil
	}
	if m.workspaceOf[att.DocumentID] != workspaceID {
		return nil, nil
	}
	copied := *att
	return &copied, nil
}

func (m *MockDocumentAttachmentRepository) ListByDocument(_ context.Context, documentID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.DocumentAttachment], error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var items []domain.DocumentAttachment
	for _, a := range m.items {
		if a.DocumentID == documentID && a.DeletedAt == nil {
			items = append(items, *a)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].ID.String() < items[j].ID.String()
	})
	return pagination.NewPage(items, len(items), pg), nil
}

func (m *MockDocumentAttachmentRepository) ListLiveByDocument(_ context.Context, documentID uuid.UUID) ([]domain.DocumentAttachment, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.DocumentAttachment
	for _, att := range m.items {
		if att.DocumentID == documentID && att.DeletedAt == nil {
			out = append(out, *att)
		}
	}
	return out, nil
}

func (m *MockDocumentAttachmentRepository) GetLiveBySourcePath(_ context.Context, documentID uuid.UUID, sourcePath string) (*domain.DocumentAttachment, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, att := range m.items {
		if att.DocumentID == documentID && att.DeletedAt == nil &&
			att.SourcePath != nil && *att.SourcePath == sourcePath {
			copied := *att
			return &copied, nil
		}
	}
	return nil, nil
}

// Replace is atomic like the real one: a failure leaves the old row live.
func (m *MockDocumentAttachmentRepository) Replace(ctx context.Context, oldID uuid.UUID, att *domain.DocumentAttachment, at time.Time) error {
	if m.createErr != nil {
		return m.createErr
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	old, ok := m.items[oldID]
	if !ok || old.DeletedAt != nil {
		m.mu.Unlock()
		return apierror.NotFound("Attachment")
	}
	stamp := at
	old.DeletedAt = &stamp
	copied := *att
	m.items[att.ID] = &copied
	m.mu.Unlock()
	return nil
}

func (m *MockDocumentAttachmentRepository) SoftDelete(_ context.Context, id uuid.UUID, at time.Time) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	att, ok := m.items[id]
	if !ok || att.DeletedAt != nil {
		return apierror.NotFound("Attachment")
	}
	stamp := at
	att.DeletedAt = &stamp
	return nil
}

// ---------------------------------------------------------------------------
// MockDocumentCommentRepository
// ---------------------------------------------------------------------------

// MockDocumentCommentRepository is an in-memory
// repository.DocumentCommentRepository.
//
// documentWorkspace maps a document to its tenant so that GetByIDInWorkspace can
// refuse a comment on another one — the cross-tenant behaviour is the point of
// several of the tests, so the mock has to be able to get it wrong.
type MockDocumentCommentRepository struct {
	mu                sync.RWMutex
	items             map[uuid.UUID]*domain.DocumentComment
	documentWorkspace map[uuid.UUID]uuid.UUID
	errToReturn       error
	createErr         error
	anchorListErr     error
	anchorWriteErr    error
	anchorWrites      int
}

func NewMockDocumentCommentRepository() *MockDocumentCommentRepository {
	return &MockDocumentCommentRepository{
		items:             make(map[uuid.UUID]*domain.DocumentComment),
		documentWorkspace: make(map[uuid.UUID]uuid.UUID),
	}
}

// WithDocumentWorkspace declares which tenant a document belongs to.
func (m *MockDocumentCommentRepository) WithDocumentWorkspace(documentID, workspaceID uuid.UUID) *MockDocumentCommentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.documentWorkspace[documentID] = workspaceID
	return m
}

// FailWith makes every call return err.
func (m *MockDocumentCommentRepository) FailWith(err error) *MockDocumentCommentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errToReturn = err
	return m
}

// FailCreateWith makes only Create return err, so a test can prove the service
// surfaces a write failure without also breaking the reads that precede it.
func (m *MockDocumentCommentRepository) FailCreateWith(err error) *MockDocumentCommentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createErr = err
	return m
}

// Count is how many comments were actually written, so a test asserting that a
// refused request stored nothing can check the table rather than infer it from
// the error it got back.
func (m *MockDocumentCommentRepository) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.items)
}

// copyDocumentComment is a DEEP copy: the anchor is a pointer, and a shallow
// copy hands the caller the very struct the mock will later mutate. That aliasing
// makes "did this write change the anchor?" unanswerable — a value read before
// the write silently becomes the value after it — which is exactly the question
// the re-anchoring tests ask. The real repository scans fresh rows and cannot
// alias; a mock that can is a mock that hides regressions.
func copyDocumentComment(c *domain.DocumentComment) *domain.DocumentComment {
	copied := *c
	if c.Anchor != nil {
		anchor := *c.Anchor
		if c.Anchor.Start != nil {
			start := *c.Anchor.Start
			anchor.Start = &start
		}
		if c.Anchor.End != nil {
			end := *c.Anchor.End
			anchor.End = &end
		}
		copied.Anchor = &anchor
	}
	return &copied
}

func (m *MockDocumentCommentRepository) Create(_ context.Context, comment *domain.DocumentComment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createErr != nil {
		return m.createErr
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.items[comment.ID] = copyDocumentComment(comment)
	return nil
}

func (m *MockDocumentCommentRepository) GetByID(_ context.Context, id uuid.UUID) (*domain.DocumentComment, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	c, ok := m.items[id]
	if !ok || c.DeletedAt != nil {
		return nil, nil
	}
	return copyDocumentComment(c), nil
}

func (m *MockDocumentCommentRepository) GetByIDInWorkspace(_ context.Context, id, workspaceID uuid.UUID) (*domain.DocumentComment, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	c, ok := m.items[id]
	if !ok || c.DeletedAt != nil {
		return nil, nil
	}
	if m.documentWorkspace[c.DocumentID] != workspaceID {
		return nil, nil
	}
	return copyDocumentComment(c), nil
}

func (m *MockDocumentCommentRepository) Update(_ context.Context, comment *domain.DocumentComment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.errToReturn != nil {
		return m.errToReturn
	}
	existing, ok := m.items[comment.ID]
	if !ok || existing.DeletedAt != nil {
		return apierror.NotFound("Comment")
	}
	// Mirrors the real UPDATE's SET list: body, the resolution triple and
	// updated_at. The anchor is deliberately not writable here either, so a test
	// that expected an edit to move it would fail rather than pass on the mock.
	existing.Body = comment.Body
	existing.ResolvedAt = comment.ResolvedAt
	existing.ResolvedBy = comment.ResolvedBy
	existing.ResolvedByType = comment.ResolvedByType
	existing.UpdatedAt = comment.UpdatedAt
	return nil
}

func (m *MockDocumentCommentRepository) SoftDelete(_ context.Context, id uuid.UUID, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.errToReturn != nil {
		return m.errToReturn
	}
	root, ok := m.items[id]
	if !ok || root.DeletedAt != nil {
		return apierror.NotFound("Comment")
	}
	stamp := at
	root.DeletedAt = &stamp
	// The replies go with the root, one level deep — the same reach as the real
	// statement's `id = $1 OR parent_comment_id = $1`.
	for _, c := range m.items {
		if c.ParentCommentID != nil && *c.ParentCommentID == id && c.DeletedAt == nil {
			c.DeletedAt = &stamp
		}
	}
	return nil
}

func (m *MockDocumentCommentRepository) ListByDocument(
	_ context.Context,
	documentID uuid.UUID,
	filter repository.DocumentCommentFilter,
	pg pagination.Params,
) (*pagination.Page[domain.DocumentComment], error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}

	resolvedRoots := map[uuid.UUID]bool{}
	for _, c := range m.items {
		if c.DeletedAt == nil && c.ParentCommentID == nil && c.ResolvedAt != nil {
			resolvedRoots[c.ID] = true
		}
	}

	var items []domain.DocumentComment
	for _, c := range m.items {
		if c.DocumentID != documentID || c.DeletedAt != nil {
			continue
		}
		if !filter.IncludeResolved {
			// Hidden by THREAD, as the real predicate is: COALESCE(parent, id).
			root := c.ID
			if c.ParentCommentID != nil {
				root = *c.ParentCommentID
			}
			if resolvedRoots[root] {
				continue
			}
		}
		items = append(items, *copyDocumentComment(c))
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].ID.String() < items[j].ID.String()
	})
	return pagination.NewPage(items, len(items), pg), nil
}

// ListAnchorsByDocument mirrors the real query's filter exactly: live comments
// that carry a quote, resolved threads included. A mock that quietly skipped
// resolved threads would make the service look correct on a case the database
// treats differently, which is the whole failure mode a mock is supposed to not
// introduce.
func (m *MockDocumentCommentRepository) ListAnchorsByDocument(_ context.Context, documentID uuid.UUID) ([]repository.DocumentCommentAnchorRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.anchorListErr != nil {
		return nil, m.anchorListErr
	}
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}

	var rows []repository.DocumentCommentAnchorRow
	var ordered []*domain.DocumentComment
	for _, c := range m.items {
		if c.DocumentID != documentID || c.DeletedAt != nil || c.Anchor == nil || c.Anchor.Exact == "" {
			continue
		}
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
		}
		return ordered[i].ID.String() < ordered[j].ID.String()
	})
	for _, c := range ordered {
		prefix, suffix := c.Anchor.Prefix, c.Anchor.Suffix
		rows = append(rows, repository.DocumentCommentAnchorRow{
			ID:     c.ID,
			Exact:  c.Anchor.Exact,
			Prefix: &prefix,
			Suffix: &suffix,
			Start:  c.Anchor.Start,
			End:    c.Anchor.End,
		})
	}
	return rows, nil
}

// UpdateAnchorPositions writes the offsets back, and counts the calls so a test
// can tell "the pass ran and found nothing to move" from "the pass never ran" —
// two states that produce identical rows and opposite conclusions.
func (m *MockDocumentCommentRepository) UpdateAnchorPositions(_ context.Context, positions []repository.DocumentCommentAnchorPosition) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.anchorWrites++
	if m.anchorWriteErr != nil {
		return m.anchorWriteErr
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	for _, p := range positions {
		c, ok := m.items[p.ID]
		if !ok || c.DeletedAt != nil || c.Anchor == nil {
			continue
		}
		c.Anchor.Prefix, c.Anchor.Suffix = p.Prefix, p.Suffix
		c.Anchor.Start, c.Anchor.End = p.Start, p.End
	}
	return nil
}

// AnchorWrites is how many times the re-anchoring pass reached the write.
func (m *MockDocumentCommentRepository) AnchorWrites() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.anchorWrites
}

// FailAnchorListWith / FailAnchorWriteWith break one half of the pass each, so a
// test can prove the document write still succeeds when re-anchoring cannot run
// — the trade this best-effort pass deliberately makes.
func (m *MockDocumentCommentRepository) FailAnchorListWith(err error) *MockDocumentCommentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.anchorListErr = err
	return m
}

func (m *MockDocumentCommentRepository) FailAnchorWriteWith(err error) *MockDocumentCommentRepository {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.anchorWriteErr = err
	return m
}

// searchText mirrors what the trigger indexes, so a service test can assert that
// the body actually reached the index rather than that a method was called.
func (m *MockDocumentRepository) SetSearchText(_ context.Context, documentID uuid.UUID, text string) error {
	if m.failSearchTextOnly {
		return assertAnError{}
	}
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.searchText == nil {
		m.searchText = make(map[uuid.UUID]string)
	}
	m.searchText[documentID] = text
	return nil
}

// SearchText reports what was indexed for a document, for assertions.
func (m *MockDocumentRepository) SearchText(documentID uuid.UUID) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	text, ok := m.searchText[documentID]
	return text, ok
}

func (m *MockDocumentRepository) SearchInProject(
	_ context.Context,
	projectID, workspaceID uuid.UUID,
	query string,
	limit int,
) ([]domain.DocumentSearchHit, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var hits []domain.DocumentSearchHit
	for _, doc := range m.items {
		if doc.ProjectID != projectID || doc.DeletedAt != nil {
			continue
		}
		if m.workspaceOf[doc.ProjectID] != workspaceID {
			continue
		}
		// Substring over title AND indexed text — a stand-in for the tsvector,
		// enough to tell "searched the content" from "searched the title".
		haystack := strings.ToLower(doc.Title + " " + m.searchText[doc.ID])
		if !strings.Contains(haystack, strings.ToLower(query)) {
			continue
		}
		hits = append(hits, domain.DocumentSearchHit{
			ID: doc.ID, ProjectID: doc.ProjectID, Title: doc.Title, Slug: doc.Slug,
		})
		if len(hits) >= limit {
			break
		}
	}
	return hits, nil
}

// ---------------------------------------------------------------------------
// MockWorkspaceMemberRepository — human half of GetTeamDirectory.
// Only List/ListWithProjects have real callers today; the rest
// are stubs so the mock satisfies repository.WorkspaceMemberRepository at
// compile time without pulling in every path's test fixture up front.
// ---------------------------------------------------------------------------

var _ repository.WorkspaceMemberRepository = (*MockWorkspaceMemberRepository)(nil)

type MockWorkspaceMemberRepository struct {
	mu          sync.RWMutex
	items       []domain.WorkspaceMemberWithUser
	errToReturn error
}

func NewMockWorkspaceMemberRepository() *MockWorkspaceMemberRepository {
	return &MockWorkspaceMemberRepository{}
}

// Seed adds a member row directly for a given workspace, bypassing Create.
func (m *MockWorkspaceMemberRepository) Seed(workspaceID uuid.UUID, member domain.WorkspaceMemberWithUser) {
	m.mu.Lock()
	defer m.mu.Unlock()
	member.WorkspaceID = workspaceID
	m.items = append(m.items, member)
}

func (m *MockWorkspaceMemberRepository) Create(_ context.Context, _ *domain.WorkspaceMember) error {
	return m.errToReturn
}

func (m *MockWorkspaceMemberRepository) GetByWorkspaceAndUser(_ context.Context, workspaceID, userID uuid.UUID) (*domain.WorkspaceMember, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, it := range m.items {
		if it.WorkspaceID == workspaceID && it.UserID == userID {
			cp := it.WorkspaceMember
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *MockWorkspaceMemberRepository) GetRole(_ context.Context, workspaceID, userID uuid.UUID) (string, error) {
	if m.errToReturn != nil {
		return "", m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, it := range m.items {
		if it.WorkspaceID == workspaceID && it.UserID == userID {
			return it.Role, nil
		}
	}
	return "", fmt.Errorf("membership not found")
}

// List returns every member of workspaceID — the query GetTeamDirectory calls.
func (m *MockWorkspaceMemberRepository) List(_ context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceMemberWithUser, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.WorkspaceMemberWithUser
	for _, it := range m.items {
		if it.WorkspaceID == workspaceID {
			out = append(out, it)
		}
	}
	return out, nil
}

// ListWithProjects returns the seeded members of workspaceID with no projects —
// the query GetTeamDirectoryTree calls.
func (m *MockWorkspaceMemberRepository) ListWithProjects(_ context.Context, workspaceID uuid.UUID) ([]repository.HumanWithProjects, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []repository.HumanWithProjects
	for _, it := range m.items {
		if it.WorkspaceID == workspaceID {
			out = append(out, repository.HumanWithProjects{WorkspaceMemberWithUser: it})
		}
	}
	return out, nil
}

func (m *MockWorkspaceMemberRepository) UpdateRole(_ context.Context, _, _ uuid.UUID, _ string) error {
	return m.errToReturn
}

// UpdateProfile applies the partial update to the seeded row, like the SQL COALESCE.
func (m *MockWorkspaceMemberRepository) UpdateProfile(_ context.Context, workspaceID, userID uuid.UUID, upd domain.MemberProfileUpdate) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		it := &m.items[i]
		if it.WorkspaceID != workspaceID || it.UserID != userID {
			continue
		}
		if upd.Capabilities != nil {
			it.Capabilities = upd.Capabilities
		}
		if upd.ResponsibilityZone != nil {
			it.ResponsibilityZone = *upd.ResponsibilityZone
		}
		if upd.Availability != nil {
			it.Availability = *upd.Availability
		}
		return true, nil
	}
	return false, nil
}

func (m *MockWorkspaceMemberRepository) Delete(_ context.Context, workspaceID, userID uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	filtered := m.items[:0]
	for _, it := range m.items {
		if it.WorkspaceID == workspaceID && it.UserID == userID {
			continue
		}
		filtered = append(filtered, it)
	}
	m.items = filtered
	return nil
}

func (m *MockWorkspaceMemberRepository) CountOwners(_ context.Context, workspaceID uuid.UUID) (int, error) {
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, it := range m.items {
		if it.WorkspaceID == workspaceID && it.Role == domain.RoleOwner {
			n++
		}
	}
	return n, nil
}

// ---------------------------------------------------------------------------
// MockEventBusService
// ---------------------------------------------------------------------------

// MockEventBusService records Publish calls so tests can assert a mutation
// reached the Events feed (event_bus_messages), distinct from the audit-only
// activity_log write. See an internal ticket: CreateSubtask stopped calling
// publishTaskEvent after the atomicity fix, and nothing caught it
// because no test in this package ever wired an EventBusService at all.
type MockEventBusService struct {
	mu       sync.Mutex
	Messages []PublishEventInput
}

func NewMockEventBusService() *MockEventBusService {
	return &MockEventBusService{}
}

func (m *MockEventBusService) Publish(_ context.Context, input PublishEventInput) (*domain.EventBusMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Messages = append(m.Messages, input)
	return &domain.EventBusMessage{ID: uuid.New(), ProjectID: input.ProjectID, EventType: input.EventType, Subject: input.Subject}, nil
}

func (m *MockEventBusService) GetByID(_ context.Context, _ uuid.UUID) (*domain.EventBusMessage, error) {
	return nil, nil
}

func (m *MockEventBusService) List(_ context.Context, _ uuid.UUID, _ repository.EventBusMessageFilter, _ pagination.Params) (*pagination.Page[domain.EventBusMessage], error) {
	return &pagination.Page[domain.EventBusMessage]{}, nil
}

func (m *MockEventBusService) ListEnriched(_ context.Context, _ uuid.UUID, _ repository.EventBusMessageFilter, _ pagination.Params) (*pagination.Page[domain.EnrichedEventBusMessage], error) {
	return &pagination.Page[domain.EnrichedEventBusMessage]{}, nil
}

func (m *MockEventBusService) GetContext(_ context.Context, _ uuid.UUID, _ GetContextOptions) ([]domain.EventBusMessage, error) {
	return nil, nil
}

func (m *MockEventBusService) CleanupExpired(_ context.Context) (int64, error) {
	return 0, nil
}

// Subjects returns the Subject field of every recorded Publish call, in order.
func (m *MockEventBusService) Subjects() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.Messages))
	for i, msg := range m.Messages {
		out[i] = msg.Subject
	}
	return out
}

// MockCommentDeliveryOutcomeRepository is an in-memory stand-in for
// repository.CommentDeliveryOutcomeRepository. Rows are keyed by
// (comment_id, recipient_slug, recipient_kind), mirroring the real repo's
// upsert conflict target, so a re-run of notifyMentions on the same comment
// (e.g. Update's edit path) replaces a row rather than duplicating it.
type MockCommentDeliveryOutcomeRepository struct {
	mu   sync.RWMutex
	rows map[uuid.UUID]map[string]domain.CommentDeliveryOutcome
}

func NewMockCommentDeliveryOutcomeRepository() *MockCommentDeliveryOutcomeRepository {
	return &MockCommentDeliveryOutcomeRepository{
		rows: make(map[uuid.UUID]map[string]domain.CommentDeliveryOutcome),
	}
}

func (m *MockCommentDeliveryOutcomeRepository) InsertBatch(_ context.Context, rows []domain.CommentDeliveryOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, row := range rows {
		byKey, ok := m.rows[row.CommentID]
		if !ok {
			byKey = make(map[string]domain.CommentDeliveryOutcome)
			m.rows[row.CommentID] = byKey
		}
		byKey[row.RecipientSlug+"/"+row.RecipientKind] = row
	}
	return nil
}

func (m *MockCommentDeliveryOutcomeRepository) MarkFailed(_ context.Context, commentID uuid.UUID, slug, kind, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	byKey, ok := m.rows[commentID]
	if !ok {
		return nil
	}
	key := slug + "/" + kind
	row, ok := byKey[key]
	if !ok || row.Outcome == domain.DeliveryFailed {
		return nil
	}
	row.Outcome = domain.DeliveryFailed
	row.Reason = reason
	byKey[key] = row
	return nil
}

func (m *MockCommentDeliveryOutcomeRepository) ListByCommentIDs(_ context.Context, commentIDs []uuid.UUID) (map[uuid.UUID][]domain.CommentDeliveryOutcome, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[uuid.UUID][]domain.CommentDeliveryOutcome)
	for _, id := range commentIDs {
		byKey, ok := m.rows[id]
		if !ok {
			continue
		}
		for _, row := range byKey {
			out[id] = append(out[id], row)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// MockClosedFollowUpRootRepository
//
// Mirrors the Postgres repo's semantics exactly where they are load-bearing:
// Claim is INSERT ... ON CONFLICT DO NOTHING (only the first claim for a key
// wins, the loser gets false, never an error), and TryReopen carries the same
// window reset and limit refusal as the SQL CASE+WHERE — a reopen whose
// predecessor is older than the 24h window starts a fresh window at 1 rather
// than growing a lifetime total, and the limit+1-th increment inside a window
// is refused. CompensateReopen mirrors the ledger: it deletes the claim's OWN
// row and recomputes count and anchor from the claims that survive inside the
// window — count and anchor both (a count-only decrement is the exact round-5
// defect the db tests pin), every claim independently compensable (a
// displaced claim's slot comes back too, round 10 — the superseded-token
// no-op was the single-pin-column variant), and never a free of a slot that
// was not ours (round 9). Two copies of "when does the window expire" that
// disagreed would make the service's storm branch lie about what TryReopen
// actually stored.

// closedFollowUpRootKey is the composite map key: one row per (source, finding).
func closedFollowUpRootKey(sourceTaskID uuid.UUID, findingKey string) string {
	return sourceTaskID.String() + "\x00" + findingKey
}

// mockReopenClaim is one row of the reopen-claim ledger the SQL side keeps in
// closed_followup_reopen_claims.
type mockReopenClaim struct {
	sourceTaskID uuid.UUID
	findingKey   string
	claimedAt    time.Time
}

type MockClosedFollowUpRootRepository struct {
	mu          sync.Mutex
	items       map[string]*domain.ClosedFollowUpRoot
	errToReturn error
	// claims mirrors closed_followup_reopen_claims: one entry per TAKEN slot,
	// keyed by the claim's unique id. Independent rows are what make a
	// displaced claim still compensable (round 10) while never freeing a
	// slot that was not ours (round 9).
	claims map[uuid.UUID]mockReopenClaim
	// onGet, when set, runs before the map read of every Get call (calls
	// counted from 1), OUTSIDE the mutex — tests use it to script mid-flight
	// state changes such as the winner's compensation deleting this very row
	// while a loser is inside its wait budget.
	onGet    func(call int, m *MockClosedFollowUpRootRepository)
	getCalls int
	// onRootsClaim, when set, runs after the call counter of every Claim
	// call (counted from 1), OUTSIDE the mutex — the overlap point for the
	// lease test: pass B runs re-entrantly from inside pass A's
	// first Claim, which is exactly the window two concurrent passes would
	// race in. Runs for B's own Claim too (call 2), so the hook guards on
	// the call number.
	onRootsClaim func(call int)
	// failClaimFirstN models a TRANSIENT outage for the retry ladder
	// exactly the first N Claim calls fail, then the store
	// recovers. The sticky errToReturn is the database down for the whole
	// test; the ladder needs the in-between shape: fail once, land on retry.
	failClaimFirstN int
	claimCalls      int
	// getErr fails Get ALONE: the read side of the store flapping while Claim
	// still succeeds — the shape deliverRepeatFinding's get_root branch wraps.
	getErr error
}

func NewMockClosedFollowUpRootRepository() *MockClosedFollowUpRootRepository {
	return &MockClosedFollowUpRootRepository{
		items:  make(map[string]*domain.ClosedFollowUpRoot),
		claims: make(map[uuid.UUID]mockReopenClaim),
	}
}

func (m *MockClosedFollowUpRootRepository) Claim(_ context.Context, sourceTaskID uuid.UUID, findingKey string, rootTaskID uuid.UUID, now time.Time) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	m.mu.Lock()
	m.claimCalls++
	call := m.claimCalls
	n := m.failClaimFirstN
	hook := m.onRootsClaim
	m.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	if call <= n {
		return false, fmt.Errorf("transient claim failure, call %d", call)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := closedFollowUpRootKey(sourceTaskID, findingKey)
	if _, exists := m.items[k]; exists {
		return false, nil
	}
	m.items[k] = &domain.ClosedFollowUpRoot{
		SourceTaskID: sourceTaskID,
		FindingKey:   findingKey,
		RootTaskID:   rootTaskID,
		CreatedAt:    now,
	}
	return true, nil
}

func (m *MockClosedFollowUpRootRepository) Get(_ context.Context, sourceTaskID uuid.UUID, findingKey string) (*domain.ClosedFollowUpRoot, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	getErr := m.getErr
	m.mu.Unlock()
	if getErr != nil {
		return nil, getErr
	}
	m.mu.Lock()
	m.getCalls++
	call := m.getCalls
	hook := m.onGet
	m.mu.Unlock()
	if hook != nil {
		hook(call, m)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.items[closedFollowUpRootKey(sourceTaskID, findingKey)]
	if !ok {
		return nil, nil
	}
	copyRow := *row
	return &copyRow, nil
}

func (m *MockClosedFollowUpRootRepository) TryReopen(_ context.Context, sourceTaskID uuid.UUID, findingKey string, now time.Time) (bool, repository.ReopenClaim, error) {
	if m.errToReturn != nil {
		return false, repository.ReopenClaim{}, m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.items[closedFollowUpRootKey(sourceTaskID, findingKey)]
	if !ok {
		return false, repository.ReopenClaim{}, nil // UPDATE on a missing row: 0 rows affected, not an error
	}
	next := 1
	if row.LastReopenedAt != nil && now.Sub(*row.LastReopenedAt) <= followUpReopenWindow {
		next = row.ReopenCount + 1
	}
	if next > followUpReopenWindowLimit {
		return false, repository.ReopenClaim{}, nil // the WHERE clause: the limit+1-th increment refused
	}
	claim := repository.ReopenClaim{ID: uuid.New()}
	row.ReopenCount = next
	t := now
	row.LastReopenedAt = &t
	m.claims[claim.ID] = mockReopenClaim{ // the ledger INSERT half of the SQL
		sourceTaskID: sourceTaskID,
		findingKey:   findingKey,
		claimedAt:    now,
	}
	return true, claim, nil
}

func (m *MockClosedFollowUpRootRepository) CompensateReopen(_ context.Context, sourceTaskID uuid.UUID, findingKey string, claim repository.ReopenClaim) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.claims[claim.ID]; !ok || c.sourceTaskID != sourceTaskID || c.findingKey != findingKey {
		return nil // DELETE matched nothing: double compensation / Delete took it / another finding's claim
	}
	delete(m.claims, claim.ID) // del: OUR row dies, nobody else's
	row, ok := m.items[closedFollowUpRootKey(sourceTaskID, findingKey)]
	if !ok {
		return nil // the root row is gone: nothing to recompute
	}
	// agg + upd: the window recomputed from the claims that survive. The SQL
	// side anchors the window at the database clock (now() - 24h); the mock
	// uses the package's scripted timeNow — the same instant the service
	// compensates at, and the divergence only exists where there is a script.
	windowStart := timeNow().Add(-followUpReopenWindow)
	count := 0
	var anchor *time.Time
	for _, c := range m.claims {
		if c.sourceTaskID != sourceTaskID || c.findingKey != findingKey {
			continue
		}
		if c.claimedAt.Before(windowStart) {
			continue
		}
		count++
		if anchor == nil || c.claimedAt.After(*anchor) {
			a := c.claimedAt
			anchor = &a
		}
	}
	row.ReopenCount = count
	row.LastReopenedAt = anchor
	return nil
}

func (m *MockClosedFollowUpRootRepository) Delete(_ context.Context, sourceTaskID uuid.UUID, findingKey string) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := closedFollowUpRootKey(sourceTaskID, findingKey)
	delete(m.items, k)
	for id, c := range m.claims { // the root's ledger rows die with it
		if c.sourceTaskID == sourceTaskID && c.findingKey == findingKey {
			delete(m.claims, id)
		}
	}
	return nil
}

// MockClosedFollowUpPendingRepository mirrors
// closed_followup_pending: a map keyed by the comment PK, an atomic attempts
// counter, and the two error shapes the delivery path needs to rehearse —
// sticky (errToReturn: the enqueue itself fails, the wholly-down database)
// and scripted (failEnqueueFirstN: the queue flaps while the finding is being
// parked, the retry ladder sees it).
type MockClosedFollowUpPendingRepository struct {
	mu    sync.Mutex
	items map[uuid.UUID]*domain.ClosedFollowUpPending
	// errToReturn, when set, fails EVERY method — the residual case where
	// even the pending row cannot be written.
	errToReturn error
	// failEnqueueFirstN fails exactly the first N Enqueue calls, then
	// recovers: the transient shape between "delivery failed" and "queue
	// down too".
	failEnqueueFirstN int
	enqueueCalls      int
	listCalls         int
	// deleteErr fails Delete ALONE: the crash window's write side — the
	// finding delivered but its row cannot leave the queue, so the next pass
	// must re-deliver idempotently.
	deleteErr error
	// markErr fails MarkAttempt ALONE: the attempt counter is unwritable
	// while the queue itself still works — markPendingAttempt's WARNING
	// branch.
	markErr error
	// claimErr fails ClaimForReconcile ALONE: the lease store is down while
	// the queue reads fine — the loop's claim-error branch.
	claimErr error
}

func NewMockClosedFollowUpPendingRepository() *MockClosedFollowUpPendingRepository {
	return &MockClosedFollowUpPendingRepository{items: make(map[uuid.UUID]*domain.ClosedFollowUpPending)}
}

// ClaimForReconcile mirrors the SQL lease: a row is claimable
// only while its lease is NULL or past — timeNow(), not a captured clock, so
// the TTL arithmetic is the same one production pays. A missing row claims
// false without an error, exactly like the UPDATE that affects nothing.
func (m *MockClosedFollowUpPendingRepository) ClaimForReconcile(_ context.Context, commentID uuid.UUID, leaseUntil time.Time) (bool, error) {
	if m.errToReturn != nil {
		return false, m.errToReturn
	}
	if m.claimErr != nil {
		return false, m.claimErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.items[commentID]
	if !ok {
		return false, nil // raced the row's deletion: nothing to claim
	}
	if row.ClaimedUntil != nil && row.ClaimedUntil.After(timeNow()) {
		return false, nil // someone else holds the lease
	}
	t := leaseUntil
	row.ClaimedUntil = &t
	return true, nil
}

// ReleaseClaim mirrors the keep-path lease release: NULL the lease, no error
// for a missing row.
func (m *MockClosedFollowUpPendingRepository) ReleaseClaim(_ context.Context, commentID uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if row, ok := m.items[commentID]; ok {
		row.ClaimedUntil = nil
	}
	return nil
}

func (m *MockClosedFollowUpPendingRepository) Enqueue(ctx context.Context, p *domain.ClosedFollowUpPending) error {
	// A real store refuses a dead request context before it ever touches the
	// row — the mock must too, or a test cannot see the difference between
	// "the queue wrote it" and "the queue never even looked at it" when the
	// park rides a cancelled context.
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	m.enqueueCalls++
	call := m.enqueueCalls
	sticky := m.errToReturn
	n := m.failEnqueueFirstN
	m.mu.Unlock()
	if sticky != nil {
		return sticky
	}
	if call <= n {
		return fmt.Errorf("transient enqueue failure, call %d", call)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.items[p.CommentID]; ok {
		existing.LastError = p.LastError // ON CONFLICT DO UPDATE: attempts survive
		return nil
	}
	copyRow := *p
	m.items[p.CommentID] = &copyRow
	return nil
}

func (m *MockClosedFollowUpPendingRepository) ListDue(_ context.Context, maxAttempts, limit int) ([]domain.ClosedFollowUpPending, error) {
	if m.errToReturn != nil {
		return nil, m.errToReturn
	}
	m.mu.Lock()
	m.listCalls++
	m.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []domain.ClosedFollowUpPending
	for _, p := range m.items {
		// Mirrors the SQL: below the budget, or past it with EITHER notice
		// still undelivered — those rows are retried for their NOTICES, and
		// retire only when both stamps are set.
		if p.Attempts < maxAttempts || p.EscalatedAt == nil || p.NoticedAt == nil {
			rows = append(rows, *p)
		}
	}
	sort.Slice(rows, func(i, j int) bool { // ORDER BY created_at, comment_id
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.Before(rows[j].CreatedAt)
		}
		return rows[i].CommentID.String() < rows[j].CommentID.String()
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (m *MockClosedFollowUpPendingRepository) MarkAttempt(_ context.Context, commentID uuid.UUID, lastErr string) (int, error) {
	if m.errToReturn != nil {
		return 0, m.errToReturn
	}
	if m.markErr != nil {
		return 0, m.markErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.items[commentID]
	if !ok {
		return 0, nil // row deleted by a concurrent pass: nothing to count
	}
	p.Attempts++
	p.LastError = lastErr
	// The lease survives the progress write: it covers the whole row unit,
	// and only the unit's end (ReleaseClaim / Delete / TTL) gives the row
	// back (codex-review round 2 on !1085).
	return p.Attempts, nil
}

// MarkEscalated mirrors the SQL stamp: first write wins, second is a no-op —
// the landing time of the notice is the fact, and a retried pass arriving
// late must not move it.
func (m *MockClosedFollowUpPendingRepository) MarkEscalated(_ context.Context, commentID uuid.UUID, at time.Time) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.items[commentID]
	if !ok {
		return nil // row gone: nothing to stamp
	}
	if p.EscalatedAt == nil {
		t := at
		p.EscalatedAt = &t
	}
	return nil
}

// MarkNoticed mirrors MarkEscalated's SQL stamp for the park's own «не
// подтверждена» notice: first write wins, a retried pass arriving late must
// not move the landing time.
func (m *MockClosedFollowUpPendingRepository) MarkNoticed(_ context.Context, commentID uuid.UUID, at time.Time) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.items[commentID]
	if !ok {
		return nil // row gone: nothing to stamp
	}
	if p.NoticedAt == nil {
		t := at
		p.NoticedAt = &t
	}
	return nil
}

func (m *MockClosedFollowUpPendingRepository) Delete(_ context.Context, commentID uuid.UUID) error {
	if m.errToReturn != nil {
		return m.errToReturn
	}
	if m.deleteErr != nil {
		return m.deleteErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, commentID)
	return nil
}
