package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions/catalog"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const (
	runnerSyncRoute    = "/api/v1/extensions/catalog/sync-runner"
	runnerRefreshRoute = "/api/v1/extensions/catalog/refresh"
	runnerUpdatesRoute = "/api/v1/extensions/updates"
	syncJobTestKey     = "agk_fleet_syncjob"
	otherTestKey       = "agk_fleet_other"
	syncGeneratedAt    = "2026-12-11T00:00:00Z"
)

type syncKeyAuth struct {
	service.AgentService
	job, other uuid.UUID
}

func (a syncKeyAuth) Authenticate(_ context.Context, workspace, key string) (*domain.Agent, error) {
	if workspace == "fleet" {
		switch key {
		case syncJobTestKey:
			return &domain.Agent{ID: a.job}, nil
		case otherTestKey:
			return &domain.Agent{ID: a.other}, nil
		}
	}
	return nil, apierror.Unauthorized("invalid test key")
}

func (a syncKeyAuth) AuthenticateAccessToken(context.Context, string) (*domain.Agent, error) {
	// Deliberately return the allowlisted UUID: a Bearer credential cannot
	// impersonate X-Agent-Key by putting an arbitrary value in that header.
	return &domain.Agent{ID: a.job}, nil
}

type syncCatalogReply struct {
	status    int
	body      []byte
	signature string
}

type syncHTTPFixture struct {
	e         *echo.Echo
	client    *catalog.Client
	legacy    *repoFixture
	key       ed25519.PrivateKey
	want      catalog.RunnerReleaseIdentity
	reply     atomic.Pointer[syncCatalogReply]
	requests  atomic.Int32
	callbacks atomic.Int32
	adminJWT  string
	memberJWT string
}

type syncAdminChecker uuid.UUID

func (admin syncAdminChecker) IsInstanceAdmin(_ context.Context, id uuid.UUID) (bool, error) {
	return id == uuid.UUID(admin), nil
}

func newSyncHTTPFixture(t *testing.T, enabled bool) *syncHTTPFixture {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	f := &syncHTTPFixture{
		e: echo.New(), legacy: newRepoFixture(t, true), key: key,
		want: catalog.RunnerReleaseIdentity{Version: "0.2.218", CommitSHA: strings.Repeat("a", 40), ArtifactSHA256: strings.Repeat("b", 64)},
	}
	spark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/mesh-extensions/catalog.json" || r.URL.Query().Get("mesh_api") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply := f.reply.Load()
		if reply == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(catalog.SignatureHeader, reply.signature)
		w.WriteHeader(reply.status)
		_, _ = w.Write(reply.body)
	}))
	t.Cleanup(spark.Close)
	f.client = catalog.NewClient(func() string { return spark.URL }, func() string {
		return base64.StdEncoding.EncodeToString(pub)
	})
	f.client.OnRefresh = func(context.Context, *catalog.Catalog) { f.callbacks.Add(1) }
	f.legacy.h.WithCatalogRefresh(func(ctx context.Context) (catalog.Receipt, error) {
		return f.client.RefreshNow(ctx, 1)
	})
	jwtKey := make([]byte, 32)
	_, err = rand.Read(jwtKey)
	require.NoError(t, err)
	authSvc := auth.NewService(nil, nil, nil, nil, string(jwtKey))
	adminID := uuid.New()
	f.legacy.h.admins = syncAdminChecker(adminID)
	signJWT := func(id uuid.UUID) string {
		claims := jwt.RegisteredClaims{Subject: id.String(), Issuer: "evc-mesh", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(jwtKey)
		require.NoError(t, err)
		return token
	}
	f.adminJWT, f.memberJWT = signJWT(adminID), signJWT(uuid.New())
	agents := syncKeyAuth{job: uuid.New(), other: uuid.New()}
	allowed := uuid.Nil
	if enabled {
		allowed = agents.job
	}
	f.e.Use(middleware.DualAuth(authSvc, agents, agents))
	f.e.POST(runnerSyncRoute, NewRunnerCatalogSyncHandler(f.client, allowed))
	f.e.POST(runnerRefreshRoute, f.legacy.h.RefreshCatalog, middleware.RequireUserAuth())
	f.e.GET(runnerUpdatesRoute, f.legacy.h.Updates, middleware.RequireUserAuth())
	return f
}

func (f *syncHTTPFixture) setCatalog(t *testing.T, key ed25519.PrivateKey, entries ...catalog.Entry) syncCatalogReply {
	t.Helper()
	body, err := json.Marshal(catalog.Catalog{Schema: 1, GeneratedAt: syncGeneratedAt, Extensions: entries})
	require.NoError(t, err)
	reply := syncCatalogReply{
		status: http.StatusOK, body: body,
		signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, body)),
	}
	f.reply.Store(&reply)
	return reply
}

func (f *syncHTTPFixture) call(method, route, key, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, route, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if key != "" {
		req.Header.Set("X-Agent-Key", key)
	}
	if bearer != "" {
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.e.ServeHTTP(rec, req)
	return rec
}

func runnerRelease(want catalog.RunnerReleaseIdentity) catalog.Release {
	return catalog.Release{Version: want.Version, CommitSHA: want.CommitSHA, ArtifactSHA256: &want.ArtifactSHA256}
}

func callRunnerSync(t *testing.T, f *syncHTTPFixture, want catalog.RunnerReleaseIdentity) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(want)
	require.NoError(t, err)
	return f.call(http.MethodPost, runnerSyncRoute, syncJobTestKey, "", string(body))
}

func assertRunnerSyncError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var body apierror.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, code, body.ErrorCode)
}

func TestRunnerCatalogSyncSignedReceipt(t *testing.T) {
	f := newSyncHTTPFixture(t, true)
	release := runnerRelease(f.want)
	signed := f.setCatalog(t, f.key, catalog.Entry{ID: domain.RunnerExtensionID,
		Latest: catalog.Release{Version: "0.2.219"}, Releases: []catalog.Release{release}})
	installed := domain.InstalledExtension{ExtensionID: domain.RunnerExtensionID, Version: "0.2.217", CommitSHA: strings.Repeat("c", 40)}
	stored := installed
	f.legacy.repo.rows[domain.RunnerExtensionID] = &stored
	start := time.Now()
	first := callRunnerSync(t, f, f.want)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var result runnerCatalogSyncResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &result))
	require.Equal(t, "verified", result.Status)
	require.True(t, result.Refreshed)
	require.Equal(t, domain.RunnerExtensionID, result.ExtensionID)
	require.Equal(t, f.want, result.RunnerReleaseIdentity)
	require.WithinRange(t, result.Receipt.FetchedAt, start, time.Now())
	require.Equal(t, syncGeneratedAt, result.Receipt.GeneratedAt)
	digest := sha256.Sum256(signed.body)
	require.Equal(t, hex.EncodeToString(digest[:]), result.Receipt.ContentSHA256)
	require.Equal(t, signed.signature, result.Receipt.Signature)
	require.EqualValues(t, 1, f.requests.Load())

	second := callRunnerSync(t, f, f.want)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	var repeat runnerCatalogSyncResponse
	require.NoError(t, json.Unmarshal(second.Body.Bytes(), &repeat))
	result.Status, result.Refreshed = "already_verified", false
	require.Equal(t, result, repeat)
	require.EqualValues(t, 1, f.requests.Load())

	forged := f.want
	forged.Version = "0.2.219"
	_, unpinnedKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	f.setCatalog(t, unpinnedKey, catalog.Entry{ID: domain.RunnerExtensionID, Latest: runnerRelease(forged)})
	assertRunnerSyncError(t, callRunnerSync(t, f, forged), http.StatusBadGateway, "service_unavailable")
	require.EqualValues(t, 2, f.requests.Load())
	f.reply.Store(nil)
	assertRunnerSyncError(t, callRunnerSync(t, f, forged), http.StatusBadGateway, "service_unavailable")
	require.EqualValues(t, 3, f.requests.Load())

	lastGood := callRunnerSync(t, f, f.want)
	require.Equal(t, http.StatusOK, lastGood.Code, lastGood.Body.String())
	require.JSONEq(t, second.Body.String(), lastGood.Body.String())
	require.EqualValues(t, 3, f.requests.Load())
	require.Zero(t, f.callbacks.Load())
	row, err := f.legacy.repo.Get(context.Background(), domain.RunnerExtensionID)
	require.NoError(t, err)
	require.Equal(t, &installed, row)
}

func TestRunnerCatalogSyncConcurrentRequests(t *testing.T) {
	f := newSyncHTTPFixture(t, true)
	want := f.want
	want.Version = "0.2.218-rc.1+build.02"
	f.setCatalog(t, f.key, catalog.Entry{ID: domain.RunnerExtensionID, Latest: runnerRelease(want)})
	body, err := json.Marshal(want)
	require.NoError(t, err)
	const calls = 8
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, calls)
	for range calls {
		go func() {
			<-start
			responses <- f.call(http.MethodPost, runnerSyncRoute, syncJobTestKey, "", string(body))
		}()
	}
	close(start)
	statuses := map[string]int{}
	for range calls {
		rec := <-responses
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result runnerCatalogSyncResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.Equal(t, want, result.RunnerReleaseIdentity)
		statuses[result.Status]++
	}
	require.Equal(t, map[string]int{"verified": 1, "already_verified": calls - 1}, statuses)
	require.EqualValues(t, 1, f.requests.Load())
}

func TestRunnerCatalogSyncConflicts(t *testing.T) {
	for _, name := range []string{"release_not_found", "release_mismatch", "release_revoked", "wrong artifact", "missing artifact"} {
		t.Run(name, func(t *testing.T) {
			f := newSyncHTTPFixture(t, true)
			release := runnerRelease(f.want)
			code := name
			switch name {
			case "release_not_found":
				release.Version = "0.2.217"
			case "release_mismatch":
				release.CommitSHA = strings.Repeat("c", 40)
			case "release_revoked":
				release.Yanked = true
			case "wrong artifact":
				digest := strings.Repeat("d", 64)
				release.ArtifactSHA256, code = &digest, "release_mismatch"
			case "missing artifact":
				release.ArtifactSHA256, code = nil, "release_mismatch"
			}
			f.setCatalog(t, f.key, catalog.Entry{ID: domain.RunnerExtensionID, Latest: release},
				catalog.Entry{ID: "different-extension", Latest: runnerRelease(f.want)})
			assertRunnerSyncError(t, callRunnerSync(t, f, f.want), http.StatusConflict, code)
			require.EqualValues(t, 1, f.requests.Load())
			require.Zero(t, f.callbacks.Load())
		})
	}
}

func TestRunnerCatalogSyncGuardsAndLegacyRoutes(t *testing.T) {
	f := newSyncHTTPFixture(t, true)
	f.setCatalog(t, f.key, catalog.Entry{ID: domain.RunnerExtensionID, Latest: runnerRelease(f.want)})
	input, err := json.Marshal(f.want)
	require.NoError(t, err)
	valid := string(input)

	for _, tc := range []struct {
		name, key, token string
		status           int
	}{
		{"missing key", "", "", http.StatusUnauthorized},
		{"invalid key", "agk_fleet_invalid", "", http.StatusUnauthorized},
		{"other agent", otherTestKey, "", http.StatusForbidden},
		{"human", "", f.memberJWT, http.StatusForbidden},
		{"FleetAdmin", "", f.adminJWT, http.StatusForbidden},
		{"OAuth with a header", "fake", "mot_fixture", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.call(http.MethodPost, runnerSyncRoute, tc.key, tc.token, valid)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
		})
	}
	for _, invalid := range []string{
		"", `null`, `{}`, `{"version":"0.2.218"}`,
		strings.Replace(valid, `"version"`, `"Version"`, 1),
		strings.Replace(valid, `"0.2.218"`, `"v0.2.218"`, 1),
		strings.Replace(valid, `"0.2.218"`, `"0.02.218"`, 1),
		strings.Replace(valid, `"0.2.218"`, `"0.2.218-01"`, 1),
		strings.Replace(valid, f.want.CommitSHA, strings.Repeat("g", 40), 1),
		strings.Replace(valid, f.want.ArtifactSHA256, strings.Repeat("b", 63), 1),
		strings.TrimSuffix(valid, "}") + `,"extension_id":"agent-runner"}`,
		strings.TrimSuffix(valid, "}") + `,"version":"0.2.218"}`,
		valid + " {}",
		strings.Repeat(" ", runnerSyncMaxBody) + valid,
	} {
		rec := f.call(http.MethodPost, runnerSyncRoute, syncJobTestKey, "", invalid)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}
	require.Zero(t, f.requests.Load())

	disabled := newSyncHTTPFixture(t, false)
	disabledResponse := disabled.call(http.MethodPost, runnerSyncRoute, syncJobTestKey, "", valid)
	require.Equal(t, http.StatusForbidden, disabledResponse.Code, disabledResponse.Body.String())
	require.Zero(t, disabled.requests.Load())

	for _, route := range []struct{ method, path string }{
		{http.MethodPost, runnerRefreshRoute}, {http.MethodGet, runnerUpdatesRoute},
	} {
		rec := f.call(route.method, route.path, syncJobTestKey, "", "")
		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		rec = f.call(route.method, route.path, "", f.memberJWT, "")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	}
	require.Zero(t, f.requests.Load())
	rec := f.call(http.MethodGet, runnerUpdatesRoute, "", f.adminJWT, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "updates")
	rec = f.call(http.MethodPost, runnerRefreshRoute, "", f.adminJWT, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"refreshed":true`)
	require.EqualValues(t, 1, f.requests.Load())
}
