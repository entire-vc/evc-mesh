package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/external"
	"github.com/entire-vc/evc-mesh/internal/extensions/uictx"
	"github.com/entire-vc/evc-mesh/internal/handler"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/pkg/encryption"
)

const benchmarkContextPath = "/api/v1/ext/tokenledger/benchmark-context"

func requestBenchmarkContext(e *echo.Echo, session, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, benchmarkContextPath, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if session != "" {
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+session)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestTokenLedgerBenchmarkContext_RequiresSession(t *testing.T) {
	e := echo.New()
	registerTokenLedgerBenchmarkRoute(&apiDeps{
		cfg: &config.Config{}, v1: e.Group("/api/v1"),
		authService:        auth.NewService(nil, nil, nil, nil, "benchmark-context-test"),
		extensionUIHandler: &handler.ExtensionUIHandler{},
		bodyWS:             mw.RequireBodyWorkspace(nil),
	})
	for _, session := range []string{"", "mpat_not-a-session", "invalid.jwt.value"} {
		rec := requestBenchmarkContext(e, session, `{"workspace_id":"`+uuid.NewString()+`"}`)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), `"token":`)
	}
}

func TestTokenLedgerBenchmarkContext_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL required; run make test-pkg PKG=./cmd/api")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Setenv(encryption.EnvKey, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	encryption.ResetForTest()
	t.Cleanup(encryption.ResetForTest)

	ctx := context.Background()
	users, workspaces := postgres.NewUserRepo(db), postgres.NewWorkspaceRepo(db)
	members, integrations := postgres.NewWorkspaceMemberRepo(db), postgres.NewIntegrationRepo(db)
	authService := auth.NewService(users, postgres.NewRefreshTokenRepo(db), workspaces, members, "benchmark-context-db-test")
	register := func() (uuid.UUID, uuid.UUID, string) {
		t.Helper()
		user, tokens, registerErr := authService.Register(ctx, "benchmark-"+uuid.NewString()+"@example.test", "Correct-Horse-Battery-Staple-1", "Benchmark tester")
		require.NoError(t, registerErr)
		ws, listErr := workspaces.ListForUser(ctx, user.ID)
		require.NoError(t, listErr)
		require.Len(t, ws, 1)
		return user.ID, ws[0].ID, tokens.AccessToken
	}
	_, enabledWorkspace, _ := register()
	_, foreignWorkspace, _ := register()
	userID, disabledWorkspace, session := register()
	now := time.Now()
	require.NoError(t, members.Create(ctx, &domain.WorkspaceMember{
		ID: uuid.New(), WorkspaceID: enabledWorkspace, UserID: userID, Role: "member", CreatedAt: now, UpdatedAt: now,
	}))
	for _, ws := range []uuid.UUID{enabledWorkspace, foreignWorkspace, disabledWorkspace} {
		require.NoError(t, integrations.Upsert(ctx, &domain.IntegrationConfig{
			ID: uuid.New(), WorkspaceID: ws, Provider: "tokenledger", IsActive: ws != disabledWorkspace,
			CreatedAt: now, UpdatedAt: now,
		}))
	}
	registry := extensions.NewRegistry()
	provider, err := external.NewProvider(extensions.Manifest{
		ID: "tokenledger", Runtime: "external",
		External: &extensions.External{BaseURLSetting: "tokenledger_url"},
	}, extensions.Deps{Conns: extensions.IntegrationConnections{Repo: integrations}}, nil, nil)
	require.NoError(t, err)
	require.NoError(t, registry.Register(provider))
	const origin = "https://mesh.example.test"
	signer := uictx.New(postgres.NewSigningKeyRepo(db), origin)
	extensionUI := handler.NewExtensionUIHandler(registry, signer, members, users, nil, nil, nil)
	e := echo.New()
	v1 := e.Group("/api/v1")
	v1.GET("/.well-known/jwks.json", extensionUI.JWKS)
	registerTokenLedgerBenchmarkRoute(&apiDeps{
		cfg: &config.Config{}, v1: v1, authService: authService,
		extensionUIHandler: extensionUI, bodyWS: mw.RequireBodyWorkspace(db),
	})

	rec := requestBenchmarkContext(e, session, `{"workspace_id":"`+enabledWorkspace.String()+`","aud":"tokenledger","scope":"benchmarks:write"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var issued struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &issued))
	require.NotEmpty(t, issued.Token)

	public := httptest.NewRecorder()
	e.ServeHTTP(public, httptest.NewRequest(http.MethodGet, "/api/v1/.well-known/jwks.json", http.NoBody))
	require.Equal(t, http.StatusOK, public.Code, public.Body.String())
	var jwks struct {
		Keys []struct{ Kid, X, Y string } `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(public.Body.Bytes(), &jwks))
	verify := func(audience string, at time.Time) (jwt.MapClaims, error) {
		t.Helper()
		claims := jwt.MapClaims{}
		_, verifyErr := jwt.ParseWithClaims(issued.Token, claims, func(token *jwt.Token) (any, error) {
			for _, key := range jwks.Keys {
				if key.Kid != token.Header["kid"] {
					continue
				}
				x, decodeErr := base64.RawURLEncoding.DecodeString(key.X)
				require.NoError(t, decodeErr)
				y, decodeErr := base64.RawURLEncoding.DecodeString(key.Y)
				require.NoError(t, decodeErr)
				return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{0x04}, x...), y...))
			}
			return nil, errors.New("unknown signing key")
		}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(origin), jwt.WithAudience(audience),
			jwt.WithExpirationRequired(), jwt.WithTimeFunc(func() time.Time { return at }))
		return claims, verifyErr
	}
	claims, err := verify("tokenledger-benchmarks", time.Now())
	require.NoError(t, err)
	aud, err := claims.GetAudience()
	require.NoError(t, err)
	require.Equal(t, jwt.ClaimStrings{"tokenledger-benchmarks"}, aud)
	require.Equal(t, "benchmarks:read", claims["scope"])
	require.Equal(t, enabledWorkspace.String(), claims["workspace_id"])
	require.Equal(t, userID.String(), claims["sub"])
	iat, err := claims.GetIssuedAt()
	require.NoError(t, err)
	require.NotNil(t, iat)
	exp, err := claims.GetExpirationTime()
	require.NoError(t, err)
	require.Equal(t, 60*time.Second, exp.Sub(iat.Time))
	require.Equal(t, exp.Unix(), issued.ExpiresAt.Unix())
	_, err = verify("tokenledger", time.Now())
	require.ErrorIs(t, err, jwt.ErrTokenInvalidAudience)
	_, err = verify("tokenledger-benchmarks", exp.Time)
	require.ErrorIs(t, err, jwt.ErrTokenExpired)

	for _, tc := range []struct {
		name   string
		body   string
		status int
		text   string
	}{
		{"foreign workspace", `{"workspace_id":"` + foreignWorkspace.String() + `"}`, http.StatusForbidden, "workspace access denied"},
		{"disabled extension", `{"workspace_id":"` + disabledWorkspace.String() + `"}`, http.StatusConflict, "the extension is not enabled"},
		{"missing workspace", `{}`, http.StatusBadRequest, "workspace_id is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := requestBenchmarkContext(e, session, tc.body)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.text)
			require.NotContains(t, rec.Body.String(), `"token":`)
		})
	}
}
