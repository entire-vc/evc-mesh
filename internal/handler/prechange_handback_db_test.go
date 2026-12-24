package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func TestPrechangeHandback_HTTP_DB(t *testing.T) {
	const testPrechangeCommitURL = "https://git.example.com/ops/commit/"
	t.Setenv("MESH_PRECHANGE_COMMIT_BASE_URL", testPrechangeCommitURL)
	db := observerHTTPTestDB(t)
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement, args...)
		require.NoError(t, err)
	}
	workspaces := postgres.NewWorkspaceRepo(db)
	projects := postgres.NewProjectRepo(db)
	members := postgres.NewProjectMemberRepo(db)
	statusRepo := postgres.NewTaskStatusRepo(db)
	agentRepo := postgres.NewAgentRepo(db)
	activity := postgres.NewActivityLogRepo(db)
	ws := &domain.Workspace{ID: uuid.New(), Name: "handback", Slug: "handback", OwnerID: uuid.New()}
	require.NoError(t, workspaces.Create(ctx, ws))
	project := &domain.Project{ID: uuid.New(), WorkspaceID: ws.ID, Name: "handback", Slug: "handback", DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, projects.Create(ctx, project))
	agents := service.NewAgentService(agentRepo, activity, workspaces, postgres.NewUserRepo(db))
	agents.(service.AgentServiceConfigurable).SetAgentWorkspaceGrantRepo(postgres.NewAgentWorkspaceGrantRepo(db))
	reviewer, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: ws.ID, Name: "reviewer", AgentType: "custom"})
	require.NoError(t, err)
	defaultReviewer, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: ws.ID, Name: "default-reviewer", AgentType: "custom"})
	require.NoError(t, err)
	owner, err := agents.Register(ctx, service.RegisterAgentInput{WorkspaceID: ws.ID, Name: "owner", AgentType: "custom"})
	require.NoError(t, err)
	for _, id := range []uuid.UUID{reviewer.Agent.ID, defaultReviewer.Agent.ID, owner.Agent.ID} {
		require.NoError(t, members.Create(ctx, &domain.ProjectMember{ID: uuid.New(), ProjectID: project.ID,
			AgentID: &id, Role: domain.RoleMember, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	}
	todo := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Name: "Todo", Slug: "todo", Color: "#112233", Category: domain.StatusCategoryTodo, IsDefault: true}
	review := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Name: "Review", Slug: "review", Color: "#223344", Category: domain.StatusCategoryReview}
	require.NoError(t, statusRepo.Create(ctx, todo))
	require.NoError(t, statusRepo.Create(ctx, review))
	taskRepo := postgres.NewTaskRepo(db)
	taskService := service.NewTaskService(taskRepo, statusRepo, postgres.NewTaskDependencyRepo(db), activity,
		service.WithProjectRepo(projects), service.WithTaskAgentRepo(agentRepo), service.WithProjectMemberRepoTask(members),
		service.WithEventBusService(service.NewEventBusService(postgres.NewEventBusMessageRepo(db), nil)))
	h := NewPrechangeHandbackHandler(service.NewPrechangeHandbackService(postgres.NewTurnCommandRepo(db), service.TurnHooksFor(taskService)), taskService)
	e := echo.New()
	e.HTTPErrorHandler = NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(mw.DualAuth(nil, agents, nil), mw.AgentReadOnlyGuard(), mw.WorkspaceRLS(db, projects),
		mw.RequireWorkspaceMemberScoped(db), mw.RequireTaskProjectMember(db))
	const route = "/tasks/:task_id/transitions/prechange-handback"
	wsAccess := mw.RequireWorkspaceMember(db)
	api.GET(route, h.Inspect, wsAccess)
	api.POST(route, h.Commit, wsAccess, mw.RequirePermission(mw.PermUpdateTask, postgres.NewWorkspaceMemberRepo(db)))

	task := &domain.Task{ID: uuid.New(), ProjectID: project.ID, StatusID: review.ID, Title: "Signed PRE-CHANGE",
		AssigneeID: &reviewer.Agent.ID, AssigneeType: domain.AssigneeTypeAgent, Priority: domain.PriorityMedium,
		CreatedBy: owner.Agent.ID, CreatedByType: domain.ActorTypeAgent}
	require.NoError(t, taskRepo.Create(ctx, task, nil))
	// A typed handoff can select a PRE-CHANGE reviewer while the task still
	// records the default reviewer.
	exec(`UPDATE tasks SET reviewer_id=$2,reviewer_type='agent',pre_review_assignee_id=$3,pre_review_assignee_type='agent' WHERE id=$1`,
		task.ID, defaultReviewer.Agent.ID, owner.Agent.ID)
	head, verdict, link := strings.Repeat("a", 40), uuid.New(), uuid.New()
	proof := attachPrechangeTestArtifact(t, db, task.ID, owner.Agent.ID, prechangeTestObjects{}, "{}")
	active, err := taskRepo.ReplacePrechangeRoute(ctx, task.ID, ws.ID, prechangeTestRoute(proof, owner.Agent.ID, reviewer.Agent.ID))
	require.NoError(t, err)
	exec(`INSERT INTO comments (id,task_id,author_id,author_type,body,created_at,updated_at)
		VALUES ($1,$2,$3,'agent',$4,now()-interval '3 hours',now()-interval '3 hours')`,
		verdict, task.ID, reviewer.Agent.ID, "Handed over to owner.\n\n**Verify: SHIP@"+strings.ToUpper(head)+"**")
	exec(`INSERT INTO activity_log (id,workspace_id,entity_type,entity_id,action,actor_id,actor_type,changes,created_at) VALUES
		(gen_random_uuid(),$1,'task',$2,'task.assigned',$3,'agent',
		 jsonb_build_object('source','typed-outcome','outcome','handoff','assignee_id',$4::uuid),now()-interval '2 hours'),
		(gen_random_uuid(),$1,'task',$2,'task.assigned',$4,'agent',
		 jsonb_build_object('source','typed-outcome','outcome','handoff','assignee_id',$3::uuid),now()-interval '1 hour')`,
		ws.ID, task.ID, reviewer.Agent.ID, owner.Agent.ID)
	exec(`INSERT INTO vcs_links (id,task_id,provider,link_type,external_id,url,metadata)
		VALUES ($1,$2,'gitlab','commit',$3::text,$4,jsonb_build_object('ship_sha',$3::text,'ship_set',
		jsonb_build_object('by_id',$5::uuid,'by_type','agent')))`,
		link, task.ID, head, testPrechangeCommitURL+head, reviewer.Agent.ID)

	path := "/api/v1" + strings.Replace(route, ":task_id", task.ID.String(), 1)
	request := func(key, method, query, raw string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path+query, strings.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Agent-Key", key)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	marshal := func(value any) string {
		t.Helper()
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		return string(raw)
	}
	candidate := func() domain.PrechangeHandbackCandidate {
		t.Helper()
		rec := request(reviewer.APIKey, http.MethodGet, "", "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var got struct {
			State string `json:"state"`
			domain.PrechangeHandbackCandidate
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, "eligible", got.State)
		require.Equal(t, reviewer.Agent.ID, got.ReviewerID)
		require.Equal(t, owner.Agent.ID, got.OwnerID)
		require.Equal(t, domain.PrechangeHandbackEvidence{HeadSHA: head, VCSLinkID: link, VerdictCommentID: verdict}, got.PrechangeHandbackEvidence)
		return got.PrechangeHandbackCandidate
	}
	type taskState struct {
		Assignee   uuid.UUID `db:"assignee_id"`
		Reviewer   uuid.UUID `db:"reviewer_id"`
		Status     uuid.UUID `db:"status_id"`
		Version    int64     `db:"version"`
		Outcomes   int       `db:"outcomes"`
		Comments   int       `db:"comments"`
		Activities int       `db:"activities"`
		Receipts   int       `db:"receipts"`
		Events     int       `db:"events"`
	}
	state := func() taskState {
		t.Helper()
		var got taskState
		require.NoError(t, db.GetContext(ctx, &got, `SELECT assignee_id,reviewer_id,status_id,version,
			(SELECT count(*) FROM turn_outcomes WHERE task_id=t.id) AS outcomes,
			(SELECT count(*) FROM comments WHERE task_id=t.id) AS comments,
			(SELECT count(*) FROM activity_log WHERE entity_type='task' AND entity_id=t.id) AS activities,
			(SELECT count(*) FROM prechange_handback_receipts WHERE task_id=t.id) AS receipts,
			(SELECT count(*) FROM event_bus_messages WHERE task_id=t.id) AS events FROM tasks t WHERE id=$1`, task.ID))
		return got
	}
	before := state()
	requirePrechangeStored(t, taskRepo, task.ID, ws.ID, []uuid.UUID{active.ID}, []string{"active"}, "")
	require.Equal(t, defaultReviewer.Agent.ID, before.Reviewer)
	input := candidate().PrechangeHandbackRequest
	body := marshal(input)
	require.Equal(t, before, state(), "candidate read does not write")
	t.Run("stale reviewer", func(t *testing.T) {
		get := request(defaultReviewer.APIKey, http.MethodGet, "", "")
		require.Equal(t, http.StatusForbidden, get.Code, get.Body.String())
		post := request(defaultReviewer.APIKey, http.MethodPost, "", body)
		require.Equal(t, http.StatusForbidden, post.Code, post.Body.String())
		require.Equal(t, before, state())
	})
	badLink, badHead := input, input
	badLink.VCSLinkID = uuid.New()
	badHead.HeadSHA = strings.Repeat("b", 40)
	for _, test := range []struct {
		name, key, body string
		want            int
	}{
		{"caller", owner.APIKey, body, http.StatusForbidden},
		{"substituted link", reviewer.APIKey, marshal(badLink), http.StatusConflict},
		{"new head", reviewer.APIKey, marshal(badHead), http.StatusConflict},
		{"unknown field", reviewer.APIKey, strings.TrimSuffix(body, "}") + `,"owner_id":"` + owner.Agent.ID.String() + `"}`, http.StatusBadRequest},
		{"duplicate field", reviewer.APIKey, strings.TrimSuffix(body, "}") + `,"head_sha":"` + head + `"}`, http.StatusBadRequest},
		{"partial snapshot", reviewer.APIKey, `{"task_version":1}`, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := request(test.key, http.MethodPost, "", test.body)
			require.Equal(t, test.want, rec.Code, rec.Body.String())
			require.Equal(t, before, state())
		})
	}
	for _, test := range []struct{ name, set, reset string }{
		{"human gate", "human_gate=true", "human_gate=false"},
		{"checkout", "checked_out_by=assignee_id,checkout_token=gen_random_uuid(),checkout_acquired_at=now(),checkout_expires=now()+interval '1 hour'", "checked_out_by=NULL,checkout_token=NULL,checkout_acquired_at=NULL,checkout_expires=NULL"},
		{"pin", "assigned_by='human'", "assigned_by='system'"},
		{"hold label", "labels=ARRAY['hold']", "labels=ARRAY[]::text[]"},
		{"supervised", "delegation_level='supervised'", "delegation_level='auto'"},
		{"scheduled launch", "start_after=now()+interval '1 hour',start_after_origin='human_explicit'", "start_after=NULL,start_after_origin=NULL"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := candidate()
			exec(`UPDATE tasks SET `+test.set+` WHERE id=$1`, task.ID)
			blockedState := state()
			rec := request(reviewer.APIKey, http.MethodPost, "", marshal(input.PrechangeHandbackRequest))
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			get := request(reviewer.APIKey, http.MethodGet, "", "")
			require.Equal(t, http.StatusConflict, get.Code, get.Body.String())
			require.Equal(t, blockedState, state())
			exec(`UPDATE tasks SET `+test.reset+` WHERE id=$1`, task.ID)
		})
	}

	before = state()
	input = candidate().PrechangeHandbackRequest
	body = marshal(input)
	results := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			results <- request(reviewer.APIKey, http.MethodPost, "", body)
		}()
	}
	close(start)
	first, concurrent := <-results, <-results
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Equal(t, http.StatusOK, concurrent.Code, concurrent.Body.String())
	require.Equal(t, first.Body.String(), concurrent.Body.String())
	replay := request(reviewer.APIKey, http.MethodPost, "", body)
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, first.Body.String(), replay.Body.String())
	var receipt domain.PrechangeHandbackReceipt
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &receipt))
	require.NotEqual(t, uuid.Nil, receipt.ReceiptID)
	require.NotEqual(t, uuid.Nil, receipt.OutcomeID)
	require.Equal(t, owner.Agent.ID, receipt.OwnerID)
	require.Equal(t, input.PrechangeHandbackEvidence, receipt.PrechangeHandbackEvidence)
	before.Version += 2
	before.Status = todo.ID
	before.Assignee = owner.Agent.ID
	before.Outcomes++
	before.Comments++
	before.Activities++
	before.Receipts++
	before.Events++
	require.Equal(t, before, state())
	require.Equal(t, before.Version, receipt.TaskVersion)
	requirePrechangeStored(t, taskRepo, task.ID, ws.ID, []uuid.UUID{active.ID}, []string{"signed"}, "prechange_handback")
	var verified bool
	require.NoError(t, db.GetContext(ctx, &verified, `SELECT EXISTS (SELECT 1 FROM turn_outcomes o
		JOIN activity_log a ON a.id=o.id JOIN comments c ON c.task_id=o.task_id
		WHERE o.id=$1 AND o.task_id=$2 AND o.kind='handoff' AND a.action='task.assigned'
		AND o.agent_id=$3 AND a.actor_id=$3 AND c.author_id=$3 AND c.metadata #>> '{typed_outcome,kind}'='handoff' AND c.metadata #>> '{typed_outcome,outcome_id}'=o.id::text
		AND a.changes->>'assignee_id'=$4)`, receipt.OutcomeID, task.ID, reviewer.Agent.ID, owner.Agent.ID.String()))
	require.True(t, verified)
	query := "?" + url.Values{"head_sha": {head}, "vcs_link_id": {link.String()}, "verdict_comment_id": {verdict.String()}}.Encode()
	read := request(reviewer.APIKey, http.MethodGet, query, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	var completed struct {
		State string `json:"state"`
		domain.PrechangeHandbackReceipt
	}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &completed))
	require.Equal(t, "completed", completed.State)
	require.Equal(t, receipt, completed.PrechangeHandbackReceipt)
	wrongCaller := request(owner.APIKey, http.MethodGet, query, "")
	require.Equal(t, http.StatusForbidden, wrongCaller.Code, wrongCaller.Body.String())
	input.TaskVersion++
	altered := request(reviewer.APIKey, http.MethodPost, "", marshal(input))
	require.Equal(t, http.StatusConflict, altered.Code, altered.Body.String())
	require.Equal(t, before, state())
}
