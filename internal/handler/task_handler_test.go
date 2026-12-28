package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

func setupTaskTest(mockSvc *MockTaskService) (*TaskHandler, *echo.Echo) {
	e := echo.New()
	h := NewTaskHandler(mockSvc)
	return h, e
}

// --- TestTaskHandler_Create ---

func TestTaskHandler_Create_Success(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			assert.Equal(t, projectID, task.ProjectID)
			assert.Equal(t, "My Task", task.Title)
			assert.Equal(t, "A description", task.Description)
			assert.Equal(t, domain.PriorityHigh, task.Priority)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"My Task","description":"A description","priority":"high","labels":["bug","urgent"]}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var result domain.Task
	err = json.Unmarshal(rec.Body.Bytes(), &result)
	require.NoError(t, err)
	assert.Equal(t, "My Task", result.Title)
	assert.Equal(t, "A description", result.Description)
	assert.Equal(t, domain.PriorityHigh, result.Priority)
	assert.Equal(t, projectID, result.ProjectID)
	assert.Contains(t, []string(result.Labels), "bug")
	assert.Contains(t, []string(result.Labels), "urgent")
}

// PossibleDuplicate is db:"-" — TaskService.Create sets it on the in-memory
// task, but the handler's post-create GetByID returns a SEPARATE object that
// knows nothing about it. This asserts the handler carries it over rather
// than silently dropping it (the whole point of the create-time check is that
// the caller sees it in THIS response, not by re-reading the task later).
func TestTaskHandler_Create_PossibleDuplicate_PropagatedFromServiceToEnrichedResponse(t *testing.T) {
	projectID := uuid.New()
	dupID := uuid.New()

	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			// Simulate what TaskService.Create actually does: set the transient
			// field and append the persisted label.
			task.PossibleDuplicate = &dupID
			task.Labels = append(task.Labels, "dup-candidate")
			return nil
		},
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			// A fresh object from the "DB" — no PossibleDuplicate set here,
			// matching the field's db:"-" contract.
			return &domain.Task{
				ID:        id,
				ProjectID: projectID,
				Title:     "My Task",
				Labels:    pq.StringArray{"dup-candidate"},
			}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"My Task"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var result domain.Task
	err = json.Unmarshal(rec.Body.Bytes(), &result)
	require.NoError(t, err)
	require.NotNil(t, result.PossibleDuplicate, "possible_duplicate must survive the GetByID re-fetch")
	assert.Equal(t, dupID, *result.PossibleDuplicate)
	assert.Contains(t, []string(result.Labels), "dup-candidate")
}

func TestTaskHandler_Create_MissingTitle(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	projectID := uuid.New()
	body := `{"description":"No title here"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var apiErr apierror.Error
	err = json.Unmarshal(rec.Body.Bytes(), &apiErr)
	require.NoError(t, err)
	assert.Equal(t, "Validation failed", apiErr.Message)
	assert.Equal(t, "title is required", apiErr.Validation["title"])
}

func TestTaskHandler_Create_InvalidJSON(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	projectID := uuid.New()
	body := `{not valid json}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_Create_InvalidProjectID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Test"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues("not-a-uuid")

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_Create_ServiceError(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			return apierror.Conflict("task already exists")
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Duplicate Task"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestTaskHandler_Create_WithAssignee(t *testing.T) {
	projectID := uuid.New()
	assigneeID := uuid.New()

	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			assert.NotNil(t, task.AssigneeID)
			assert.Equal(t, assigneeID, *task.AssigneeID)
			assert.Equal(t, domain.AssigneeTypeAgent, task.AssigneeType)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Agent Task","assignee_id":"` + assigneeID.String() + `","assignee_type":"agent"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

func TestTaskHandler_Create_WithCustomFields(t *testing.T) {
	projectID := uuid.New()

	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			assert.NotNil(t, task.CustomFields)
			var cf map[string]any
			err := json.Unmarshal(task.CustomFields, &cf)
			require.NoError(t, err)
			assert.Equal(t, "bar", cf["foo"])
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Custom Task","custom_fields":{"foo":"bar"}}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

func TestTaskHandler_Create_RejectsReviewStatus(t *testing.T) {
	projectID := uuid.New()
	reviewStatusID := uuid.New()

	mockSvc := &MockTaskService{
		GetStatusByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
			assert.Equal(t, reviewStatusID, id)
			return &domain.TaskStatus{ID: id, Name: "Review", Category: domain.StatusCategoryReview}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Oops","status_id":"` + reviewStatusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, fmt.Sprint(resp["message"]), "review status")
}

func TestTaskHandler_Create_AllowsInProgressStatus(t *testing.T) {
	projectID := uuid.New()
	inProgressStatusID := uuid.New()

	mockSvc := &MockTaskService{
		GetStatusByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
			return &domain.TaskStatus{ID: id, Name: "In Progress", Category: domain.StatusCategoryInProgress}, nil
		},
		CreateFunc: func(_ context.Context, _ *domain.Task) error { return nil },
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Active Work","status_id":"` + inProgressStatusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

func TestTaskHandler_MoveTask_ToReviewAllowed(t *testing.T) {
	taskID := uuid.New()
	reviewStatusID := uuid.New()
	moved := false

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(_ context.Context, _ uuid.UUID, _ service.MoveTaskInput) error {
			moved = true
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + reviewStatusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, moved, "MoveTask should succeed even when moving to review")
}

// --- TestTaskHandler_GetByID ---

func TestTaskHandler_GetByID_Found(t *testing.T) {
	taskID := uuid.New()
	now := time.Now()
	expectedTask := &domain.Task{
		ID:        taskID,
		ProjectID: uuid.New(),
		Title:     "Found Task",
		Priority:  domain.PriorityMedium,
		Labels:    pq.StringArray{"feature"},
		CreatedAt: now,
		UpdatedAt: now,
	}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			assert.Equal(t, taskID, id)
			return expectedTask, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.GetByID(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var result domain.Task
	err = json.Unmarshal(rec.Body.Bytes(), &result)
	require.NoError(t, err)
	assert.Equal(t, taskID, result.ID)
	assert.Equal(t, "Found Task", result.Title)
}

// TestTaskHandler_GetByID_GatedTask_AttachesHumanGateInfo is an internal ticket:
// a gated task's GET response must carry human_gate_info populated from
// commentService.GetHumanGateOwner, not just the bare human_gate boolean.
func TestTaskHandler_GetByID_GatedTask_AttachesHumanGateInfo(t *testing.T) {
	taskID := uuid.New()
	ownerID := uuid.New()
	markerID := uuid.New()
	markerAt := time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC)
	gatedTask := &domain.Task{ID: taskID, HumanGate: true, Title: "Gated"}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
			assert.Equal(t, taskID, id)
			return gatedTask, nil
		},
	}
	mockComment := &MockCommentService{
		GetHumanGateOwnerFunc: func(_ context.Context, gotTaskID uuid.UUID) (*domain.HumanGateInfo, error) {
			assert.Equal(t, taskID, gotTaskID)
			return &domain.HumanGateInfo{
				Gated:            true,
				OwnerAgentID:     &ownerID,
				OwnerName:        "Harper",
				MarkerCommentID:  &markerID,
				MarkerCreatedAt:  &markerAt,
				ClearableByOwner: true,
			}, nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.GetByID(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var result domain.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.NotNil(t, result.HumanGateInfo)
	assert.True(t, result.HumanGateInfo.Gated)
	require.NotNil(t, result.HumanGateInfo.OwnerAgentID)
	assert.Equal(t, ownerID, *result.HumanGateInfo.OwnerAgentID)
	assert.Equal(t, "Harper", result.HumanGateInfo.OwnerName)
	assert.True(t, result.HumanGateInfo.ClearableByOwner)
}

// TestTaskHandler_GetByID_UngatedTask_NoHumanGateInfoLookup ensures the
// lookup is skipped entirely (no wasted comment-thread scan) when the task
// isn't gated — the common case, and the one an internal ticket's live measurement
// says applies to nearly every task in the workspace.
func TestTaskHandler_GetByID_UngatedTask_NoHumanGateInfoLookup(t *testing.T) {
	taskID := uuid.New()
	ungatedTask := &domain.Task{ID: taskID, HumanGate: false, Title: "Ungated"}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
			return ungatedTask, nil
		},
	}
	mockComment := &MockCommentService{
		GetHumanGateOwnerFunc: func(_ context.Context, _ uuid.UUID) (*domain.HumanGateInfo, error) {
			t.Fatal("GetHumanGateOwner must not be called for an ungated task")
			return nil, nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.GetByID(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var result domain.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	assert.Nil(t, result.HumanGateInfo)
}

func TestTaskHandler_GetByID_NotFound(t *testing.T) {
	taskID := uuid.New()
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return nil, apierror.NotFound("Task")
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.GetByID(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	var apiErr apierror.Error
	err = json.Unmarshal(rec.Body.Bytes(), &apiErr)
	require.NoError(t, err)
	assert.Equal(t, "Task not found", apiErr.Message)
}

func TestTaskHandler_GetByID_InvalidUUID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues("not-a-uuid")

	err := h.GetByID(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_GetByID_InternalError(t *testing.T) {
	taskID := uuid.New()
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return nil, assert.AnError
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.GetByID(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

// --- has_description on every task DTO ---
//
// decorateTaskList computes has_description for the list-shaped endpoints; the
// one-object endpoints used to serialize the field at its Go zero value, so
// get_task reported has_description:false for a task whose description was
// visibly there while list_tasks(search=...) said true about the same task.
// The flag must mean TrimSpace(description) != "" on every path that returns a
// task DTO, and the description text itself must never change.

// decodeTaskResponse unmarshals a handler's JSON body as a single task.
func decodeTaskResponse(t *testing.T, rec *httptest.ResponseRecorder) domain.Task {
	t.Helper()
	var task domain.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &task))
	return task
}

var hasDescriptionCases = []struct {
	name string
	desc string
	want bool
}{
	{"non-empty description", "AC: go test output pasted in closing comment", true},
	{"empty description", "", false},
	{"whitespace-only description", " \n\t ", false},
}

func TestTaskHandler_GetByID_HasDescriptionConsistentWithBody(t *testing.T) {
	for _, tc := range hasDescriptionCases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := uuid.New()
			stored := &domain.Task{
				ID:          taskID,
				ProjectID:   uuid.New(),
				Title:       "Consistency probe",
				Description: tc.desc,
			}
			mockSvc := &MockTaskService{
				GetByIDFunc:      func(context.Context, uuid.UUID) (*domain.Task, error) { return stored, nil },
				GetByShortIDFunc: func(_ context.Context, prefix string) (*domain.Task, error) { return stored, nil },
			}
			h, e := setupTaskTest(mockSvc)

			// All three one-object read routes must agree with each other and
			// with the listing decorator: full UUID, 6–12 hex prefix on the
			// same route, and the dedicated by-short-id endpoint.
			routes := []struct {
				name   string
				path   string
				param  string
				value  string
				invoke func(echo.Context) error
			}{
				{"full UUID", "/tasks/:task_id", "task_id", taskID.String(), h.GetByID},
				{"short-ID prefix", "/tasks/:task_id", "task_id", taskID.String()[:8], h.GetByID},
				{"by-short-id endpoint", "/tasks/by-short-id/:short", "short", taskID.String()[:8], h.GetByShortID},
			}
			for _, r := range routes {
				t.Run(r.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
					rec := httptest.NewRecorder()
					c := e.NewContext(req, rec)
					c.SetPath(r.path)
					c.SetParamNames(r.param)
					c.SetParamValues(r.value)

					require.NoError(t, r.invoke(c))
					require.Equal(t, http.StatusOK, rec.Code)

					result := decodeTaskResponse(t, rec)
					assert.Equal(t, tc.want, result.HasDescription,
						`has_description must reflect TrimSpace(description) != ""`)
					assert.Equal(t, tc.desc, result.Description,
						"the one-object read must not rewrite the description text")
					assert.NotEmpty(t, result.URL, "computed URL must stay set")
				})
			}
		})
	}
}

func TestTaskHandler_Update_HasDescriptionConsistentWithBody(t *testing.T) {
	for _, tc := range hasDescriptionCases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := uuid.New()
			existing := &domain.Task{
				ID:          taskID,
				ProjectID:   uuid.New(),
				Title:       "Old Title",
				Description: tc.desc,
			}
			mockSvc := &MockTaskService{
				GetByIDFunc: func(context.Context, uuid.UUID) (*domain.Task, error) { return existing, nil },
				UpdateFunc:  func(context.Context, *domain.Task) error { return nil },
			}
			h, e := setupTaskTest(mockSvc)

			body := `{"title":"New Title"}`
			req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/tasks/:task_id")
			c.SetParamNames("task_id")
			c.SetParamValues(taskID.String())

			require.NoError(t, h.Update(c))
			require.Equal(t, http.StatusOK, rec.Code)

			result := decodeTaskResponse(t, rec)
			assert.Equal(t, tc.want, result.HasDescription,
				`PATCH must report has_description from the post-update body`)
			assert.Equal(t, tc.desc, result.Description)
		})
	}
}

func TestTaskHandler_Create_HasDescriptionConsistentWithBody(t *testing.T) {
	for _, tc := range hasDescriptionCases {
		// The enriched re-fetch path: CreateFunc persists, GetByIDFunc returns
		// the stored shape, the response is that enriched object.
		t.Run(tc.name+"/enriched-refetch", func(t *testing.T) {
			projectID := uuid.New()
			var stored uuid.UUID
			mockSvc := &MockTaskService{
				CreateFunc: func(_ context.Context, task *domain.Task) error {
					stored = task.ID
					return nil
				},
				GetByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
					return &domain.Task{ID: id, ProjectID: projectID, Title: "T", Description: tc.desc}, nil
				},
			}
			h, e := setupTaskTest(mockSvc)

			body := fmt.Sprintf(`{"title":"T","description":%q}`, tc.desc)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/projects/:proj_id/tasks")
			c.SetParamNames("proj_id")
			c.SetParamValues(projectID.String())

			require.NoError(t, h.Create(c))
			require.Equal(t, http.StatusCreated, rec.Code)

			result := decodeTaskResponse(t, rec)
			assert.Equal(t, tc.want, result.HasDescription)
			assert.Equal(t, tc.desc, result.Description)
			assert.NotEmpty(t, result.URL)
			_ = stored
		})

		// The fallback path: the post-create GetByID fails, so the in-memory
		// task object is returned directly.
		t.Run(tc.name+"/fallback", func(t *testing.T) {
			projectID := uuid.New()
			mockSvc := &MockTaskService{
				CreateFunc: func(context.Context, *domain.Task) error { return nil },
			}
			h, e := setupTaskTest(mockSvc)

			body := fmt.Sprintf(`{"title":"T","description":%q}`, tc.desc)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/projects/:proj_id/tasks")
			c.SetParamNames("proj_id")
			c.SetParamValues(projectID.String())

			require.NoError(t, h.Create(c))
			require.Equal(t, http.StatusCreated, rec.Code)

			result := decodeTaskResponse(t, rec)
			assert.Equal(t, tc.want, result.HasDescription)
			assert.Equal(t, tc.desc, result.Description)
		})
	}
}

func TestTaskHandler_CreateSubtask_HasDescriptionConsistentWithBody(t *testing.T) {
	for _, tc := range hasDescriptionCases {
		t.Run(tc.name, func(t *testing.T) {
			parentID, childID := uuid.New(), uuid.New()
			mockSvc := &MockTaskService{
				CreateSubtaskFunc: func(_ context.Context, _ uuid.UUID, _ service.CreateSubtaskInput) (*domain.Task, error) {
					return &domain.Task{ID: childID, ParentTaskID: &parentID, Title: "Child", Description: tc.desc}, nil
				},
				GetByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
					return &domain.Task{ID: id, ParentTaskID: &parentID, Title: "Child", Description: tc.desc}, nil
				},
			}
			h, e := setupTaskTest(mockSvc)

			body := `{"title":"Child"}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/tasks/:task_id/subtasks")
			c.SetParamNames("task_id")
			c.SetParamValues(parentID.String())

			require.NoError(t, h.CreateSubtask(c))
			require.Equal(t, http.StatusCreated, rec.Code)

			result := decodeTaskResponse(t, rec)
			assert.Equal(t, tc.want, result.HasDescription)
			assert.Equal(t, tc.desc, result.Description)
		})
	}
}

func TestTaskHandler_MoveToProject_HasDescriptionConsistentWithBody(t *testing.T) {
	for _, tc := range hasDescriptionCases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := uuid.New()
			mockSvc := &MockTaskService{
				MoveToProjectFunc: func(_ context.Context, _, _ uuid.UUID) (*domain.Task, error) {
					return &domain.Task{ID: taskID, ProjectID: uuid.New(), Title: "Moved", Description: tc.desc}, nil
				},
			}
			h, e := setupTaskTest(mockSvc)

			body := fmt.Sprintf(`{"project_id":%q}`, uuid.New().String())
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			mw.SetProjectAccess(c, openAccess)
			c.SetPath("/tasks/:task_id/move-to-project")
			c.SetParamNames("task_id")
			c.SetParamValues(taskID.String())

			require.NoError(t, h.MoveToProject(c))
			require.Equal(t, http.StatusOK, rec.Code)

			result := decodeTaskResponse(t, rec)
			assert.Equal(t, tc.want, result.HasDescription)
			assert.NotEmpty(t, result.URL)
		})
	}
}

func TestTaskHandler_GetCurrentUserTasks_HasDescriptionConsistentWithBody(t *testing.T) {
	userID, wsID := uuid.New(), uuid.New()
	mockSvc := &MockTaskService{
		GetUserActiveTasksFunc: func(context.Context, uuid.UUID, uuid.UUID, pagination.Params) (*pagination.Page[domain.Task], error) {
			return &pagination.Page[domain.Task]{
				Items: []domain.Task{
					{ID: uuid.New(), Title: "With body", Description: "has one"},
					{ID: uuid.New(), Title: "Whitespace", Description: " \t "},
					{ID: uuid.New(), Title: "Empty", Description: ""},
				},
			}, nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/me/tasks?workspace_id="+wsID.String(), http.NoBody)
	req = req.WithContext(actorctx.WithActor(req.Context(), userID, domain.ActorTypeUser))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.GetCurrentUserTasks(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var page pagination.Page[domain.Task]
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 3)
	assert.True(t, page.Items[0].HasDescription)
	assert.False(t, page.Items[1].HasDescription)
	assert.False(t, page.Items[2].HasDescription)
	// /me/tasks has no include_description contract — the text stays.
	assert.Equal(t, "has one", page.Items[0].Description)
}

// --- TestTaskHandler_Update ---

func TestTaskHandler_Update_Success(t *testing.T) {
	taskID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:          taskID,
		ProjectID:   uuid.New(),
		Title:       "Old Title",
		Description: "Old Desc",
		Priority:    domain.PriorityLow,
		Labels:      pq.StringArray{"old"},
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			assert.Equal(t, "New Title", task.Title)
			assert.Equal(t, domain.PriorityUrgent, task.Priority)
			// Description should remain unchanged since we didn't send it
			assert.Equal(t, "Old Desc", task.Description)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"New Title","priority":"urgent"}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var result domain.Task
	err = json.Unmarshal(rec.Body.Bytes(), &result)
	require.NoError(t, err)
	assert.Equal(t, "New Title", result.Title)
}

func TestTaskHandler_Update_InvalidUUID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	body := `{"title":"X"}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues("bad-id")

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_Update_NotFound(t *testing.T) {
	taskID := uuid.New()
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return nil, apierror.NotFound("Task")
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"X"}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestTaskHandler_Update_ServiceError(t *testing.T) {
	taskID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:        taskID,
		Title:     "Old",
		CreatedAt: now,
		UpdatedAt: now,
	}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			return apierror.Conflict("concurrent update")
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Conflict"}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestTaskHandler_Update_PartialLabels(t *testing.T) {
	taskID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:        taskID,
		Title:     "Existing",
		Labels:    pq.StringArray{"old-label"},
		CreatedAt: now,
		UpdatedAt: now,
	}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			assert.Equal(t, pq.StringArray{"new-label-1", "new-label-2"}, task.Labels)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"labels":["new-label-1","new-label-2"]}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
}

// --- TestTaskHandler_Update_ParentTaskID ---
//
// Before this fix, updateTaskRequest had no parent_task_id field at all: Bind()
// silently dropped the JSON key, task.ParentTaskID kept whatever GetByID fetched,
// and the handler still answered 200 with the field unchanged. This is the
// "detach a subtask from a cancelled-blocked parent" workaround from task
// That got a false-success response.

// TestTaskHandler_Update_ParentTaskID_Reparent verifies PATCH with a new
// parent_task_id actually reaches the service layer with the new value applied —
// not silently dropped.
func TestTaskHandler_Update_ParentTaskID_Reparent(t *testing.T) {
	taskID := uuid.New()
	oldParentID := uuid.New()
	newParentID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:           taskID,
		Title:        "Existing",
		ParentTaskID: &oldParentID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	var applied *domain.Task
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			applied = task
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := fmt.Sprintf(`{"parent_task_id":%q}`, newParentID.String())
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	mw.SetProjectAccess(c, openAccess)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, applied, "service Update must have been called")
	require.NotNil(t, applied.ParentTaskID, "parent_task_id must be applied, not silently dropped")
	assert.Equal(t, newParentID, *applied.ParentTaskID)

	// Also confirm the response body reflects the change — re-fetch semantics.
	var result domain.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.NotNil(t, result.ParentTaskID)
	assert.Equal(t, newParentID, *result.ParentTaskID)
}

// TestTaskHandler_Update_ParentTaskID_DetachViaExplicitNull verifies that sending
// parent_task_id:null actually detaches (clears) the parent — the exact workaround
// attempted, and silently no-op'd, in the an internal ticket.
func TestTaskHandler_Update_ParentTaskID_DetachViaExplicitNull(t *testing.T) {
	taskID := uuid.New()
	oldParentID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:           taskID,
		Title:        "Existing",
		ParentTaskID: &oldParentID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	var applied *domain.Task
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			applied = task
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"parent_task_id":null}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, applied, "service Update must have been called")
	assert.Nil(t, applied.ParentTaskID, "explicit null must detach — this is the false-success case from an internal ticket")
}

// TestTaskHandler_Update_ParentTaskID_OmittedLeavesUnchanged verifies the other
// half of the flexUUID contract: when parent_task_id is simply not present in the
// PATCH body, the existing value must be left alone (not implicitly cleared).
func TestTaskHandler_Update_ParentTaskID_OmittedLeavesUnchanged(t *testing.T) {
	taskID := uuid.New()
	oldParentID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:           taskID,
		Title:        "Existing",
		ParentTaskID: &oldParentID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	var applied *domain.Task
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			applied = task
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"New Title"}` // parent_task_id key absent entirely
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, applied)
	require.NotNil(t, applied.ParentTaskID, "omitted parent_task_id must leave the existing parent untouched")
	assert.Equal(t, oldParentID, *applied.ParentTaskID)
}

// TestTaskHandler_Update_ParentTaskID_SelfParentRejected verifies the handler
// returns an explicit error rather than persisting a self-referencing parent.
func TestTaskHandler_Update_ParentTaskID_SelfParentRejected(t *testing.T) {
	taskID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:        taskID,
		Title:     "Existing",
		CreatedAt: now,
		UpdatedAt: now,
	}

	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			updateCalled = true
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := fmt.Sprintf(`{"parent_task_id":%q}`, taskID.String())
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "self-parent must be an explicit error, not a silent 200")
	assert.False(t, updateCalled, "service Update must not be called for a rejected self-parent")
}

// TestTaskHandler_Update_ParentTaskID_NonexistentParentErrors verifies the
// negative-2 case from an internal ticket's acceptance criteria: PATCH parent_task_id
// to a well-formed but nonexistent task id must fail, not silently succeed
// with 200. flexUUID applies any syntactically valid UUID unconditionally —
// existence is enforced by the DB's `parent_task_id REFERENCES tasks(id)` FK
// (migrations/20260224009_create_tasks.sql), which the service layer surfaces
// as a *pq.Error with code 23503. This test proves the handler propagates
// that error through handleError's existing foreign_key_violation mapping
// rather than swallowing it — the same silent-no-op class this whole fix
// exists to close, just triggered at the DB boundary instead of Bind().
func TestTaskHandler_Update_ParentTaskID_NonexistentParentErrors(t *testing.T) {
	taskID := uuid.New()
	nonexistentParentID := uuid.New()
	now := time.Now()
	existingTask := &domain.Task{
		ID:        taskID,
		Title:     "Existing",
		CreatedAt: now,
		UpdatedAt: now,
	}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			return &pq.Error{Code: "23503", Message: "insert or update on table \"tasks\" violates foreign key constraint"}
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := fmt.Sprintf(`{"parent_task_id":%q}`, nonexistentParentID.String())
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	mw.SetProjectAccess(c, openAccess)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.NotEqual(t, http.StatusOK, rec.Code, "a nonexistent parent_task_id must not silently succeed with 200")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// --- start_after (sub1) -------------------------------
//
// start_after is written on the same three paths (Create, Update,
// CreateSubtask) with due_date's wasSet semantics, but the handler no longer
// parses or applies it: it hands the raw value, claimed origin and evidence to
// the service validator (service.prepareStartAfter), which owns the rules.
// due_date itself keeps its own separate meaning (backlog wake-alarm) and must
// not be affected by writes to start_after or vice versa — that independence
// is the whole point of the split, so it is asserted explicitly.

func TestTaskHandler_Create_WithStartAfter(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			require.NotNil(t, task.StartAfterWrite)
			assert.Equal(t, "2026-09-16T00:00:00+03:00", task.StartAfterWrite.Raw, "the offset reaches the validator as sent")
			require.NotNil(t, task.StartAfterWrite.Evidence)
			assert.Equal(t, "nightly-export", task.StartAfterWrite.Evidence.EventRef)
			assert.Nil(t, task.DueDate, "start_after must not implicitly set due_date")
			at := time.Date(2026, 9, 15, 21, 0, 0, 0, time.UTC)
			task.StartAfter = &at
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Not before next week","start_after":"2026-09-16T00:00:00+03:00",
		"start_after_evidence":{"event_ref":"nightly-export","source":"https://ci.example/schedules/1","why":"the export publishes at this time"}}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.Create(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var result domain.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.NotNil(t, result.StartAfter)
	assert.Equal(t, "2026-09-15T21:00:00Z", result.StartAfter.UTC().Format(time.RFC3339))
}

// TestTaskHandler_Update_StartAfter_SetAndClear mirrors the due_date flexTime
// contract (wasSet distinguishes "omitted" from "present, possibly null") on
// the new field, and pins that setting start_after leaves the existing
// due_date on the task completely untouched.
func TestTaskHandler_Update_StartAfter_SetAndClear(t *testing.T) {
	existingDue := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	existing := &domain.Task{ID: uuid.New(), Title: "Existing", DueDate: &existingDue}

	got := updateTaskWithBody(t, existing, `{"start_after":"2026-09-16","start_after_origin":"human_explicit"}`)
	require.NotNil(t, got.StartAfterWrite, "a present start_after reaches the validator")
	assert.Equal(t, "2026-09-16", got.StartAfterWrite.Raw)
	assert.Equal(t, "human_explicit", got.StartAfterWrite.Origin, "the claimed origin is passed on, the validator judges it")
	require.NotNil(t, got.DueDate, "an unrelated start_after write must not touch due_date")
	assert.True(t, existingDue.Equal(*got.DueDate))

	// Explicit null is a clear request (wasSet=true, Null) — whether it may
	// clear is the validator's call, not the handler's.
	existing2 := &domain.Task{ID: uuid.New(), Title: "Existing", StartAfter: &existingDue}
	got2 := updateTaskWithBody(t, existing2, `{"start_after":null}`)
	require.NotNil(t, got2.StartAfterWrite)
	assert.True(t, got2.StartAfterWrite.Null)
	require.NotNil(t, got2.StartAfter, "the handler itself never clears start_after")
}

// TestTaskHandler_Update_StartAfter_OmittedLeavesUnchanged is the other half
// of the wasSet contract: a PATCH that never mentions start_after must not
// clear it (the same failure class §204c0311 fixed for parent_task_id).
func TestTaskHandler_Update_StartAfter_OmittedLeavesUnchanged(t *testing.T) {
	existingStart := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)
	existing := &domain.Task{ID: uuid.New(), Title: "Existing", StartAfter: &existingStart}

	got := updateTaskWithBody(t, existing, `{"title":"New Title"}`)
	assert.Nil(t, got.StartAfterWrite, "an omitted start_after is no write at all")
	require.NotNil(t, got.StartAfter, "omitted start_after must leave the existing value untouched")
	assert.True(t, existingStart.Equal(*got.StartAfter))
}

// TestTaskHandler_Update_DueDate_RegressionUnchanged is the AC's required
// due_date regression test: setting due_date through the same PATCH endpoint,
// on a task that also carries start_after, must behave exactly as before —
// start_after is left alone, same wasSet/flexTime parsing as always.
func TestTaskHandler_Update_DueDate_RegressionUnchanged(t *testing.T) {
	existingStart := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)
	existing := &domain.Task{ID: uuid.New(), Title: "Existing", StartAfter: &existingStart}

	got := updateTaskWithBody(t, existing, `{"due_date":"2026-10-01"}`)
	require.NotNil(t, got.DueDate)
	assert.Equal(t, "2026-10-01", got.DueDate.Format("2006-01-02"))
	require.NotNil(t, got.StartAfter, "an unrelated due_date write must not touch start_after")
	assert.True(t, existingStart.Equal(*got.StartAfter))
}

func TestTaskHandler_CreateSubtask_WithStartAfter(t *testing.T) {
	parentID := uuid.New()

	mockSvc := &MockTaskService{
		CreateSubtaskFunc: func(ctx context.Context, pid uuid.UUID, input service.CreateSubtaskInput) (*domain.Task, error) {
			require.NotNil(t, input.StartAfterWrite)
			assert.Equal(t, "2026-09-16T00:00:00Z", input.StartAfterWrite.Raw)
			assert.Nil(t, input.StartAfter, "the date is set by the validator, not the handler")
			assert.Nil(t, input.DueDate)
			return &domain.Task{ID: uuid.New(), Title: input.Title, ParentTaskID: &pid}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Delayed subtask","start_after":"2026-09-16T00:00:00Z"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.CreateSubtask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

// --- TestTaskHandler_Delete ---

// --- TestTaskHandler_Update_HumanGate ---

func TestUpdate_HumanGate_AgentForbidden(t *testing.T) {
	taskID := uuid.New()
	existingTask := &domain.Task{ID: taskID, HumanGate: true}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
	}
	mockComment := &MockCommentService{}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)

	falseVal := false
	body, _ := json.Marshal(map[string]interface{}{"human_gate": falseVal})
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	// Inject agent actor context
	agentID := uuid.New()
	ctx := actorctx.WithActor(req.Context(), agentID, domain.ActorTypeAgent)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	var apiErr apierror.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
	assert.Contains(t, apiErr.Message, "human_gate")
}

func TestUpdate_HumanGate_UserAllowed(t *testing.T) {
	taskID := uuid.New()
	existingTask := &domain.Task{ID: taskID, HumanGate: true}

	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(_ context.Context, task *domain.Task) error {
			updateCalled = true
			assert.False(t, task.HumanGate)
			return nil
		},
	}
	commentCaptured := false
	mockComment := &MockCommentService{
		CreateFunc: func(_ context.Context, c *domain.Comment) error {
			commentCaptured = true
			assert.Equal(t, taskID, c.TaskID)
			assert.True(t, c.IsInternal)
			assert.Contains(t, c.Body, "human_gate")
			return nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)

	falseVal := false
	body, _ := json.Marshal(map[string]interface{}{"human_gate": falseVal})
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	userID := uuid.New()
	ctx := actorctx.WithActor(req.Context(), userID, domain.ActorTypeUser)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, updateCalled)
	assert.True(t, commentCaptured)
}

func TestUpdate_HumanGate_AgentSetTrue(t *testing.T) {
	taskID := uuid.New()
	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return &domain.Task{ID: taskID, HumanGate: false}, nil
		},
		UpdateFunc: func(_ context.Context, task *domain.Task) error {
			updateCalled = true
			return nil
		},
	}
	h := NewTaskHandler(mockSvc).WithCommentService(&MockCommentService{})

	patch := func(actorType domain.ActorType) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]interface{}{"human_gate": true})
		req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req = req.WithContext(actorctx.WithActor(req.Context(), uuid.New(), actorType))
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.SetPath("/tasks/:task_id")
		c.SetParamNames("task_id")
		c.SetParamValues(taskID.String())
		require.NoError(t, h.Update(c))
		return rec
	}

	// An agent key cannot arm the gate with PATCH.
	rec := patch(domain.ActorTypeAgent)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "gate_marker_required", resp["error_code"])
	assert.Contains(t, resp["message"], "Blocking @")
	assert.False(t, updateCalled, "the refused PATCH must not persist anything")

	// POSITIVE CONTROL: the same PATCH from a user (UI) is unchanged.
	rec = patch(domain.ActorTypeUser)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, updateCalled)
}

// TestUpdate_HumanGate_AgentSetTrue_PostsRawArmComment is an internal ticket: a raw
// false→true PATCH (agent or user, either way — arming itself stays
// unrestricted) must leave a trace, or releaseHumanGateOnWithdrawal's
// soleMarkerAuthor fast path (comment_service.go) cannot tell
// a genuine first marker apart from one fabricated onto an already-armed
// gate. See hasRawArmMarker for the read side this comment feeds.
func TestUpdate_HumanGate_AgentSetTrue_PostsRawArmComment(t *testing.T) {
	taskID := uuid.New()
	existingTask := &domain.Task{ID: taskID, HumanGate: false}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(_ context.Context, task *domain.Task) error {
			return nil
		},
	}
	commentCaptured := false
	mockComment := &MockCommentService{
		CreateFunc: func(_ context.Context, c *domain.Comment) error {
			commentCaptured = true
			assert.Equal(t, taskID, c.TaskID)
			assert.True(t, c.IsInternal)
			assert.Contains(t, c.Body, "human_gate armed directly")
			require.NotNil(t, c.SystemCode)
			assert.Equal(t, service.SysCodeGateArmedRaw, *c.SystemCode)
			return nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)

	trueVal := true
	body, _ := json.Marshal(map[string]interface{}{"human_gate": trueVal})
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	agentID := uuid.New()
	ctx := actorctx.WithActor(req.Context(), agentID, domain.ActorTypeUser)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, commentCaptured, "a raw arm must post the system comment releaseHumanGateOnWithdrawal looks for")
}

// TestUpdate_HumanGate_AlreadyTrue_NoDuplicateArmComment ensures the raw-arm
// comment only fires on a genuine false→true transition, not on every PATCH
// that merely re-asserts an already-true gate (which would let a bystander
// pad the thread with fresh "arm" markers indefinitely).
func TestUpdate_HumanGate_AlreadyTrue_NoDuplicateArmComment(t *testing.T) {
	taskID := uuid.New()
	existingTask := &domain.Task{ID: taskID, HumanGate: true}

	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(_ context.Context, task *domain.Task) error {
			return nil
		},
	}
	mockComment := &MockCommentService{
		CreateFunc: func(_ context.Context, c *domain.Comment) error {
			t.Fatalf("no comment should be created when human_gate was already true")
			return nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)

	trueVal := true
	body, _ := json.Marshal(map[string]interface{}{"human_gate": trueVal})
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	agentID := uuid.New()
	ctx := actorctx.WithActor(req.Context(), agentID, domain.ActorTypeAgent)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestUpdate_CompletionSignal_AgentSetsTrue(t *testing.T) {
	taskID := uuid.New()
	existingTask := &domain.Task{ID: taskID, CompletionSignal: false}

	var captured domain.Task
	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(_ context.Context, task *domain.Task) error {
			captured = *task
			return nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc)

	trueVal := true
	body, _ := json.Marshal(map[string]interface{}{"completion_signal": trueVal})
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	agentID := uuid.New()
	ctx := actorctx.WithActor(req.Context(), agentID, domain.ActorTypeAgent)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, captured.CompletionSignal, "completion_signal should be set to true")
}

func TestUpdate_CompletionSignal_DoesNotChangeStatus(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	existingTask := &domain.Task{ID: taskID, StatusID: statusID, CompletionSignal: false}

	var captured domain.Task
	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return existingTask, nil
		},
		UpdateFunc: func(_ context.Context, task *domain.Task) error {
			captured = *task
			return nil
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc)

	trueVal := true
	body, _ := json.Marshal(map[string]interface{}{"completion_signal": trueVal})
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(string(body)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	agentID := uuid.New()
	ctx := actorctx.WithActor(req.Context(), agentID, domain.ActorTypeAgent)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Update(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	// Status ID must be unchanged — completion_signal is signal-only, no status move.
	assert.Equal(t, statusID, captured.StatusID)
	assert.True(t, captured.CompletionSignal)
}

func TestTaskHandler_Delete_Success(t *testing.T) {
	taskID := uuid.New()
	mockSvc := &MockTaskService{
		DeleteFunc: func(ctx context.Context, id uuid.UUID) error {
			assert.Equal(t, taskID, id)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodDelete, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Delete(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, rec.Code)
}

func TestTaskHandler_Delete_NotFound(t *testing.T) {
	taskID := uuid.New()
	mockSvc := &MockTaskService{
		DeleteFunc: func(ctx context.Context, id uuid.UUID) error {
			return apierror.NotFound("Task")
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodDelete, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Delete(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestTaskHandler_Delete_InvalidUUID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodDelete, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues("garbage")

	err := h.Delete(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// --- TestTaskHandler_List ---

func TestTaskHandler_List_Success(t *testing.T) {
	projectID := uuid.New()
	now := time.Now()
	tasks := []domain.Task{
		{ID: uuid.New(), ProjectID: projectID, Title: "Task 1", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), ProjectID: projectID, Title: "Task 2", CreatedAt: now, UpdatedAt: now},
	}

	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			assert.Equal(t, projectID, pid)
			return pagination.NewPage(tasks, 2, pg), nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?page=1&page_size=10", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.List(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var page pagination.Page[domain.Task]
	err = json.Unmarshal(rec.Body.Bytes(), &page)
	require.NoError(t, err)
	assert.Equal(t, 2, page.TotalCount)
	assert.Len(t, page.Items, 2)
	assert.Equal(t, "Task 1", page.Items[0].Title)
	assert.Equal(t, "Task 2", page.Items[1].Title)
}

func TestTaskHandler_List_EmptyResult(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			return pagination.NewPage([]domain.Task{}, 0, pg), nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.List(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var page pagination.Page[domain.Task]
	err = json.Unmarshal(rec.Body.Bytes(), &page)
	require.NoError(t, err)
	assert.Equal(t, 0, page.TotalCount)
	assert.Empty(t, page.Items)
}

func TestTaskHandler_List_WithFilters(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			assert.NotNil(t, filter.Priority)
			assert.Equal(t, domain.PriorityHigh, *filter.Priority)
			assert.NotNil(t, filter.AssigneeType)
			assert.Equal(t, domain.AssigneeTypeAgent, *filter.AssigneeType)
			assert.Equal(t, "search term", filter.Search)
			return pagination.NewPage([]domain.Task{}, 0, pg), nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?priority=high&assignee_type=agent&search=search+term", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.List(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestTaskHandler_List_StatusCategoryFilter verifies that status_category is
// forwarded to the service layer as TaskFilter.StatusCategory.
func TestTaskHandler_List_StatusCategoryFilter(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(_ context.Context, _ uuid.UUID, filter repository.TaskFilter, _ pagination.Params) (*pagination.Page[domain.Task], error) {
			require.NotNil(t, filter.StatusCategory)
			assert.Equal(t, domain.StatusCategoryReview, *filter.StatusCategory)
			assert.Empty(t, filter.StatusIDs)
			return pagination.NewPage([]domain.Task{}, 0, pagination.Params{Page: 1, PageSize: 50}), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?status_category=review", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestTaskHandler_List_StatusIDFilter verifies that status_id= is forwarded as StatusIDs.
func TestTaskHandler_List_StatusIDFilter(t *testing.T) {
	projectID := uuid.New()
	statusID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(_ context.Context, _ uuid.UUID, filter repository.TaskFilter, _ pagination.Params) (*pagination.Page[domain.Task], error) {
			require.Len(t, filter.StatusIDs, 1)
			assert.Equal(t, statusID, filter.StatusIDs[0])
			assert.Nil(t, filter.StatusCategory)
			return pagination.NewPage([]domain.Task{}, 0, pagination.Params{Page: 1, PageSize: 50}), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?status_id="+statusID.String(), http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestTaskHandler_List_HumanGateFilter (an internal ticket subtask): human_gate=true and
// human_gate=false are each forwarded as the matching TaskFilter.HumanGate value;
// an absent or unparseable value must NOT silently constrain the query (nil).
func TestTaskHandler_List_HumanGateFilter(t *testing.T) {
	projectID := uuid.New()

	cases := []struct {
		name      string
		query     string
		wantNil   bool
		wantValue bool
	}{
		{name: "true", query: "?human_gate=true", wantValue: true},
		{name: "false", query: "?human_gate=false", wantValue: false},
		{name: "absent", query: "", wantNil: true},
		{name: "garbage_value_not_silently_false", query: "?human_gate=maybe", wantNil: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockSvc := &MockTaskService{
				ListFunc: func(_ context.Context, _ uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
					if tc.wantNil {
						assert.Nil(t, filter.HumanGate)
					} else {
						require.NotNil(t, filter.HumanGate)
						assert.Equal(t, tc.wantValue, *filter.HumanGate)
					}
					return pagination.NewPage([]domain.Task{}, 0, pg), nil
				},
			}
			h, e := setupTaskTest(mockSvc)

			req := httptest.NewRequest(http.MethodGet, "/"+tc.query, http.NoBody)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/projects/:proj_id/tasks")
			c.SetParamNames("proj_id")
			c.SetParamValues(projectID.String())

			require.NoError(t, h.List(c))
			assert.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

// TestTaskHandler_List_OffsetPagination verifies that offset=50 advances to page 2.
func TestTaskHandler_List_OffsetPagination(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(_ context.Context, _ uuid.UUID, _ repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			assert.Equal(t, 2, pg.Page)
			assert.Equal(t, 50, pg.PageSize)
			return pagination.NewPage([]domain.Task{}, 0, pg), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?offset=50", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestTaskHandler_List_LimitPagination verifies that limit= sets page_size.
func TestTaskHandler_List_LimitPagination(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(_ context.Context, _ uuid.UUID, _ repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			assert.Equal(t, 200, pg.PageSize)
			return pagination.NewPage([]domain.Task{}, 0, pg), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?limit=200", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestTaskHandler_List_InvalidProjectID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues("bad-id")

	err := h.List(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_List_ServiceError(t *testing.T) {
	projectID := uuid.New()
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			return nil, apierror.InternalError("database error")
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	err := h.List(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

// --- TestTaskHandler_MoveTask ---

func TestTaskHandler_MoveTask_Success(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	position := 2.5

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			assert.Equal(t, taskID, tid)
			assert.Equal(t, statusID, *input.StatusID)
			assert.Equal(t, position, *input.Position)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `","position":2.5}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestTaskHandler_MoveTask_ReturnsWarningsWhenMoveCarriesThem(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	childID := uuid.New()

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, _ uuid.UUID, _ service.MoveTaskInput) error {
			service.MoveWarningsFromContext(ctx).Add(service.MoveWarning{
				Code: service.MoveWarningOpenChildren, Message: "open children", OpenChildren: 1, ChildIDs: []uuid.UUID{childID},
			})
			return nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"status_id":"`+statusID.String()+`"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.MoveTask(c))
	assert.Equal(t, http.StatusOK, rec.Code, "warnings never turn a successful move into an error")

	var body struct {
		Status   string `json:"status"`
		Warnings []struct {
			Code         string      `json:"code"`
			OpenChildren int         `json:"open_children"`
			ChildIDs     []uuid.UUID `json:"child_ids"`
		} `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "ok", body.Status)
	require.Len(t, body.Warnings, 1)
	assert.Equal(t, "open_children", body.Warnings[0].Code)
	assert.Equal(t, 1, body.Warnings[0].OpenChildren)
	assert.Equal(t, []uuid.UUID{childID}, body.Warnings[0].ChildIDs)
}

func TestTaskHandler_MoveTask_NoWarningsKeepsPlainResponse(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	mockSvc := &MockTaskService{MoveTaskFunc: func(context.Context, uuid.UUID, service.MoveTaskInput) error { return nil }}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"status_id":"`+statusID.String()+`"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.MoveTask(c))
	assert.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
}

func TestTaskHandler_MoveTask_StatusOnly(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			assert.NotNil(t, input.StatusID)
			assert.Nil(t, input.Position)
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestTaskHandler_MoveTask_EmptyBody(t *testing.T) {
	taskID := uuid.New()
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	body := `{}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_MoveTask_InvalidTaskID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + uuid.New().String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues("invalid")

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_MoveTask_ServiceError(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			return apierror.NotFound("Task")
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// TestTaskHandler_MoveTask_HumanGateFrozen_DoneMessageDoesNotMentionBacklog is the
// HTTP-layer counterpart of the service-level control in task_human_gate_test.go:
// the wire message a caller actually sees for a refused done/cancelled
// move must not claim backlog is human-only too, since the gate's own author IS
// allowed to park there — the handler used to hardcode a single string
// for every category and this pinned the stale one.
func TestTaskHandler_MoveTask_HumanGateFrozen_DoneMessageDoesNotMentionBacklog(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			return &service.HumanGateFrozenError{TargetCategory: domain.StatusCategoryDone}
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "human_gate_frozen", resp["code"])
	assert.NotContains(t, resp["message"], "backlog",
		"the gate author IS allowed to park in backlog — the done/cancelled refusal must not say otherwise")
}

// TestTaskHandler_MoveTask_HumanGateFrozen_BacklogMessageNamesAuthorship is the
// mirror control: a refused backlog move must say the reason is authorship, not
// "only a human" — a human is never the only door to backlog since that fix.
func TestTaskHandler_MoveTask_HumanGateFrozen_BacklogMessageNamesAuthorship(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			return &service.HumanGateFrozenError{TargetCategory: domain.StatusCategoryBacklog}
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "human_gate_frozen", resp["code"])
	assert.Contains(t, resp["message"], "author",
		"backlog refusal for a non-author agent must name authorship, not just \"only a human\"")
}

// --- TestTaskHandler_ListSubtasks ---

func TestTaskHandler_ListSubtasks_Success(t *testing.T) {
	parentID := uuid.New()
	now := time.Now()
	subtasks := []domain.Task{
		{ID: uuid.New(), ParentTaskID: &parentID, Title: "Sub 1", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), ParentTaskID: &parentID, Title: "Sub 2", CreatedAt: now, UpdatedAt: now},
	}

	mockSvc := &MockTaskService{
		ListSubtasksFunc: func(ctx context.Context, pid uuid.UUID) ([]domain.Task, error) {
			assert.Equal(t, parentID, pid)
			return subtasks, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.ListSubtasks(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var wrapper struct {
		Items []domain.Task `json:"items"`
	}
	err = json.Unmarshal(rec.Body.Bytes(), &wrapper)
	require.NoError(t, err)
	assert.Len(t, wrapper.Items, 2)
}

func TestTaskHandler_ListSubtasks_Empty(t *testing.T) {
	parentID := uuid.New()

	mockSvc := &MockTaskService{
		ListSubtasksFunc: func(ctx context.Context, pid uuid.UUID) ([]domain.Task, error) {
			return []domain.Task{}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.ListSubtasks(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)

	var wrapper struct {
		Items []domain.Task `json:"items"`
	}
	err = json.Unmarshal(rec.Body.Bytes(), &wrapper)
	require.NoError(t, err)
	assert.Empty(t, wrapper.Items)
}

func TestTaskHandler_ListSubtasks_InvalidUUID(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues("nope")

	err := h.ListSubtasks(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTaskHandler_ListSubtasks_ServiceError(t *testing.T) {
	parentID := uuid.New()

	mockSvc := &MockTaskService{
		ListSubtasksFunc: func(ctx context.Context, pid uuid.UUID) ([]domain.Task, error) {
			return nil, apierror.NotFound("Task")
		},
	}

	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.ListSubtasks(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// --- CreateSubtask field parity with Create (regression) ---

// TestTaskHandler_CreateSubtask_WithAssignee mirrors
// TestTaskHandler_Create_WithAssignee: assignee_id/assignee_type must reach
// service.CreateSubtaskInput, and when assignee_type is omitted it must be
// inferred as "agent" (not left empty/unassigned) so an explicit assignee_id
// is never silently clobbered by applyAutoAssign.
func TestTaskHandler_CreateSubtask_WithAssignee(t *testing.T) {
	parentID := uuid.New()
	assigneeID := uuid.New()

	mockSvc := &MockTaskService{
		CreateSubtaskFunc: func(ctx context.Context, pid uuid.UUID, input service.CreateSubtaskInput) (*domain.Task, error) {
			assert.Equal(t, parentID, pid)
			require.NotNil(t, input.AssigneeID)
			assert.Equal(t, assigneeID, *input.AssigneeID)
			assert.Equal(t, domain.AssigneeTypeAgent, input.AssigneeType, "assignee_type must be inferred as agent when assignee_id is set but assignee_type is omitted")
			return &domain.Task{ID: uuid.New(), Title: input.Title, ParentTaskID: &pid, AssigneeID: input.AssigneeID, AssigneeType: input.AssigneeType}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Delegated subtask","assignee_id":"` + assigneeID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.CreateSubtask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

// TestTaskHandler_CreateSubtask_WithLabelsAndCustomFields confirms the
// remaining previously-dropped fields (labels, custom_fields, due_date,
// estimated_hours) now reach service.CreateSubtaskInput.
func TestTaskHandler_CreateSubtask_WithLabelsAndCustomFields(t *testing.T) {
	parentID := uuid.New()

	mockSvc := &MockTaskService{
		CreateSubtaskFunc: func(ctx context.Context, pid uuid.UUID, input service.CreateSubtaskInput) (*domain.Task, error) {
			assert.Equal(t, []string{"a", "b"}, input.Labels)
			require.NotNil(t, input.CustomFields)
			var cf map[string]any
			require.NoError(t, json.Unmarshal(input.CustomFields, &cf))
			assert.Equal(t, "bar", cf["foo"])
			require.NotNil(t, input.DueDate)
			require.NotNil(t, input.EstimatedHours)
			assert.Equal(t, 3.5, *input.EstimatedHours)
			return &domain.Task{ID: uuid.New(), Title: input.Title, ParentTaskID: &pid}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Labelled subtask","labels":["a","b"],"custom_fields":{"foo":"bar"},"due_date":"2026-08-01T00:00:00Z","estimated_hours":3.5}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.CreateSubtask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

// TestTaskHandler_CreateSubtask_NoAssignee_RegressionUnchanged confirms
// omitting assignee_id still leaves AssigneeType empty on the input (the
// service layer defaults it to "unassigned" and may auto-assign) — the fix
// must not force every subtask to carry an assignee.
func TestTaskHandler_CreateSubtask_NoAssignee_RegressionUnchanged(t *testing.T) {
	parentID := uuid.New()

	mockSvc := &MockTaskService{
		CreateSubtaskFunc: func(ctx context.Context, pid uuid.UUID, input service.CreateSubtaskInput) (*domain.Task, error) {
			assert.Nil(t, input.AssigneeID)
			assert.Equal(t, domain.AssigneeType(""), input.AssigneeType, "must not infer an assignee_type when no assignee_id was given")
			return &domain.Task{ID: uuid.New(), Title: input.Title, ParentTaskID: &pid}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Undelegated subtask"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	err := h.CreateSubtask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

// --- TestTaskHandler_Checkout 409 body ---

func TestTaskHandler_Checkout_409_AllFieldsPresent(t *testing.T) {
	taskID := uuid.New()
	holderID := uuid.New()
	acquiredAt := time.Now().Add(-10 * time.Minute)
	expiresAt := time.Now().Add(50 * time.Minute)

	mockSvc := &MockTaskService{
		CheckoutTaskFunc: func(_ context.Context, _ uuid.UUID, _ int, _ map[string]interface{}) (*service.CheckoutResult, error) {
			return nil, &service.CheckoutConflictError{
				CheckedOutBy:     holderID,
				CheckedOutByName: "Liam",
				CheckedOutByKind: "agent",
				ExpiresAt:        expiresAt,
				AcquiredAt:       &acquiredAt,
			}
		},
	}

	h, e := setupTaskTest(mockSvc)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ttl_minutes":30}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/checkout")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Checkout(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, rec.Code)

	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "task_already_checked_out", body["error_code"], "the conflict carries a stable machine code")
	details, ok := body["details"].(map[string]interface{})
	require.True(t, ok, "response must have a 'details' object")
	assert.Equal(t, "Liam", details["checked_out_by_name"], "checked_out_by_name must always be present")
	assert.NotNil(t, details["expires_in_seconds"], "expires_in_seconds must always be present")
	assert.NotNil(t, details["acquired_at"], "acquired_at must be present when AcquiredAt is set")
}

func TestTaskHandler_Checkout_409_FallbackNameAndZeroExpiry(t *testing.T) {
	taskID := uuid.New()
	holderID := uuid.New()
	// Lock is already expired (in the past).
	expiresAt := time.Now().Add(-5 * time.Minute)

	mockSvc := &MockTaskService{
		CheckoutTaskFunc: func(_ context.Context, _ uuid.UUID, _ int, _ map[string]interface{}) (*service.CheckoutResult, error) {
			return nil, &service.CheckoutConflictError{
				CheckedOutBy:     holderID,
				CheckedOutByName: "", // name unavailable
				CheckedOutByKind: "agent",
				ExpiresAt:        expiresAt,
				AcquiredAt:       nil, // no acquired_at in older lock
			}
		},
	}

	h, e := setupTaskTest(mockSvc)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ttl_minutes":30}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/checkout")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.Checkout(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, rec.Code)

	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	details, ok := body["details"].(map[string]interface{})
	require.True(t, ok, "response must have a 'details' object")
	assert.Equal(t, holderID.String(), details["checked_out_by_name"],
		"checked_out_by_name must fall back to UUID string when name is empty")
	expiresIn, ok := details["expires_in_seconds"].(float64)
	require.True(t, ok, "expires_in_seconds must always be present")
	assert.Equal(t, float64(0), expiresIn, "expires_in_seconds must be 0 for expired locks (not negative)")
	assert.Nil(t, details["acquired_at"], "acquired_at must be absent when AcquiredAt is nil")
}

func TestTaskHandler_MoveTask_ShortID(t *testing.T) {
	taskID := uuid.New()
	shortID := taskID.String()[:8] // first 8 hex chars
	statusID := uuid.New()
	moved := false

	mockSvc := &MockTaskService{
		GetByShortIDFunc: func(ctx context.Context, prefix string) (*domain.Task, error) {
			assert.Equal(t, shortID, prefix)
			return &domain.Task{ID: taskID}, nil
		},
		MoveTaskFunc: func(_ context.Context, id uuid.UUID, _ service.MoveTaskInput) error {
			assert.Equal(t, taskID, id)
			moved = true
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)
	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("task_id")
	c.SetParamValues(shortID)

	require.NoError(t, h.MoveTask(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, moved)
}

func TestTaskHandler_AssignTask_ShortID(t *testing.T) {
	taskID := uuid.New()
	shortID := taskID.String()[:8]
	agentID := uuid.New()
	assigned := false

	mockSvc := &MockTaskService{
		GetByShortIDFunc: func(ctx context.Context, prefix string) (*domain.Task, error) {
			assert.Equal(t, shortID, prefix)
			return &domain.Task{ID: taskID}, nil
		},
		AssignTaskFunc: func(_ context.Context, id uuid.UUID, _ service.AssignTaskInput) error {
			assert.Equal(t, taskID, id)
			assigned = true
			return nil
		},
		GetByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
			return &domain.Task{ID: taskID}, nil
		},
	}

	h, e := setupTaskTest(mockSvc)
	body := `{"assignee_id":"` + agentID.String() + `","assignee_type":"agent"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("task_id")
	c.SetParamValues(shortID)

	require.NoError(t, h.AssignTask(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, assigned)
}

// AssignTask re-reads and returns the task after a successful assignment —
// the one single-object path the first sweep of an internal ticket missed (caught by
// independent review, MR !1061): it serialized has_description at the zero
// value exactly like the paths fixed before it.
func TestTaskHandler_AssignTask_HasDescriptionConsistentWithBody(t *testing.T) {
	for _, tc := range hasDescriptionCases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := uuid.New()
			mockSvc := &MockTaskService{
				AssignTaskFunc: func(_ context.Context, id uuid.UUID, _ service.AssignTaskInput) error {
					assert.Equal(t, taskID, id)
					return nil
				},
				GetByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
					return &domain.Task{
						ID:          taskID,
						ProjectID:   uuid.New(),
						Title:       "Consistency probe",
						Description: tc.desc,
					}, nil
				},
			}
			h, e := setupTaskTest(mockSvc)
			body := `{"assignee_id":"` + uuid.New().String() + `","assignee_type":"agent"}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetParamNames("task_id")
			c.SetParamValues(taskID.String())

			require.NoError(t, h.AssignTask(c))
			require.Equal(t, http.StatusOK, rec.Code)

			result := decodeTaskResponse(t, rec)
			assert.Equal(t, tc.want, result.HasDescription,
				`has_description must reflect TrimSpace(description) != ""`)
			assert.Equal(t, tc.desc, result.Description,
				"assignment must not rewrite the description text")
			assert.NotEmpty(t, result.URL, "computed URL must stay set")
		})
	}
}

func TestTaskHandler_MoveTask_FullUUID_StillWorks(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	moved := false

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(_ context.Context, id uuid.UUID, _ service.MoveTaskInput) error {
			assert.Equal(t, taskID, id)
			moved = true
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)
	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.MoveTask(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, moved)
}

func TestTaskHandler_MoveTask_InvalidID_Returns400(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + uuid.New().String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("task_id")
	c.SetParamValues("not-a-uuid-or-hex")

	require.NoError(t, h.MoveTask(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// --- delegation_level default regression tests ---
// The default must be "auto" so agents close tasks as done, not pile them
// into review (which 72h auto-moves to triage → lands on the workspace owner).

func TestTaskHandler_Create_DelegationLevel_DefaultsToAuto(t *testing.T) {
	projectID := uuid.New()
	var capturedDelegation domain.DelegationLevel
	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			capturedDelegation = task.DelegationLevel
			return nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	body := `{"title":"No delegation field"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.Create(c))
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, domain.DelegationLevelAuto, capturedDelegation, "default must be auto, not review")
}

func TestTaskHandler_Create_DelegationLevel_ExplicitReviewKept(t *testing.T) {
	projectID := uuid.New()
	var capturedDelegation domain.DelegationLevel
	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			capturedDelegation = task.DelegationLevel
			return nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Captain task","delegation_level":"review"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.Create(c))
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, domain.DelegationLevelReview, capturedDelegation, "explicit review must be preserved")
}

func TestTaskHandler_Create_DelegationLevel_ExplicitSupervisedKept(t *testing.T) {
	projectID := uuid.New()
	var capturedDelegation domain.DelegationLevel
	mockSvc := &MockTaskService{
		CreateFunc: func(ctx context.Context, task *domain.Task) error {
			capturedDelegation = task.DelegationLevel
			return nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	body := `{"title":"Money task","delegation_level":"supervised"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.Create(c))
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, domain.DelegationLevelSupervised, capturedDelegation, "explicit supervised must be preserved")
}

func TestTaskHandler_MoveTask_CASConflict_Returns409(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	currentStatusID := uuid.New()
	currentUpdatedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	expectedAssignee, currentAssignee := uuid.New(), uuid.New()

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			require.Equal(t, int64(7), *input.ExpectedVersion)
			require.Equal(t, expectedAssignee, *input.ExpectedAssigneeID)
			return &service.CASConflictError{
				CurrentVersion:    8,
				CurrentStatusID:   currentStatusID,
				CurrentUpdatedAt:  currentUpdatedAt,
				CurrentAssigneeID: &currentAssignee,
			}
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `","expected_version":7,"expected_status_id":"` + uuid.New().String() + `","expected_assignee_id":"` + expectedAssignee.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	err := h.MoveTask(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, rec.Code)

	var body409 map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body409))
	assert.Equal(t, "cas_conflict", body409["code"])
	assert.Equal(t, float64(8), body409["current_version"])
	assert.NotEmpty(t, body409["current_status_id"])
	assert.NotEmpty(t, body409["current_updated_at"])
	assert.Equal(t, currentAssignee.String(), body409["current_assignee_id"])
}

func TestTaskHandler_MoveTask_DefaultSource_IsAPI(t *testing.T) {
	taskID := uuid.New()
	statusID := uuid.New()
	var capturedSource string

	mockSvc := &MockTaskService{
		MoveTaskFunc: func(ctx context.Context, tid uuid.UUID, input service.MoveTaskInput) error {
			capturedSource = input.Source
			return nil
		},
	}

	h, e := setupTaskTest(mockSvc)

	body := `{"status_id":"` + statusID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/move")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.MoveTask(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "api", capturedSource)
}

// --- Reviewer binding on PATCH /tasks/:task_id ---
//
// reviewer_id and clear_reviewer are two fields rather than one nullable field on
// purpose, and the asymmetry is the part worth pinning: a PATCH that omits
// reviewer_id must leave an existing reviewer alone (otherwise every unrelated
// edit — retitling a card — silently unassigns the reviewer), so "absent" cannot
// also mean "remove". clear_reviewer carries the removal intent explicitly.

// updateTaskWithBody runs h.Update against a task whose current state is `existing`
// and returns whatever the handler handed to the service.
func updateTaskWithBody(t *testing.T, existing *domain.Task, body string) *domain.Task {
	t.Helper()
	var got *domain.Task
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
			return existing, nil
		},
		UpdateFunc: func(ctx context.Context, task *domain.Task) error {
			got = task
			return nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, got, "service Update was never called")
	return got
}

func newReviewerTask(reviewerID *uuid.UUID, reviewerType *domain.AssigneeType) *domain.Task {
	return &domain.Task{
		ID: uuid.New(), ProjectID: uuid.New(), Title: "Old Title",
		Priority: domain.PriorityLow, ReviewerID: reviewerID, ReviewerType: reviewerType,
	}
}

func TestTaskHandler_Update_SetsReviewer(t *testing.T) {
	reviewerID := uuid.New()
	got := updateTaskWithBody(t, newReviewerTask(nil, nil),
		fmt.Sprintf(`{"reviewer_id":%q,"reviewer_type":"user"}`, reviewerID))

	require.NotNil(t, got.ReviewerID)
	assert.Equal(t, reviewerID, *got.ReviewerID)
	require.NotNil(t, got.ReviewerType)
	assert.Equal(t, domain.AssigneeTypeUser, *got.ReviewerType)
}

func TestTaskHandler_Update_ClearReviewerRemovesBothFields(t *testing.T) {
	existingID := uuid.New()
	existingType := domain.AssigneeTypeUser
	got := updateTaskWithBody(t, newReviewerTask(&existingID, &existingType),
		`{"clear_reviewer":true}`)

	assert.Nil(t, got.ReviewerID, "clear_reviewer must drop the reviewer id")
	assert.Nil(t, got.ReviewerType,
		"clear_reviewer must drop the type too — a dangling reviewer_type is the "+
			"inconsistent-row shape the assignee columns had to be repaired for")
}

// clear_reviewer wins over a reviewer_id sent in the same body. Pinning a
// deterministic winner matters because the two fields are independent on the wire
// and a client can send both.
func TestTaskHandler_Update_ClearReviewerBeatsReviewerID(t *testing.T) {
	got := updateTaskWithBody(t, newReviewerTask(nil, nil),
		fmt.Sprintf(`{"clear_reviewer":true,"reviewer_id":%q,"reviewer_type":"user"}`, uuid.New()))

	assert.Nil(t, got.ReviewerID, "clear_reviewer must win over a reviewer_id in the same body")
	assert.Nil(t, got.ReviewerType)
}

// The regression this guards: an omitted reviewer_id must not be read as "clear".
func TestTaskHandler_Update_OmittedReviewerLeavesItUntouched(t *testing.T) {
	existingID := uuid.New()
	existingType := domain.AssigneeTypeAgent
	got := updateTaskWithBody(t, newReviewerTask(&existingID, &existingType),
		`{"title":"New Title"}`)

	require.NotNil(t, got.ReviewerID, "an unrelated edit must not unassign the reviewer")
	assert.Equal(t, existingID, *got.ReviewerID)
	require.NotNil(t, got.ReviewerType)
	assert.Equal(t, domain.AssigneeTypeAgent, *got.ReviewerType)
}

// --- status change via PATCH is rejected, not silently ignored --
//
// updateTaskRequest has no status field at all, so Bind() used to drop
// status_id/status_slug/status on the floor and still answer 200 — the caller
// walked away believing the status changed. These pin the fix: presence of
// any status-shaped key is a 422 naming the real endpoint, and — the part
// that actually matters — the service's Update is never even called, so a
// same-body PATCH can't race a stray status write in behind the rejection.

func TestTaskHandler_Update_StatusSlugRejected(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Untouched", Priority: domain.PriorityLow}
	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) { return existing, nil },
		UpdateFunc:  func(ctx context.Context, task *domain.Task) error { updateCalled = true; return nil },
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"status_slug":"backlog"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code,
		"PATCH must refuse a status change attempt, not silently no-op with 200")
	assert.False(t, updateCalled, "status_slug must never reach taskService.Update")

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "status_change_via_patch_rejected", body["code"])
	assert.Contains(t, body["message"], "/tasks/:id/move")
}

func TestTaskHandler_Update_StatusIDRejected(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Untouched", Priority: domain.PriorityLow}
	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) { return existing, nil },
		UpdateFunc:  func(ctx context.Context, task *domain.Task) error { updateCalled = true; return nil },
	}
	h, e := setupTaskTest(mockSvc)

	body := fmt.Sprintf(`{"status_id":%q}`, uuid.New().String())
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.False(t, updateCalled)
}

func TestTaskHandler_Update_BareStatusStringRejected(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Untouched", Priority: domain.PriorityLow}
	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) { return existing, nil },
		UpdateFunc:  func(ctx context.Context, task *domain.Task) error { updateCalled = true; return nil },
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"status":"todo"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.False(t, updateCalled)
}

// Negative control: POST /tasks/:id/move — the real status-change path — must
// keep working after the PATCH rejection lands. TestTaskHandler_MoveTask_* above
// already cover it; this just pins that Update() itself doesn't start moving
// tasks (it must reject, not silently redirect the intent to MoveTask either).
func TestTaskHandler_Update_UnrelatedFieldsStillWork(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Old", Priority: domain.PriorityLow}
	got := updateTaskWithBody(t, existing, `{"title":"New Title"}`)
	assert.Equal(t, "New Title", got.Title)
}

// --- include_description projection ------------------------------
//
// The board's task list was 77% description bytes for cards that never render a
// description. These tests pin the three things that made the obvious fix unsafe:
// the default must stay INCLUSIVE (the fleet dispatcher reads descriptions out of
// this list to decide whether a task is prose-gated), the opt-out must drop the
// KEY and not just blank it, and has_description must describe the task rather
// than the projection — otherwise the card loses its "has a description" glyph.

func listTasksForDescriptionTest(t *testing.T, query string) map[string]any {
	t.Helper()
	projectID := uuid.New()
	now := time.Now()
	tasks := []domain.Task{
		{ID: uuid.New(), ProjectID: projectID, Title: "with", Description: "a long spec", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), ProjectID: projectID, Title: "without", Description: "", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), ProjectID: projectID, Title: "whitespace", Description: "   \n\t ", CreatedAt: now, UpdatedAt: now},
	}
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			return pagination.NewPage(tasks, len(tasks), pg), nil
		},
	}
	h, e := setupTaskTest(mockSvc)
	req := httptest.NewRequest(http.MethodGet, "/?page=1&page_size=10"+query, http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	require.Equal(t, http.StatusOK, rec.Code)

	// Decode into map[string]any, NOT domain.Task: unmarshalling into the struct
	// turns an absent key and an empty string into the same zero value, which is
	// exactly the distinction under test.
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	return raw
}

func rawItems(t *testing.T, raw map[string]any) []map[string]any {
	t.Helper()
	items, ok := raw["items"].([]any)
	require.True(t, ok, "response has no items array")
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		require.True(t, ok)
		out = append(out, m)
	}
	return out
}

// The default must not change. The fleet dispatcher's dependency-park gate greps
// the description of every task in a list feed; serving it a description-less
// list does not fail loudly, it silently stops matching.
func TestTaskHandler_List_IncludesDescriptionByDefault(t *testing.T) {
	items := rawItems(t, listTasksForDescriptionTest(t, ""))
	require.Len(t, items, 3)
	assert.Equal(t, "a long spec", items[0]["description"],
		"description must be present by default — opting OUT is the caller's choice")
	assert.Equal(t, true, items[0]["has_description"])
}

func TestTaskHandler_List_ExcludeDescriptionDropsTheKey(t *testing.T) {
	items := rawItems(t, listTasksForDescriptionTest(t, "&include_description=false"))
	require.Len(t, items, 3)
	for _, it := range items {
		_, present := it["description"]
		assert.False(t, present,
			"include_description=false must omit the key, not send an empty string: %v", it["title"])
	}
}

// The whole point of the projection: the card keeps its glyph. has_description
// reflects the task, not what the caller asked to be sent — and whitespace-only
// text is not a description.
func TestTaskHandler_List_HasDescriptionSurvivesExclusion(t *testing.T) {
	for _, q := range []string{"", "&include_description=false"} {
		items := rawItems(t, listTasksForDescriptionTest(t, q))
		require.Len(t, items, 3)
		assert.Equal(t, true, items[0]["has_description"], "q=%q: real description", q)
		assert.Equal(t, false, items[1]["has_description"], "q=%q: empty description", q)
		assert.Equal(t, false, items[2]["has_description"], "q=%q: whitespace-only description", q)
	}
}

// Only an explicit negative opts out. A typo, an empty value, or an unrelated
// word must fall back to the safe side, because the failure mode of guessing
// wrong here is silent.
func TestTaskHandler_List_ExclusionRequiresAnExplicitNegative(t *testing.T) {
	for _, q := range []string{
		"&include_description=true",
		"&include_description=",
		"&include_description=maybe",
		"&include_description=FALSEY",
	} {
		items := rawItems(t, listTasksForDescriptionTest(t, q))
		_, present := items[0]["description"]
		assert.True(t, present, "%q must NOT be read as an opt-out", q)
	}
	// ...and the spellings that must work, including case and the numeric form.
	for _, q := range []string{
		"&include_description=false",
		"&include_description=FALSE",
		"&include_description=0",
		"&include_description=no",
	} {
		items := rawItems(t, listTasksForDescriptionTest(t, q))
		_, present := items[0]["description"]
		assert.False(t, present, "%q must be read as an opt-out", q)
	}
}

// SearchGlobal shares the list decorator with List. It is here because the first
// version of this change patched only one of the two call sites — they contain a
// byte-identical block — and left global search reporting has_description:false
// for every task that had one. A silently wrong flag is worse than an absent one.
func TestTaskHandler_SearchGlobal_DecoratesLikeList(t *testing.T) {
	now := time.Now()
	tasks := []domain.Task{
		{ID: uuid.New(), Title: "with", Description: "a long spec", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), Title: "without", Description: "", CreatedAt: now, UpdatedAt: now},
	}
	mockSvc := &MockTaskService{
		SearchFunc: func(ctx context.Context, wsID uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			return pagination.NewPage(tasks, len(tasks), pg), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	call := func(query string) []map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/?search=spec"+query, http.NoBody)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPath("/workspaces/:ws_id/tasks")
		c.SetParamNames("ws_id")
		c.SetParamValues(uuid.New().String())
		require.NoError(t, h.SearchGlobal(c))
		require.Equal(t, http.StatusOK, rec.Code)
		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		return rawItems(t, raw)
	}

	items := call("")
	require.Len(t, items, 2)
	assert.Equal(t, true, items[0]["has_description"], "search must set the flag too")
	assert.Equal(t, false, items[1]["has_description"])
	assert.Equal(t, "a long spec", items[0]["description"], "search still includes bodies by default")

	slim := call("&include_description=false")
	require.Len(t, slim, 2)
	_, present := slim[0]["description"]
	assert.False(t, present)
	assert.Equal(t, true, slim[0]["has_description"], "flag survives exclusion in search too")
}

// TestTaskHandler_List_SizeCeiling_TruncatesTailDescriptions reproduces the
// live incident (Robin, 2026-08-20): a 200-item project list with full
// descriptions serialized to 494,772 bytes in one line and blew the caller's
// tool-output limit. Root cause and fix both live in enforceListSizeCeiling.
func TestTaskHandler_List_SizeCeiling_TruncatesTailDescriptions(t *testing.T) {
	projectID := uuid.New()
	now := time.Now()

	// One description alone crosses maxListDescriptionBytes (200_000), so the
	// SECOND item is the first to get dropped — proves the ceiling engages
	// mid-page, not only once the whole page is huge.
	huge := strings.Repeat("x", maxListDescriptionBytes+1)
	tasks := []domain.Task{
		{ID: uuid.New(), Title: "first, huge", Description: huge, CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), Title: "second, dropped", Description: "should be blanked", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), Title: "third, dropped", Description: "also blanked", CreatedAt: now, UpdatedAt: now},
	}
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			return pagination.NewPage(tasks, len(tasks), pg), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	items := rawItems(t, raw)
	require.Len(t, items, 3, "item count/order must be unaffected — only content is dropped")

	assert.Equal(t, true, raw["truncated"], "page must flag that it dropped content")
	assert.Len(t, items[0]["description"], maxListDescriptionBytes+1, "first item is under no prior budget — kept whole")
	_, secondHasDesc := items[1]["description"]
	_, thirdHasDesc := items[2]["description"]
	assert.False(t, secondHasDesc, "second item crossed the ceiling — description dropped (omitempty, field absent)")
	assert.False(t, thirdHasDesc, "third item stays dropped too")
	assert.Equal(t, true, items[1]["has_description"], "has_description still reports the task HAS one — only the body is gone")

	// The response itself must actually be small now, not just flagged.
	assert.Less(t, len(rec.Body.Bytes()), maxListDescriptionBytes+10_000,
		"response bytes must stay near the ceiling, not include every huge/dropped description")
}

// TestTaskHandler_List_SizeCeiling_SmallListUnaffected is the negative control
// for the ceiling above: an ordinary small page must round-trip byte-for-byte
// as before — no truncated flag, no dropped content.
func TestTaskHandler_List_SizeCeiling_SmallListUnaffected(t *testing.T) {
	projectID := uuid.New()
	now := time.Now()
	tasks := []domain.Task{
		{ID: uuid.New(), Title: "normal", Description: "a perfectly ordinary spec", CreatedAt: now, UpdatedAt: now},
	}
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			return pagination.NewPage(tasks, len(tasks), pg), nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.List(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	items := rawItems(t, raw)
	require.Len(t, items, 1)

	_, hasTruncatedField := raw["truncated"]
	assert.False(t, hasTruncatedField, "omitempty must keep the field off the wire when nothing was dropped")
	assert.Equal(t, "a perfectly ordinary spec", items[0]["description"])
}

// TestTaskHandler_List_StaleRevision_Returns410WithExactBodyShape pins
// ADR-0004 Decision 4's contract: a stale list_revision must produce HTTP 410
// with a distinct error code (not the SSE handler's cursor_expired — the
// recovery action differs), the concrete before/after numbers in both the
// message and as typed fields, and no silent fallback (no 200, no page-1
// substitution).
func TestTaskHandler_List_StaleRevision_Returns410WithExactBodyShape(t *testing.T) {
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			assert.Equal(t, int64(47), pg.ListRevision, "the handler must bind list_revision from the query string")
			return nil, &service.ListRevisionStaleError{Requested: 47, Current: 52}
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/?list_revision=47", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(uuid.New().String())

	require.NoError(t, h.List(c))
	require.Equal(t, http.StatusGone, rec.Code)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))

	assert.Equal(t, "list_revision_stale", raw["error"], "distinct code from the SSE handler's cursor_expired — different recovery action")
	assert.Equal(t, float64(47), raw["requested_revision"])
	assert.Equal(t, float64(52), raw["current_revision"])
	msg, _ := raw["message"].(string)
	assert.Contains(t, msg, "47")
	assert.Contains(t, msg, "52")
	assert.Contains(t, msg, "retry from page=1 without list_revision")
}

// TestTaskHandler_List_FreshRevision_EchoesListRevisionOnPage confirms the
// happy path: a fresh page (or a matching list_revision) round-trips the
// current revision on the response so the caller has something to echo back
// on its next page request.
func TestTaskHandler_List_FreshRevision_EchoesListRevisionOnPage(t *testing.T) {
	now := time.Now()
	mockSvc := &MockTaskService{
		ListFunc: func(ctx context.Context, pid uuid.UUID, filter repository.TaskFilter, pg pagination.Params) (*pagination.Page[domain.Task], error) {
			tasks := []domain.Task{{ID: uuid.New(), Title: "t", CreatedAt: now, UpdatedAt: now}}
			page := pagination.NewPage(tasks, len(tasks), pg)
			page.ListRevision = 47
			return page, nil
		},
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(uuid.New().String())

	require.NoError(t, h.List(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Equal(t, float64(47), raw["list_revision"])
}

// ListSubtasks is a third list-shaped endpoint (list-view.tsx's inline subtask
// expansion renders it through the same EnhancedTitleCell as the board/list, which
// trusts has_description over a live text check). Before decorateTaskList was
// wired in here too, HasDescription was left at its Go zero value for every
// subtask row — a subtask with real description text reported
// has_description:false and the card silently lost its glyph, even though this
// endpoint never truncates the text itself. Caught auditing consumers of the
// Projection.
func TestTaskHandler_ListSubtasks_HasDescriptionAndURLAreDecorated(t *testing.T) {
	parentID := uuid.New()
	now := time.Now()
	subtasks := []domain.Task{
		{ID: uuid.New(), ParentTaskID: &parentID, Title: "with", Description: "real text", CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), ParentTaskID: &parentID, Title: "without", Description: "", CreatedAt: now, UpdatedAt: now},
	}
	mockSvc := &MockTaskService{
		ListSubtasksFunc: func(ctx context.Context, pid uuid.UUID) ([]domain.Task, error) {
			return subtasks, nil
		},
	}
	h, e := setupTaskTest(mockSvc)
	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	require.NoError(t, h.ListSubtasks(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	items := rawItems(t, raw)
	require.Len(t, items, 2)

	assert.Equal(t, true, items[0]["has_description"], "subtask with real text must report has_description:true")
	assert.Equal(t, "real text", items[0]["description"], "ListSubtasks never truncates — no caller asked it to")
	assert.NotEmpty(t, items[0]["url"], "decorateTaskList also fills in the URL, which this endpoint never set before")

	assert.Equal(t, false, items[1]["has_description"])
}

// --- TestTaskHandler_UnknownField ---
//
// Generalizes the fix (status_id/status_slug/status hand-rejected
// on Update) to any field name none of the three handlers declare: a
// caller's typo or invented field must be a 400 naming it, never a 200/201
// that quietly changed nothing it claimed to.

func TestTaskHandler_Create_UnknownFieldRejected(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)
	projectID := uuid.New()

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"x","start_afterr":"2026-09-29T00:00:00Z"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/projects/:proj_id/tasks")
	c.SetParamNames("proj_id")
	c.SetParamValues(projectID.String())

	require.NoError(t, h.Create(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Contains(t, body["details"], "start_afterr", "the response must name the offending field, not just say \"bad request\"")
}

func TestTaskHandler_Update_UnknownFieldRejected(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Untouched", Priority: domain.PriorityLow}
	updateCalled := false
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) { return existing, nil },
		UpdateFunc:  func(ctx context.Context, task *domain.Task) error { updateCalled = true; return nil },
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"start_afterr":"2026-09-29T00:00:00Z"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code,
		"a made-up field name must be refused, not silently dropped behind a 200 that changed nothing")
	assert.False(t, updateCalled, "an unknown field must never reach taskService.Update")

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Contains(t, body["details"], "start_afterr")
}

func TestTaskHandler_CreateSubtask_UnknownFieldRejected(t *testing.T) {
	mockSvc := &MockTaskService{}
	h, e := setupTaskTest(mockSvc)
	parentID := uuid.New()

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"x","start_afterr":"2026-09-29T00:00:00Z"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/subtasks")
	c.SetParamNames("task_id")
	c.SetParamValues(parentID.String())

	require.NoError(t, h.CreateSubtask(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Contains(t, body["details"], "start_afterr")
}

// TestTaskHandler_Update_KnownFieldTypoStillCaughtAsUnknown is the negative
// control the task's own acceptance criteria demand: without it, "success"
// on a garbage field is indistinguishable from "it actually applied". A
// near-miss on a real field name (not just gibberish) must still be refused.
func TestTaskHandler_Update_KnownFieldTypoStillCaughtAsUnknown(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Untouched"}
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) { return existing, nil },
		UpdateFunc:  func(ctx context.Context, task *domain.Task) error { return nil },
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"tittle":"typo'd field name"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// TestTaskHandler_Update_KnownFieldsStillAcceptedTogether pins that the
// strict decode is additive, not a regression on any legitimate combination
// of the handler's real fields.
func TestTaskHandler_Update_KnownFieldsStillAcceptedTogether(t *testing.T) {
	existing := &domain.Task{ID: uuid.New(), ProjectID: uuid.New(), Title: "Untouched"}
	mockSvc := &MockTaskService{
		GetByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Task, error) { return existing, nil },
		UpdateFunc:  func(ctx context.Context, task *domain.Task) error { return nil },
	}
	h, e := setupTaskTest(mockSvc)

	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(
		`{"title":"New","priority":"high","due_date":"2026-10-01","start_after":"2026-09-20T00:00:00Z"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(existing.ID.String())

	require.NoError(t, h.Update(c))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func patchTaskWithBody(t *testing.T, h *TaskHandler, e *echo.Echo, taskID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())
	require.NoError(t, h.Update(c))
	return rec
}

func TestTaskHandler_Update_Preconditions(t *testing.T) {
	taskID := uuid.New()
	updatedAt := time.Date(2026, 10, 14, 12, 0, 0, 123456000, time.UTC)
	stale := updatedAt.Add(-time.Minute)

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantWrite  bool
	}{
		{"no preconditions behaves as before", `{"title":"New"}`, http.StatusOK, true},
		{"matching updated_at writes", `{"title":"New","expected_updated_at":"` + updatedAt.Format(time.RFC3339Nano) + `"}`, http.StatusOK, true},
		{"matching updated_at in another zone writes (Equal, not string match)", `{"title":"New","expected_updated_at":"` + updatedAt.In(time.FixedZone("x", 3*3600)).Format(time.RFC3339Nano) + `"}`, http.StatusOK, true},
		{"matching version writes", `{"title":"New","expected_version":7}`, http.StatusOK, true},
		{"both matching writes", `{"title":"New","expected_version":7,"expected_updated_at":"` + updatedAt.Format(time.RFC3339Nano) + `"}`, http.StatusOK, true},
		{"stale updated_at conflicts, no write", `{"title":"New","expected_updated_at":"` + stale.Format(time.RFC3339Nano) + `"}`, http.StatusConflict, false},
		{"stale version conflicts, no write", `{"title":"New","expected_version":6}`, http.StatusConflict, false},
		{"updated_at matches but version does not: still conflicts", `{"title":"New","expected_version":6,"expected_updated_at":"` + updatedAt.Format(time.RFC3339Nano) + `"}`, http.StatusConflict, false},
		{"version matches but updated_at does not: still conflicts", `{"title":"New","expected_version":7,"expected_updated_at":"` + stale.Format(time.RFC3339Nano) + `"}`, http.StatusConflict, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrote := false
			mockSvc := &MockTaskService{
				GetByIDFunc: func(context.Context, uuid.UUID) (*domain.Task, error) {
					return &domain.Task{ID: taskID, ProjectID: uuid.New(), Title: "Old", UpdatedAt: updatedAt, Version: 7}, nil
				},
				UpdateFunc: func(context.Context, *domain.Task) error { wrote = true; return nil },
			}
			h, e := setupTaskTest(mockSvc)

			rec := patchTaskWithBody(t, h, e, taskID, tc.body)

			assert.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, tc.wantWrite, wrote)
			if tc.wantStatus == http.StatusConflict {
				var body map[string]any
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				assert.Equal(t, "cas_conflict", body["code"])
				assert.EqualValues(t, 7, body["current_version"])
				assert.Equal(t, updatedAt.Format(time.RFC3339Nano), body["current_updated_at"])
			}
		})
	}
}

func TestTaskHandler_AssignmentDeadline(t *testing.T) {
	for _, raw := range []string{`null`, `""`, `123`, `"2026-03-01T12:00:00+01:00"`, `"2026-02-30T12:00:00Z"`, `"2026-03-01T12:00:00.1234567Z"`} {
		t.Run(raw, func(t *testing.T) {
			h, e := setupTaskTest(&MockTaskService{})
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"source":"rule","assignment_deadline":`+raw+`}`))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetParamNames("task_id")
			c.SetParamValues(uuid.NewString())
			require.NoError(t, h.AssignTask(c))
			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
	for _, refusal := range []error{domain.ErrAssignmentBlocked, domain.ErrAssignmentExpired} {
		t.Run(refusal.Error(), func(t *testing.T) {
			h, e := setupTaskTest(&MockTaskService{
				AssignTaskFunc: func(_ context.Context, _ uuid.UUID, in service.AssignTaskInput) error {
					require.Equal(t, domain.AssignmentSourceRule, in.Source)
					require.NotNil(t, in.AssignmentDeadline)
					require.Equal(t, "2026-03-01T12:00:00.123456Z", in.AssignmentDeadline.UTC().Format(time.RFC3339Nano))
					return refusal
				},
			})
			body := `{"source":"rule","assignee_id":"` + uuid.NewString() + `","assignment_deadline":"2026-03-01T12:00:00.123456+00:00"}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetParamNames("task_id")
			c.SetParamValues(uuid.NewString())
			require.NoError(t, h.AssignTask(c))
			require.Equal(t, http.StatusConflict, rec.Code)
			require.JSONEq(t, `{"code":"`+refusal.Error()+`","error_code":"`+refusal.Error()+`"}`, rec.Body.String())
		})
	}
}

func TestTaskHandler_AssignTask_PassesPreconditionsThrough(t *testing.T) {
	taskID := uuid.New()
	updatedAt := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	var got service.AssignTaskInput
	mockSvc := &MockTaskService{
		AssignTaskFunc: func(_ context.Context, _ uuid.UUID, in service.AssignTaskInput) error {
			got = in
			return &service.CASConflictError{CurrentVersion: 9, CurrentUpdatedAt: updatedAt}
		},
	}
	h, e := setupTaskTest(mockSvc)

	body := `{"assignee_id":"` + uuid.NewString() + `","expected_version":8,"expected_updated_at":"` + updatedAt.Format(time.RFC3339) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id/assign")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.AssignTask(c))

	require.NotNil(t, got.ExpectedVersion)
	assert.EqualValues(t, 8, *got.ExpectedVersion)
	require.NotNil(t, got.ExpectedUpdatedAt)
	assert.True(t, got.ExpectedUpdatedAt.Equal(updatedAt))
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "cas_conflict")
}

func TestTaskHandler_Checkout_409_LogsHolderAndEscapesName(t *testing.T) {
	taskID := uuid.New()
	holderID := uuid.New()
	expiresAt := time.Now().Add(50 * time.Minute)

	mockSvc := &MockTaskService{
		CheckoutTaskFunc: func(_ context.Context, _ uuid.UUID, _ int, _ map[string]interface{}) (*service.CheckoutResult, error) {
			return nil, &service.CheckoutConflictError{
				CheckedOutBy:     holderID,
				CheckedOutByName: "Evil\nWARN forged",
				ExpiresAt:        expiresAt,
			}
		},
	}

	h, e := setupTaskTest(mockSvc)
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ttl_minutes":30}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	c := e.NewContext(req, httptest.NewRecorder())
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.Checkout(c))

	out := logBuf.String()
	assert.Contains(t, out, "checkout 409")
	assert.Contains(t, out, taskID.String())
	assert.Contains(t, out, holderID.String())
	assert.Contains(t, out, expiresAt.Format(time.RFC3339))
	assert.Equal(t, 1, strings.Count(strings.TrimSpace(out), "\n")+1, "a newline in the holder name must not split the log entry")
}

// TestTaskHandler_GetTask_CarriesStatusCategory is an internal ticket: the single-task
// GETs must name the category of status_id. A REST client walking a WAIT chain
// (the runner's blocking-path diagnostic) read only status_id and reported
// "status unknown" for every live card. A failed status lookup omits the key.
func TestTaskHandler_GetTask_CarriesStatusCategory(t *testing.T) {
	taskID := uuid.MustParse("721a63a9-0000-4000-8000-000000000001")
	statusID := uuid.New()
	task := func() *domain.Task { return &domain.Task{ID: taskID, ProjectID: uuid.New(), StatusID: statusID} }

	cases := []struct {
		name     string
		lookup   func(ctx context.Context, id uuid.UUID) (*domain.TaskStatus, error)
		want     string
		wantSent bool
	}{
		{"resolved", func(_ context.Context, id uuid.UUID) (*domain.TaskStatus, error) {
			assert.Equal(t, statusID, id)
			return &domain.TaskStatus{ID: id, Category: domain.StatusCategoryInProgress}, nil
		}, "in_progress", true},
		{"lookup error", func(context.Context, uuid.UUID) (*domain.TaskStatus, error) {
			return nil, errors.New("db down")
		}, "", false},
	}
	routes := []struct {
		name, path, param, value string
		call                     func(h *TaskHandler, c echo.Context) error
	}{
		{"by uuid", "/tasks/:task_id", "task_id", taskID.String(), (*TaskHandler).GetByID},
		{"by short id via task_id", "/tasks/:task_id", "task_id", "721a63a9", (*TaskHandler).GetByID},
		{"by short id", "/tasks/by-short-id/:short", "short", "721a63a9", (*TaskHandler).GetByShortID},
	}
	for _, tc := range cases {
		for _, rt := range routes {
			t.Run(tc.name+"/"+rt.name, func(t *testing.T) {
				mockSvc := &MockTaskService{
					GetByIDFunc:       func(context.Context, uuid.UUID) (*domain.Task, error) { return task(), nil },
					GetByShortIDFunc:  func(context.Context, string) (*domain.Task, error) { return task(), nil },
					GetStatusByIDFunc: tc.lookup,
				}
				h, e := setupTaskTest(mockSvc)
				rec := httptest.NewRecorder()
				c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", http.NoBody), rec)
				c.SetPath(rt.path)
				c.SetParamNames(rt.param)
				c.SetParamValues(rt.value)

				require.NoError(t, rt.call(h, c))
				require.Equal(t, http.StatusOK, rec.Code)
				var body map[string]any
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				got, sent := body["status_category"]
				assert.Equal(t, tc.wantSent, sent)
				if tc.wantSent {
					assert.Equal(t, tc.want, got)
				}
			})
		}
	}
}

func TestTaskHandler_GetByID_GatedTask_GetHumanGateOwnerErrorDegrades(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	taskID := uuid.New()
	mockSvc := &MockTaskService{
		GetByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
			return &domain.Task{ID: taskID, HumanGate: true, Title: "Gated"}, nil
		},
	}
	mockComment := &MockCommentService{
		GetHumanGateOwnerFunc: func(_ context.Context, _ uuid.UUID) (*domain.HumanGateInfo, error) {
			return nil, errors.New("db error")
		},
	}

	e := echo.New()
	h := NewTaskHandler(mockSvc).WithCommentService(mockComment)
	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/tasks/:task_id")
	c.SetParamNames("task_id")
	c.SetParamValues(taskID.String())

	require.NoError(t, h.GetByID(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	var result domain.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	assert.Nil(t, result.HumanGateInfo)
	assert.Contains(t, buf.String(), "GetHumanGateOwner failed")
}
