package handler

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/mdoc"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// MockWorkspaceService implements service.WorkspaceService for testing.
type MockWorkspaceService struct {
	CreateFunc      func(ctx context.Context, workspace *domain.Workspace) error
	GetByIDFunc     func(ctx context.Context, id uuid.UUID) (*domain.Workspace, error)
	GetBySlugFunc   func(ctx context.Context, slug string) (*domain.Workspace, error)
	UpdateFunc      func(ctx context.Context, workspace *domain.Workspace) error
	DeleteFunc      func(ctx context.Context, id uuid.UUID) error
	ListByOwnerFunc func(ctx context.Context, ownerID uuid.UUID) ([]domain.Workspace, error)
	ListForUserFunc func(ctx context.Context, userID uuid.UUID) ([]domain.Workspace, error)
}

func (m *MockWorkspaceService) Create(ctx context.Context, workspace *domain.Workspace) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, workspace)
	}
	return nil
}

func (m *MockWorkspaceService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Workspace, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockWorkspaceService) GetBySlug(ctx context.Context, slug string) (*domain.Workspace, error) {
	if m.GetBySlugFunc != nil {
		return m.GetBySlugFunc(ctx, slug)
	}
	return nil, nil
}

func (m *MockWorkspaceService) Update(ctx context.Context, workspace *domain.Workspace) error {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, workspace)
	}
	return nil
}

func (m *MockWorkspaceService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockWorkspaceService) ListByOwner(ctx context.Context, ownerID uuid.UUID) ([]domain.Workspace, error) {
	if m.ListByOwnerFunc != nil {
		return m.ListByOwnerFunc(ctx, ownerID)
	}
	return nil, nil
}

func (m *MockWorkspaceService) ListForUser(ctx context.Context, userID uuid.UUID) ([]domain.Workspace, error) {
	if m.ListForUserFunc != nil {
		return m.ListForUserFunc(ctx, userID)
	}
	return nil, nil
}

// MockProjectService implements service.ProjectService for testing.
type MockProjectService struct {
	CreateFunc    func(ctx context.Context, project *domain.Project) error
	GetByIDFunc   func(ctx context.Context, id uuid.UUID) (*domain.Project, error)
	UpdateFunc    func(ctx context.Context, project *domain.Project) error
	ArchiveFunc   func(ctx context.Context, id uuid.UUID) error
	UnarchiveFunc func(ctx context.Context, id uuid.UUID) error
	DeleteFunc    func(ctx context.Context, id uuid.UUID) error
	ListFunc      func(ctx context.Context, workspaceID uuid.UUID, filter repository.ProjectFilter, pg pagination.Params) (*pagination.Page[domain.Project], error)
}

func (m *MockProjectService) Create(ctx context.Context, project *domain.Project) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, project)
	}
	return nil
}

func (m *MockProjectService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Project, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockProjectService) Update(ctx context.Context, project *domain.Project) error {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, project)
	}
	return nil
}

func (m *MockProjectService) Archive(ctx context.Context, id uuid.UUID) error {
	if m.ArchiveFunc != nil {
		return m.ArchiveFunc(ctx, id)
	}
	return nil
}

func (m *MockProjectService) Unarchive(ctx context.Context, id uuid.UUID) error {
	if m.UnarchiveFunc != nil {
		return m.UnarchiveFunc(ctx, id)
	}
	return nil
}

func (m *MockProjectService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockProjectService) List(ctx context.Context, workspaceID uuid.UUID, filter repository.ProjectFilter, pg pagination.Params) (*pagination.Page[domain.Project], error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, workspaceID, filter, pg)
	}
	return nil, nil
}

// MockTaskStatusService implements service.TaskStatusService for testing.
type MockTaskStatusService struct {
	CreateFunc        func(ctx context.Context, status *domain.TaskStatus) error
	UpdateFunc        func(ctx context.Context, status *domain.TaskStatus) error
	DeleteFunc        func(ctx context.Context, id uuid.UUID) error
	ListByProjectFunc func(ctx context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error)
	ListByTaskFunc    func(ctx context.Context, taskID uuid.UUID) ([]domain.TaskStatus, error)
	ReorderFunc       func(ctx context.Context, projectID uuid.UUID, statusIDs []uuid.UUID) error
}

func (m *MockTaskStatusService) Create(ctx context.Context, status *domain.TaskStatus) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, status)
	}
	return nil
}

func (m *MockTaskStatusService) Update(ctx context.Context, status *domain.TaskStatus, defaultChange ...bool) error {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, status)
	}
	return nil
}

func (m *MockTaskStatusService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockTaskStatusService) ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.TaskStatus, error) {
	if m.ListByProjectFunc != nil {
		return m.ListByProjectFunc(ctx, projectID)
	}
	return nil, nil
}

func (m *MockTaskStatusService) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskStatus, error) {
	if m.ListByTaskFunc != nil {
		return m.ListByTaskFunc(ctx, taskID)
	}
	return nil, nil
}

func (m *MockTaskStatusService) Reorder(ctx context.Context, projectID uuid.UUID, statusIDs []uuid.UUID) error {
	if m.ReorderFunc != nil {
		return m.ReorderFunc(ctx, projectID, statusIDs)
	}
	return nil
}

// MockCommentService implements service.CommentService for testing.
type MockCommentService struct {
	CreateFunc                  func(ctx context.Context, comment *domain.Comment) error
	UpdateFunc                  func(ctx context.Context, comment *domain.Comment) error
	DeleteFunc                  func(ctx context.Context, id uuid.UUID) error
	ListByTaskFunc              func(ctx context.Context, taskID uuid.UUID, filter repository.CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error)
	ListByAuthorFunc            func(ctx context.Context, authorID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error)
	ListRecentByWorkspaceFunc   func(ctx context.Context, wsID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error)
	CheckAgentGateArmFunc       func(ctx context.Context, taskID uuid.UUID, addressee, supersedes, canonicalKey string) error
	GetHumanGateOwnerFunc       func(ctx context.Context, taskID uuid.UUID) (*domain.HumanGateInfo, error)
	RecordHumanGateDecisionFunc func(ctx context.Context, input domain.RecordHumanGateDecisionInput) (*domain.HumanGateDecision, error)
	RevokeHumanGateDecisionFunc func(ctx context.Context, input domain.RevokeHumanGateDecisionInput) error
	ListHumanGateDecisionsFunc  func(ctx context.Context, taskID uuid.UUID) ([]domain.HumanGateDecision, error)
}

func (m *MockCommentService) Create(ctx context.Context, comment *domain.Comment) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, comment)
	}
	return nil
}

func (m *MockCommentService) Update(ctx context.Context, comment *domain.Comment) error {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, comment)
	}
	return nil
}

func (m *MockCommentService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockCommentService) ListByTask(ctx context.Context, taskID uuid.UUID, filter repository.CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error) {
	if m.ListByTaskFunc != nil {
		return m.ListByTaskFunc(ctx, taskID, filter, pg)
	}
	return nil, nil
}

func (m *MockCommentService) ListByAuthor(ctx context.Context, authorID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error) {
	if m.ListByAuthorFunc != nil {
		return m.ListByAuthorFunc(ctx, authorID, filter)
	}
	return &domain.CommentViewPage{Items: []domain.CommentView{}}, nil
}

func (m *MockCommentService) ListRecentByWorkspace(ctx context.Context, wsID uuid.UUID, filter repository.CommentViewFilter) (*domain.CommentViewPage, error) {
	if m.ListRecentByWorkspaceFunc != nil {
		return m.ListRecentByWorkspaceFunc(ctx, wsID, filter)
	}
	return &domain.CommentViewPage{Items: []domain.CommentView{}}, nil
}

func (m *MockCommentService) CheckAgentGateArm(ctx context.Context, taskID uuid.UUID, addressee, supersedes, canonicalKey string) error {
	if m.CheckAgentGateArmFunc != nil {
		return m.CheckAgentGateArmFunc(ctx, taskID, addressee, supersedes, canonicalKey)
	}
	return nil
}

func (m *MockCommentService) GetHumanGateOwner(ctx context.Context, taskID uuid.UUID) (*domain.HumanGateInfo, error) {
	if m.GetHumanGateOwnerFunc != nil {
		return m.GetHumanGateOwnerFunc(ctx, taskID)
	}
	return nil, nil
}

func (m *MockCommentService) RecordHumanGateDecision(ctx context.Context, input domain.RecordHumanGateDecisionInput) (*domain.HumanGateDecision, error) {
	if m.RecordHumanGateDecisionFunc != nil {
		return m.RecordHumanGateDecisionFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockCommentService) RevokeHumanGateDecision(ctx context.Context, input domain.RevokeHumanGateDecisionInput) error {
	if m.RevokeHumanGateDecisionFunc != nil {
		return m.RevokeHumanGateDecisionFunc(ctx, input)
	}
	return nil
}

func (m *MockCommentService) ListHumanGateDecisions(ctx context.Context, taskID uuid.UUID) ([]domain.HumanGateDecision, error) {
	if m.ListHumanGateDecisionsFunc != nil {
		return m.ListHumanGateDecisionsFunc(ctx, taskID)
	}
	return nil, nil
}

func (m *MockCommentService) ReconcileClosedFollowUpPending(ctx context.Context) (delivered, retried, escalated int, err error) {
	return 0, 0, 0, nil
}

func (m *MockCommentService) ReconcileMarkerGateClasses(context.Context) (int, error) { return 0, nil }

// MockTaskDependencyService implements service.TaskDependencyService for testing.
type MockTaskDependencyService struct {
	CreateFunc                   func(ctx context.Context, dep *domain.TaskDependency) error
	DeleteFunc                   func(ctx context.Context, id uuid.UUID) error
	DeleteIfGenerationFunc       func(ctx context.Context, taskID, id uuid.UUID, gen int64) error
	DeleteIfOwnedFunc            func(ctx context.Context, taskID, id uuid.UUID, gen int64, owner uuid.UUID) error
	ListByTaskFunc               func(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error)
	ListByTaskBothDirectionsFunc func(ctx context.Context, taskID uuid.UUID) (outgoing, incoming []domain.EnrichedTaskDependency, err error)
	CheckCycleFunc               func(ctx context.Context, taskID, dependsOnTaskID uuid.UUID) (bool, error)
	UpdateConditionFunc          func(ctx context.Context, id uuid.UUID, in service.UpdateDependencyConditionInput) (*domain.TaskDependency, error)
}

func (m *MockTaskDependencyService) Create(ctx context.Context, dep *domain.TaskDependency) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, dep)
	}
	return nil
}

func (m *MockTaskDependencyService) UpdateCondition(ctx context.Context, id uuid.UUID, in service.UpdateDependencyConditionInput) (*domain.TaskDependency, error) {
	if m.UpdateConditionFunc != nil {
		return m.UpdateConditionFunc(ctx, id, in)
	}
	return nil, nil
}

func (m *MockTaskDependencyService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockTaskDependencyService) DeleteIfGeneration(ctx context.Context, taskID, id uuid.UUID, gen int64) error {
	if m.DeleteIfGenerationFunc != nil {
		return m.DeleteIfGenerationFunc(ctx, taskID, id, gen)
	}
	return nil
}

func (m *MockTaskDependencyService) DeleteIfOwned(ctx context.Context, taskID, id uuid.UUID, gen int64, owner uuid.UUID) error {
	if m.DeleteIfOwnedFunc != nil {
		return m.DeleteIfOwnedFunc(ctx, taskID, id, gen, owner)
	}
	return nil
}

func (m *MockTaskDependencyService) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error) {
	if m.ListByTaskFunc != nil {
		return m.ListByTaskFunc(ctx, taskID)
	}
	return nil, nil
}

func (m *MockTaskDependencyService) ListByTaskBothDirections(ctx context.Context, taskID uuid.UUID) (outgoing, incoming []domain.EnrichedTaskDependency, err error) {
	if m.ListByTaskBothDirectionsFunc != nil {
		return m.ListByTaskBothDirectionsFunc(ctx, taskID)
	}
	return nil, nil, nil
}

func (m *MockTaskDependencyService) CheckCycle(ctx context.Context, taskID, dependsOnTaskID uuid.UUID) (bool, error) {
	if m.CheckCycleFunc != nil {
		return m.CheckCycleFunc(ctx, taskID, dependsOnTaskID)
	}
	return false, nil
}

// MockEventBusService implements service.EventBusService for testing.
type MockEventBusService struct {
	PublishFunc        func(ctx context.Context, input service.PublishEventInput) (*domain.EventBusMessage, error)
	GetByIDFunc        func(ctx context.Context, id uuid.UUID) (*domain.EventBusMessage, error)
	ListFunc           func(ctx context.Context, projectID uuid.UUID, filter repository.EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EventBusMessage], error)
	GetContextFunc     func(ctx context.Context, projectID uuid.UUID, opts service.GetContextOptions) ([]domain.EventBusMessage, error)
	CleanupExpiredFunc func(ctx context.Context) (int64, error)
}

func (m *MockEventBusService) Publish(ctx context.Context, input service.PublishEventInput) (*domain.EventBusMessage, error) {
	if m.PublishFunc != nil {
		return m.PublishFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockEventBusService) GetByID(ctx context.Context, id uuid.UUID) (*domain.EventBusMessage, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockEventBusService) List(ctx context.Context, projectID uuid.UUID, filter repository.EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EventBusMessage], error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, projectID, filter, pg)
	}
	return nil, nil
}

func (m *MockEventBusService) GetContext(ctx context.Context, projectID uuid.UUID, opts service.GetContextOptions) ([]domain.EventBusMessage, error) {
	if m.GetContextFunc != nil {
		return m.GetContextFunc(ctx, projectID, opts)
	}
	return nil, nil
}

func (m *MockEventBusService) CleanupExpired(ctx context.Context) (int64, error) {
	if m.CleanupExpiredFunc != nil {
		return m.CleanupExpiredFunc(ctx)
	}
	return 0, nil
}

// MockActivityLogService implements service.ActivityLogService for testing.
type MockActivityLogService struct {
	LogFunc        func(ctx context.Context, entry *domain.ActivityLog) error
	ListFunc       func(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error)
	ListByTaskFunc func(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error)
	ExportFunc     func(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, limit int) ([]domain.ActivityLog, error)
}

func (m *MockActivityLogService) Log(ctx context.Context, entry *domain.ActivityLog) error {
	if m.LogFunc != nil {
		return m.LogFunc(ctx, entry)
	}
	return nil
}

func (m *MockActivityLogService) List(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, workspaceID, filter, pg)
	}
	return nil, nil
}

func (m *MockActivityLogService) ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error) {
	if m.ListByTaskFunc != nil {
		return m.ListByTaskFunc(ctx, taskID, pg)
	}
	return nil, nil
}

func (m *MockActivityLogService) Export(ctx context.Context, workspaceID uuid.UUID, filter repository.ActivityLogFilter, limit int) ([]domain.ActivityLog, error) {
	if m.ExportFunc != nil {
		return m.ExportFunc(ctx, workspaceID, filter, limit)
	}
	return nil, nil
}

// MockTaskService implements service.TaskService for testing.
type MockTaskService struct {
	MoveToProjectBatchFunc   func(context.Context, domain.MoveBatchInput) (*domain.MoveBatchResult, error)
	SetRuntimeStateFunc      func(state *domain.RuntimeState) (*domain.RuntimeState, error)
	ArmHumanGateFunc         func(ctx context.Context, in domain.ArmHumanGateInput) error
	ClearHumanGateFunc       func(ctx context.Context, id uuid.UUID) error
	CreateFunc               func(ctx context.Context, task *domain.Task) error
	GetByIDFunc              func(ctx context.Context, id uuid.UUID) (*domain.Task, error)
	GetByShortIDFunc         func(ctx context.Context, prefix string) (*domain.Task, error)
	UpdateFunc               func(ctx context.Context, task *domain.Task) error
	DeleteFunc               func(ctx context.Context, id uuid.UUID) error
	ListFunc                 func(ctx context.Context, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error)
	SearchFunc               func(ctx context.Context, workspaceID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error)
	MoveTaskFunc             func(ctx context.Context, taskID uuid.UUID, input service.MoveTaskInput) error
	AssignTaskFunc           func(ctx context.Context, taskID uuid.UUID, input service.AssignTaskInput) error
	CreateSubtaskFunc        func(ctx context.Context, parentTaskID uuid.UUID, input service.CreateSubtaskInput) (*domain.Task, error)
	ListSubtasksFunc         func(ctx context.Context, parentTaskID uuid.UUID) ([]domain.Task, error)
	GetMyTasksFunc           func(ctx context.Context, workspaceID, assigneeID uuid.UUID, assigneeType domain.AssigneeType, filter repository.AssigneeTaskFilter) ([]domain.Task, int, error)
	GetUserActiveTasksFunc   func(ctx context.Context, workspaceID, userID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error)
	GetDefaultStatusFunc     func(ctx context.Context, projectID uuid.UUID) (*domain.TaskStatus, error)
	GetStatusByIDFunc        func(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error)
	BulkUpdateFunc           func(ctx context.Context, projectID uuid.UUID, input service.BulkUpdateTasksInput) service.BulkUpdateTasksResult
	CheckoutTaskFunc         func(ctx context.Context, taskID uuid.UUID, ttlMinutes int, sessionMetadata map[string]interface{}) (*service.CheckoutResult, error)
	ReleaseCheckoutFunc      func(ctx context.Context, taskID uuid.UUID, token uuid.UUID) error
	SelfReleaseCheckoutFunc  func(ctx context.Context, taskID uuid.UUID) error
	ExtendCheckoutFunc       func(ctx context.Context, taskID uuid.UUID, token uuid.UUID, ttlMinutes int) (*service.CheckoutResult, error)
	ForceReleaseCheckoutFunc func(ctx context.Context, taskID uuid.UUID) error
	MoveToProjectFunc        func(ctx context.Context, taskID, targetProjectID uuid.UUID) (*domain.Task, error)
	ValidateAssigneeFunc     func(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) (domain.AssigneeType, error)
}

func (m *MockTaskService) Create(ctx context.Context, task *domain.Task) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, task)
	}
	return nil
}

func (m *MockTaskService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockTaskService) Update(ctx context.Context, task *domain.Task) error {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, task)
	}
	return nil
}

func (m *MockTaskService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockTaskService) List(ctx context.Context, projectID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, projectID, filter, pg)
	}
	return nil, nil
}

func (m *MockTaskService) MoveTask(ctx context.Context, taskID uuid.UUID, input service.MoveTaskInput) error {
	if m.MoveTaskFunc != nil {
		return m.MoveTaskFunc(ctx, taskID, input)
	}
	return nil
}

func (m *MockTaskService) AssignTask(ctx context.Context, taskID uuid.UUID, input service.AssignTaskInput) error {
	if m.AssignTaskFunc != nil {
		return m.AssignTaskFunc(ctx, taskID, input)
	}
	return nil
}

func (m *MockTaskService) CreateSubtask(ctx context.Context, parentTaskID uuid.UUID, input service.CreateSubtaskInput) (*domain.Task, error) {
	if m.CreateSubtaskFunc != nil {
		return m.CreateSubtaskFunc(ctx, parentTaskID, input)
	}
	return nil, nil
}

func (m *MockTaskService) ListSubtasks(ctx context.Context, parentTaskID uuid.UUID) ([]domain.Task, error) {
	if m.ListSubtasksFunc != nil {
		return m.ListSubtasksFunc(ctx, parentTaskID)
	}
	return nil, nil
}

func (m *MockTaskService) GetMyTasks(ctx context.Context, workspaceID, assigneeID uuid.UUID, assigneeType domain.AssigneeType, filter repository.AssigneeTaskFilter) ([]domain.Task, int, error) {
	if m.GetMyTasksFunc != nil {
		return m.GetMyTasksFunc(ctx, workspaceID, assigneeID, assigneeType, filter)
	}
	return nil, 0, nil
}

func (m *MockTaskService) GetUserActiveTasks(ctx context.Context, workspaceID, userID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.GetUserActiveTasksFunc != nil {
		return m.GetUserActiveTasksFunc(ctx, workspaceID, userID, pg)
	}
	return pagination.NewPage([]domain.Task{}, 0, pg), nil
}

func (m *MockTaskService) GetDefaultStatus(ctx context.Context, projectID uuid.UUID) (*domain.TaskStatus, error) {
	if m.GetDefaultStatusFunc != nil {
		return m.GetDefaultStatusFunc(ctx, projectID)
	}
	return &domain.TaskStatus{ID: uuid.New(), Name: "To Do", IsDefault: true}, nil
}

func (m *MockTaskService) GetStatusByID(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
	if m.GetStatusByIDFunc != nil {
		return m.GetStatusByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockTaskService) BulkUpdate(ctx context.Context, projectID uuid.UUID, input service.BulkUpdateTasksInput) service.BulkUpdateTasksResult {
	if m.BulkUpdateFunc != nil {
		return m.BulkUpdateFunc(ctx, projectID, input)
	}
	return service.BulkUpdateTasksResult{Updated: len(input.TaskIDs)}
}

func (m *MockTaskService) CheckoutTask(ctx context.Context, taskID uuid.UUID, ttlMinutes int, sessionMetadata map[string]interface{}, scopes ...domain.CheckoutScope) (*service.CheckoutResult, error) {
	if m.CheckoutTaskFunc != nil {
		return m.CheckoutTaskFunc(ctx, taskID, ttlMinutes, sessionMetadata)
	}
	return nil, nil
}

func (m *MockTaskService) ReleaseCheckout(ctx context.Context, taskID, token uuid.UUID) error {
	if m.ReleaseCheckoutFunc != nil {
		return m.ReleaseCheckoutFunc(ctx, taskID, token)
	}
	return nil
}

func (m *MockTaskService) SelfReleaseCheckout(ctx context.Context, taskID uuid.UUID, expected ...domain.CheckoutExpectation) error {
	if m.SelfReleaseCheckoutFunc != nil {
		return m.SelfReleaseCheckoutFunc(ctx, taskID)
	}
	return nil
}

func (m *MockTaskService) ExtendCheckout(ctx context.Context, taskID, token uuid.UUID, ttlMinutes int, expected ...domain.CheckoutExpectation) (*service.CheckoutResult, error) {
	if m.ExtendCheckoutFunc != nil {
		return m.ExtendCheckoutFunc(ctx, taskID, token, ttlMinutes)
	}
	return nil, nil
}

func (m *MockTaskService) ForceReleaseCheckout(ctx context.Context, taskID uuid.UUID, expected ...domain.CheckoutExpectation) error {
	if m.ForceReleaseCheckoutFunc != nil {
		return m.ForceReleaseCheckoutFunc(ctx, taskID)
	}
	return nil
}

func (m *MockTaskService) MoveToProjectBatch(ctx context.Context, in domain.MoveBatchInput) (*domain.MoveBatchResult, error) {
	if m.MoveToProjectBatchFunc != nil {
		return m.MoveToProjectBatchFunc(ctx, in)
	}
	return &domain.MoveBatchResult{}, nil
}

func (m *MockTaskService) MoveToProject(ctx context.Context, taskID, targetProjectID uuid.UUID) (*domain.Task, error) {
	if m.MoveToProjectFunc != nil {
		return m.MoveToProjectFunc(ctx, taskID, targetProjectID)
	}
	return nil, nil
}

func (m *MockTaskService) GetByShortID(ctx context.Context, prefix string) (*domain.Task, error) {
	if m.GetByShortIDFunc != nil {
		return m.GetByShortIDFunc(ctx, prefix)
	}
	return nil, nil
}

func (m *MockTaskService) Search(ctx context.Context, workspaceID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
	if m.SearchFunc != nil {
		return m.SearchFunc(ctx, workspaceID, filter, pg)
	}
	return nil, nil
}

func (m *MockTaskService) SupersedeRecurringInstances(_ context.Context, _, _ uuid.UUID) (worked, missed int, err error) {
	return 0, 0, nil
}

func (m *MockTaskService) FindOpenRecurringInstance(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
	return nil, nil
}

func (m *MockTaskService) RepeatOpenInstance(_ context.Context, _ uuid.UUID) error {
	return nil
}

func (m *MockTaskService) ArmHumanGate(ctx context.Context, in domain.ArmHumanGateInput) error {
	if m.ArmHumanGateFunc != nil {
		return m.ArmHumanGateFunc(ctx, in)
	}
	return nil
}
func (m *MockTaskService) ClearHumanGate(ctx context.Context, id uuid.UUID) error {
	if m.ClearHumanGateFunc != nil {
		return m.ClearHumanGateFunc(ctx, id)
	}
	return nil
}
func (m *MockTaskService) SetHumanGate(_ context.Context, _ uuid.UUID, _ bool) error { return nil }
func (m *MockTaskService) SetHumanGateClass(_ context.Context, _ uuid.UUID, _ domain.HumanGateClass) error {
	return nil
}
func (m *MockTaskService) TriageEntryGate(_ context.Context, _ *domain.Task) (ok, strict bool) {
	return true, false
}
func (m *MockTaskService) TriageEntryStrict(_ context.Context, _ uuid.UUID) bool { return false }
func (m *MockTaskService) TriageParkDueHours(_ context.Context, _ uuid.UUID) int {
	return domain.DefaultTriageParkDueHours
}
func (m *MockTaskService) ShipTask(_ context.Context, _ uuid.UUID, _ bool) error { return nil }
func (m *MockTaskService) SetDodCheck(_ context.Context, _ uuid.UUID, _, _, _ string) error {
	return nil
}

func (m *MockTaskService) SetRuntimeState(_ context.Context, _ uuid.UUID, state *domain.RuntimeState) (*domain.RuntimeState, error) {
	if m.SetRuntimeStateFunc != nil {
		return m.SetRuntimeStateFunc(state)
	}
	return state, nil
}

func (m *MockTaskService) ValidateAssigneeForProject(ctx context.Context, projectID uuid.UUID, assigneeID *uuid.UUID, assigneeType domain.AssigneeType) (domain.AssigneeType, error) {
	if m.ValidateAssigneeFunc != nil {
		return m.ValidateAssigneeFunc(ctx, projectID, assigneeID, assigneeType)
	}
	return assigneeType, nil
}

// MockAgentService implements service.AgentService for testing.
type MockAgentService struct {
	RegisterFunc          func(ctx context.Context, input service.RegisterAgentInput) (*service.RegisterAgentOutput, error)
	GetByIDFunc           func(ctx context.Context, id uuid.UUID) (*domain.Agent, error)
	UpdateFunc            func(ctx context.Context, agent *domain.Agent) error
	DeleteFunc            func(ctx context.Context, id uuid.UUID) error
	ListFunc              func(ctx context.Context, workspaceID uuid.UUID, filter repository.AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error)
	HeartbeatFunc         func(ctx context.Context, agentID uuid.UUID, input *service.HeartbeatInput) error
	CreateActivityLogFunc func(ctx context.Context, entry *domain.AgentActivityLog) error
	ListActivityLogFunc   func(ctx context.Context, agentID uuid.UUID, filter repository.AgentActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.AgentActivityLog], error)
	AuthenticateFunc      func(ctx context.Context, workspaceSlug, apiKey string) (*domain.Agent, error)
	RotateAPIKeyFunc      func(ctx context.Context, agentID uuid.UUID) (string, error)
	GetBySlugFunc         func(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error)
}

func (m *MockAgentService) Register(ctx context.Context, input service.RegisterAgentInput) (*service.RegisterAgentOutput, error) {
	if m.RegisterFunc != nil {
		return m.RegisterFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockAgentService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Agent, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockAgentService) Update(ctx context.Context, agent *domain.Agent) error {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, agent)
	}
	return nil
}

func (m *MockAgentService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockAgentService) List(ctx context.Context, workspaceID uuid.UUID, filter repository.AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, workspaceID, filter, pg)
	}
	return nil, nil
}

func (m *MockAgentService) Heartbeat(ctx context.Context, agentID uuid.UUID, input *service.HeartbeatInput) error {
	if m.HeartbeatFunc != nil {
		return m.HeartbeatFunc(ctx, agentID, input)
	}
	return nil
}

func (m *MockAgentService) CreateActivityLog(ctx context.Context, entry *domain.AgentActivityLog) error {
	if m.CreateActivityLogFunc != nil {
		return m.CreateActivityLogFunc(ctx, entry)
	}
	return nil
}

func (m *MockAgentService) ListActivityLog(ctx context.Context, agentID uuid.UUID, filter repository.AgentActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.AgentActivityLog], error) {
	if m.ListActivityLogFunc != nil {
		return m.ListActivityLogFunc(ctx, agentID, filter, pg)
	}
	return pagination.NewPage([]domain.AgentActivityLog{}, 0, pg), nil
}

func (m *MockAgentService) Authenticate(ctx context.Context, workspaceSlug, apiKey string) (*domain.Agent, error) {
	if m.AuthenticateFunc != nil {
		return m.AuthenticateFunc(ctx, workspaceSlug, apiKey)
	}
	return nil, nil
}

func (m *MockAgentService) RotateAPIKey(ctx context.Context, agentID uuid.UUID) (string, error) {
	if m.RotateAPIKeyFunc != nil {
		return m.RotateAPIKeyFunc(ctx, agentID)
	}
	return "", nil
}

func (m *MockAgentService) ListSubAgents(ctx context.Context, parentID uuid.UUID, recursive bool) ([]domain.Agent, error) {
	return nil, nil
}

func (m *MockAgentService) TouchLastSeen(_ context.Context, _ uuid.UUID) error {
	return nil
}

func (m *MockAgentService) GetBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error) {
	if m.GetBySlugFunc != nil {
		return m.GetBySlugFunc(ctx, workspaceID, slug)
	}
	return nil, nil
}

// MockRulesService implements service.RulesService for testing.
type MockRulesService struct {
	GetTeamDirectoryFunc            func(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectory, error)
	GetTeamDirectoryTreeFunc        func(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectoryTree, error)
	UpdateAgentProfileFunc          func(ctx context.Context, agentID uuid.UUID, profile domain.AgentProfileUpdate) error
	GetWorkspaceAssignmentRulesFunc func(ctx context.Context, workspaceID uuid.UUID) (*domain.AssignmentRulesConfig, error)
	SetWorkspaceAssignmentRulesFunc func(ctx context.Context, workspaceID uuid.UUID, config domain.AssignmentRulesConfig) error
	GetEffectiveAssignmentRulesFunc func(ctx context.Context, projectID uuid.UUID) (*domain.EffectiveAssignmentRules, error)
	SetProjectAssignmentRulesFunc   func(ctx context.Context, projectID uuid.UUID, config domain.AssignmentRulesConfig) error
	GetProjectWorkflowRulesFunc     func(ctx context.Context, projectID uuid.UUID, callerAgentID *uuid.UUID) (*domain.WorkflowRulesResponse, error)
	SetProjectWorkflowRulesFunc     func(ctx context.Context, projectID uuid.UUID, config domain.WorkflowRulesConfig) error
	ListViolationsFunc              func(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.RuleViolationLog, error)
	LogViolationFunc                func(ctx context.Context, v *domain.RuleViolationLog) error
	ImportConfigFunc                func(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.ImportResult, error)
	ExportConfigFunc                func(ctx context.Context, workspaceID uuid.UUID) ([]byte, error)
	ImportTeamFunc                  func(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.TeamImportResult, error)
	GetWorkflowTemplatesFunc        func(ctx context.Context, workspaceID uuid.UUID) (map[string]domain.WorkflowRulesConfig, error)
	SetWorkflowTemplatesFunc        func(ctx context.Context, workspaceID uuid.UUID, templates map[string]domain.WorkflowRulesConfig) error
}

func (m *MockRulesService) GetTeamDirectory(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectory, error) {
	if m.GetTeamDirectoryFunc != nil {
		return m.GetTeamDirectoryFunc(ctx, workspaceID)
	}
	return &domain.TeamDirectory{}, nil
}
func (m *MockRulesService) GetTeamDirectoryTree(ctx context.Context, workspaceID uuid.UUID) (*domain.TeamDirectoryTree, error) {
	if m.GetTeamDirectoryTreeFunc != nil {
		return m.GetTeamDirectoryTreeFunc(ctx, workspaceID)
	}
	return &domain.TeamDirectoryTree{}, nil
}
func (m *MockRulesService) UpdateAgentProfile(ctx context.Context, agentID uuid.UUID, profile domain.AgentProfileUpdate) error {
	if m.UpdateAgentProfileFunc != nil {
		return m.UpdateAgentProfileFunc(ctx, agentID, profile)
	}
	return nil
}
func (m *MockRulesService) GetWorkspaceAssignmentRules(ctx context.Context, workspaceID uuid.UUID) (*domain.AssignmentRulesConfig, error) {
	if m.GetWorkspaceAssignmentRulesFunc != nil {
		return m.GetWorkspaceAssignmentRulesFunc(ctx, workspaceID)
	}
	return nil, nil
}
func (m *MockRulesService) SetWorkspaceAssignmentRules(ctx context.Context, workspaceID uuid.UUID, config domain.AssignmentRulesConfig) error {
	if m.SetWorkspaceAssignmentRulesFunc != nil {
		return m.SetWorkspaceAssignmentRulesFunc(ctx, workspaceID, config)
	}
	return nil
}
func (m *MockRulesService) GetEffectiveAssignmentRules(ctx context.Context, projectID uuid.UUID) (*domain.EffectiveAssignmentRules, error) {
	if m.GetEffectiveAssignmentRulesFunc != nil {
		return m.GetEffectiveAssignmentRulesFunc(ctx, projectID)
	}
	return nil, nil
}
func (m *MockRulesService) SetProjectAssignmentRules(ctx context.Context, projectID uuid.UUID, config domain.AssignmentRulesConfig) error {
	if m.SetProjectAssignmentRulesFunc != nil {
		return m.SetProjectAssignmentRulesFunc(ctx, projectID, config)
	}
	return nil
}
func (m *MockRulesService) GetProjectWorkflowRules(ctx context.Context, projectID uuid.UUID, callerAgentID *uuid.UUID) (*domain.WorkflowRulesResponse, error) {
	if m.GetProjectWorkflowRulesFunc != nil {
		return m.GetProjectWorkflowRulesFunc(ctx, projectID, callerAgentID)
	}
	return nil, nil
}
func (m *MockRulesService) SetProjectWorkflowRules(ctx context.Context, projectID uuid.UUID, config domain.WorkflowRulesConfig) error {
	if m.SetProjectWorkflowRulesFunc != nil {
		return m.SetProjectWorkflowRulesFunc(ctx, projectID, config)
	}
	return nil
}
func (m *MockRulesService) ListViolations(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.RuleViolationLog, error) {
	if m.ListViolationsFunc != nil {
		return m.ListViolationsFunc(ctx, workspaceID, limit)
	}
	return nil, nil
}
func (m *MockRulesService) LogViolation(ctx context.Context, v *domain.RuleViolationLog) error {
	if m.LogViolationFunc != nil {
		return m.LogViolationFunc(ctx, v)
	}
	return nil
}
func (m *MockRulesService) ImportConfig(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.ImportResult, error) {
	if m.ImportConfigFunc != nil {
		return m.ImportConfigFunc(ctx, workspaceID, yamlData)
	}
	return nil, nil
}
func (m *MockRulesService) ExportConfig(ctx context.Context, workspaceID uuid.UUID) ([]byte, error) {
	if m.ExportConfigFunc != nil {
		return m.ExportConfigFunc(ctx, workspaceID)
	}
	return nil, nil
}
func (m *MockRulesService) ImportTeam(ctx context.Context, workspaceID uuid.UUID, yamlData []byte) (*domain.TeamImportResult, error) {
	if m.ImportTeamFunc != nil {
		return m.ImportTeamFunc(ctx, workspaceID, yamlData)
	}
	return nil, nil
}
func (m *MockRulesService) GetWorkflowTemplates(ctx context.Context, workspaceID uuid.UUID) (map[string]domain.WorkflowRulesConfig, error) {
	if m.GetWorkflowTemplatesFunc != nil {
		return m.GetWorkflowTemplatesFunc(ctx, workspaceID)
	}
	return nil, nil
}
func (m *MockRulesService) SetWorkflowTemplates(ctx context.Context, workspaceID uuid.UUID, templates map[string]domain.WorkflowRulesConfig) error {
	if m.SetWorkflowTemplatesFunc != nil {
		return m.SetWorkflowTemplatesFunc(ctx, workspaceID, templates)
	}
	return nil
}

// MockMemoryService implements service.MemoryService for testing.
// Only the methods needed by CanonicalUpdatesHandler are fully wired;
// all others are no-ops.
type MockMemoryService struct {
	ListMemoriesFunc func(ctx context.Context, filter domain.MemoryListFilter) (*service.RecallResult, error)
	RecallFunc       func(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.SearchMode, error)
	RecallStatsFunc  func(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.RecallStats, error)
	GetByIDFunc      func(ctx context.Context, id uuid.UUID) (*domain.Memory, error)
	RememberFunc     func(ctx context.Context, mem *domain.Memory) (service.RememberResult, error)
	// RememberIntentFunc takes precedence over RememberFunc when set, for tests
	// that need to see the write intent (reason / expected_version).
	RememberIntentFunc func(ctx context.Context, mem *domain.Memory, intent domain.MemoryWriteIntent) (service.RememberResult, error)
	ListRevisionsFunc  func(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error)
	LastRememberIntent domain.MemoryWriteIntent
	LastForgetReason   string
	ForgetFunc         func(ctx context.Context, id uuid.UUID, actorAgentID *uuid.UUID, isAdmin bool) error
	FindRelatedFunc    func(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.ScoredMemory, error)
	BackfillChunksFunc func(ctx context.Context, workspaceID uuid.UUID, limit int) (int, error)
	RechunkStaleFunc   func(ctx context.Context, workspaceID uuid.UUID, limit int) (int, int, error)

	// The write-side hooks exist so a test can assert the service was NOT reached.
	// Without them a cross-tenant test on these endpoints can only observe the
	// status code, which stays 200 for any handler that swallows the error.
	ImportMemoriesFunc func(ctx context.Context, workspaceID uuid.UUID, data []byte) (int, error)
	BatchEmbedFunc     func(ctx context.Context, workspaceID uuid.UUID) (int, error)
	RecallGraphFunc    func(ctx context.Context, opts domain.RecallGraphOpts) ([]domain.RecallGraphResult, error)
}

func (m *MockMemoryService) ListMemories(ctx context.Context, filter domain.MemoryListFilter) (*service.RecallResult, error) {
	if m.ListMemoriesFunc != nil {
		return m.ListMemoriesFunc(ctx, filter)
	}
	return &service.RecallResult{Items: []domain.ScoredMemory{}}, nil
}

func (m *MockMemoryService) Remember(ctx context.Context, mem *domain.Memory, intent domain.MemoryWriteIntent, _ ...service.MemoryProjectWriteCheck) (service.RememberResult, error) {
	m.LastRememberIntent = intent
	if m.RememberIntentFunc != nil {
		return m.RememberIntentFunc(ctx, mem, intent)
	}
	if m.RememberFunc != nil {
		return m.RememberFunc(ctx, mem)
	}
	return service.RememberResult{Outcome: "created"}, nil
}

func (m *MockMemoryService) ListRevisions(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error) {
	if m.ListRevisionsFunc != nil {
		return m.ListRevisionsFunc(ctx, memoryID, limit)
	}
	return nil, nil
}
func (m *MockMemoryService) Recall(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.SearchMode, error) {
	if m.RecallFunc != nil {
		return m.RecallFunc(ctx, opts)
	}
	return nil, domain.SearchModeHybrid, nil
}

// RecallWithStats mirrors the production wiring in reverse: the real service
// derives Recall FROM RecallWithStats, so the mock derives the stats from
// RecallFunc and lets a test override only the counts it cares about via
// RecallStatsFunc. Without the fallback every existing test that sets RecallFunc
// would stop reaching the handler, which now calls this method.
func (m *MockMemoryService) RecallWithStats(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.RecallStats, error) {
	if m.RecallStatsFunc != nil {
		return m.RecallStatsFunc(ctx, opts)
	}
	items, mode, err := m.Recall(ctx, opts)
	stats := domain.RecallStats{Mode: mode, DenseRows: len(items), SparseRows: len(items)}
	if mode != domain.SearchModeHybrid {
		stats.DenseRows = 0
	}
	return items, stats, err
}
func (m *MockMemoryService) GetProjectKnowledge(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error) {
	return nil, 0, nil
}
func (m *MockMemoryService) SetProjectKnowledge(ctx context.Context, input service.SetProjectKnowledgeInput) (*domain.Memory, string, error) {
	return nil, "", nil
}
func (m *MockMemoryService) Forget(ctx context.Context, id uuid.UUID, actorAgentID *uuid.UUID, isAdmin bool, reason string) error {
	m.LastForgetReason = reason
	if m.ForgetFunc != nil {
		return m.ForgetFunc(ctx, id, actorAgentID, isAdmin)
	}
	return nil
}
func (m *MockMemoryService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Memory, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}
func (m *MockMemoryService) ExportMemories(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]byte, error) {
	return nil, nil
}
func (m *MockMemoryService) ImportMemories(ctx context.Context, workspaceID uuid.UUID, data []byte, _ ...service.MemoryProjectWriteCheck) (int, error) {
	if m.ImportMemoriesFunc != nil {
		return m.ImportMemoriesFunc(ctx, workspaceID, data)
	}
	return 0, nil
}
func (m *MockMemoryService) BatchEmbed(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	if m.BatchEmbedFunc != nil {
		return m.BatchEmbedFunc(ctx, workspaceID)
	}
	return 0, nil
}
func (m *MockMemoryService) BackfillChunks(ctx context.Context, workspaceID uuid.UUID, limit int) (int, error) {
	if m.BackfillChunksFunc != nil {
		return m.BackfillChunksFunc(ctx, workspaceID, limit)
	}
	return 0, nil
}
func (m *MockMemoryService) RechunkStale(ctx context.Context, workspaceID uuid.UUID, limit int) (processed, remaining int, err error) {
	if m.RechunkStaleFunc != nil {
		return m.RechunkStaleFunc(ctx, workspaceID, limit)
	}
	return 0, 0, nil
}
func (m *MockMemoryService) FindRelated(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.ScoredMemory, error) {
	if m.FindRelatedFunc != nil {
		return m.FindRelatedFunc(ctx, memoryID, limit)
	}
	return nil, nil
}
func (m *MockMemoryService) ExtractFromEvent(ctx context.Context, event *domain.EventBusMessage, hint *domain.MemoryHint) error {
	return nil
}
func (m *MockMemoryService) Supersede(ctx context.Context, oldID, newID uuid.UUID) error {
	return nil
}
func (m *MockMemoryService) RecallGraph(ctx context.Context, opts domain.RecallGraphOpts) ([]domain.RecallGraphResult, error) {
	if m.RecallGraphFunc != nil {
		return m.RecallGraphFunc(ctx, opts)
	}
	return nil, nil
}

// MockAgentSessionRepository implements repository.AgentSessionRepository for testing.
// MockArtifactService implements service.ArtifactService for testing.
type MockArtifactService struct {
	UploadFunc             func(ctx context.Context, input service.UploadArtifactInput) (*domain.Artifact, error)
	GetByIDFunc            func(ctx context.Context, id uuid.UUID) (*domain.Artifact, error)
	GetByIDInWorkspaceFunc func(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error)
	GetDownloadURLFunc     func(ctx context.Context, id uuid.UUID, inline bool) (string, error)
	DeleteFunc             func(ctx context.Context, id uuid.UUID) error
	ListByTaskFunc         func(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error)
}

func (m *MockArtifactService) Upload(ctx context.Context, input service.UploadArtifactInput) (*domain.Artifact, error) {
	if m.UploadFunc != nil {
		return m.UploadFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockArtifactService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Artifact, error) {
	if m.GetByIDFunc != nil {
		return m.GetByIDFunc(ctx, id)
	}
	return nil, nil
}

func (m *MockArtifactService) GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error) {
	if m.GetByIDInWorkspaceFunc != nil {
		return m.GetByIDInWorkspaceFunc(ctx, id, workspaceID)
	}
	return nil, nil
}

func (m *MockArtifactService) GetDownloadURL(ctx context.Context, id uuid.UUID, inline bool) (string, error) {
	if m.GetDownloadURLFunc != nil {
		return m.GetDownloadURLFunc(ctx, id, inline)
	}
	return "", nil
}

func (m *MockArtifactService) Delete(ctx context.Context, id uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id)
	}
	return nil
}

func (m *MockArtifactService) ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error) {
	if m.ListByTaskFunc != nil {
		return m.ListByTaskFunc(ctx, taskID, pg)
	}
	return nil, nil
}

// MockDocumentService implements service.DocumentService for testing.
type MockDocumentService struct {
	CreateFunc             func(ctx context.Context, input service.CreateDocumentInput) (*domain.Document, error)
	GetByIDInWorkspaceFunc func(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Document, error)
	UpdateFunc             func(ctx context.Context, id, workspaceID uuid.UUID, input service.UpdateDocumentInput) (*domain.Document, error)
	DeleteFunc             func(ctx context.Context, id, workspaceID, deletedBy uuid.UUID, deletedByType domain.ActorType) error
	ListByProjectFunc      func(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Document], error)
	SearchFunc             func(ctx context.Context, projectID, workspaceID uuid.UUID, query string, limit int) ([]domain.DocumentSearchHit, error)
	OutlineFunc            func(ctx context.Context, id, workspaceID uuid.UUID) (*service.DocumentOutline, error)
	SectionFunc            func(ctx context.Context, id, workspaceID uuid.UUID, ref string) (*service.DocumentSection, error)
	GetByPathFunc          func(ctx context.Context, projectID uuid.UUID, path string) (*domain.Document, error)
	ResolveAnchorFunc      func(ctx context.Context, id, workspaceID uuid.UUID, input service.ResolveAnchorInput) (*mdoc.Anchor, error)
	WalkExportTreeFunc     func(ctx context.Context, rootID, workspaceID uuid.UUID) ([]domain.Document, error)
}

func (m *MockDocumentService) WalkExportTree(ctx context.Context, rootID, workspaceID uuid.UUID) ([]domain.Document, error) {
	if m.WalkExportTreeFunc != nil {
		return m.WalkExportTreeFunc(ctx, rootID, workspaceID)
	}
	return nil, nil
}

func (m *MockDocumentService) Outline(ctx context.Context, id, workspaceID uuid.UUID) (*service.DocumentOutline, error) {
	if m.OutlineFunc != nil {
		return m.OutlineFunc(ctx, id, workspaceID)
	}
	return nil, nil
}

func (m *MockDocumentService) Section(ctx context.Context, id, workspaceID uuid.UUID, ref string) (*service.DocumentSection, error) {
	if m.SectionFunc != nil {
		return m.SectionFunc(ctx, id, workspaceID, ref)
	}
	return nil, nil
}

func (m *MockDocumentService) GetByPath(ctx context.Context, projectID uuid.UUID, path string) (*domain.Document, error) {
	if m.GetByPathFunc != nil {
		return m.GetByPathFunc(ctx, projectID, path)
	}
	return nil, nil
}

func (m *MockDocumentService) ResolveAnchor(ctx context.Context, id, workspaceID uuid.UUID, input service.ResolveAnchorInput) (*mdoc.Anchor, error) {
	if m.ResolveAnchorFunc != nil {
		return m.ResolveAnchorFunc(ctx, id, workspaceID, input)
	}
	return nil, nil
}

func (m *MockDocumentService) Create(ctx context.Context, input service.CreateDocumentInput) (*domain.Document, error) {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockDocumentService) GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Document, error) {
	if m.GetByIDInWorkspaceFunc != nil {
		return m.GetByIDInWorkspaceFunc(ctx, id, workspaceID)
	}
	return nil, nil
}

func (m *MockDocumentService) Update(ctx context.Context, id, workspaceID uuid.UUID, input service.UpdateDocumentInput) (*domain.Document, error) {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, id, workspaceID, input)
	}
	return nil, nil
}

func (m *MockDocumentService) Delete(ctx context.Context, id, workspaceID, deletedBy uuid.UUID, deletedByType domain.ActorType) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id, workspaceID, deletedBy, deletedByType)
	}
	return nil
}

func (m *MockDocumentService) ListByProject(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Document], error) {
	if m.ListByProjectFunc != nil {
		return m.ListByProjectFunc(ctx, projectID, pg)
	}
	return nil, nil
}

// MockDocumentAttachmentService implements service.DocumentAttachmentService for testing.
type MockDocumentAttachmentService struct {
	UploadFunc         func(ctx context.Context, input service.UploadDocumentAttachmentInput) (*domain.DocumentAttachment, error)
	GetDownloadURLFunc func(ctx context.Context, id, workspaceID uuid.UUID, inline bool) (string, error)
	ListByDocumentFunc func(ctx context.Context, documentID, workspaceID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.DocumentAttachment], error)
	DeleteFunc         func(ctx context.Context, id, workspaceID uuid.UUID) error
}

func (m *MockDocumentAttachmentService) Upload(ctx context.Context, input service.UploadDocumentAttachmentInput) (*domain.DocumentAttachment, error) {
	if m.UploadFunc != nil {
		return m.UploadFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockDocumentAttachmentService) GetDownloadURL(ctx context.Context, id, workspaceID uuid.UUID, inline bool) (string, error) {
	if m.GetDownloadURLFunc != nil {
		return m.GetDownloadURLFunc(ctx, id, workspaceID, inline)
	}
	return "", nil
}

func (m *MockDocumentAttachmentService) ListByDocument(ctx context.Context, documentID, workspaceID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.DocumentAttachment], error) {
	if m.ListByDocumentFunc != nil {
		return m.ListByDocumentFunc(ctx, documentID, workspaceID, pg)
	}
	return nil, nil
}

func (m *MockDocumentAttachmentService) Delete(ctx context.Context, id, workspaceID uuid.UUID) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id, workspaceID)
	}
	return nil
}

// MockDocumentCommentService implements service.DocumentCommentService for testing.
type MockDocumentCommentService struct {
	CreateFunc func(ctx context.Context, input service.CreateDocumentCommentInput) (*domain.DocumentComment, error)

	ListByDocumentFunc func(ctx context.Context, documentID, workspaceID uuid.UUID, filter repository.DocumentCommentFilter, pg pagination.Params) (*pagination.Page[domain.DocumentComment], error)

	UpdateFunc      func(ctx context.Context, id, workspaceID uuid.UUID, input service.UpdateDocumentCommentInput) (*domain.DocumentComment, error)
	SetResolvedFunc func(ctx context.Context, id, workspaceID uuid.UUID, input service.ResolveDocumentCommentInput) (*domain.DocumentComment, error)
	DeleteFunc      func(ctx context.Context, id, workspaceID, actorID uuid.UUID, actorType domain.ActorType) error
}

func (m *MockDocumentCommentService) Create(ctx context.Context, input service.CreateDocumentCommentInput) (*domain.DocumentComment, error) {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, input)
	}
	return nil, nil
}

func (m *MockDocumentCommentService) ListByDocument(ctx context.Context, documentID, workspaceID uuid.UUID, filter repository.DocumentCommentFilter, pg pagination.Params) (*pagination.Page[domain.DocumentComment], error) {
	if m.ListByDocumentFunc != nil {
		return m.ListByDocumentFunc(ctx, documentID, workspaceID, filter, pg)
	}
	return nil, nil
}

func (m *MockDocumentCommentService) Update(ctx context.Context, id, workspaceID uuid.UUID, input service.UpdateDocumentCommentInput) (*domain.DocumentComment, error) {
	if m.UpdateFunc != nil {
		return m.UpdateFunc(ctx, id, workspaceID, input)
	}
	return nil, nil
}

func (m *MockDocumentCommentService) SetResolved(ctx context.Context, id, workspaceID uuid.UUID, input service.ResolveDocumentCommentInput) (*domain.DocumentComment, error) {
	if m.SetResolvedFunc != nil {
		return m.SetResolvedFunc(ctx, id, workspaceID, input)
	}
	return nil, nil
}

func (m *MockDocumentCommentService) Delete(ctx context.Context, id, workspaceID, actorID uuid.UUID, actorType domain.ActorType) error {
	if m.DeleteFunc != nil {
		return m.DeleteFunc(ctx, id, workspaceID, actorID, actorType)
	}
	return nil
}

type MockAgentSessionRepository struct {
	GetPreviousStartedAtFunc func(ctx context.Context, agentID uuid.UUID) (*time.Time, error)
}

func (m *MockAgentSessionRepository) Create(ctx context.Context, session *domain.AgentSession) error {
	return nil
}
func (m *MockAgentSessionRepository) Update(ctx context.Context, session *domain.AgentSession) error {
	return nil
}
func (m *MockAgentSessionRepository) GetActiveAgentWide(ctx context.Context, agentID uuid.UUID) (*domain.AgentSession, error) {
	return nil, nil
}
func (m *MockAgentSessionRepository) AddUsage(ctx context.Context, agentID, workspaceID uuid.UUID, taskID *uuid.UUID, tokensIn, tokensOut int64, cost float64, model string) (*domain.AgentSession, error) {
	return &domain.AgentSession{AgentID: agentID, WorkspaceID: workspaceID, TaskID: taskID, TokensIn: tokensIn, TokensOut: tokensOut, EstimatedCost: cost, ModelUsed: model}, nil
}
func (m *MockAgentSessionRepository) ReportUsage(ctx context.Context, agentID, workspaceID uuid.UUID, taskID *uuid.UUID, u domain.SessionUsage, model string) (*domain.AgentSession, error) {
	return m.AddUsage(ctx, agentID, workspaceID, taskID, u.TokensIn, u.TokensOut, u.Cost, model)
}
func (m *MockAgentSessionRepository) GetActiveForTask(ctx context.Context, agentID, taskID uuid.UUID) (*domain.AgentSession, error) {
	return nil, nil
}
func (m *MockAgentSessionRepository) EndStale(ctx context.Context, timeout time.Duration) (int, error) {
	return 0, nil
}
func (m *MockAgentSessionRepository) GetPreviousStartedAt(ctx context.Context, agentID uuid.UUID) (*time.Time, error) {
	if m.GetPreviousStartedAtFunc != nil {
		return m.GetPreviousStartedAtFunc(ctx, agentID)
	}
	return nil, nil
}
func (m *MockAgentSessionRepository) GetTaskCostSummary(ctx context.Context, taskID uuid.UUID) (*domain.TaskCostSummary, error) {
	return nil, nil
}
func (m *MockAgentSessionRepository) IncrementToolBreakdown(ctx context.Context, agentID, workspaceID uuid.UUID, taskID *uuid.UUID, counts map[string]int64) error {
	return nil
}

func (m *MockDocumentService) Search(ctx context.Context, projectID, workspaceID uuid.UUID, query string, limit int) ([]domain.DocumentSearchHit, error) {
	if m.SearchFunc != nil {
		return m.SearchFunc(ctx, projectID, workspaceID, query, limit)
	}
	return nil, nil
}

// MockProjectIntegrationService is a service.ProjectIntegrationService whose
// every method is a swappable func, so a test names only the behaviour it is
// about.
type MockProjectIntegrationService struct {
	GetTeamRelayFunc    func(ctx context.Context, projectID uuid.UUID) (*domain.ProjectIntegration, error)
	UpsertTeamRelayFunc func(ctx context.Context, projectID uuid.UUID, input service.UpsertProjectIntegrationInput) (*domain.ProjectIntegration, error)
	DeleteTeamRelayFunc func(ctx context.Context, projectID uuid.UUID) error
	ListFunc            func(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectIntegration, error)
	SearchTRFunc        func(ctx context.Context, shareSlug, q string, limit int) ([]domain.RelayFileItem, error)
	GetBindingFunc      func(ctx context.Context, projectID uuid.UUID, extensionID string) (*domain.ProjectIntegration, error)
	UpsertBindingFunc   func(ctx context.Context, projectID uuid.UUID, extensionID string, input service.UpsertProjectBindingInput) (*domain.ProjectIntegration, error)
	DeleteBindingFunc   func(ctx context.Context, projectID uuid.UUID, extensionID string) error
}

func (m *MockProjectIntegrationService) GetBinding(ctx context.Context, projectID uuid.UUID, extensionID string) (*domain.ProjectIntegration, error) {
	if m.GetBindingFunc != nil {
		return m.GetBindingFunc(ctx, projectID, extensionID)
	}
	return nil, nil
}

func (m *MockProjectIntegrationService) UpsertBinding(ctx context.Context, projectID uuid.UUID, extensionID string, input service.UpsertProjectBindingInput) (*domain.ProjectIntegration, error) {
	if m.UpsertBindingFunc != nil {
		return m.UpsertBindingFunc(ctx, projectID, extensionID, input)
	}
	return nil, nil
}

func (m *MockProjectIntegrationService) DeleteBinding(ctx context.Context, projectID uuid.UUID, extensionID string) error {
	if m.DeleteBindingFunc != nil {
		return m.DeleteBindingFunc(ctx, projectID, extensionID)
	}
	return nil
}

func (m *MockProjectIntegrationService) GetTeamRelay(ctx context.Context, projectID uuid.UUID) (*domain.ProjectIntegration, error) {
	if m.GetTeamRelayFunc != nil {
		return m.GetTeamRelayFunc(ctx, projectID)
	}
	return nil, nil
}

func (m *MockProjectIntegrationService) UpsertTeamRelay(ctx context.Context, projectID uuid.UUID, input service.UpsertProjectIntegrationInput) (*domain.ProjectIntegration, error) {
	if m.UpsertTeamRelayFunc != nil {
		return m.UpsertTeamRelayFunc(ctx, projectID, input)
	}
	return nil, nil
}

func (m *MockProjectIntegrationService) DeleteTeamRelay(ctx context.Context, projectID uuid.UUID) error {
	if m.DeleteTeamRelayFunc != nil {
		return m.DeleteTeamRelayFunc(ctx, projectID)
	}
	return nil
}

func (m *MockProjectIntegrationService) List(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectIntegration, error) {
	if m.ListFunc != nil {
		return m.ListFunc(ctx, projectID)
	}
	return nil, nil
}

func (m *MockProjectIntegrationService) SearchTR(ctx context.Context, shareSlug, q string, limit int) ([]domain.RelayFileItem, error) {
	if m.SearchTRFunc != nil {
		return m.SearchTRFunc(ctx, shareSlug, q, limit)
	}
	return nil, nil
}

type MockDocumentExportService struct {
	ExportMarkdownFunc func(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) ([]byte, string, string, error)
	MergeForExportFunc func(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) (*service.MergedExportDoc, error)
	ExportPDFFunc      func(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) ([]byte, string, string, error)
	ExportDOCXFunc     func(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) ([]byte, string, string, error)
}

func (m *MockDocumentExportService) ExportMarkdown(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) (data []byte, filename, contentType string, err error) {
	if m.ExportMarkdownFunc != nil {
		return m.ExportMarkdownFunc(ctx, rootID, workspaceID, scope)
	}
	return nil, "", "", nil
}

func (m *MockDocumentExportService) MergeForExport(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) (*service.MergedExportDoc, error) {
	if m.MergeForExportFunc != nil {
		return m.MergeForExportFunc(ctx, rootID, workspaceID, scope)
	}
	return nil, nil
}

func (m *MockDocumentExportService) ExportPDF(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) (data []byte, filename, contentType string, err error) {
	if m.ExportPDFFunc != nil {
		return m.ExportPDFFunc(ctx, rootID, workspaceID, scope)
	}
	return nil, "", "", nil
}

func (m *MockDocumentExportService) ExportDOCX(ctx context.Context, rootID, workspaceID uuid.UUID, scope service.ExportScope) (data []byte, filename, contentType string, err error) {
	if m.ExportDOCXFunc != nil {
		return m.ExportDOCXFunc(ctx, rootID, workspaceID, scope)
	}
	return nil, "", "", nil
}

// MockAnalyticsService implements service.AnalyticsService for testing.
type MockAnalyticsService struct {
	GetMetricsFunc func(ctx context.Context, filter service.AnalyticsFilter) (*service.AnalyticsMetrics, error)
	GetUsageFunc   func(ctx context.Context, q service.UsageQuery) (*service.UsageResult, error)
}

func (m *MockAnalyticsService) GetUsage(ctx context.Context, q service.UsageQuery) (*service.UsageResult, error) {
	if m.GetUsageFunc != nil {
		return m.GetUsageFunc(ctx, q)
	}
	return &service.UsageResult{}, nil
}

func (m *MockAnalyticsService) GetMetrics(ctx context.Context, filter service.AnalyticsFilter) (*service.AnalyticsMetrics, error) {
	if m.GetMetricsFunc != nil {
		return m.GetMetricsFunc(ctx, filter)
	}
	return &service.AnalyticsMetrics{}, nil
}
