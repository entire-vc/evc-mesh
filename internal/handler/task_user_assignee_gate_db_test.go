package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

func TestTaskUserAssigneeGateDB(t *testing.T) {
	f := completionHTTPSetup(t)
	ctx := context.Background()
	tasks := postgres.NewTaskRepo(f.db)
	statuses := postgres.NewTaskStatusRepo(f.db)
	members := postgres.NewProjectMemberRepo(f.db)
	h := NewTaskHandler(service.NewTaskService(tasks, statuses, postgres.NewTaskDependencyRepo(f.db),
		postgres.NewActivityLogRepo(f.db), service.WithProjectRepo(postgres.NewProjectRepo(f.db)),
		service.WithUserRepoTask(postgres.NewUserRepo(f.db)),
		service.WithProjectMemberRepoTask(members),
		service.WithWorkspaceMembershipReader(postgres.NewWorkspaceMembershipReader(f.db))))
	agent, user := uuid.New(), uuid.New()
	_, err := f.db.Exec(`INSERT INTO agents(id,workspace_id,name,slug,api_key_hash,api_key_prefix)
		SELECT $1,workspace_id,'writer',$2,'fixture-hash','test' FROM projects WHERE id=$3`, agent, agent.String(), f.project)
	require.NoError(t, err)
	_, err = f.db.Exec(`INSERT INTO users (id,email,username,password_hash,display_name) VALUES ($1,$2,$3,'fixture-hash','Assignee')`,
		user, user.String()+"@example.test", "u-"+user.String()[:30])
	require.NoError(t, err)
	t.Cleanup(func() {
		_, cleanupErr := f.db.Exec(`DELETE FROM users WHERE id=$1`, user)
		require.NoError(t, cleanupErr)
	})
	_, err = f.db.Exec(`INSERT INTO workspace_members (id,workspace_id,user_id,role)
		SELECT $1,workspace_id,$2,'member' FROM projects WHERE id=$3`, uuid.New(), user, f.project)
	require.NoError(t, err)
	status := map[string]uuid.UUID{"todo": f.status}
	for slug, category := range map[string]domain.StatusCategory{
		"working": domain.StatusCategoryInProgress, "later": domain.StatusCategoryBacklog, "approval": domain.StatusCategoryReview,
		"done": domain.StatusCategoryDone,
	} {
		st := &domain.TaskStatus{ID: uuid.New(), ProjectID: f.project, Name: slug, Slug: slug, Category: category, Color: "#000000"}
		require.NoError(t, statuses.Create(ctx, st))
		status[slug] = st.ID
	}

	for _, operation := range []struct {
		name, method string
		do           echo.HandlerFunc
		creates      bool
	}{
		{"create", http.MethodPost, h.Create, true},
		{"subtask", http.MethodPost, h.CreateSubtask, true},
		{"patch", http.MethodPatch, h.Update, false},
		{"assign", http.MethodPost, h.AssignTask, false},
		{"move", http.MethodPost, h.MoveTask, false},
	} {
		t.Run(operation.name, func(t *testing.T) {
			for _, scenario := range []struct {
				name, slug, settings, target, waiter, from string
				gated, human, refused, inherited           bool
			}{
				{name: "active", target: "todo", refused: true},
				{name: "custom_in_progress", target: "working", refused: true},
				{name: "inherited_user_on_move", target: "todo", refused: true, inherited: true},
				{name: "backlog", target: "later"},
				{name: "review", target: "approval"},
				{name: "existing_gate", target: "todo", gated: true},
				{name: "human_actor", target: "todo", human: true},
				{name: "crm_slug", target: "todo", slug: "crm"},
				{name: "crm_setting", target: "todo", settings: `{"allow_ungated_user_assignee":true}`},
				{name: "crm_agent_dependency", target: "todo", slug: "crm", waiter: "blocks", refused: true},
				{name: "crm_agent_wait", target: "todo", slug: "crm", waiter: "wait", refused: true},
				{name: "crm_human_dependency", target: "todo", slug: "crm", waiter: "human"},
				{name: "crm_reopen_agent_dependency", target: "todo", slug: "crm", from: "done", waiter: "blocks", refused: true},
				{name: "crm_reopen_without_waiter", target: "todo", slug: "crm", from: "done"},
			} {
				if (scenario.inherited || scenario.from != "") && operation.name != "move" {
					continue
				}
				if operation.creates && (scenario.gated || scenario.waiter != "" || scenario.target == "approval") {
					continue
				}
				t.Run(scenario.name, func(t *testing.T) {
					slug, settings := scenario.slug, scenario.settings
					if slug == "" {
						slug = "work"
					}
					if settings == "" {
						settings = "{}"
					}
					_, err := f.db.Exec(`UPDATE projects SET slug=$1, settings=$2 WHERE id=$3`, slug, settings, f.project)
					require.NoError(t, err)
					if operation.name == "move" {
						_, err = f.db.Exec(`DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`, f.project, user)
						require.NoError(t, err)
					}

					id := f.task(t, nil)
					target := status[scenario.target]
					initial := target
					if operation.name == "move" {
						initial = status["todo"]
						if target == initial {
							initial = status["working"]
						}
					}
					// A backlog blocker can already have an agent waiting before a move.
					if operation.name == "move" && (scenario.waiter != "" || scenario.inherited) {
						initial = status["later"]
					}
					if scenario.from != "" {
						initial = status[scenario.from]
					}
					_, err = f.db.Exec(`UPDATE tasks SET status_id=$2 WHERE id=$1`, id, initial)
					require.NoError(t, err)
					if scenario.inherited {
						_, err = f.db.Exec(`UPDATE tasks SET assignee_id=$2, assignee_type='user' WHERE id=$1`, id, user)
						require.NoError(t, err)
					}
					if scenario.gated {
						require.NoError(t, tasks.SetHumanGate(ctx, id, true))
					}
					if scenario.waiter != "" {
						waiter := f.task(t, nil)
						waiterID, waiterType := agent, domain.AssigneeTypeAgent
						if scenario.waiter == "human" {
							waiterID, waiterType = user, domain.AssigneeTypeUser
						}
						_, err = f.db.Exec(`UPDATE tasks SET status_id=$2, assignee_id=$3, assignee_type=$4 WHERE id=$1`, waiter, status["later"], waiterID, waiterType)
						require.NoError(t, err)
						if scenario.waiter == "wait" {
							_, err = f.db.Exec(`INSERT INTO task_waits(task_id,agent_id,kind,target_task_id,target_condition) VALUES ($1,$2,'card',$3,'task_done')`, waiter, agent, id)
						} else {
							_, err = f.db.Exec(`INSERT INTO task_dependencies(task_id,depends_on_task_id,dependency_type,id) VALUES ($1,$2,'blocks',$3)`, waiter, id, uuid.New())
						}
						require.NoError(t, err)
					}
					before, err := tasks.GetByID(ctx, id)
					require.NoError(t, err)

					title := uuid.NewString()
					payload := map[string]any{"assignee_id": user, "assignee_type": "user"}
					if scenario.name == "custom_in_progress" {
						// The user lookup must override the request's declared type.
						payload["assignee_type"] = "agent"
					}
					param, routeID := "task_id", id
					if operation.creates {
						payload["title"] = title
					}
					switch operation.name {
					case "create":
						param, routeID = "proj_id", f.project
						if scenario.target != "todo" {
							payload["status_id"] = target
						}
					case "subtask":
						payload["status_id"] = target
					case "move":
						payload["status_id"] = target
						if scenario.inherited {
							delete(payload, "assignee_id")
							delete(payload, "assignee_type")
						}
					}
					body, err := json.Marshal(payload)
					require.NoError(t, err)
					actorID, actorType := agent, domain.ActorTypeAgent
					if scenario.human {
						actorID, actorType = user, domain.ActorTypeUser
					}
					req := httptest.NewRequest(operation.method, "/", bytes.NewReader(body))
					req = req.WithContext(actorctx.WithActor(ctx, actorID, actorType))
					req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
					rec := httptest.NewRecorder()
					c := echo.New().NewContext(req, rec)
					c.SetParamNames(param)
					c.SetParamValues(routeID.String())
					c.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
					c.Set(mw.ContextKeyAgentID, agent)
					if scenario.human {
						c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
						c.Set(mw.ContextKeyUserID, user)
					}
					mw.SetProjectAccess(c, openAccess)
					require.NoError(t, operation.do(c))
					switch {
					case scenario.refused:
						require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
						var failure struct {
							Code    string `json:"error_code"`
							Message string `json:"message"`
						}
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &failure))
						require.Equal(t, "user_assignee_requires_human_gate", failure.Code)
						require.Contains(t, failure.Message, "set_human_gate")
						require.Contains(t, failure.Message, "backlog")
					case operation.creates:
						require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
					default:
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					}
					if operation.name == "move" {
						member, memberErr := members.GetByProjectAndUser(ctx, f.project, user)
						require.NoError(t, memberErr)
						require.Equal(t, !scenario.refused && !scenario.inherited, member != nil, "project membership after move")
					}

					if operation.creates {
						var ids []uuid.UUID
						require.NoError(t, f.db.Select(&ids, `SELECT id FROM tasks WHERE project_id=$1 AND title=$2`, f.project, title))
						if scenario.refused {
							require.Empty(t, ids)
							return
						}
						require.Len(t, ids, 1)
						id = ids[0]
					}
					after, err := tasks.GetByID(ctx, id)
					require.NoError(t, err)
					require.NotNil(t, after)
					if scenario.refused {
						require.Equal(t, before.Version, after.Version)
						require.Equal(t, before.StatusID, after.StatusID)
						require.Equal(t, before.AssigneeType, after.AssigneeType)
						require.Equal(t, before.AssigneeID, after.AssigneeID)
						return
					}
					require.Equal(t, target, after.StatusID)
					require.Equal(t, &user, after.AssigneeID)
					require.Equal(t, domain.AssigneeTypeUser, after.AssigneeType)
					require.Equal(t, scenario.gated, after.HumanGate)
				})
			}
		})
	}
}
