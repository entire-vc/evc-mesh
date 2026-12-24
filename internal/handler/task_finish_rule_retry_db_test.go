package handler

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// requireCommentRuleService arms a blocking workspace rule «Agent must comment
// before done» with the given minimum length and returns a task service that
// evaluates it, plus the comment repository the rule reads.
func requireCommentRuleService(t *testing.T, f *finishSourceFixture, minLen int) (service.TaskService, *postgres.CommentRepo) {
	t.Helper()
	ctx := context.Background()
	var wsID uuid.UUID
	require.NoError(t, f.db.Get(&wsID, `SELECT workspace_id FROM projects WHERE id=$1`, f.project))
	rules := postgres.NewRuleRepo(f.db)
	require.NoError(t, rules.Create(ctx, &domain.Rule{
		ID: uuid.New(), WorkspaceID: wsID, Scope: domain.RuleScopeWorkspace,
		RuleType: "transition_gate.require_comment", Name: "Agent must comment before done",
		Config:              json.RawMessage(fmt.Sprintf(`{"min_comment_length": %d, "target_status_categories": ["done"]}`, minLen)),
		AppliesToActorTypes: pq.StringArray{"agent"}, AppliesToRoles: pq.StringArray{},
		Enforcement: domain.RuleEnforcementBlock, IsEnabled: true,
		CreatedBy: uuid.New(), CreatedByType: domain.ActorTypeUser,
	}))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM rules WHERE workspace_id=$1`, wsID) })

	comments := postgres.NewCommentRepo(f.db)
	ruleSvc := service.NewRuleService(rules, postgres.NewActivityLogRepo(f.db), service.WithRuleCommentRepo(comments))
	statuses := postgres.NewTaskStatusRepo(f.db)
	svc := service.NewTaskService(postgres.NewTaskRepo(f.db), statuses, nil, postgres.NewActivityLogRepo(f.db),
		service.WithProjectRepo(postgres.NewProjectRepo(f.db)), service.WithRuleService(ruleSvc))
	return svc, comments
}

// finishTaskRoute serves POST /finish as the given agent behind the
// idempotency middleware, the way the API mounts it.
func finishTaskRoute(f *finishSourceFixture, svc service.TaskService) *echo.Echo {
	h := NewTypedOutcomeCommandHandler(svc.(service.TypedOutcomeCommands), svc)
	agentAuth := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.SetRequest(c.Request().WithContext(actorctx.WithActor(c.Request().Context(), f.agent, domain.ActorTypeAgent)))
			mw.SetProjectAccess(c, openAccess)
			return next(c)
		}
	}
	e := echo.New()
	e.POST("/api/v1/tasks/:task_id/finish", h.FinishTask, agentAuth, mw.Idempotency(postgres.NewIdempotencyRepo(f.db), 16<<20))
	return e
}

// A recurring [Updates] card has no comment, link or artifact before its
// owner closes it. Under «Agent must comment before done» the closing comment
// finish_task writes in the same transaction is that comment: one call moves
// the card to done, with no add_comment first.
func TestFinishTaskHTTP_OneCallPassesRequireCommentRule_DB(t *testing.T) {
	f := finishSourceSetup(t)
	ctx := context.Background()
	svc, _ := requireCommentRuleService(t, f, 20)

	id := f.task(t)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM idempotency_keys WHERE path LIKE '%'||$1||'%'`, id.String()) })
	actor := actorctx.WithActor(ctx, f.agent, domain.ActorTypeAgent)
	session, request := uuid.New(), uuid.New()
	_, err := svc.CheckoutTask(actor, id, 30, nil, domain.CheckoutScope{SessionID: &session, RequestID: &request})
	require.NoError(t, err)

	var before int
	require.NoError(t, f.db.Get(&before, `SELECT count(*) FROM comments WHERE task_id=$1`, id))
	require.Zero(t, before, "fixture card must start without comments")

	e := finishTaskRoute(f, svc)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+id.String()+"/finish",
		strings.NewReader(`{"result_kind":"ops","evidence":"post_project_update published the daily update","to":"done"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(mw.HeaderIdempotencyKey, "one-call-"+id.String())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var category string
	require.NoError(t, f.db.Get(&category, `SELECT ts.category FROM tasks t JOIN task_statuses ts ON ts.id=t.status_id WHERE t.id=$1`, id))
	assert.Equal(t, string(domain.StatusCategoryDone), category)
	var bodies []string
	require.NoError(t, f.db.Select(&bodies, `SELECT body FROM comments WHERE task_id=$1`, id))
	require.Len(t, bodies, 1, "the closing comment is the only comment")
	assert.Contains(t, bodies[0], "post_project_update published the daily update")
}

// The rule measures the evidence the caller wrote, not the "**Result: …**"
// header the server puts in front of it: evidence shorter than
// min_comment_length is refused with 422 rule_violation, the card stays where
// it was and no comment is written.
func TestFinishTaskHTTP_ShortEvidenceRefusedByRequireCommentRule_DB(t *testing.T) {
	f := finishSourceSetup(t)
	ctx := context.Background()
	svc, _ := requireCommentRuleService(t, f, 20)

	id := f.task(t)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM idempotency_keys WHERE path LIKE '%'||$1||'%'`, id.String()) })
	actor := actorctx.WithActor(ctx, f.agent, domain.ActorTypeAgent)
	session, request := uuid.New(), uuid.New()
	_, err := svc.CheckoutTask(actor, id, 30, nil, domain.CheckoutScope{SessionID: &session, RequestID: &request})
	require.NoError(t, err)
	var categoryBefore string
	require.NoError(t, f.db.Get(&categoryBefore, `SELECT ts.category FROM tasks t JOIN task_statuses ts ON ts.id=t.status_id WHERE t.id=$1`, id))

	e := finishTaskRoute(f, svc)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+id.String()+"/finish",
		strings.NewReader(`{"result_kind":"ops","evidence":"ok","to":"done"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(mw.HeaderIdempotencyKey, "short-evidence-"+id.String())
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "rule_violation")

	var category string
	require.NoError(t, f.db.Get(&category, `SELECT ts.category FROM tasks t JOIN task_statuses ts ON ts.id=t.status_id WHERE t.id=$1`, id))
	assert.Equal(t, categoryBefore, category, "a refused close leaves the card where it was")
	var stored int
	require.NoError(t, f.db.Get(&stored, `SELECT count(*) FROM comments WHERE task_id=$1`, id))
	assert.Zero(t, stored, "a refused close writes no comment")
}

// Finish_task refused by «Agent must comment before done», the
// assignee comments, then repeats finish_task with the same arguments. The MCP
// derives the Idempotency-Key from the arguments, so the repeat carries the key
// of the refused call. The repeat must be checked against the comment that now
// exists (200), not get the stored 422 back. The rule asks for 200 characters,
// more than this call's evidence carries, so the closing comment alone does
// not satisfy it and the first call is refused.
func TestFinishTaskHTTP_RetryAfterCommentPassesRequireCommentRule_DB(t *testing.T) {
	f := finishSourceSetup(t)
	ctx := context.Background()
	svc, comments := requireCommentRuleService(t, f, 200)

	id := f.task(t)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM idempotency_keys WHERE path LIKE '%'||$1||'%'`, id.String()) })
	actor := actorctx.WithActor(ctx, f.agent, domain.ActorTypeAgent)
	session, request := uuid.New(), uuid.New()
	_, err := svc.CheckoutTask(actor, id, 30, nil, domain.CheckoutScope{SessionID: &session, RequestID: &request})
	require.NoError(t, err)

	e := finishTaskRoute(f, svc)
	body := `{"result_kind":"defect","evidence":"fixture finish behind the comment rule","to":"done"}`
	finish := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+id.String()+"/finish", strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set(mw.HeaderIdempotencyKey, key)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	// Positive control: without the comment the rule really refuses.
	refused := finish("mcp-derived-key")
	require.Equal(t, http.StatusUnprocessableEntity, refused.Code, refused.Body.String())
	require.Contains(t, refused.Body.String(), "rule_violation")

	require.NoError(t, comments.Create(ctx, &domain.Comment{
		ID: uuid.New(), TaskID: id, AuthorID: f.agent, AuthorType: domain.ActorTypeAgent,
		Body: strings.Repeat("Разбор сделан, действий не требуется, ссылки в закрывающем комментарии. ", 3), Metadata: json.RawMessage(`{}`),
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}))

	retry := finish("mcp-derived-key")
	assert.Empty(t, retry.Header().Get(mw.HeaderIdempotentReplayed), "the refusal must not be replayed")
	require.Equal(t, http.StatusOK, retry.Code, retry.Body.String())

	var category string
	require.NoError(t, f.db.Get(&category, `SELECT ts.category FROM tasks t JOIN task_statuses ts ON ts.id=t.status_id WHERE t.id=$1`, id))
	assert.Equal(t, string(domain.StatusCategoryDone), category)

	// The successful close is now the stored answer: a further repeat replays
	// it and writes nothing.
	again := finish("mcp-derived-key")
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	assert.Equal(t, "true", again.Header().Get(mw.HeaderIdempotentReplayed))
}

// The evidence submitted with finish_task is evaluated before it is atomically
// persisted. A refusal must leave both the card and its comment history alone.
func TestFinishTaskHTTP_StrictReviewUsesSubmittedEvidence_DB(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
		links          []string
		want           int
	}{
		{"links", "Checks passed; see attached proof", []string{"https://example.com/pipeline/42"}, http.StatusOK},
		{"inline", "Checks passed https://example.com/pipeline/42", nil, http.StatusOK},
		{"no_url", "Checks passed but no proof is linked", nil, http.StatusUnprocessableEntity},
		{"bare_scheme", "Checks passed https://", nil, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishSourceSetup(t)
			ctx := context.Background()
			rules := service.NewRulesService(nil, postgres.NewProjectRuleRepo(f.db), nil, nil, nil, nil, nil)
			require.NoError(t, rules.SetProjectWorkflowRules(ctx, f.project, domain.WorkflowRulesConfig{
				MidPipeline: &domain.MidPipelineConfig{ReviewEvidenceStrict: true},
			}))
			svc := service.NewTaskService(postgres.NewTaskRepo(f.db), postgres.NewTaskStatusRepo(f.db), nil, postgres.NewActivityLogRepo(f.db),
				service.WithProjectRepo(postgres.NewProjectRepo(f.db)), service.WithCommentRepoTask(postgres.NewCommentRepo(f.db)),
				service.WithVCSLinkRepoTask(postgres.NewVCSLinkRepo(f.db)), service.WithRulesConfigService(rules))
			id := f.task(t)
			t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM idempotency_keys WHERE path LIKE '%'||$1||'%'`, id.String()) })
			body, err := json.Marshal(map[string]any{"result_kind": "research", "to": "review", "evidence": tc.evidence, "evidence_links": tc.links})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+id.String()+"/finish", strings.NewReader(string(body)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			req.Header.Set(mw.HeaderIdempotencyKey, "strict-"+id.String())
			rec := httptest.NewRecorder()
			finishTaskRoute(f, svc).ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			fresh, err := svc.GetByID(ctx, id)
			require.NoError(t, err)
			status, err := postgres.NewTaskStatusRepo(f.db).GetByID(ctx, fresh.StatusID)
			require.NoError(t, err)
			var bodies []string
			require.NoError(t, f.db.Select(&bodies, `SELECT body FROM comments WHERE task_id=$1`, id))
			if tc.want == http.StatusOK {
				require.Equal(t, domain.StatusCategoryReview, status.Category)
				require.Len(t, bodies, 1)
				require.Contains(t, bodies[0], tc.evidence)
				if len(tc.links) > 0 {
					require.Contains(t, bodies[0], tc.links[0])
				}
			} else {
				require.Equal(t, domain.StatusCategoryTodo, status.Category)
				require.Empty(t, bodies)
				require.Contains(t, rec.Body.String(), "review_evidence_required")
			}
		})
	}
}
