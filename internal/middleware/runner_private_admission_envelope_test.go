package middleware

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
)

func TestRunnerPrivateAdmissionEnvelope_ClosedErrorsAndPassthrough(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		err        error
		wantStatus int
		wantCode   string
	}{
		{"401 unauthenticated", http.StatusUnauthorized, nil, http.StatusUnauthorized, "unauthenticated"},
		{"403 actor_not_allowed", http.StatusForbidden, nil, http.StatusForbidden, "actor_not_allowed"},
		{"404 admission_not_found", http.StatusNotFound, nil, http.StatusNotFound, "admission_not_found"},
		{"400 invalid_admission", http.StatusBadRequest, nil, http.StatusBadRequest, "invalid_admission"},
		{"500 mapped to 503", http.StatusInternalServerError, nil, http.StatusServiceUnavailable, "admission_unavailable"},
		{"echo http error", 0, echo.NewHTTPError(http.StatusUnauthorized, "nope"), http.StatusUnauthorized, "unauthenticated"},
		{"generic error", 0, errors.New("boom"), http.StatusServiceUnavailable, "admission_unavailable"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/11111111-1111-4111-8111-111111111111/runner-private-admissions", http.NoBody)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath("/api/v1/workspaces/:ws_id/runner-private-admissions")

			h := RunnerPrivateAdmissionEnvelope()(func(c echo.Context) error {
				if tc.err != nil {
					return tc.err
				}
				return c.String(tc.status, "raw middleware error")
			})
			require.NoError(t, h(c))
			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

			var env struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
				RequestID string `json:"request_id"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			require.Equal(t, tc.wantCode, env.Error.Code)
			require.NotEmpty(t, env.RequestID)
		})
	}

	t.Run("non-matching route passes through untouched", func(t *testing.T) {
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/11111111-1111-4111-8111-111111111111/tasks", http.NoBody)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPath("/api/v1/workspaces/:ws_id/tasks")

		h := RunnerPrivateAdmissionEnvelope()(func(c echo.Context) error {
			return c.String(http.StatusForbidden, "ordinary-error")
		})
		require.NoError(t, h(c))
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, "ordinary-error", rec.Body.String())
	})
}
