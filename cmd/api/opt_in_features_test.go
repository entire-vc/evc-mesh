package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/config"
)

func TestFleetOptInRoutesSkippedWhenUnconfigured(t *testing.T) {
	e := echo.New()
	v1 := e.Group("/api/v1")
	deps := &apiDeps{
		cfg: &config.Config{},
		e:   e,
		v1:  v1,
	}

	registerLeadAcceptRoutes(deps)
	registerGateIntakeRoutes(deps)

	assert.Empty(t, e.Routes(), "unconfigured fleet routes must not be registered")

	for _, tc := range []struct {
		method string
		path   string
		token  string
	}{
		{http.MethodGet, "/api/v1/lead-accept-context", "mlr_unconfigured"},
		{http.MethodPost, "/api/v1/lead-accept-registry/attestations", "mlp_unconfigured"},
		{http.MethodPost, "/api/v1/gate-intake", "mgi_unconfigured"},
		{http.MethodGet, "/api/v1/tasks", "mlr_unconfigured"},
		{http.MethodGet, "/api/v1/tasks", "mgi_unconfigured"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, http.NoBody)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should bypass Echo guards when unconfigured", tc.method, tc.path)
	}
}

func TestFleetOptInRoutesMountedWhenConfigured(t *testing.T) {
	e := echo.New()
	v1 := e.Group("/api/v1")
	deps := &apiDeps{
		cfg: &config.Config{
			LeadAccept: config.LeadAcceptConfig{
				Project:           "acme/app",
				WorkspaceID:       uuid.New(),
				EvidenceProjectID: uuid.New(),
			},
			GateIntake: config.GateIntakeConfig{
				ArticlePrefix: "https://blog.example.com/blog/",
				ProjectID:     12,
			},
		},
		e:  e,
		v1: v1,
	}

	registerLeadAcceptRoutes(deps)
	registerGateIntakeRoutes(deps)

	registered := map[string]bool{}
	for _, r := range e.Routes() {
		registered[r.Method+" "+r.Path] = true
	}
	require.True(t, registered["GET /api/v1/lead-accept-context"])
	require.True(t, registered["POST /api/v1/lead-accept-registry/attestations"])
	require.True(t, registered["POST /api/v1/gate-intake"])

	for _, tc := range []struct {
		path  string
		token string
	}{
		{"/api/v1/unrelated", "mlr_malformed"},
		{"/api/v1/unrelated", "mgi_malformed"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, http.NoBody)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "Echo guard must still reject malformed token %s when configured", tc.token)
	}
}

func TestBacklogPromotionAdvisorySweeperOptIn(t *testing.T) {
	assert.False(t, startBacklogPromotionAdvisorySweeper(nil))
	assert.False(t, startBacklogPromotionAdvisorySweeper(&apiDeps{cfg: &config.Config{}}))

	shutdown := make(chan struct{})
	defer close(shutdown)
	started := startBacklogPromotionAdvisorySweeper(&apiDeps{
		cfg: &config.Config{
			BacklogPromotion: config.BacklogPromotionConfig{AdvisoryEnabled: true},
		},
		schedulerShutdownCh: shutdown,
	})
	assert.True(t, started)

	src, err := os.ReadFile("jobs_sweepers.go")
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(src), "service.WithBacklogPromotionConfig(deps.cfg.BacklogPromotion)"),
		"advisory sweeper must receive BacklogPromotionConfig")
	assert.True(t, strings.Contains(string(src), "service.WithMonitorBacklogPromotionConfig(deps.cfg.BacklogPromotion)"),
		"monitor promotion sweeper must receive BacklogPromotionConfig")
}
