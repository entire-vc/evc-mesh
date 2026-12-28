package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func TestAssignmentDeadlineLateRuntimeState_DB(t *testing.T) {
	f := newConstraintsDB(t)
	id := f.task(t, nil)
	agent := uuid.New()
	_, err := f.db.Exec(`INSERT INTO agents(id,workspace_id,name,slug,api_key_hash,api_key_prefix)
		SELECT $1,workspace_id,'reviewer',$2,'fixture-hash','test' FROM projects WHERE id=$3`, agent, agent.String(), f.project)
	require.NoError(t, err)
	repo := postgres.NewTaskRepo(f.db)
	svc := service.NewTaskService(repo, postgres.NewTaskStatusRepo(f.db), nil, postgres.NewActivityLogRepo(f.db),
		service.WithProjectRepo(postgres.NewProjectRepo(f.db)), service.WithTaskAgentRepo(postgres.NewAgentRepo(f.db)),
		service.WithProjectMemberRepoTask(postgres.NewProjectMemberRepo(f.db)))
	h := NewTaskHandler(svc)
	ctx := context.Background()
	before, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"source": "rule", "assignee_id": agent, "expected_version": before.Version,
		"expected_updated_at": before.UpdatedAt, "assignment_deadline": time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond),
	})
	require.NoError(t, err)
	assign := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/assign", strings.NewReader(string(body)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.SetParamNames("task_id")
		c.SetParamValues(id.String())
		require.NoError(t, h.AssignTask(c))
		return rec
	}
	f.call(t, allow, h.PutRuntimeState, []string{"task_id"}, []string{id.String()}, http.MethodPut, `{"kind":"waiting","ref":"card:dependency"}`)
	rec := assign()
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"code":"assignment_blocked","error_code":"assignment_blocked"}`, rec.Body.String())
	after, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Nil(t, after.AssigneeID)
	require.Equal(t, before.Version, after.Version)
	require.Equal(t, before.UpdatedAt, after.UpdatedAt)
	require.Equal(t, domain.RuntimeKindWaiting, after.RuntimeState.Kind)
	require.Equal(t, "card:dependency", *after.RuntimeState.Ref)
	f.call(t, allow, h.PutRuntimeState, []string{"task_id"}, []string{id.String()}, http.MethodPut, `{"kind":"working"}`)
	rec = assign()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	after, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, &agent, after.AssigneeID)
	require.Equal(t, domain.AssignmentSourceRule, after.AssignedBy)
}
