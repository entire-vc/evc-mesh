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
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// Every request authenticates a real native key and traverses the production
// workspace/project guards. Authorities and storage exist only in this test DB.
type sharedHTTPFixture struct {
	db                                   *sqlx.DB
	ws, source, receiver, project        uuid.UUID
	publisher, consumer, owner, stranger *service.RegisterAgentOutput
	agents                               service.AgentService
}

func newSharedHTTPFixture(t *testing.T) *sharedHTTPFixture {
	t.Helper()
	db := observerHTTPTestDB(t)
	workspaces := postgres.NewWorkspaceRepo(db)
	ws := &domain.Workspace{ID: uuid.New(), Name: "synthetic shared HTTP", Slug: "shared-" + uuid.NewString()[:8], OwnerID: uuid.New()}
	require.NoError(t, workspaces.Create(t.Context(), ws))
	agents := service.NewAgentService(postgres.NewAgentRepo(db), postgres.NewActivityLogRepo(db), workspaces, postgres.NewUserRepo(db))
	agents.(service.AgentServiceConfigurable).SetAgentWorkspaceGrantRepo(postgres.NewAgentWorkspaceGrantRepo(db))
	register := func(name string) *service.RegisterAgentOutput {
		a, err := agents.Register(t.Context(), service.RegisterAgentInput{WorkspaceID: ws.ID, Name: name, AgentType: "custom"})
		require.NoError(t, err)
		return a
	}
	f := &sharedHTTPFixture{db: db, ws: ws.ID, agents: agents, publisher: register("publisher"), consumer: register("receiver"), owner: register("owner"), stranger: register("stranger")}
	project := func(name string, actor uuid.UUID) (uuid.UUID, uuid.UUID) {
		p := &domain.Project{ID: uuid.New(), WorkspaceID: ws.ID, Name: name, Slug: name, DefaultAssigneeType: domain.DefaultAssigneeNone}
		require.NoError(t, postgres.NewProjectRepo(db).Create(t.Context(), p))
		s := &domain.TaskStatus{ID: uuid.New(), ProjectID: p.ID, Name: "Open", Slug: "open", Color: "#000000", Category: domain.StatusCategoryInProgress, IsDefault: true}
		require.NoError(t, postgres.NewTaskStatusRepo(db).Create(t.Context(), s))
		require.NoError(t, postgres.NewProjectMemberRepo(db).Create(t.Context(), &domain.ProjectMember{ID: uuid.New(), ProjectID: p.ID, AgentID: &actor, Role: domain.RoleMember, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
		task := &domain.Task{ID: uuid.New(), ProjectID: p.ID, StatusID: s.ID, Title: name, AssigneeID: &actor, AssigneeType: domain.AssigneeTypeAgent, Priority: domain.PriorityMedium, CreatedBy: actor, CreatedByType: domain.ActorTypeAgent}
		require.NoError(t, postgres.NewTaskRepo(db).Create(t.Context(), task, nil))
		return p.ID, task.ID
	}
	f.project, f.source = project("source", f.publisher.Agent.ID)
	_, f.receiver = project("receiver", f.consumer.Agent.ID)
	_, err := db.Exec(`UPDATE tasks SET checkout_generation=7,checked_out_by=$2,checkout_expires=now()+interval '1 hour',checkout_token=gen_random_uuid(),checkout_acquired_at=now() WHERE id=$1`, f.receiver, f.consumer.Agent.ID)
	require.NoError(t, err)
	return f
}

func (f *sharedHTTPFixture) server(capability, exposure bool) *echo.Echo {
	e := echo.New()
	e.HTTPErrorHandler = NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	api := e.Group("/api/v1")
	api.Use(mw.DualAuth(nil, f.agents, nil))
	// Substitute only authentication-boundary principals, after a real native
	// key authenticated. DB, middleware authorization and repositories stay real.
	api.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			switch c.Request().Header.Get("X-Test-Principal") {
			case "viewer":
				c.Set(mw.ContextKeyWorkspaceRole, domain.RoleViewer)
			case "oauth":
				c.Set(mw.ContextKeyOAuthConnectorUserID, uuid.New())
			case "extension":
				c.Set(mw.ContextKeyAuthType, mw.AuthTypeExtension)
			case "chat":
				c.Set(mw.ContextKeyChatSession, &service.ChatSessionPrincipal{})
			case "pat":
				c.Set(mw.ContextKeyUserPAT, &domain.UserAPIToken{})
			case "workspace":
				c.Set(mw.ContextKeyAgentAuthWorkspaceID, uuid.New())
			case "reader":
				c.Set(mw.ContextKeyReaderProjectID, f.project)
			}
			return next(c)
		}
	})
	api.Use(mw.AgentReadOnlyGuard())
	api.Use(mw.ProjectReaderGuard(func(ctx context.Context, c echo.Context) ([]uuid.UUID, bool, error) {
		return mw.RequestProjects(ctx, f.db, c)
	}))
	api.Use(mw.WorkspaceRLS(f.db, postgres.NewProjectRepo(f.db)))
	api.Use(mw.RequireWorkspaceMemberScoped(f.db))
	api.Use(mw.RequireTaskProjectMember(f.db))
	rbac := mw.RequirePermission(mw.PermUpdateTask, postgres.NewWorkspaceMemberRepo(f.db))
	shared := NewSharedResultHandler(postgres.NewSharedResultRepo(f.db, capability, exposure), nil, capability, exposure)
	reads := NewTypedOutcomeHandler(service.NewTypedOutcomeService(postgres.NewTaskWaitRepo(f.db), postgres.NewTurnOutcomeRepo(f.db)), nil).WithSharedResults(shared)
	turns := NewTurnCommandHandler(service.NewTurnCommandService(postgres.NewTurnCommandRepo(f.db), postgres.NewVCSLinkRepo(f.db), nil, nil), nil).WithSharedResults(shared)
	api.GET("/shared-result-capabilities", shared.Capabilities)
	api.POST("/tasks/:task_id/result-exports", shared.Stage, rbac)
	api.GET("/result-exports/:export_id/preview", shared.Preview)
	api.GET("/result-exports/:export_id/preview-content/:export_artifact_id", shared.PreviewContent)
	api.POST("/result-exports/:export_id/disclosures", shared.Authorize)
	api.POST("/result-disclosures/:disclosure_id/activate", shared.Activate)
	api.POST("/result-disclosures/:disclosure_id/revoke", shared.Revoke)
	api.GET("/result-disclosures/:disclosure_id", shared.Inspect)
	api.GET("/result-disclosures/:disclosure_id/content/:export_artifact_id", shared.Content)
	api.POST("/tasks/:task_id/wait", turns.WaitFor, rbac,
		mw.IdempotencyReceipts(postgres.NewIdempotencyRepo(f.db), 16<<20, HasResultFence))
	api.GET("/tasks/:task_id/wait", reads.GetActiveWait)
	api.POST("/tasks/:task_id/waits/:wait_id/resolve", reads.ResolveWait, rbac)
	api.POST("/tasks/:task_id/waits/:wait_id/delivery", shared.Delivery, rbac)
	return e
}

func sharedHTTPRequest(t *testing.T, e *echo.Echo, key, method, path string, body any, principal ...string) *httptest.ResponseRecorder {
	t.Helper()
	return sharedHTTPRequestWithHeaders(t, e, key, method, path, body, nil, principal...)
}

func sharedHTTPRequestWithHeaders(t *testing.T, e *echo.Echo, key, method, path string, body any, headers map[string]string, principal ...string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Key", key)
	req.Header.Set("Idempotency-Key", uuid.NewString())
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if len(principal) > 0 {
		req.Header.Set("X-Test-Principal", principal[0])
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func sharedHTTPDecode[T any](t *testing.T, rec *httptest.ResponseRecorder, status int) T {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var value T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &value), rec.Body.String())
	return value
}

func TestSharedResultHTTPNativeProjectionDB(t *testing.T) {
	f := newSharedHTTPFixture(t)
	e := f.server(true, true)
	request := func(key, method, path string, body any) *httptest.ResponseRecorder {
		return sharedHTTPRequest(t, e, key, method, path, body)
	}
	capabilities := sharedHTTPDecode[domain.SharedResultCapabilities](t, request(f.consumer.APIKey, http.MethodGet, "/shared-result-capabilities", nil), 200)
	require.True(t, capabilities.Enabled)
	content := []byte("exact synthetic decision\x00\n")
	stage := domain.SharedResultStageRequest{Version: 1, ResultName: "synthetic owner result", ResultRevision: 1, HeadSHA: strings.Repeat("a", 40), PreviewRef: "https://preview.invalid/exact", Outcome: "approved",
		Scope: domain.SharedResultScope{Version: 1, Purpose: "owner_result", AllowedFiles: []string{"decision.txt"}}, Provenance: domain.SharedResultProvenance{Version: 1, Records: []domain.SharedResultProvenanceRecord{}},
		Files: []domain.SharedResultStageFile{{SafeName: "decision.txt", MediaType: "text/plain", ContentBase64: content}}}
	for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}} {
		disabled := f.server(flags[0], flags[1])
		caps := sharedHTTPDecode[domain.SharedResultCapabilities](t, sharedHTTPRequest(t, disabled, f.consumer.APIKey, http.MethodGet, "/shared-result-capabilities", nil), 200)
		require.False(t, caps.Enabled)
		require.Equal(t, 404, sharedHTTPRequest(t, disabled, f.publisher.APIKey, http.MethodPost, "/tasks/"+f.source.String()+"/result-exports", stage).Code)
	}
	staged := sharedHTTPDecode[domain.SharedResultStaged](t, request(f.publisher.APIKey, http.MethodPost, "/tasks/"+f.source.String()+"/result-exports", stage), 201)
	exportPath := "/result-exports/" + staged.ExportID.String()
	// Workspace membership and knowledge of E alone confer no preview rights.
	require.Equal(t, 404, request(f.owner.APIKey, http.MethodGet, exportPath+"/preview", nil).Code)
	require.Equal(t, 404, request(f.consumer.APIKey, http.MethodGet, exportPath+"/preview", nil).Code)
	decision := uuid.New()
	_, err := f.db.Exec(`INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id) VALUES($1,$2,1,$3)`, f.project, f.owner.Agent.ID, decision)
	require.NoError(t, err)
	previewResponse := request(f.owner.APIKey, http.MethodGet, exportPath+"/preview", nil)
	preview := sharedHTTPDecode[domain.SharedResultPreview](t, previewResponse, 200)
	require.Equal(t, "no-store", previewResponse.Header().Get("Cache-Control"))
	require.Equal(t, staged.EnvelopeSHA256, preview.EnvelopeSHA256)
	artifact := preview.Envelope.Manifest[0].ExportArtifactID
	previewFile := sharedHTTPDecode[domain.SharedResultContentPreview](t, request(f.owner.APIKey, http.MethodGet, exportPath+"/preview-content/"+artifact.String(), nil), 200)
	require.Equal(t, content, previewFile.ContentBase64)
	require.Equal(t, 404, request(f.owner.APIKey, http.MethodGet, exportPath+"/preview-content/"+uuid.NewString(), nil).Code)
	consent := domain.SharedResultConsentRequest{Version: 1, EnvelopeSHA256: staged.EnvelopeSHA256, ScopeSHA256: staged.ScopeSHA256, ReceiverID: f.consumer.Agent.ID, ReceiverTaskID: f.receiver, ExpectedReceiverGeneration: 7, OwnerDecisionID: decision}
	require.Equal(t, 404, request(f.stranger.APIKey, http.MethodPost, exportPath+"/disclosures", consent).Code)
	grant := sharedHTTPDecode[domain.SharedResultDisclosure](t, request(f.owner.APIKey, http.MethodPost, exportPath+"/disclosures", consent), 201)
	grantPath := "/result-disclosures/" + grant.DisclosureID.String()
	contentPath := grantPath + "/content/" + artifact.String()
	require.Equal(t, 404, request(f.consumer.APIKey, http.MethodGet, contentPath, nil).Code)
	mutation := domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: staged.EnvelopeSHA256, ScopeSHA256: staged.ScopeSHA256, ExpectedAuthorizationEpoch: grant.AuthorizationEpoch}
	grant = sharedHTTPDecode[domain.SharedResultDisclosure](t, request(f.publisher.APIKey, http.MethodPost, grantPath+"/activate", mutation), 200)
	file := sharedHTTPDecode[domain.SharedResultContentPreview](t, request(f.consumer.APIKey, http.MethodGet, contentPath, nil), 200)
	require.Equal(t, previewFile, file)
	for _, principal := range []string{"viewer", "oauth", "extension", "chat", "pat", "workspace", "reader"} {
		for _, path := range []string{contentPath, "/shared-result-capabilities"} {
			response := sharedHTTPRequest(t, e, f.consumer.APIKey, http.MethodGet, path, nil, principal)
			require.Contains(t, []int{403, 404}, response.Code, "%s %s: %s", principal, path, response.Body.String())
			require.NotContains(t, response.Body.String(), "content_base64")
		}
	}
	disabled := f.server(false, false)
	require.Equal(t, 404, sharedHTTPRequest(t, disabled, f.consumer.APIKey, http.MethodGet, contentPath, nil).Code)
	require.Equal(t, 404, sharedHTTPRequest(t, disabled, f.publisher.APIKey, http.MethodPost, grantPath+"/activate", mutation).Code)
	sharedHTTPDecode[domain.SharedResultDisclosure](t, sharedHTTPRequest(t, disabled, f.owner.APIKey, http.MethodGet, grantPath, nil), 200)
	require.Equal(t, 404, request(f.stranger.APIKey, http.MethodGet, contentPath, nil).Code)
	require.Equal(t, 404, request(f.consumer.APIKey, http.MethodGet, grantPath+"/content/"+uuid.NewString(), nil).Code)
	// Granting a projection never grants ordinary source RBAC.
	var sourceMemberships int
	require.NoError(t, f.db.Get(&sourceMemberships, `SELECT count(*) FROM project_members WHERE project_id=$1 AND agent_id IN ($2,$3)`, f.project, f.owner.Agent.ID, f.consumer.Agent.ID))
	require.Zero(t, sourceMemberships)
	envelope := preview.Envelope
	binding := domain.SharedResultBinding{Version: 1, SourceTaskID: f.source, ExportID: staged.ExportID, ResultName: envelope.ResultName, ResultRevision: envelope.ResultRevision, HeadSHA: envelope.HeadSHA, PreviewRef: envelope.PreviewRef, ScopeSHA256: staged.ScopeSHA256, PublisherID: f.publisher.Agent.ID, ReceiverID: f.consumer.Agent.ID, EnvelopeSHA256: staged.EnvelopeSHA256}
	arm := domain.SharedResultWaitRequest{On: "shared_result", DisclosureID: grant.DisclosureID, SharedResultBinding: binding, SessionID: "synthetic native receiver"}
	taskPath := "/tasks/" + f.receiver.String()
	var checkoutToken uuid.UUID
	require.NoError(t, f.db.Get(&checkoutToken, `SELECT checkout_token FROM tasks WHERE id=$1`, f.receiver))
	armHeaders := map[string]string{HeaderCheckoutToken: uuid.NewString(), mw.HeaderIdempotencyKey: uuid.NewString()}
	postArm := func() *httptest.ResponseRecorder {
		return sharedHTTPRequestWithHeaders(t, e, f.consumer.APIKey, http.MethodPost, taskPath+"/wait", arm, armHeaders)
	}
	refused := postArm()
	require.Equal(t, 409, refused.Code, refused.Body.String())
	require.Equal(t, "checkout_precondition_failed", errorCode(t, refused))
	var keptToken uuid.UUID
	require.NoError(t, f.db.Get(&keptToken, `SELECT checkout_token FROM tasks WHERE id=$1`, f.receiver))
	require.Equal(t, checkoutToken, keptToken)
	armHeaders[HeaderCheckoutToken] = checkoutToken.String()
	accepted := sharedHTTPDecode[domain.SharedResultAcceptedWait](t, postArm(), 201)
	require.NoError(t, accepted.Validate())
	require.True(t, accepted.Released)
	var held bool
	require.NoError(t, f.db.Get(&held, `SELECT checked_out_by IS NOT NULL FROM tasks WHERE id=$1`, f.receiver))
	require.False(t, held)
	replayed := sharedHTTPDecode[domain.SharedResultAcceptedWait](t, postArm(), 201)
	require.Equal(t, accepted.Outcome.ID, replayed.Outcome.ID)
	require.Equal(t, accepted.Wait.ID, replayed.Wait.ID)
	w := sharedHTTPDecode[domain.SharedResultReceipt](t, request(f.consumer.APIKey, http.MethodGet, taskPath+"/wait?wait_id="+accepted.Wait.ID.String(), nil), 200)
	require.Equal(t, "approved", w.Snapshot.State)
	resolvePath := taskPath + "/waits/" + w.ID.String() + "/resolve"
	// Generic met, cause injection and unknown fields cannot manufacture a seal.
	for _, invalid := range []any{map[string]any{"resolution": "met"}, map[string]any{"resolution": "met", "cause": "approved"}, map[string]any{"resolution": "cancelled", "extra": true}} {
		require.Equal(t, 400, request(f.consumer.APIKey, http.MethodPost, resolvePath, invalid).Code)
	}
	claim := domain.SharedResultClaim{Version: 1, DisclosureID: w.DisclosureID, IntentID: uuid.New(), ExpectedRevision: w.Snapshot.Revision, ExpectedAuthorizationEpoch: w.Snapshot.AuthorizationEpoch, ReceiverSessionID: w.ReceiverSessionID, CheckoutGeneration: w.CheckoutGeneration, Binding: w.Binding}
	sealed := sharedHTTPDecode[struct {
		Wait     domain.SharedResultReceipt `json:"wait"`
		Resolved bool                       `json:"resolved"`
	}](t, request(f.consumer.APIKey, http.MethodPost, resolvePath, domain.SharedResultResolveRequest{Resolution: "met", SharedResultClaim: &claim}), 200)
	require.True(t, sealed.Resolved)
	require.NotNil(t, sealed.Wait.Manifest)
	var outboxCount int
	require.NoError(t, f.db.Get(&outboxCount, `SELECT count(*) FROM shared_result_outbox WHERE wait_id=$1`, w.ID))
	require.Equal(t, 1, outboxCount)
	m := sealed.Wait.Manifest
	deliveryRequest := domain.SharedResultDeliveryRequest{Version: 1, IntentID: m.IntentID, ReceiverSessionID: m.ReceiverSessionID, CheckoutGeneration: m.CheckoutGeneration, ExpectedAuthorizationEpoch: m.AuthorizationEpoch, OutboxEventID: m.OutboxEventID}
	deliveryPath := taskPath + "/waits/" + w.ID.String() + "/delivery"
	released := sharedHTTPDecode[domain.SharedResultDelivery](t, request(f.consumer.APIKey, http.MethodPost, deliveryPath, deliveryRequest), 200)
	require.NoError(t, released.Validate())
	require.Equal(t, "released", released.State)
	require.Equal(t, content, released.Artifacts[0].ContentBase64)
	// A fresh HTTP/server instance reads the same durable release, not a cache.
	e = f.server(true, true)
	retry := sharedHTTPDecode[domain.SharedResultDelivery](t, request(f.consumer.APIKey, http.MethodPost, deliveryPath, deliveryRequest), 200)
	require.Equal(t, released.DeliveryEventID, retry.DeliveryEventID)
	var ledgerCount int
	require.NoError(t, f.db.Get(&ledgerCount, `SELECT count(*) FROM shared_result_release_ledger WHERE export_id=$1`, staged.ExportID))
	require.Equal(t, 1, ledgerCount)
	mutation.ExpectedAuthorizationEpoch = grant.AuthorizationEpoch
	sharedHTTPDecode[domain.SharedResultDisclosure](t, request(f.owner.APIKey, http.MethodPost, grantPath+"/revoke", mutation), 200)
	tombstoneResponse := request(f.consumer.APIKey, http.MethodPost, deliveryPath, deliveryRequest)
	tombstone := sharedHTTPDecode[map[string]any](t, tombstoneResponse, 200)
	require.Len(t, tombstone, 3)
	require.Equal(t, "revoked", tombstone["state"])
	require.NotContains(t, tombstoneResponse.Body.String(), "envelope")
	require.Equal(t, 404, request(f.consumer.APIKey, http.MethodGet, contentPath, nil).Code)
	// Revocation cannot alter the immutable bytes the authority previewed.
	after := sharedHTTPDecode[domain.SharedResultPreview](t, request(f.owner.APIKey, http.MethodGet, exportPath+"/preview", nil), 200)
	require.Equal(t, preview, after)
}
