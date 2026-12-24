package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func namedResultBody(f *turnFixture) map[string]any {
	return map[string]any{"on": "result", "target_task_id": f.other.String(),
		"result_name": "Решение по preview", "result_head_sha": strings.Repeat("a", 40),
		"result_preview_ref": "https://preview.example/review/42", "result_publisher_id": f.agent2.String()}
}

func resultParentFixture(t *testing.T) *turnFixture {
	t.Helper()
	f := newTurnFixture(t)
	_, err := f.db.Exec(`UPDATE tasks SET assignee_id=$2, assignee_type='agent' WHERE id=$1`, f.other, f.agent2)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE tasks SET parent_task_id=$2 WHERE id=$1`, f.task, f.other)
	require.NoError(t, err)
	return f
}

func TestNamedResultWait_ParentRoundtrip_DB(t *testing.T) {
	f := resultParentFixture(t)
	body := namedResultBody(f)
	rec := f.post(f.agent, "/wait", body)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var response struct {
		Wait map[string]any `json:"wait"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Equal(t, "result", response.Wait["kind"])
	require.Nil(t, f.holder(t), "accepted wait releases checkout")
	require.Equal(t, turnCounts{Waits: 1, Outcomes: 1, Comments: 1}, f.counts(t))
	var parent uuid.UUID
	require.NoError(t, f.db.Get(&parent, `SELECT parent_task_id FROM tasks WHERE id=$1`, f.task))
	require.Equal(t, f.other, parent)
	// Assignment changes must not rewrite the publisher frozen in this receipt.
	_, err := f.db.Exec(`UPDATE tasks SET assignee_id=$2 WHERE id=$1`, f.other, f.agent)
	require.NoError(t, err)
	h := NewTypedOutcomeHandler(service.NewTypedOutcomeService(postgres.NewTaskWaitRepo(f.db), postgres.NewTurnOutcomeRepo(f.db)), nil)
	f.e.GET("/api/v1/tasks/:task_id/wait", h.GetActiveWait)
	inspect := httptest.NewRecorder()
	f.e.ServeHTTP(inspect, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+f.task.String()+"/wait?wait_id="+response.Wait["id"].(string), http.NoBody))
	require.Equal(t, http.StatusOK, inspect.Code, inspect.Body.String())
	var stored map[string]any
	require.NoError(t, json.Unmarshal(inspect.Body.Bytes(), &stored))
	for _, key := range []string{"target_task_id", "result_name", "result_head_sha", "result_preview_ref", "result_publisher_id"} {
		require.Equal(t, body[key], stored[key], key)
	}
	t.Log("CommitTurn result accepted; exact binding survives inspect and reassignment; parent preserved; dependencies=0")
	var workspaceID uuid.UUID
	require.NoError(t, f.db.Get(&workspaceID, `SELECT workspace_id FROM agents WHERE id=$1`, f.agent))
	f.e.POST("/api/v1/tasks/:task_id/waits/:wait_id/resolve", func(c echo.Context) error {
		c.Set(mw.ContextKeyAgentID, f.agent)
		c.Set(mw.ContextKeyAgentAuthWorkspaceID, workspaceID)
		return h.ResolveWait(c)
	})
	cancelPath := "/waits/" + response.Wait["id"].(string) + "/resolve"
	cancelBody := map[string]string{"resolution": "cancelled", "cause": "observer cancelled by receiver"}
	for i := 0; i < 2; i++ {
		cancelled := f.post(f.agent, cancelPath, cancelBody)
		require.Equal(t, http.StatusOK, cancelled.Code, cancelled.Body.String())
		var receipt struct {
			Wait     map[string]any `json:"wait"`
			Resolved bool           `json:"resolved"`
		}
		require.NoError(t, json.Unmarshal(cancelled.Body.Bytes(), &receipt))
		require.Equal(t, i == 0, receipt.Resolved)
		require.Equal(t, "cancelled", receipt.Wait["resolution"])
		for _, key := range []string{"target_task_id", "result_name", "result_head_sha", "result_preview_ref", "result_publisher_id"} {
			require.Equal(t, body[key], receipt.Wait[key], key)
		}
	}
	t.Log("POST waits/{id}/resolve cancelled without checkout; exact binding retained; repeated cancellation is idempotent")
	// The ordinary child -> parent completion edge remains forbidden.
	f.checkout(t, f.task, f.agent)
	before := f.counts(t)
	blocked := f.post(f.agent, "/wait", map[string]any{"on": "card", "target_task_id": f.other})
	require.Equal(t, http.StatusUnprocessableEntity, blocked.Code, blocked.Body.String())
	require.Contains(t, blocked.Body.String(), "dependency cycle")
	require.Equal(t, before, f.counts(t))
	require.Equal(t, f.agent, *f.holder(t))
	_, err = f.db.Exec(`INSERT INTO task_dependencies(id, task_id, depends_on_task_id, dependency_type) VALUES($1,$2,$3,'blocks')`, uuid.New(), f.task, f.other)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "completion_cycle", pgErr.Constraint)
	t.Log("positive control: on=card child -> parent still completion_cycle, no writes/release")
}

func TestNamedResultWait_UserPublisherAndArtifactRef_DB(t *testing.T) {
	f := resultParentFixture(t)
	user := &domain.User{ID: uuid.New(), Email: uuid.NewString() + "@example.com", Username: uuid.NewString(), Name: "Result owner", PasswordHash: "test", IsActive: true}
	require.NoError(t, postgres.NewUserRepo(f.db).Create(context.Background(), user))
	_, err := f.db.Exec(`UPDATE tasks SET assignee_id=$2,assignee_type='user' WHERE id=$1`, f.other, user.ID)
	require.NoError(t, err)
	b := namedResultBody(f)
	b["result_name"], b["result_head_sha"] = " exact name ", strings.Repeat("b", 64)
	b["result_preview_ref"], b["result_publisher_id"] = "artifact:"+strings.ToUpper(uuid.NewString()), user.ID.String()
	rec := f.post(f.agent, "/wait", b)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var response struct {
		Wait map[string]any `json:"wait"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	for _, key := range []string{"result_name", "result_head_sha", "result_preview_ref", "result_publisher_id"} {
		require.Equal(t, b[key], response.Wait[key], key)
	}
}

func TestNamedResultWait_ActorAndSourceValidatedInTransaction_DB(t *testing.T) {
	for _, scenario := range []string{"foreign actor", "deleted actor", "unassigned source", "deleted source"} {
		t.Run(scenario, func(t *testing.T) {
			f := resultParentFixture(t)
			actor := f.agent
			var err error
			switch scenario {
			case "foreign actor":
				actor = resultParentFixture(t).agent
				f.checkout(t, f.task, actor)
			case "deleted actor":
				_, err = f.db.Exec(`UPDATE agents SET deleted_at=now() WHERE id=$1`, actor)
			case "unassigned source":
				_, err = f.db.Exec(`UPDATE tasks SET assignee_id=NULL,assignee_type='unassigned' WHERE id=$1`, f.other)
			case "deleted source":
				_, err = f.db.Exec(`UPDATE tasks SET deleted_at=now() WHERE id=$1`, f.other)
			}
			require.NoError(t, err)
			before := f.counts(t)
			rec := f.post(actor, "/wait", namedResultBody(f))
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			require.Equal(t, before, f.counts(t))
			require.Equal(t, actor, *f.holder(t))
		})
	}
}

func TestNamedResultWait_RefusalsAreAtomic_DB(t *testing.T) {
	f := resultParentFixture(t)
	cases := map[string]func(map[string]any){
		"self":                 func(b map[string]any) { b["target_task_id"] = f.task },
		"missing target":       func(b map[string]any) { delete(b, "target_task_id") },
		"bad publisher":        func(b map[string]any) { b["result_publisher_id"] = f.agent },
		"nil publisher":        func(b map[string]any) { b["result_publisher_id"] = uuid.Nil },
		"unknown source":       func(b map[string]any) { b["target_task_id"] = uuid.New() },
		"empty name":           func(b map[string]any) { b["result_name"] = " " },
		"long name":            func(b map[string]any) { b["result_name"] = strings.Repeat("я", 501) },
		"short sha":            func(b map[string]any) { b["result_head_sha"] = "abc" },
		"uppercase sha":        func(b map[string]any) { b["result_head_sha"] = strings.Repeat("A", 40) },
		"http preview":         func(b map[string]any) { b["result_preview_ref"] = "http://preview.example/42" },
		"hostless preview":     func(b map[string]any) { b["result_preview_ref"] = "https:///42" },
		"bad artifact preview": func(b map[string]any) { b["result_preview_ref"] = "artifact:no" },
		"long preview":         func(b map[string]any) { b["result_preview_ref"] = "https://example.com/" + strings.Repeat("x", 2048) },
	}
	for _, field := range []string{"result_name", "result_head_sha", "result_preview_ref", "result_publisher_id"} {
		cases["missing "+field] = func(b map[string]any) { delete(b, field) }
		cases["card with "+field] = func(b map[string]any) {
			value := b[field]
			clear(b)
			b["on"], b["target_task_id"], b[field] = "card", f.other, value
		}
		cases["card with null "+field] = func(b map[string]any) {
			clear(b)
			b["on"], b["target_task_id"], b[field] = "card", f.other, nil
		}
	}
	for field, value := range map[string]any{"target_condition": "task_done", "criterion": "receipt", "provider": "gitlab",
		"project_path": "g/p", "mr_iid": 1, "pipeline_id": 1, "vcs_link_id": uuid.New(), "required_jobs": []string{"test"},
		"until": "merged", "until_at": "2026-12-10T00:00:00Z", "event_ref": "event", "source": "https://example.com",
		"why": "reason", "registration": "queue", "registration_ref": "12345678", "after_sha": strings.Repeat("a", 40),
		"after_pipeline_id": 1, "after_status": "opened"} {
		cases["foreign "+field] = func(b map[string]any) { b[field] = value }
		cases["foreign null "+field] = func(b map[string]any) { b[field] = nil }
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b := namedResultBody(f)
			mutate(b)
			before := f.counts(t)
			rec := f.post(f.agent, "/wait", b)
			require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
			require.Less(t, rec.Code, 500, rec.Body.String())
			require.Equal(t, before, f.counts(t))
			require.Equal(t, f.agent, *f.holder(t))
		})
	}
	// A valid source and publisher in another workspace is still refused.
	foreign := resultParentFixture(t)
	b := namedResultBody(f)
	b["target_task_id"], b["result_publisher_id"] = foreign.other, foreign.agent2
	before := f.counts(t)
	rec := f.post(f.agent, "/wait", b)
	require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	require.Less(t, rec.Code, 500, rec.Body.String())
	require.Equal(t, before, f.counts(t))
	require.Equal(t, f.agent, *f.holder(t))
}
