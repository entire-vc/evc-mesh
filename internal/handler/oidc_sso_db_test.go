package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func TestOIDCSSOHandler_Postgres(t *testing.T) {
	db := oauthE2ETestDB(t)
	ctx := t.Context()
	users := postgres.NewUserRepo(db)
	workspaces := postgres.NewWorkspaceRepo(db)
	members := postgres.NewWorkspaceMemberRepo(db)
	identities := postgres.NewUserIdentityRepo(db)
	invites := postgres.NewInviteRepo(db)
	const secret = "oidc-sso-db-test-secret"
	authSvc := auth.NewService(users, postgres.NewRefreshTokenRepo(db), workspaces, members, secret)
	inviteSvc := service.NewInviteService(invites, users, members, workspaces, nil, authSvc, "", service.WithInviteSSOOnly(true))
	inviteHandler := NewInviteHandler(inviteSvc, authSvc).WithSSOOnly(true)

	for _, scenario := range []string{"concurrent_first_and_repeat", "invite"} {
		t.Run(scenario, func(t *testing.T) {
			email := "oidc-" + uuid.NewString() + "@example.com"
			issuer := newHandlerOIDCIdP(t, email)
			sso := auth.NewOIDCSSOService(auth.OIDCSSOConfig{
				Issuer: issuer, ClientID: "mesh-client", JWTSecret: secret,
				RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback",
			}, authSvc, identities)
			h := NewOIDCSSOHandler(sso, authSvc)
			e := echo.New()
			e.GET("/api/v1/auth/oidc/login", h.Login)
			e.GET("/api/v1/auth/oidc/callback", h.Callback)
			e.POST("/api/v1/invites/:token/accept", inviteHandler.Accept, mw.OptionalAuth(authSvc, nil, nil))

			var invite domain.WorkspaceInvite
			target := "/"
			if scenario == "invite" {
				ws, owner := seedRuntimeWorkspace(t, db)
				t.Cleanup(func() {
					_, _ = db.Exec("DELETE FROM workspaces WHERE id = $1", ws)
					_, _ = db.Exec("DELETE FROM users WHERE id = $1", owner)
				})
				invite = domain.WorkspaceInvite{
					ID: uuid.New(), WorkspaceID: ws, InvitedBy: &owner, Email: email,
					Role: domain.RoleMember, Token: uuid.NewString(),
					CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
				}
				require.NoError(t, invites.Create(ctx, &invite))
				target = "/accept-invite/" + invite.Token
			}
			t.Cleanup(func() {
				_, _ = db.Exec("DELETE FROM workspaces WHERE owner_id IN (SELECT id FROM users WHERE email = $1)", email)
				_, _ = db.Exec("DELETE FROM users WHERE email = $1", email)
			})

			callback := func() *http.Request {
				login := httptest.NewRecorder()
				e.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?invite="+invite.Token, http.NoBody))
				require.Equal(t, http.StatusFound, login.Code)
				loc, err := url.Parse(login.Header().Get("Location"))
				require.NoError(t, err)
				req := oidcCallbackRequest(loc)
				cookie := findCookieByName(login, oidcTxCookieName)
				require.NotNil(t, cookie)
				req.AddCookie(cookie)
				return req
			}
			var userID uuid.UUID
			checkLogin := func(rec *httptest.ResponseRecorder) string {
				require.Equal(t, http.StatusFound, rec.Code)
				require.Equal(t, target, rec.Header().Get("Location"))
				cookie := findCookieByName(rec, refreshCookieName)
				require.NotNil(t, cookie)
				require.True(t, cookie.HttpOnly)
				pair, err := authSvc.RefreshTokens(ctx, cookie.Value)
				require.NoError(t, err)
				claims, err := authSvc.ValidateAccessToken(pair.AccessToken)
				require.NoError(t, err)
				if userID == uuid.Nil {
					userID = uuid.MustParse(claims.Subject)
				}
				require.Equal(t, userID.String(), claims.Subject)
				return pair.AccessToken
			}

			if invite.Token == "" {
				results := make([]*httptest.ResponseRecorder, 4)
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range results {
					req := callback()
					results[i] = httptest.NewRecorder()
					wg.Go(func() {
						<-start
						e.ServeHTTP(results[i], req)
					})
				}
				close(start)
				wg.Wait()
				for _, rec := range results {
					checkLogin(rec)
				}
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, callback())
			access := checkLogin(rec)
			identity, err := identities.GetByIssuerSubject(ctx, issuer, "oidc-sub-1")
			require.NoError(t, err)
			require.NotNil(t, identity)
			require.Equal(t, userID, identity.UserID)
			ws, err := workspaces.ListForUser(ctx, userID)
			require.NoError(t, err)
			if invite.Token == "" {
				require.Len(t, ws, 1)
				require.Equal(t, userID, ws[0].OwnerID)
				return
			}
			require.Empty(t, ws)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/"+invite.Token+"/accept", http.NoBody)
			req.Header.Set("Authorization", "Bearer "+access)
			accepted := httptest.NewRecorder()
			e.ServeHTTP(accepted, req)
			require.Equal(t, http.StatusOK, accepted.Code, accepted.Body.String())
			member, err := members.GetByWorkspaceAndUser(ctx, invite.WorkspaceID, userID)
			require.NoError(t, err)
			require.NotNil(t, member)
			require.Equal(t, invite.Role, member.Role)
			stored, err := invites.GetByToken(ctx, invite.Token)
			require.NoError(t, err)
			require.NotNil(t, stored.AcceptedAt)
		})
	}
}
