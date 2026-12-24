package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

type prechangeTestObjects map[string]string

func (s prechangeTestObjects) Download(_ context.Context, key string) (io.ReadCloser, error) {
	raw, ok := s[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(strings.NewReader(raw)), nil
}

func attachPrechangeTestArtifact(t *testing.T, db *sqlx.DB, task, author uuid.UUID, objects prechangeTestObjects, body string) domain.PrechangeProof {
	t.Helper()
	id := uuid.New()
	sum := sha256.Sum256([]byte(body))
	checksum := hex.EncodeToString(sum[:])
	objects[id.String()] = body
	require.NoError(t, postgres.NewArtifactRepo(db).Create(t.Context(), &domain.Artifact{
		ID: id, TaskID: task, Name: "prechange.json", ArtifactType: domain.ArtifactTypeFile,
		MimeType: "application/json", StorageKey: id.String(), SizeBytes: int64(len(body)),
		ChecksumSHA256: checksum, Metadata: json.RawMessage("{}"), UploadedBy: author, UploadedByType: domain.UploaderTypeAgent,
	}))
	return domain.PrechangeProof{
		ArtifactID: id, ArtifactSHA256: checksum, Repo: "entire-vc/mesh", HeadSHA: strings.Repeat("a", 40),
		ProvenanceRevision: strings.Repeat("b", 64),
	}
}

func prechangeTestRoute(proof domain.PrechangeProof, author, reviewer uuid.UUID) domain.PrechangeRouteInput {
	return domain.PrechangeRouteInput{
		PrechangeProof: proof, Version: 2, AuthorID: author, ReviewerID: reviewer, AuthorLane: "developer",
		ReviewerLane: "review", ProfileID: "preferred", AccountRef: "review-account", Harness: "codex",
		ExecKind: "headless", Provider: "openai", Family: "gpt", BindingFingerprint: strings.Repeat("c", 64),
		PrechangeDigest: strings.Repeat("d", 64), Metadata: json.RawMessage(`{"artifact_only":true}`),
	}
}

func prechangeTestEvidence(t *testing.T, proof domain.PrechangeProof, task, project uuid.UUID, version any) string {
	t.Helper()
	raw, err := json.Marshal(struct {
		domain.PrechangeReviewContract
		Version any `json:"version,omitempty"`
	}{domain.PrechangeReviewContract{PrechangeProof: proof, SourceTaskID: task, ProjectID: project}, version})
	require.NoError(t, err)
	return "Unreviewed-delivery: exact PRE-CHANGE artifact\nPrechange-ops-review: " + string(raw)
}

func prechangeTestWorkspace(t *testing.T, f *finishSourceFixture) uuid.UUID {
	t.Helper()
	var workspace uuid.UUID
	require.NoError(t, f.db.Get(&workspace, `SELECT workspace_id FROM projects WHERE id=$1`, f.project))
	return workspace
}

func requirePrechangeStored(t *testing.T, repo *postgres.TaskRepo, task, workspace uuid.UUID, ids []uuid.UUID, states []string, reasons ...string) {
	t.Helper()
	routes, err := repo.PrechangeRoutes(t.Context(), task, workspace, true)
	require.NoError(t, err)
	require.Len(t, routes, len(ids))
	for i, route := range routes {
		require.Equal(t, ids[i], route.ID)
		require.Equal(t, states[i], route.State)
		if reasons[i] == "" {
			require.Nil(t, route.ClosedAt)
			require.Nil(t, route.ClosedReason)
		} else {
			require.NotNil(t, route.ClosedAt)
			require.Equal(t, &reasons[i], route.ClosedReason)
		}
	}
}

func TestPrechangeRouteHTTPAndTerminalMoves_DB(t *testing.T) {
	f := finishSourceSetup(t)
	task, workspace := f.task(t), prechangeTestWorkspace(t, f)
	repo := postgres.NewTaskRepo(f.db)
	handler := NewPrechangeRouteHandler(repo, f.svc)
	e := echo.New()
	const path = "/api/v1/tasks/:task_id/prechange-route"
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(mw.ContextKeyWorkspaceID, workspace)
			return next(c)
		}
	})
	e.GET(path, handler.Get)
	e.PUT(path, handler.Put)
	e.POST(path+"/transition", handler.Transition)
	request := func(method, suffix string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, "/api/v1/tasks/"+task.String()+"/prechange-route"+suffix, strings.NewReader(string(raw)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		res := httptest.NewRecorder()
		e.ServeHTTP(res, req)
		return res
	}
	decode := func(response *httptest.ResponseRecorder) domain.PrechangeRoute {
		t.Helper()
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var got domain.PrechangeRoute
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
		return got
	}
	require.Equal(t, http.StatusNotFound, request(http.MethodGet, "", nil).Code)
	proof := attachPrechangeTestArtifact(t, f.db, task, f.agent, prechangeTestObjects{}, "{}")
	input := prechangeTestRoute(proof, f.agent, uuid.New())
	first := decode(request(http.MethodPut, "", input))
	require.Equal(t, "active", first.State)
	require.Equal(t, first, decode(request(http.MethodGet, "", nil)))
	input.HeadSHA = strings.Repeat("e", 40)
	second := decode(request(http.MethodPut, "", input))
	require.NotEqual(t, first.ID, second.ID)
	res := request(http.MethodGet, "?include_history=true", nil)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var history struct {
		domain.PrechangeRoute
		History []domain.PrechangeRoute `json:"history"`
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &history))
	require.Equal(t, second, history.PrechangeRoute)
	require.Len(t, history.History, 2)
	require.Equal(t, first.ID, history.History[1].ID)
	require.Equal(t, "superseded", history.History[1].State)

	_, err := f.db.Exec(`UPDATE task_prechange_routes SET state='active', closed_reason=NULL, closed_at=NULL WHERE id=$1`, first.ID)
	var pg *pq.Error
	require.ErrorAs(t, err, &pg)
	require.Equal(t, "23505", string(pg.Code))
	requirePrechangeStored(t, repo, task, workspace, []uuid.UUID{second.ID, first.ID}, []string{"active", "superseded"}, "", "replaced")

	res = request(http.MethodPost, "/transition", map[string]any{"route_id": first.ID, "state": "closed", "reason": "stale decision"})
	require.Equal(t, http.StatusConflict, res.Code, res.Body.String())
	res = request(http.MethodPost, "/transition", map[string]any{"route_id": second.ID, "state": "closed", "reason": "operator closed"})
	require.Equal(t, second.ID, decode(res).ID)
	require.Equal(t, "closed", decode(request(http.MethodGet, "", nil)).State)
	requirePrechangeStored(t, repo, task, workspace, []uuid.UUID{second.ID, first.ID}, []string{"closed", "superseded"}, "operator closed", "replaced")

	var done uuid.UUID
	require.NoError(t, f.db.Get(&done, `SELECT id FROM task_statuses WHERE project_id=$1 AND category='done'`, f.project))
	cancelled := uuid.New()
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(t.Context(), &domain.TaskStatus{
		ID: cancelled, ProjectID: f.project, Name: "Cancelled", Slug: "cancelled", Category: domain.StatusCategoryCancelled, Color: "#111111",
	}))
	for name, status := range map[string]uuid.UUID{"done": done, "cancelled": cancelled} {
		t.Run(name, func(t *testing.T) {
			id := f.task(t)
			proof := attachPrechangeTestArtifact(t, f.db, id, f.agent, prechangeTestObjects{}, "{}")
			active, err := repo.ReplacePrechangeRoute(t.Context(), id, workspace, prechangeTestRoute(proof, f.agent, uuid.New()))
			require.NoError(t, err)
			ctx := actorctx.WithActor(t.Context(), uuid.Nil, domain.ActorTypeSystem)
			require.NoError(t, f.svc.MoveTask(ctx, id, service.MoveTaskInput{StatusID: &status}))
			requirePrechangeStored(t, repo, id, workspace, []uuid.UUID{active.ID}, []string{"closed"}, "task_"+name)
		})
	}
}

func TestFinishTaskPrechangeContractHTTP_DB(t *testing.T) {
	f := finishSourceSetup(t)
	task, workspace := f.task(t), prechangeTestWorkspace(t, f)
	repo := postgres.NewTaskRepo(f.db)
	objects := prechangeTestObjects{}
	repo.SetPrechangeArtifactStorage(objects)
	svc := service.NewTaskService(repo, postgres.NewTaskStatusRepo(f.db), nil, postgres.NewActivityLogRepo(f.db),
		service.WithProjectRepo(postgres.NewProjectRepo(f.db)))
	session, request := uuid.New(), uuid.New()
	actor := actorctx.WithActor(t.Context(), f.agent, domain.ActorTypeAgent)
	_, err := svc.CheckoutTask(actor, task, 30, nil, domain.CheckoutScope{SessionID: &session, RequestID: &request})
	require.NoError(t, err)
	valid := attachPrechangeTestArtifact(t, f.db, task, f.agent, objects, "{}")
	headless := attachPrechangeTestArtifact(t, f.db, task, f.agent, objects, `{"requires_mesh_artifact":true}`)
	foreign := attachPrechangeTestArtifact(t, f.db, f.task(t), f.agent, objects, "{}")
	oversized := attachPrechangeTestArtifact(t, f.db, task, f.agent, objects, "{}")
	_, err = f.db.Exec(`UPDATE artifacts SET size_bytes=$2 WHERE id=$1`, oversized.ArtifactID, 33<<20)
	require.NoError(t, err)
	broken := valid
	broken.ArtifactSHA256 = strings.Repeat("f", 64)
	demand := valid
	demand.RequiresMeshArtifact = true
	active, err := repo.ReplacePrechangeRoute(t.Context(), task, workspace, prechangeTestRoute(valid, f.agent, uuid.New()))
	require.NoError(t, err)
	e := finishTaskRoute(f, svc)
	post := func(evidence string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"result_kind": "change", "evidence": evidence, "to": "review"})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.String()+"/finish", strings.NewReader(string(raw)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		res := httptest.NewRecorder()
		e.ServeHTTP(res, req)
		return res
	}
	state := func() string {
		t.Helper()
		var result string
		require.NoError(t, f.db.Get(&result, `SELECT jsonb_build_array(t.version,t.status_id,t.checked_out_by,
			(SELECT count(*) FROM comments WHERE task_id=t.id),(SELECT count(*) FROM turn_outcomes WHERE task_id=t.id),
			(SELECT count(*) FROM activity_log WHERE entity_id=t.id))::text FROM tasks t WHERE t.id=$1`, task))
		return result
	}
	evidence := func(proof domain.PrechangeProof, version any) string {
		return prechangeTestEvidence(t, proof, task, f.project, version)
	}
	for _, tc := range []struct{ name, evidence, code string }{
		{"marker only", "Unreviewed-delivery: exact PRE-CHANGE artifact", domain.CodePrechangeV2Required},
		{"v1", evidence(valid, 1), domain.CodePrechangeV2Required},
		{"missing version", evidence(valid, nil), domain.CodePrechangeV2Required},
		{"string version", evidence(valid, "2"), domain.CodePrechangeV2Required},
		{"duplicate version", strings.Replace(evidence(valid, 2), `"version":2`, `"version":1,"version":2`, 1), domain.CodePrechangeV2Required},
		{"foreign artifact", evidence(foreign, 2), domain.CodePrechangeProofInvalid},
		{"checksum mismatch", evidence(broken, 2), domain.CodePrechangeProofInvalid},
		{"oversized manifest", evidence(oversized, 2), domain.CodePrechangeProofInvalid},
		{"foreign task", prechangeTestEvidence(t, valid, uuid.New(), f.project, 2), domain.CodePrechangeProofInvalid},
		{"contract requires headless", evidence(demand, 2), domain.CodeArtifactHeadlessUnavailable},
		{"manifest requires headless", evidence(headless, 2), domain.CodeArtifactHeadlessUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := state()
			res := post(tc.evidence)
			require.Equal(t, http.StatusUnprocessableEntity, res.Code, res.Body.String())
			var refusal struct {
				ErrorCode string `json:"error_code"`
			}
			require.NoError(t, json.Unmarshal(res.Body.Bytes(), &refusal))
			require.Equal(t, tc.code, refusal.ErrorCode)
			require.Equal(t, original, state())
			requirePrechangeStored(t, repo, task, workspace, []uuid.UUID{active.ID}, []string{"active"}, "")
		})
	}
	valid.HeadSHA = strings.Repeat("e", 40)
	res := post(evidence(valid, 2))
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var category string
	var written bool
	require.NoError(t, f.db.Get(&category, `SELECT s.category FROM tasks t JOIN task_statuses s ON s.id=t.status_id WHERE t.id=$1`, task))
	require.Equal(t, "review", category)
	require.NoError(t, f.db.Get(&written, `SELECT EXISTS (SELECT 1 FROM comments WHERE task_id=$1 AND body LIKE '%Prechange-ops-review:%')
		AND EXISTS (SELECT 1 FROM turn_outcomes WHERE task_id=$1 AND kind='review')`, task))
	require.True(t, written)
	requirePrechangeStored(t, repo, task, workspace, []uuid.UUID{active.ID}, []string{"superseded"}, "new_prechange_evidence")
}

func TestHandOffSupersedesPrechangeRoute_DB(t *testing.T) {
	f := finishSourceSetup(t)
	task, workspace := f.task(t), prechangeTestWorkspace(t, f)
	reviewer := uuid.New()
	_, err := f.db.Exec(`INSERT INTO agents(id,workspace_id,name,slug,api_key_hash,api_key_prefix)
		VALUES($1,$2,'prechange reviewer',$3,'fixture-hash','test')`, reviewer, workspace, reviewer.String())
	require.NoError(t, err)
	session, request := uuid.New(), uuid.New()
	ctx := actorctx.WithActor(t.Context(), f.agent, domain.ActorTypeAgent)
	_, err = f.svc.CheckoutTask(ctx, task, 30, nil, domain.CheckoutScope{SessionID: &session, RequestID: &request})
	require.NoError(t, err)
	objects := prechangeTestObjects{}
	proof := attachPrechangeTestArtifact(t, f.db, task, f.agent, objects, "{}")
	repo := postgres.NewTaskRepo(f.db)
	active, err := repo.ReplacePrechangeRoute(t.Context(), task, workspace, prechangeTestRoute(proof, f.agent, reviewer))
	require.NoError(t, err)
	next := attachPrechangeTestArtifact(t, f.db, task, f.agent, objects, `{"changes":true}`)
	body := prechangeTestEvidence(t, next, task, f.project, 2)
	command := &domain.TurnCommand{
		TaskID: task, AgentID: f.agent, Kind: domain.TurnOutcomeHandoff, HandoffTo: &reviewer, Note: body, CommentBody: body,
	}
	commands := postgres.NewTurnCommandRepo(f.db)
	missing := uuid.New()
	command.HandoffTo = &missing
	_, err = commands.CommitTurn(ctx, command)
	require.Error(t, err)
	requirePrechangeStored(t, repo, task, workspace, []uuid.UUID{active.ID}, []string{"active"}, "")
	command.HandoffTo = &reviewer
	result, err := commands.CommitTurn(ctx, command)
	require.NoError(t, err)
	require.Equal(t, &reviewer, result.Task.AssigneeID)
	var assignee uuid.UUID
	require.NoError(t, f.db.Get(&assignee, `SELECT assignee_id FROM tasks WHERE id=$1`, task))
	require.Equal(t, reviewer, assignee)
	requirePrechangeStored(t, repo, task, workspace, []uuid.UUID{active.ID}, []string{"superseded"}, "new_prechange_evidence")
}
