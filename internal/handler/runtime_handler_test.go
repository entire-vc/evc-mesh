package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mw "github.com/entire-vc/evc-mesh/internal/middleware"
)

// The body checks run before the repository is touched, so a handler with a nil
// repository proves every case below is refused at the HTTP boundary.
func TestRuntimeHandlerRefusesMalformedBodiesBeforeRepository(t *testing.T) {
	e := echo.New()
	e.HTTPErrorHandler = NewHTTPErrorHandler(e.DefaultHTTPErrorHandler)
	h := NewRuntimeHandler(nil)
	e.PUT("/workspaces/:ws_id/runtime", h.Save)
	e.POST("/workspaces/:ws_id/runtime/restore", h.Restore)
	e.POST("/workspaces/:ws_id/runtime/controllers/:controller_ref/report", h.Report)
	e.GET("/workspaces/:ws_id/runtime/controllers/:controller_ref/desired", h.Desired)
	e.POST("/workspaces/:ws_id/runtime/controllers/:controller_ref/quota-observations", h.ReportQuota)
	e.PUT("/workspaces/:ws_id/runtime/bindings/:binding_id/admission", h.Admit)
	e.PUT("/workspaces/:ws_id/runtime/bindings/:binding_id/policy", h.SetPolicy)
	e.POST("/workspaces/:ws_id/runtime/bindings/:binding_id/preview", h.Preview)
	e.POST("/workspaces/:ws_id/runtime/artifacts/:provenance_artifact_id/provenance", h.Provenance)
	e.GET("/workspaces/:ws_id/runtime/capacity", h.Capacity)
	e.GET("/workspaces/:ws_id/runtime/revisions", h.Revisions)
	e.GET("/workspaces/:ws_id/runtime/bindings/:binding_id/reservations", h.ListReservations)
	e.POST("/workspaces/:ws_id/runtime/bindings/:binding_id/reservations", h.AcquireReservation)
	e.GET("/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id", h.GetReservation)
	e.POST("/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/consume", h.ConsumeReservation)
	e.POST("/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/release", h.ReleaseReservation)

	ws := uuid.New().String()
	owner := "?resource_owner_workspace_id=" + uuid.New().String()
	rid := uuid.New().String()
	reservation := "/workspaces/" + ws + "/runtime/bindings/b/reservations/" + rid
	reservations := "/workspaces/" + ws + "/runtime/bindings/b/reservations" + owner
	acquire := `{"idempotency_key":"k","profile_id":"p","task_id":"` + uuid.New().String() + `","checkout_generation":1,"checkout_request_id":null,"worker_ref":"w",` +
		`"expected_catalog_revision":1,"expected_catalog_digest":"d","expected_admission_revision":1,"expected_profile_revision":"rev-1","expected_pool_set_digest":"p","ttl_seconds":60}`
	cases := []struct {
		name, method, path, body string
	}{
		{"save missing if_revision", http.MethodPut, "/workspaces/" + ws + "/runtime", `{"enabled":true,"config":{}}`},
		{"save unknown secret field", http.MethodPut, "/workspaces/" + ws + "/runtime", `{"if_revision":0,"enabled":true,"config":{},"api_key":"x"}`},
		{"save invalid workspace", http.MethodPut, "/workspaces/not-a-uuid/runtime", `{"if_revision":0,"enabled":true,"config":{}}`},
		{"restore missing revision", http.MethodPost, "/workspaces/" + ws + "/runtime/restore", `{"if_revision":2}`},
		{"restore missing if_revision", http.MethodPost, "/workspaces/" + ws + "/runtime/restore", `{"revision":1}`},
		{"restore client config", http.MethodPost, "/workspaces/" + ws + "/runtime/restore", `{"if_revision":2,"revision":1,"config":{}}`},
		{"restore invalid workspace", http.MethodPost, "/workspaces/not-a-uuid/runtime/restore", `{"if_revision":2,"revision":1}`},
		{"report missing pools", http.MethodPost, "/workspaces/" + ws + "/runtime/controllers/runner-a/report", `{"schema_version":2,"revision":1,"digest":"d","status":"applied","capabilities":[],"emergency_paused":false}`},
		{"quota missing observations", http.MethodPost, "/workspaces/" + ws + "/runtime/controllers/runner-a/quota-observations", `{"schema_version":1}`},
		{"quota unknown field", http.MethodPost, "/workspaces/" + ws + "/runtime/controllers/runner-a/quota-observations", `{"schema_version":1,"observations":[],"token":"x"}`},
		{"quota explicit null", http.MethodPost, "/workspaces/" + ws + "/runtime/controllers/runner-a/quota-observations", `{"schema_version":1,"observations":[{"pool":"p","provider":"x","window":"5h","unit":"fraction","used_fraction":null,"observed_at":"2026-01-01T00:00:00Z","source":"s","confidence":"high","max_age_seconds":60,"status":"unknown"}]}`},
		{"quota invalid workspace", http.MethodPost, "/workspaces/nope/runtime/controllers/runner-a/quota-observations", `{"schema_version":1,"observations":[]}`},
		{"desired invalid workspace", http.MethodGet, "/workspaces/not-a-uuid/runtime/controllers/runner-a/desired", ``},
		{"admission without owner", http.MethodPut, "/workspaces/" + ws + "/runtime/bindings/b/admission", `{"if_revision":0,"enabled":true,"permitted_profiles":[]}`},
		{"admission missing profiles", http.MethodPut, "/workspaces/" + ws + "/runtime/bindings/b/admission" + owner, `{"if_revision":0,"enabled":true}`},
		{"policy without owner", http.MethodPut, "/workspaces/" + ws + "/runtime/bindings/b/policy", `{"if_revision":1,"policy":{}}`},
		{"policy missing if_revision", http.MethodPut, "/workspaces/" + ws + "/runtime/bindings/b/policy" + owner, `{"policy":{}}`},
		{"policy missing policy", http.MethodPut, "/workspaces/" + ws + "/runtime/bindings/b/policy" + owner, `{"if_revision":1}`},
		{"policy credential field", http.MethodPut, "/workspaces/" + ws + "/runtime/bindings/b/policy" + owner, `{"if_revision":1,"policy":{},"credential_ref":"x"}`},
		{"policy invalid workspace", http.MethodPut, "/workspaces/not-a-uuid/runtime/bindings/b/policy" + owner, `{"if_revision":1,"policy":{}}`},
		{"preview forged qa flag", http.MethodPost, "/workspaces/" + ws + "/runtime/bindings/b/preview" + owner, `{"purpose":"new_launch","required_capabilities":[],"qa_allowed":true}`},
		{"provenance invalid artifact", http.MethodPost, "/workspaces/" + ws + "/runtime/artifacts/nope/provenance", `{"controller_ref":"c","artifact_revision":"s","complete":true,"authors":[]}`},
		{"provenance artifact in body", http.MethodPost, "/workspaces/" + ws + "/runtime/artifacts/" + uuid.New().String() + "/provenance", `{"controller_ref":"c","artifact_id":"` + uuid.New().String() + `","artifact_revision":"s","complete":true,"authors":[]}`},
		{"preview missing capabilities", http.MethodPost, "/workspaces/" + ws + "/runtime/bindings/b/preview" + owner, `{"purpose":"new_launch"}`},

		{"capacity invalid workspace", http.MethodGet, "/workspaces/not-a-uuid/runtime/capacity", ""},
		{"revisions invalid workspace", http.MethodGet, "/workspaces/not-a-uuid/runtime/revisions", ""},
		{"revisions limit not a number", http.MethodGet, "/workspaces/" + ws + "/runtime/revisions?limit=x", ""},
		{"revisions limit zero", http.MethodGet, "/workspaces/" + ws + "/runtime/revisions?limit=0", ""},
		{"revisions limit above cap", http.MethodGet, "/workspaces/" + ws + "/runtime/revisions?limit=201", ""},
		{"capacity invalid agent", http.MethodGet, "/workspaces/" + ws + "/runtime/capacity?agent_id=nope", ""},
		{"capacity nil agent", http.MethodGet, "/workspaces/" + ws + "/runtime/capacity?agent_id=" + uuid.Nil.String(), ""},
		{"acquire invalid workspace", http.MethodPost, "/workspaces/nope/runtime/bindings/b/reservations" + owner, acquire},
		{"acquire without owner", http.MethodPost, "/workspaces/" + ws + "/runtime/bindings/b/reservations", acquire},
		{"list invalid workspace", http.MethodGet, "/workspaces/nope/runtime/bindings/b/reservations" + owner, ""},
		{"list without owner", http.MethodGet, "/workspaces/" + ws + "/runtime/bindings/b/reservations", ""},
		{"list invalid owner", http.MethodGet, "/workspaces/" + ws + "/runtime/bindings/b/reservations?resource_owner_workspace_id=nope", ""},
		{"list nil owner", http.MethodGet, "/workspaces/" + ws + "/runtime/bindings/b/reservations?resource_owner_workspace_id=" + uuid.Nil.String(), ""},
		{"list invalid task_id", http.MethodGet, reservations + "&task_id=nope", ""},
		{"list empty task_id", http.MethodGet, reservations + "&task_id=", ""},
		{"list duplicate task_id", http.MethodGet, reservations + "&task_id=" + uuid.New().String() + "&task_id=" + uuid.New().String(), ""},
		{"list nil task_id", http.MethodGet, reservations + "&task_id=" + uuid.Nil.String(), ""},
		{"acquire missing ttl", http.MethodPost, reservations, strings.Replace(acquire, `,"ttl_seconds":60`, "", 1)},
		{"acquire client-chosen pools", http.MethodPost, reservations, strings.Replace(acquire, `"ttl_seconds":60`, `"ttl_seconds":60,"pools":["x"]`, 1)},
		{"get without owner", http.MethodGet, "/workspaces/" + ws + "/runtime/bindings/b/reservations/" + rid, ""},
		{"get invalid reservation", http.MethodGet, "/workspaces/" + ws + "/runtime/bindings/b/reservations/nope" + owner, ""},
		{"get nil reservation", http.MethodGet, "/workspaces/" + ws + "/runtime/bindings/b/reservations/" + uuid.Nil.String() + owner, ""},
		{"consume invalid reservation", http.MethodPost, "/workspaces/" + ws + "/runtime/bindings/b/reservations/nope/consume" + owner, `{"fence":1,"checkout_generation":1,"run_lease_seconds":60}`},
		{"consume missing lease", http.MethodPost, reservation + "/consume" + owner, `{"fence":1,"checkout_generation":1}`},
		{"release without owner", http.MethodPost, reservation + "/release", `{"fence":1,"checkout_generation":1,"stopped":true,"proof":{"kind":"no_child"}}`},
		{"release missing proof", http.MethodPost, reservation + "/release" + owner, `{"fence":1,"checkout_request_id":null,"checkout_generation":1,"stopped":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "api_key", "refusal must not echo the rejected field value")
		})
	}
}

// AcquireReservation is handed a task in the body, which the workspace guard on
// the path never saw: a task outside the caller's projects is refused before the
// repository (nil here, so reaching it would panic), and so is a request that
// carries no access check at all.
func TestRuntimeAcquireReservationRequiresTaskProjectAccess(t *testing.T) {
	own, foreign := uuid.New(), uuid.New()
	onlyOwn := mw.ProjectAccessCheck{Task: func(id uuid.UUID) bool { return id == own }}
	h := NewRuntimeHandler(nil)
	body := func(task uuid.UUID) string {
		return `{"idempotency_key":"k","profile_id":"p","task_id":"` + task.String() + `","checkout_generation":1,"checkout_request_id":"` + uuid.New().String() + `","worker_ref":"w",` +
			`"expected_catalog_revision":1,"expected_catalog_digest":"d","expected_admission_revision":1,"expected_profile_revision":"rev-1","expected_pool_set_digest":"p","ttl_seconds":60}`
	}
	for _, tc := range []struct {
		name   string
		checks []mw.ProjectAccessCheck
	}{{"not a member", []mw.ProjectAccessCheck{onlyOwn}}, {"no check on the request", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/?resource_owner_workspace_id="+uuid.New().String(), strings.NewReader(body(foreign)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("ws_id", "binding_id")
			c.SetParamValues(uuid.New().String(), "b")
			for _, check := range tc.checks {
				mw.SetProjectAccess(c, check)
			}
			require.NoError(t, h.AcquireReservation(c))
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		})
	}
}
