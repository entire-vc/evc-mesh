package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

type deviceAuthFixture struct {
	*finishSourceFixture
	ws         uuid.UUID
	wsName     string
	viewerWS   uuid.UUID
	strangerWS uuid.UUID
	user       *domain.User
	tokens     *service.UserAPITokenService
	cipher     *service.DeviceAuthCipher
	deviceRepo *postgres.DeviceAuthRepo
	deviceSvc  *service.DeviceAuthService
	clockMu    sync.Mutex
	clockNow   time.Time
	e          *echo.Echo
}

func newDeviceAuthFixture(t *testing.T, limits DeviceAuthRateLimits) *deviceAuthFixture {
	t.Helper()
	f := finishSourceSetup(t)
	ctx := context.Background()
	df := &deviceAuthFixture{
		finishSourceFixture: f,
		clockNow:            time.Now().UTC().Truncate(time.Second),
	}
	require.NoError(t, f.db.Get(&df.ws, `SELECT workspace_id FROM projects WHERE id=$1`, f.project))
	require.NoError(t, f.db.Get(&df.wsName, `SELECT name FROM workspaces WHERE id=$1`, df.ws))

	suffix := uuid.NewString()[:8]
	df.user = &domain.User{
		ID:           uuid.New(),
		Email:        "devauth-" + suffix + "@example.com",
		PasswordHash: "x",
		Name:         "Device User",
		Username:     "devauth-" + suffix,
		IsActive:     true,
	}
	require.NoError(t, postgres.NewUserRepo(f.db).Create(ctx, df.user))
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM device_auth_codes WHERE user_id=$1`, df.user.ID)
		_, _ = f.db.Exec(`DELETE FROM users WHERE id=$1`, df.user.ID)
	})

	// Member workspace (admin).
	_, err := f.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1,$2,$3,'admin',now(),now())`,
		uuid.New(), df.ws, df.user.ID)
	require.NoError(t, err)

	// Viewer workspace.
	vws := &domain.Workspace{ID: uuid.New(), Name: "Viewer WS " + suffix, Slug: "devauth-viewer-" + suffix, OwnerID: uuid.New()}
	require.NoError(t, postgres.NewWorkspaceRepo(f.db).Create(ctx, vws))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM workspaces WHERE id=$1`, vws.ID) })
	df.viewerWS = vws.ID
	_, err = f.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1,$2,$3,'viewer',now(),now())`,
		uuid.New(), df.viewerWS, df.user.ID)
	require.NoError(t, err)

	// Stranger workspace (user is NOT a member).
	sws := &domain.Workspace{ID: uuid.New(), Name: "Stranger WS " + suffix, Slug: "devauth-stranger-" + suffix, OwnerID: uuid.New()}
	require.NoError(t, postgres.NewWorkspaceRepo(f.db).Create(ctx, sws))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM workspaces WHERE id=$1`, sws.ID) })
	df.strangerWS = sws.ID

	activityRepo := postgres.NewActivityLogRepo(f.db)
	df.tokens = service.NewUserAPITokenService(
		postgres.NewUserAPITokenRepo(f.db),
		postgres.NewUserRepo(f.db),
		func(ctx context.Context, wsID, userID uuid.UUID) (bool, error) {
			return mw.UserWorkspaceMembership(ctx, f.db, wsID, userID)
		},
	).WithActivityLog(activityRepo)

	key, err := service.DeriveDeviceAuthKey("", "db-test-device-auth-secret")
	require.NoError(t, err)
	cipher, err := service.NewDeviceAuthCipher(key)
	require.NoError(t, err)
	df.cipher = cipher

	df.deviceRepo = postgres.NewDeviceAuthRepo(f.db)
	df.deviceSvc = service.NewDeviceAuthService(
		df.deviceRepo,
		df.tokens,
		postgres.NewUserRepo(f.db),
		activityRepo,
		cipher,
		"https://mesh.example.invalid",
	)
	df.deviceSvc.SetClock(func() time.Time {
		df.clockMu.Lock()
		defer df.clockMu.Unlock()
		return df.clockNow
	})

	devH := NewDeviceAuthHandler(df.deviceSvc)
	tokH := NewUserAPITokenHandler(df.tokens)

	e := echo.New()
	v1 := e.Group("/api/v1")
	v1.POST("/auth/device/start", devH.Start, mw.RateLimit(limits.StartLimiter()))
	v1.POST("/auth/device/poll", devH.Poll, mw.RateLimit(limits.PollLimiter()))

	api := v1.Group("")
	api.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if c.Request().Header.Get(testInteractiveHeader) != "" {
				c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
				c.Set(mw.ContextKeyUserID, df.user.ID)
				c.SetRequest(c.Request().WithContext(actorctx.WithActor(c.Request().Context(), df.user.ID, domain.ActorTypeUser)))
			} else if c.Request().Header.Get("X-Test-Agent") != "" {
				c.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
				c.Set(mw.ContextKeyAgentID, df.agent)
				c.Set(mw.ContextKeyWorkspaceID, df.ws)
			}
			return next(c)
		}
	})
	api.Use(mw.UserPATAuth(df.tokens))
	api.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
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

	api.GET("/auth/device/info", devH.Info, mw.RequireUserAuth())
	api.POST("/auth/device/approve", devH.Approve, mw.RequireUserAuth())
	api.POST("/auth/device/deny", devH.Deny, mw.RequireUserAuth())

	api.POST("/me/tokens", tokH.Issue, mw.RequireUserAuth())
	api.GET("/me/tokens", tokH.List, mw.RequireUserAuth())
	api.GET("/me/tokens/self", tokH.Self)
	api.DELETE("/me/tokens/self", tokH.RevokeSelf)
	api.DELETE("/me/tokens/:token_id", tokH.Revoke, mw.RequireUserAuth())

	df.e = e
	return df
}

func (df *deviceAuthFixture) advance(d time.Duration) {
	df.clockMu.Lock()
	df.clockNow = df.clockNow.Add(d)
	df.clockMu.Unlock()
}

func (df *deviceAuthFixture) doPublic(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.RemoteAddr = "198.51.100.10:12345"
	rec := httptest.NewRecorder()
	df.e.ServeHTTP(rec, req)
	return rec
}

func (df *deviceAuthFixture) doJWT(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(testInteractiveHeader, "1")
	rec := httptest.NewRecorder()
	df.e.ServeHTTP(rec, req)
	return rec
}

func (df *deviceAuthFixture) doPAT(method, path, pat, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("Authorization", "Bearer "+pat)
	rec := httptest.NewRecorder()
	df.e.ServeHTTP(rec, req)
	return rec
}

func (df *deviceAuthFixture) doAgent(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("X-Test-Agent", "1")
	rec := httptest.NewRecorder()
	df.e.ServeHTTP(rec, req)
	return rec
}

func TestDeviceAuth_FullFlow_OneShotPoll_AndSelfRevoke_DB(t *testing.T) {
	df := newDeviceAuthFixture(t, DeviceAuthRateLimits{})

	// 1. Start device flow.
	rec := df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"BB Plugin","device_label":"MacBook Pro"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var started service.StartDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &started))
	assert.Regexp(t, `^[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}$`, started.UserCode)
	assert.Equal(t, "https://mesh.example.invalid/connect", started.VerificationURI)
	assert.Equal(t, "https://mesh.example.invalid/connect?code="+started.UserCode, started.VerificationURIComplete)
	assert.Equal(t, 600, started.ExpiresIn)
	assert.Equal(t, 5, started.Interval)
	t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, started.UserCode) })

	// Raw device_code is never stored in DB — only its secret-keyed HMAC-SHA256 digest.
	var storedDigest string
	require.NoError(t, df.db.Get(&storedDigest, `SELECT device_code_sha256 FROM device_auth_codes WHERE user_code=$1`, started.UserCode))
	assert.Equal(t, df.cipher.Digest(started.DeviceCode), storedDigest)
	assert.NotEqual(t, started.DeviceCode, storedDigest)

	// 2. Poll while pending -> 202 authorization_pending.
	pollBody, _ := json.Marshal(map[string]string{"device_code": started.DeviceCode})
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", string(pollBody))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))
	var pollResp service.PollDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pollResp))
	assert.Equal(t, "authorization_pending", pollResp.Status)
	assert.Equal(t, "authorization_pending", pollResp.Error)

	// 3. Poll too fast (within 5s) -> 429 slow_down with next interval = 10.
	df.advance(2 * time.Second)
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", string(pollBody))
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pollResp))
	assert.Equal(t, "slow_down", pollResp.Status)
	assert.Equal(t, "slow_down", pollResp.Error)
	assert.Equal(t, 10, pollResp.Interval)

	// 4. GET /auth/device/info with lowercase/unhyphenated/padded code.
	messyCode := " " + strings.ToLower(strings.ReplaceAll(started.UserCode, "-", " ")) + " "
	rec = df.doJWT(http.MethodGet, "/auth/device/info?code="+strings.ReplaceAll(messyCode, " ", "%20"), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var info service.DeviceAuthInfoResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &info))
	assert.Equal(t, started.UserCode, info.UserCode)
	assert.Equal(t, "BB Plugin", info.ClientName)
	assert.Equal(t, "MacBook Pro", info.DeviceLabel)
	assert.Equal(t, []string{"read", "write", "human_gate:answer"}, info.Scopes)
	wsRoles := map[uuid.UUID]string{}
	for _, w := range info.Workspaces {
		wsRoles[w.ID] = w.Role
	}
	assert.Equal(t, "admin", wsRoles[df.ws])
	assert.Equal(t, "viewer", wsRoles[df.viewerWS])
	_, hasStranger := wsRoles[df.strangerWS]
	assert.False(t, hasStranger, "stranger workspace must never be listed")

	// 5. Approve -> 200 OK, no raw token in approve response, encrypted at rest in DB.
	approveBody, _ := json.Marshal(map[string]any{
		"user_code":    strings.ToLower(started.UserCode),
		"workspace_id": df.ws,
		"scopes":       []string{"read", "write", "human_gate:answer"},
	})
	rec = df.doJWT(http.MethodPost, "/auth/device/approve", string(approveBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var approved service.ApproveDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &approved))
	assert.Equal(t, "approved", approved.Status)
	assert.Equal(t, df.ws, approved.WorkspaceID)
	assert.Equal(t, df.wsName, approved.WorkspaceName)
	assert.Regexp(t, `^mpat_[0-9a-f]{8}$`, approved.TokenPrefix)
	assert.NotContains(t, rec.Body.String(), approved.TokenPrefix+"_", "approve response must never contain raw PAT")

	var dbRow struct {
		Status         string    `db:"status"`
		EncryptedToken *string   `db:"encrypted_token"`
		ExpiresAt      time.Time `db:"expires_at"`
	}
	require.NoError(t, df.db.Get(&dbRow, `SELECT status, encrypted_token, expires_at FROM device_auth_codes WHERE user_code=$1`, started.UserCode))
	assert.Equal(t, "approved", dbRow.Status)
	require.NotNil(t, dbRow.EncryptedToken)
	assert.True(t, strings.HasPrefix(*dbRow.EncryptedToken, "enc:v1:"), "stored token must be AES-256-GCM encrypted")
	assert.NotContains(t, *dbRow.EncryptedToken, "mpat_", "plaintext token must never appear in DB")
	assert.LessOrEqual(t, dbRow.ExpiresAt.Sub(df.clockNow), service.DeviceAuthApprovedTTL+time.Second, "approved token delivery TTL must be tightened")

	// Audit log entry was recorded without leaking secrets.
	var auditCount int
	require.NoError(t, df.db.Get(&auditCount, `SELECT count(*) FROM activity_log WHERE workspace_id=$1 AND action='device_auth_approved' AND actor_id=$2`, df.ws, df.user.ID))
	assert.Equal(t, 1, auditCount)

	// Info after approve -> 410 Gone (expired_token).
	rec = df.doJWT(http.MethodGet, "/auth/device/info?code="+started.UserCode, "")
	assert.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "expired_token")

	// 6. Poll after approve -> 200 OK with raw mpat_ token (strictly once!).
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", string(pollBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var finalPoll service.PollDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &finalPoll))
	assert.Equal(t, "approved", finalPoll.Status)
	assert.True(t, strings.HasPrefix(finalPoll.Token, approved.TokenPrefix+"_"))
	require.NotNil(t, finalPoll.WorkspaceID)
	assert.Equal(t, df.ws, *finalPoll.WorkspaceID)
	assert.Equal(t, df.wsName, finalPoll.WorkspaceName)
	assert.Equal(t, df.user.Email, finalPoll.UserEmail)
	assert.Equal(t, []string{"human_gate:answer", "read", "write"}, finalPoll.Scopes)

	// DB row is now consumed and encrypted_token is NULL.
	var consumedRow struct {
		Status         string     `db:"status"`
		EncryptedToken *string    `db:"encrypted_token"`
		ConsumedAt     *time.Time `db:"consumed_at"`
	}
	require.NoError(t, df.db.Get(&consumedRow, `SELECT status, encrypted_token, consumed_at FROM device_auth_codes WHERE user_code=$1`, started.UserCode))
	assert.Equal(t, "consumed", consumedRow.Status)
	assert.Nil(t, consumedRow.EncryptedToken)
	assert.NotNil(t, consumedRow.ConsumedAt)

	// 7. Second poll -> 410 Gone expired_token and NEVER delivers token again.
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", string(pollBody))
	require.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), finalPoll.Token)
	assert.Contains(t, rec.Body.String(), "expired_token")

	// 8. Issued PAT works on /me/tokens/self and appears in GET /me/tokens with workspace_name.
	rec = df.doPAT(http.MethodGet, "/me/tokens/self", finalPoll.Token, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = df.doJWT(http.MethodGet, "/me/tokens", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listResp struct {
		Tokens []struct {
			TokenPrefix   string `json:"token_prefix"`
			WorkspaceID   string `json:"workspace_id"`
			WorkspaceName string `json:"workspace_name"`
			Label         string `json:"label"`
		} `json:"tokens"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.NotEmpty(t, listResp.Tokens)
	assert.Equal(t, approved.TokenPrefix, listResp.Tokens[0].TokenPrefix)
	assert.Equal(t, df.wsName, listResp.Tokens[0].WorkspaceName)
	assert.Equal(t, "BB Plugin (MacBook Pro)", listResp.Tokens[0].Label)

	// 9. PAT cannot reach interactive device endpoints (RequireUserAuth -> 403).
	assert.Equal(t, http.StatusForbidden, df.doPAT(http.MethodGet, "/auth/device/info?code="+started.UserCode, finalPoll.Token, "").Code)
	assert.Equal(t, http.StatusForbidden, df.doPAT(http.MethodPost, "/auth/device/approve", finalPoll.Token, string(approveBody)).Code)
	assert.Equal(t, http.StatusForbidden, df.doPAT(http.MethodPost, "/auth/device/deny", finalPoll.Token, `{"user_code":"`+started.UserCode+`"}`).Code)

	// 10. DELETE /me/tokens/self: JWT and Agent get 403; PAT gets 204 and is revoked.
	assert.Equal(t, http.StatusForbidden, df.doJWT(http.MethodDelete, "/me/tokens/self", "").Code)
	assert.Equal(t, http.StatusForbidden, df.doAgent(http.MethodDelete, "/me/tokens/self", "").Code)

	rec = df.doPAT(http.MethodDelete, "/me/tokens/self", finalPoll.Token, "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Equal(t, http.StatusUnauthorized, df.doPAT(http.MethodGet, "/me/tokens/self", finalPoll.Token, "").Code, "revoked PAT must immediately 401")

	var selfRevokeAudit int
	require.NoError(t, df.db.Get(&selfRevokeAudit, `SELECT count(*) FROM activity_log WHERE workspace_id=$1 AND action='user_api_token_self_revoked' AND actor_id=$2`, df.ws, df.user.ID))
	assert.Equal(t, 1, selfRevokeAudit)
}

func TestDeviceAuth_NegativeCases_DB(t *testing.T) {
	df := newDeviceAuthFixture(t, DeviceAuthRateLimits{})

	// Unknown code: info -> 404, poll -> 410 expired_token.
	assert.Equal(t, http.StatusNotFound, df.doJWT(http.MethodGet, "/auth/device/info?code=ZZZZ-ZZZZ", "").Code)
	rec := df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"nonexistent-device-code"}`)
	assert.Equal(t, http.StatusGone, rec.Code)
	assert.Contains(t, rec.Body.String(), "expired_token")

	// Start a session for deny flow.
	rec = df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"CLI"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var denySess service.StartDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &denySess))
	t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, denySess.UserCode) })

	rec = df.doJWT(http.MethodPost, "/auth/device/deny", `{"user_code":"`+denySess.UserCode+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"denied"`)

	// Poll after deny -> 403 access_denied.
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"`+denySess.DeviceCode+`"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "access_denied")
	// Info/approve after deny -> 410 Gone.
	assert.Equal(t, http.StatusGone, df.doJWT(http.MethodGet, "/auth/device/info?code="+denySess.UserCode, "").Code)

	// Foreign workspace, consent-scope boundary & viewer role clamping on approve.
	rec = df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"BB","scopes":["read","write"]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var rbacSess service.StartDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbacSess))
	t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, rbacSess.UserCode) })

	// Approving a scope not requested by /auth/device/start -> 400, code stays pending.
	b, _ := json.Marshal(map[string]any{"user_code": rbacSess.UserCode, "workspace_id": df.ws, "scopes": []string{"read", "human_gate:answer"}})
	assert.Equal(t, http.StatusBadRequest, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)

	// Stranger workspace -> 403, code stays pending.
	b, _ = json.Marshal(map[string]any{"user_code": rbacSess.UserCode, "workspace_id": df.strangerWS, "scopes": []string{"read"}})
	assert.Equal(t, http.StatusForbidden, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)

	// Viewer requesting write -> 403, code stays pending.
	b, _ = json.Marshal(map[string]any{"user_code": rbacSess.UserCode, "workspace_id": df.viewerWS, "scopes": []string{"read", "write"}})
	assert.Equal(t, http.StatusForbidden, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)

	// Viewer requesting read-only -> 200 OK, and resulting read-only PAT can STILL revoke itself via DELETE /me/tokens/self!
	b, _ = json.Marshal(map[string]any{"user_code": rbacSess.UserCode, "workspace_id": df.viewerWS, "scopes": []string{"read"}})
	require.Equal(t, http.StatusOK, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)

	rec = df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"`+rbacSess.DeviceCode+`"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var roPoll service.PollDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &roPoll))
	assert.Equal(t, []string{"read"}, roPoll.Scopes)

	// Read-only PAT can revoke itself (no write scope required for DELETE /me/tokens/self).
	require.Equal(t, http.StatusNoContent, df.doPAT(http.MethodDelete, "/me/tokens/self", roPoll.Token, "").Code)
	assert.Equal(t, http.StatusUnauthorized, df.doPAT(http.MethodGet, "/me/tokens/self", roPoll.Token, "").Code)

	// Expired code -> 410 Gone across info, approve, deny, poll.
	rec = df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"ExpiryTest"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var expSess service.StartDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &expSess))
	t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, expSess.UserCode) })

	df.advance(service.DeviceAuthCodeTTL + time.Second)
	assert.Equal(t, http.StatusGone, df.doJWT(http.MethodGet, "/auth/device/info?code="+expSess.UserCode, "").Code)
	b, _ = json.Marshal(map[string]any{"user_code": expSess.UserCode, "workspace_id": df.ws, "scopes": []string{"read"}})
	assert.Equal(t, http.StatusGone, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)
	assert.Equal(t, http.StatusGone, df.doJWT(http.MethodPost, "/auth/device/deny", `{"user_code":"`+expSess.UserCode+`"}`).Code)
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"`+expSess.DeviceCode+`"}`)
	assert.Equal(t, http.StatusGone, rec.Code)
	assert.Contains(t, rec.Body.String(), "expired_token")

	// CleanupExpired deletes rows past retention while leaving fresh rows intact.
	df.advance(service.DeviceAuthCleanupRetention + time.Minute)
	deleted, err := df.deviceSvc.CleanupExpired(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, deleted, int64(1))
	var remaining int
	require.NoError(t, df.db.Get(&remaining, `SELECT count(*) FROM device_auth_codes WHERE user_code=$1`, expSess.UserCode))
	assert.Zero(t, remaining)

	// Approved code that expires before poll -> poll scrubs encrypted_token and returns 410 expired_token.
	rec = df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"ApprovedExpiry"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var appExp service.StartDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &appExp))
	t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, appExp.UserCode) })
	b, _ = json.Marshal(map[string]any{"user_code": appExp.UserCode, "workspace_id": df.ws, "scopes": []string{"read"}})
	require.Equal(t, http.StatusOK, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)
	df.advance(service.DeviceAuthApprovedTTL + time.Second)
	rec = df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"`+appExp.DeviceCode+`"}`)
	assert.Equal(t, http.StatusGone, rec.Code)
	var scrubbed *string
	require.NoError(t, df.db.Get(&scrubbed, `SELECT encrypted_token FROM device_auth_codes WHERE user_code=$1`, appExp.UserCode))
	assert.Nil(t, scrubbed, "poll on expired approved code must scrub encrypted_token")

	// Malformed JSON and missing required fields return 400 Bad Request across all endpoints.
	assert.Equal(t, http.StatusBadRequest, df.doPublic(http.MethodPost, "/auth/device/start", `{bad`).Code)
	assert.Equal(t, http.StatusBadRequest, df.doPublic(http.MethodPost, "/auth/device/start", `{}`).Code)
	assert.Equal(t, http.StatusBadRequest, df.doPublic(http.MethodPost, "/auth/device/poll", `{bad`).Code)
	assert.Equal(t, http.StatusBadRequest, df.doPublic(http.MethodPost, "/auth/device/poll", `{}`).Code)
	assert.Equal(t, http.StatusBadRequest, df.doJWT(http.MethodGet, "/auth/device/info", "").Code)
	assert.Equal(t, http.StatusBadRequest, df.doJWT(http.MethodPost, "/auth/device/approve", `{bad`).Code)
	assert.Equal(t, http.StatusBadRequest, df.doJWT(http.MethodPost, "/auth/device/deny", `{bad`).Code)

	// Handler-level unauthorized guard (missing user_id in echo context -> 401).
	devH := NewDeviceAuthHandler(df.deviceSvc)
	e := echo.New()
	for _, fn := range []func(echo.Context) error{devH.Info, devH.Approve, devH.Deny} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		recUnauth := httptest.NewRecorder()
		require.NoError(t, fn(e.NewContext(req, recUnauth)))
		assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)
	}
}

func TestDeviceAuth_ConcurrentPoll_StrictlyOneWinner_DB(t *testing.T) {
	df := newDeviceAuthFixture(t, DeviceAuthRateLimits{})

	rec := df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"RaceClient"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var sess service.StartDeviceAuthResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sess))
	t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, sess.UserCode) })

	b, _ := json.Marshal(map[string]any{"user_code": sess.UserCode, "workspace_id": df.ws, "scopes": []string{"read"}})
	require.Equal(t, http.StatusOK, df.doJWT(http.MethodPost, "/auth/device/approve", string(b)).Code)

	const workers = 5
	codes := make([]int, workers)
	tokens := make([]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	pollBody := `{"device_code":"` + sess.DeviceCode + `"}`
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			r := df.doPublic(http.MethodPost, "/auth/device/poll", pollBody)
			codes[idx] = r.Code
			var out service.PollDeviceAuthResult
			_ = json.Unmarshal(r.Body.Bytes(), &out)
			tokens[idx] = out.Token
		}(i)
	}
	wg.Wait()

	winners := 0
	gone := 0
	for i := 0; i < workers; i++ {
		switch codes[i] {
		case http.StatusOK:
			winners++
			assert.NotEmpty(t, tokens[i])
		case http.StatusGone:
			gone++
			assert.Empty(t, tokens[i])
		default:
			t.Fatalf("unexpected poll status %d", codes[i])
		}
	}
	assert.Equal(t, 1, winners, "exactly one concurrent poll may receive the token")
	assert.Equal(t, workers-1, gone, "all losing concurrent polls must receive 410 expired_token")
}

func TestDeviceAuth_RateLimited_DB(t *testing.T) {
	for _, ipTrusted := range []bool{true, false} {
		name := "trusted_ip"
		if !ipTrusted {
			name = "untrusted_ip_global_fallback"
		}
		t.Run(name, func(t *testing.T) {
			df := newDeviceAuthFixture(t, DeviceAuthRateLimits{
				Enabled:   true,
				IPTrusted: ipTrusted,
				StartRPM:  2,
				PollRPM:   2,
			})

			var lastCode string
			for i := 0; i < 2; i++ {
				rec := df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"RL"}`)
				require.Equal(t, http.StatusOK, rec.Code)
				var out service.StartDeviceAuthResult
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
				lastCode = out.DeviceCode
				uCode := out.UserCode
				t.Cleanup(func() { _, _ = df.db.Exec(`DELETE FROM device_auth_codes WHERE user_code=$1`, uCode) })
			}
			// 3rd start within 1 minute hits HTTP 429 rate limit.
			rec := df.doPublic(http.MethodPost, "/auth/device/start", `{"client_name":"RL"}`)
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)

			// Poll rate limit: 2 allowed, 3rd hits HTTP 429 from middleware (both trusted and untrusted IP).
			for i := 0; i < 2; i++ {
				r := df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"`+lastCode+`"}`)
				assert.NotEqual(t, http.StatusInternalServerError, r.Code)
				df.advance(6 * time.Second)
			}
			rec = df.doPublic(http.MethodPost, "/auth/device/poll", `{"device_code":"`+lastCode+`"}`)
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		})
	}
}
