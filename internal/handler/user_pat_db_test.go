package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// Scoped personal API tokens (mpat_) end to end against real Postgres: the
// production guard order (UserPATAuth → WorkspaceRLS → RequireWorkspaceMember-
// Scoped → UserPATGuard → RequireTaskProjectMember), the real RBAC guards and
// the real task/comment/decision handlers and services.
//
// An "interactive" request (header X-Test-User) stands in for a JWT session:
// it is the positive control for every refusal a token gets.

const testInteractiveHeader = "X-Test-User"

type patFixture struct {
	*finishSourceFixture
	ws, otherWS     uuid.UUID
	otherProject    uuid.UUID
	user            *domain.User
	tokens          *service.UserAPITokenService
	taskRepo        *postgres.TaskRepo
	commentRepo     *postgres.CommentRepo
	e               *echo.Echo
	doneStatus      uuid.UUID
	otherTodoStatus uuid.UUID
}

func newPATFixture(t *testing.T) *patFixture {
	t.Helper()
	f := finishSourceSetup(t)
	ctx := context.Background()
	pf := &patFixture{finishSourceFixture: f, taskRepo: postgres.NewTaskRepo(f.db), commentRepo: postgres.NewCommentRepo(f.db)}
	require.NoError(t, f.db.Get(&pf.ws, `SELECT workspace_id FROM projects WHERE id=$1`, f.project))
	require.NoError(t, f.db.Get(&pf.doneStatus, `SELECT id FROM task_statuses WHERE project_id=$1 AND slug='done'`, f.project))

	suffix := uuid.NewString()[:8]
	pf.user = &domain.User{ID: uuid.New(), Email: "pat-" + suffix + "@example.com", PasswordHash: "x", Name: "Pat Owner", Username: "pat-" + suffix, IsActive: true}
	require.NoError(t, postgres.NewUserRepo(f.db).Create(ctx, pf.user))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id=$1`, pf.user.ID) })

	// A second workspace the same user is ALSO an admin of: a refusal there
	// is the token's pin, not a missing membership.
	other := &domain.Workspace{ID: uuid.New(), Name: "PAT other", Slug: "pat-other-" + suffix, OwnerID: uuid.New()}
	require.NoError(t, postgres.NewWorkspaceRepo(f.db).Create(ctx, other))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM workspaces WHERE id=$1`, other.ID) })
	pf.otherWS = other.ID
	op := &domain.Project{ID: uuid.New(), WorkspaceID: other.ID, Name: "Other", Slug: "pat-other-" + suffix, DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, postgres.NewProjectRepo(f.db).Create(ctx, op))
	pf.otherProject = op.ID
	pf.otherTodoStatus = uuid.New()
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(ctx, &domain.TaskStatus{ID: pf.otherTodoStatus, ProjectID: op.ID, Name: "Todo", Slug: "todo", Category: domain.StatusCategoryTodo, IsDefault: true, Color: "#000000"}))

	for _, ws := range []uuid.UUID{pf.ws, pf.otherWS} {
		_, err := f.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1,$2,$3,'admin',now(),now())`, uuid.New(), ws, pf.user.ID)
		require.NoError(t, err)
	}

	pf.tokens = service.NewUserAPITokenService(postgres.NewUserAPITokenRepo(f.db), postgres.NewUserRepo(f.db),
		func(ctx context.Context, wsID, userID uuid.UUID) (bool, error) {
			return mw.UserWorkspaceMembership(ctx, f.db, wsID, userID)
		})

	commentSvc := service.NewCommentService(pf.commentRepo, pf.taskRepo, postgres.NewActivityLogRepo(f.db),
		service.WithCommentTaskService(f.svc), service.WithHumanGateDecisionRepo(postgres.NewHumanGateDecisionRepo(f.db)),
		service.WithCommentProjectRepo(postgres.NewProjectRepo(f.db)))
	taskH := NewTaskHandler(f.svc)
	commentH := NewCommentHandler(commentSvc, f.svc)
	decisionH := NewHumanGateDecisionHandler(commentSvc, f.svc)
	wsH := NewWorkspaceHandler(service.NewWorkspaceService(postgres.NewWorkspaceRepo(f.db), postgres.NewActivityLogRepo(f.db), postgres.NewWorkspaceMemberRepo(f.db)))
	tokH := NewUserAPITokenHandler(pf.tokens)
	members := postgres.NewWorkspaceMemberRepo(f.db)
	rbac := func(p mw.Permission) echo.MiddlewareFunc { return mw.RequirePermission(p, members) }
	reached := func(c echo.Context) error { return c.String(http.StatusOK, "handler-reached") }
	wsAccess := mw.RequireWorkspaceMember(f.db)

	e := echo.New()
	api := e.Group("/api/v1")
	api.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if c.Request().Header.Get(testInteractiveHeader) != "" {
				c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
				c.Set(mw.ContextKeyUserID, pf.user.ID)
				c.SetRequest(c.Request().WithContext(actorctx.WithActor(c.Request().Context(), pf.user.ID, domain.ActorTypeUser)))
			}
			return next(c)
		}
	})
	api.Use(mw.UserPATAuth(pf.tokens))
	api.Use(func(next echo.HandlerFunc) echo.HandlerFunc { // the rest of DualAuth: nobody else gets in
		return func(c echo.Context) error {
			if c.Get(mw.ContextKeyAuthType) == nil {
				return c.JSON(http.StatusUnauthorized, map[string]string{"error": "auth"})
			}
			return next(c)
		}
	})
	api.Use(mw.WorkspaceRLS(f.db, postgres.NewProjectRepo(f.db)))
	api.Use(mw.RequireWorkspaceMemberScoped(f.db))
	api.Use(mw.UserPATGuard(f.db))
	api.Use(mw.RequireTaskProjectMember(f.db))

	api.POST("/me/tokens", tokH.Issue, mw.RequireUserAuth())
	api.GET("/me/tokens", tokH.List, mw.RequireUserAuth())
	api.GET("/me/tokens/self", tokH.Self)
	api.DELETE("/me/tokens/:token_id", tokH.Revoke, mw.RequireUserAuth())
	api.GET("/workspaces", wsH.List)
	api.GET("/tasks/:task_id", taskH.GetByID, wsAccess)
	api.PATCH("/tasks/:task_id", taskH.Update, wsAccess, rbac(mw.PermUpdateTask))
	api.POST("/tasks/:task_id/comments", commentH.Create, wsAccess, rbac(mw.PermAddComment))
	api.DELETE("/tasks/:task_id/human-gate", taskH.ClearHumanGate, wsAccess, rbac(mw.PermUpdateTask))
	api.POST("/tasks/:task_id/human-gate-decisions", decisionH.Create, wsAccess, rbac(mw.PermAddComment))
	// Stand-ins for the routes a token must never reach; each carries the
	// guard its production registration carries.
	api.GET("/oauth/consent", reached, mw.RequireUserAuth())
	api.GET("/me/runtime", reached, mw.RequireUserAuth())
	api.PATCH("/auth/me", reached)
	api.GET("/notifications", reached)
	api.GET("/workspaces/:ws_id/members", reached, wsAccess)
	api.POST("/workspaces/:ws_id/secrets", reached, wsAccess, rbac(mw.PermManageSecrets))
	api.DELETE("/workspaces/:ws_id/agents/:agent_id", reached, wsAccess, rbac(mw.PermDeleteAgent))
	pf.e = e
	return pf
}

func (pf *patFixture) do(t *testing.T, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if bearer == "" {
		req.Header.Set(testInteractiveHeader, "1")
	} else {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	pf.e.ServeHTTP(rec, req)
	return rec
}

// issue mints a token through the real POST /me/tokens as the interactive user.
func (pf *patFixture) issue(t *testing.T, ws uuid.UUID, scopes ...string) (raw string, id uuid.UUID) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"label": "bb plugin", "workspace_id": ws, "scopes": scopes})
	rec := pf.do(t, http.MethodPost, "/me/tokens", "", string(b))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var out struct {
		ID    uuid.UUID `json:"id"`
		Token string    `json:"token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Token, out.ID
}

// plantTokenEndingInA stores a live read token of pf.user in pf.ws whose raw
// form ends in 'A' (the secret's last nibble is zero): the case a fixed "…A"
// mutation used to leave equal to the live token. Issue draws from
// crypto/rand, so the row is written through the repository instead.
func (pf *patFixture) plantTokenEndingInA(t *testing.T) string {
	t.Helper()
	hint := make([]byte, 4)
	secret := make([]byte, 32)
	_, err := rand.Read(hint)
	require.NoError(t, err)
	_, err = rand.Read(secret)
	require.NoError(t, err)
	secret[len(secret)-1] &= 0xF0
	prefix := domain.UserAPITokenPrefix + hex.EncodeToString(hint)
	raw := prefix + "_" + base64.RawURLEncoding.EncodeToString(secret)
	require.True(t, strings.HasSuffix(raw, "A"), "precondition: the planted token ends in A")
	now := time.Now().UTC()
	require.NoError(t, postgres.NewUserAPITokenRepo(pf.db).Create(context.Background(), &domain.UserAPIToken{
		ID: uuid.New(), UserID: pf.user.ID, WorkspaceID: pf.ws, TokenPrefix: prefix,
		TokenSHA256: service.UserAPITokenDigest(raw), Label: "ends in A",
		Scopes: []string{domain.UserTokenScopeRead}, ExpiresAt: now.Add(24 * time.Hour), CreatedAt: now,
	}))
	return raw
}

// oneCharOff returns raw with its last character replaced by a different one.
// The last character of the 43-char base64url secret carries only 4 bits (one
// of A E I M Q U Y c g k o s w 0 4 8), so a fixed "A" replacement equals the
// original about once in 16. A↔E keeps it a canonical encoding of other bytes.
func oneCharOff(raw string) string {
	last := "A"
	if strings.HasSuffix(raw, "A") {
		last = "E"
	}
	return raw[:len(raw)-1] + last
}

// TestUserPAT_OneCharOffNeverEqualsToken pins the mutation itself, without a
// database: for a secret ending in 'A' (last byte 0x00, 0xF0) and for others
// it changes only the last character and yields another canonical secret.
func TestUserPAT_OneCharOffNeverEqualsToken(t *testing.T) {
	const prefix = "mpat_0123abcd_"
	for _, last := range []byte{0x00, 0xF0, 0x01, 0x0F, 0xFF} {
		secret := bytes.Repeat([]byte{0x5A}, 32)
		secret[31] = last
		tok := prefix + base64.RawURLEncoding.EncodeToString(secret)
		off := oneCharOff(tok)
		require.NotEqual(t, tok, off, "last byte %#x", last)
		assert.Equal(t, tok[:len(tok)-1], off[:len(off)-1], "only the last character changes")
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(off[len(prefix):])
		require.NoError(t, err, "last byte %#x: the mutated secret stays canonical", last)
		assert.NotEqual(t, secret, decoded, "last byte %#x", last)
	}
}

// gatedTask creates a task with an agent's blocking marker and an armed gate.
func (pf *patFixture) gatedTask(t *testing.T) uuid.UUID {
	t.Helper()
	id := pf.task(t)
	ctx := context.Background()
	require.NoError(t, pf.commentRepo.Create(ctx, &domain.Comment{ID: uuid.New(), TaskID: id, AuthorID: pf.agent, AuthorType: domain.ActorTypeAgent,
		Body: "❓ Blocking @" + pf.user.Username + ": согласовать выкатку?", CreatedAt: time.Now().Add(-time.Minute)}))
	require.NoError(t, pf.taskRepo.SetHumanGate(ctx, id, true))
	return id
}

// marker returns the task's blocking-marker comment.
func (pf *patFixture) marker(t *testing.T, task uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pf.db.Get(&id, `SELECT id FROM comments WHERE task_id=$1 AND author_type='agent' ORDER BY created_at LIMIT 1`, task))
	return id
}

func (pf *patFixture) gate(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var g bool
	require.NoError(t, pf.db.Get(&g, `SELECT human_gate FROM tasks WHERE id=$1`, id))
	return g
}

func TestUserPAT_IssueListSelfRevoke_DB(t *testing.T) {
	pf := newPATFixture(t)

	b, _ := json.Marshal(map[string]any{"label": "bb plugin", "workspace_id": pf.ws, "scopes": []string{"read", "human_gate:answer"}})
	rec := pf.do(t, http.MethodPost, "/me/tokens", "", string(b))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var issued struct {
		ID          uuid.UUID `json:"id"`
		Token       string    `json:"token"`
		TokenPrefix string    `json:"token_prefix"`
		Scopes      []string  `json:"scopes"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &issued))
	assert.Regexp(t, `^mpat_[0-9a-f]{8}_[A-Za-z0-9_-]{43}$`, issued.Token)
	assert.True(t, strings.HasPrefix(issued.Token, issued.TokenPrefix+"_"))
	assert.Equal(t, []string{"human_gate:answer", "read"}, issued.Scopes)
	assert.WithinDuration(t, time.Now().Add(90*24*time.Hour), issued.ExpiresAt, time.Minute, "default lifetime is 90 days")

	// Stored: digest and prefix only, never the token.
	var stored struct {
		Digest string `db:"token_sha256"`
		Prefix string `db:"token_prefix"`
	}
	require.NoError(t, pf.db.Get(&stored, `SELECT token_sha256, token_prefix FROM user_api_tokens WHERE id=$1`, issued.ID))
	assert.Equal(t, service.UserAPITokenDigest(issued.Token), stored.Digest)
	assert.NotContains(t, stored.Digest, issued.Token[len(issued.TokenPrefix)+1:])
	var leaked int
	require.NoError(t, pf.db.Get(&leaked, `SELECT count(*) FROM user_api_tokens WHERE token_sha256 = $1 OR label = $1`, issued.Token))
	assert.Zero(t, leaked)

	// List: metadata (including workspace_name), no secret, no digest.
	rec = pf.do(t, http.MethodGet, "/me/tokens", "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), issued.ID.String())
	assert.Contains(t, rec.Body.String(), `"workspace_name":`)
	assert.NotContains(t, rec.Body.String(), issued.Token[len(issued.TokenPrefix)+1:])
	assert.NotContains(t, rec.Body.String(), stored.Digest)

	// Self: the token's own metadata; an interactive session gets 403.
	rec = pf.do(t, http.MethodGet, "/me/tokens/self", issued.Token, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var self map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &self))
	assert.Equal(t, issued.ID.String(), self["id"])
	assert.Equal(t, pf.user.ID.String(), self["user_id"])
	assert.Equal(t, pf.ws.String(), self["workspace_id"])
	assert.NotContains(t, rec.Body.String(), issued.Token)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodGet, "/me/tokens/self", "", "").Code)
	var lastUsed *time.Time
	require.NoError(t, pf.db.Get(&lastUsed, `SELECT last_used_at FROM user_api_tokens WHERE id=$1`, issued.ID))
	assert.NotNil(t, lastUsed, "a use is recorded")

	// Revoke: next use is 401; a second revoke is 404.
	require.Equal(t, http.StatusNoContent, pf.do(t, http.MethodDelete, "/me/tokens/"+issued.ID.String(), "", "").Code)
	assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", issued.Token, "").Code)
	assert.Equal(t, http.StatusNotFound, pf.do(t, http.MethodDelete, "/me/tokens/"+issued.ID.String(), "", "").Code)
}

func TestUserPAT_IssueValidation_DB(t *testing.T) {
	pf := newPATFixture(t)
	stranger := &domain.Workspace{ID: uuid.New(), Name: "stranger", Slug: "pat-stranger-" + uuid.NewString()[:8], OwnerID: uuid.New()}
	require.NoError(t, postgres.NewWorkspaceRepo(pf.db).Create(context.Background(), stranger))
	t.Cleanup(func() { _, _ = pf.db.Exec(`DELETE FROM workspaces WHERE id=$1`, stranger.ID) })

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"unknown scope", map[string]any{"workspace_id": pf.ws, "scopes": []string{"read", "admin"}}, http.StatusBadRequest},
		{"no scopes", map[string]any{"workspace_id": pf.ws, "scopes": []string{}}, http.StatusBadRequest},
		{"no workspace", map[string]any{"scopes": []string{"read"}}, http.StatusBadRequest},
		{"366 days", map[string]any{"workspace_id": pf.ws, "scopes": []string{"read"}, "expires_in_days": 366}, http.StatusBadRequest},
		{"negative days", map[string]any{"workspace_id": pf.ws, "scopes": []string{"read"}, "expires_in_days": -1}, http.StatusBadRequest},
		{"not a member", map[string]any{"workspace_id": stranger.ID, "scopes": []string{"read"}}, http.StatusForbidden},
		{"365 days", map[string]any{"workspace_id": pf.ws, "scopes": []string{"read"}, "expires_in_days": 365}, http.StatusCreated},
	}
	for _, tc := range cases {
		b, _ := json.Marshal(tc.body)
		rec := pf.do(t, http.MethodPost, "/me/tokens", "", string(b))
		assert.Equal(t, tc.want, rec.Code, "%s: %s", tc.name, rec.Body.String())
	}
}

func TestUserPAT_RefusedRoutes_DB(t *testing.T) {
	pf := newPATFixture(t)
	tok, tokID := pf.issue(t, pf.ws, "read", "write", "human_gate:answer")
	otherTask := &domain.Task{ID: uuid.New(), ProjectID: pf.otherProject, StatusID: pf.otherTodoStatus, Title: "other ws", AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityMedium, CreatedByType: domain.ActorTypeSystem}
	require.NoError(t, pf.svc.Create(actorctx.WithActor(context.Background(), uuid.Nil, domain.ActorTypeSystem), otherTask))

	cases := []struct {
		name, method, path, body string
		interactive              int // positive control: the same request as an interactive session
	}{
		{"issue a token", http.MethodPost, "/me/tokens", `{"workspace_id":"` + pf.ws.String() + `","scopes":["read"]}`, http.StatusCreated},
		{"list tokens", http.MethodGet, "/me/tokens", "", http.StatusOK},
		{"revoke a token", http.MethodDelete, "/me/tokens/" + uuid.NewString(), "", http.StatusNotFound},
		{"oauth consent", http.MethodGet, "/oauth/consent", "", http.StatusOK},
		{"me/runtime", http.MethodGet, "/me/runtime", "", http.StatusOK},
		{"PATCH auth/me", http.MethodPatch, "/auth/me", "{}", http.StatusOK},
		{"user-wide list", http.MethodGet, "/notifications", "", http.StatusOK},
		{"PermManageSecrets", http.MethodPost, "/workspaces/" + pf.ws.String() + "/secrets", "{}", http.StatusOK},
		{"PermDeleteAgent", http.MethodDelete, "/workspaces/" + pf.ws.String() + "/agents/" + pf.agent.String(), "", http.StatusOK},
		{"other workspace by :ws_id", http.MethodGet, "/workspaces/" + pf.otherWS.String() + "/members", "", http.StatusOK},
		{"other workspace by task", http.MethodGet, "/tasks/" + otherTask.ID.String(), "", http.StatusOK},
	}
	for _, tc := range cases {
		assert.Equal(t, http.StatusForbidden, pf.do(t, tc.method, tc.path, tok, tc.body).Code, "token: %s", tc.name)
		assert.Equal(t, tc.interactive, pf.do(t, tc.method, tc.path, "", tc.body).Code, "interactive control: %s", tc.name)
	}
	// Its own workspace is reachable.
	assert.Equal(t, http.StatusOK, pf.do(t, http.MethodGet, "/workspaces/"+pf.ws.String()+"/members", tok, "").Code)

	// The token was not revoked by the refused DELETE above, and minted nothing.
	var n int
	require.NoError(t, pf.db.Get(&n, `SELECT count(*) FROM user_api_tokens WHERE user_id=$1 AND revoked_at IS NULL`, pf.user.ID))
	assert.Equal(t, 2, n, "the fixture token plus the interactive control's one")
	_ = tokID
}

func TestUserPAT_InvalidTokens401_DB(t *testing.T) {
	pf := newPATFixture(t)
	expired, expiredID := pf.issue(t, pf.ws, "read")
	_, err := pf.db.Exec(`UPDATE user_api_tokens SET expires_at = now() - interval '1 second' WHERE id=$1`, expiredID)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", expired, "").Code, "expired")

	live, _ := pf.issue(t, pf.ws, "read")
	assert.Equal(t, http.StatusOK, pf.do(t, http.MethodGet, "/me/tokens/self", live, "").Code, "control: a live token")
	endsInA := pf.plantTokenEndingInA(t)
	assert.Equal(t, http.StatusOK, pf.do(t, http.MethodGet, "/me/tokens/self", endsInA, "").Code, "control: a live token ending in A")
	// A token one character off (also when the live one ends in A), a
	// malformed one, and an unknown well-formed one.
	for _, tok := range []string{live, endsInA} {
		off := oneCharOff(tok)
		assert.NotEqual(t, tok, off, "the mutated token must differ from the live one")
		assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", off, "").Code, "one character off")
	}
	assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", "mpat_nothex", "").Code)
	assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", "mpat_00000000_"+strings.Repeat("A", 43), "").Code)

	// Losing the membership kills the token at once (no cache).
	_, err = pf.db.Exec(`DELETE FROM workspace_members WHERE workspace_id=$1 AND user_id=$2`, pf.ws, pf.user.ID)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", live, "").Code, "membership removed")
	_, err = pf.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1,$2,$3,'admin',now(),now())`, uuid.New(), pf.ws, pf.user.ID)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, pf.do(t, http.MethodGet, "/me/tokens/self", live, "").Code, "membership back")

	// A deactivated user's token stops too.
	_, err = pf.db.Exec(`UPDATE users SET is_active=false WHERE id=$1`, pf.user.ID)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, pf.do(t, http.MethodGet, "/me/tokens/self", live, "").Code, "user deactivated")
}

func TestUserPAT_WorkspaceListIsPinned_DB(t *testing.T) {
	pf := newPATFixture(t)
	tok, _ := pf.issue(t, pf.ws, "read")
	ids := func(rec *httptest.ResponseRecorder) []string {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out []map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
		var s []string
		for _, w := range out {
			s = append(s, w["id"].(string))
		}
		return s
	}
	all := ids(pf.do(t, http.MethodGet, "/workspaces", "", ""))
	assert.Contains(t, all, pf.otherWS.String(), "control: the session sees both workspaces")
	assert.Equal(t, []string{pf.ws.String()}, ids(pf.do(t, http.MethodGet, "/workspaces", tok, "")))
}

func TestUserPAT_AnswersHumanGate_DB(t *testing.T) {
	pf := newPATFixture(t)
	tok, _ := pf.issue(t, pf.ws, "read", "write", "human_gate:answer")

	t.Run("comment", func(t *testing.T) {
		id := pf.gatedTask(t)
		rec := pf.do(t, http.MethodPost, "/tasks/"+id.String()+"/comments", tok, `{"body":"Да, согласовано."}`)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var c struct {
			AuthorType string    `json:"author_type"`
			AuthorID   uuid.UUID `json:"author_id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &c))
		assert.Equal(t, "user", c.AuthorType)
		assert.Equal(t, pf.user.ID, c.AuthorID)
		assert.False(t, pf.gate(t, id), "the answer lifted the gate")
	})
	t.Run("DELETE human-gate", func(t *testing.T) {
		id := pf.gatedTask(t)
		rec := pf.do(t, http.MethodDelete, "/tasks/"+id.String()+"/human-gate", tok, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, pf.gate(t, id))
	})
	t.Run("decision provenance=direct", func(t *testing.T) {
		id := pf.gatedTask(t)
		body := `{"question_ref":"` + pf.marker(t, id).String() + `","decided_by":"` + pf.user.ID.String() + `","provenance":"direct","channel":"mesh"}`
		rec := pf.do(t, http.MethodPost, "/tasks/"+id.String()+"/human-gate-decisions", tok, body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assert.False(t, pf.gate(t, id))
		var d struct {
			DecidedBy  uuid.UUID  `db:"decided_by"`
			RecordedBy *uuid.UUID `db:"recorded_by"`
			Provenance string     `db:"provenance"`
		}
		require.NoError(t, pf.db.Get(&d, `SELECT decided_by, recorded_by, provenance FROM human_gate_decisions WHERE task_id=$1`, id))
		assert.Equal(t, pf.user.ID, d.DecidedBy)
		assert.Nil(t, d.RecordedBy, "a person's own act, not an agent's record")
		assert.Equal(t, "direct", d.Provenance)
	})
}

func TestUserPAT_GateNeedsAnswerScope_DB(t *testing.T) {
	pf := newPATFixture(t)
	tok, _ := pf.issue(t, pf.ws, "read", "write") // no human_gate:answer

	id := pf.gatedTask(t)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodDelete, "/tasks/"+id.String()+"/human-gate", tok, "").Code)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodPost, "/tasks/"+id.String()+"/human-gate-decisions", tok,
		`{"question_ref":"`+pf.marker(t, id).String()+`","decided_by":"`+pf.user.ID.String()+`","provenance":"direct","channel":"mesh"}`).Code)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodPatch, "/tasks/"+id.String(), tok, `{"human_gate":false}`).Code)
	rec := pf.do(t, http.MethodPatch, "/tasks/"+id.String(), tok, `{"status_id":"`+pf.doneStatus.String()+`"}`)
	assert.GreaterOrEqual(t, rec.Code, 400, "closing a gated task is an answer too: %s", rec.Body.String())
	// write still comments, but the comment is not an answer.
	require.Equal(t, http.StatusCreated, pf.do(t, http.MethodPost, "/tasks/"+id.String()+"/comments", tok, `{"body":"Да, согласовано."}`).Code)
	assert.True(t, pf.gate(t, id), "gate still armed after every attempt")
	var n int
	require.NoError(t, pf.db.Get(&n, `SELECT count(*) FROM human_gate_decisions WHERE task_id=$1`, id))
	assert.Zero(t, n)

	// Positive control: the interactive session lifts the same gate by PATCH.
	require.Equal(t, http.StatusOK, pf.do(t, http.MethodPatch, "/tasks/"+id.String(), "", `{"human_gate":false}`).Code)
	assert.False(t, pf.gate(t, id))
}

func TestUserPAT_AnswerOnlyAndReadOnlyScopes_DB(t *testing.T) {
	pf := newPATFixture(t)
	answerOnly, _ := pf.issue(t, pf.ws, "read", "human_gate:answer")
	readOnly, _ := pf.issue(t, pf.ws, "read")

	plain := pf.task(t)
	gated := pf.gatedTask(t)
	// read-only: reads, never writes.
	assert.Equal(t, http.StatusOK, pf.do(t, http.MethodGet, "/tasks/"+plain.String(), readOnly, "").Code)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodPost, "/tasks/"+gated.String()+"/comments", readOnly, `{"body":"ok"}`).Code)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodDelete, "/tasks/"+gated.String()+"/human-gate", readOnly, "").Code)
	// answer-only: no general write, a comment only on an armed gate.
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodPost, "/tasks/"+plain.String()+"/comments", answerOnly, `{"body":"ok"}`).Code)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodPatch, "/tasks/"+plain.String(), answerOnly, `{"title":"renamed"}`).Code)
	assert.Equal(t, http.StatusForbidden, pf.do(t, http.MethodPatch, "/tasks/"+gated.String(), answerOnly, `{"human_gate":false}`).Code)
	assert.True(t, pf.gate(t, gated))
	require.Equal(t, http.StatusCreated, pf.do(t, http.MethodPost, "/tasks/"+gated.String()+"/comments", answerOnly, `{"body":"Да, согласовано."}`).Code)
	assert.False(t, pf.gate(t, gated))
	gated2 := pf.gatedTask(t)
	require.Equal(t, http.StatusOK, pf.do(t, http.MethodDelete, "/tasks/"+gated2.String()+"/human-gate", answerOnly, "").Code)
	assert.False(t, pf.gate(t, gated2))
}
