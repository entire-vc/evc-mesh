package middleware

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
)

// RunnerPrivateAdmissionRouteMarker matches all routes of the private bootstrap
// admission API (Mesh Doc 577f22cf / 0111f020).
const RunnerPrivateAdmissionRouteMarker = "/workspaces/:ws_id/runner-private-admissions"

const contextKeyRunnerPrivateAdmissionOwn = "runner_private_admission_own_answer"

// MarkRunnerPrivateAdmissionOwn marks the current response as already formatted
// by RunnerPrivateAdmissionHandler (either success JSON or closed error envelope).
func MarkRunnerPrivateAdmissionOwn(c echo.Context) {
	c.Set(contextKeyRunnerPrivateAdmissionOwn, true)
}

// RunnerPrivateAdmissionRequestID returns the request ID header if present, or
// generates a fresh UUID so every closed error envelope carries request_id.
func RunnerPrivateAdmissionRequestID(c echo.Context) string {
	if rid := strings.TrimSpace(c.Response().Header().Get(echo.HeaderXRequestID)); rid != "" {
		return rid
	}
	if rid := strings.TrimSpace(c.Request().Header.Get(echo.HeaderXRequestID)); rid != "" {
		return rid
	}
	return uuid.NewString()
}

// RunnerPrivateAdmissionError writes the closed error envelope:
//
//	{"error":{"code":"<code>","message":"<message>"},"request_id":"<id>"}
func RunnerPrivateAdmissionError(c echo.Context, status int, code, message string) error {
	MarkRunnerPrivateAdmissionOwn(c)
	reqID := RunnerPrivateAdmissionRequestID(c)
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
		"request_id": reqID,
	})
}

// RunnerPrivateAdmissionEnvelope runs early on the protected API group so that
// authentication, workspace membership, and other middleware refusals on
// /workspaces/:ws_id/runner-private-admissions* always return the contract's
// closed JSON error envelope without leaking internal details or credentials.
func RunnerPrivateAdmissionEnvelope() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if !strings.Contains(c.Path(), RunnerPrivateAdmissionRouteMarker) {
				return next(c)
			}
			res := c.Response()
			orig := res.Writer
			bw := &bufferedWriter{h: http.Header{}}
			res.Writer = bw
			err := next(c)
			res.Writer = orig

			status := bw.status
			var he *echo.HTTPError
			switch {
			case err != nil && errors.As(err, &he):
				status = he.Code
			case err != nil:
				status = http.StatusServiceUnavailable
			case status == 0:
				status = http.StatusOK
			}
			res.Committed, res.Size, res.Status = false, 0, 0

			if own, _ := c.Get(contextKeyRunnerPrivateAdmissionOwn).(bool); own && err == nil {
				for k, v := range bw.h {
					orig.Header()[k] = v
				}
				res.WriteHeader(status)
				_, _ = res.Write(bw.buf.Bytes())
				return nil
			}

			switch status {
			case http.StatusUnauthorized:
				return RunnerPrivateAdmissionError(c, http.StatusUnauthorized, "unauthenticated", "authentication required")
			case http.StatusForbidden:
				return RunnerPrivateAdmissionError(c, http.StatusForbidden, "actor_not_allowed", "actor or workspace is not allowed")
			case http.StatusNotFound:
				return RunnerPrivateAdmissionError(c, http.StatusNotFound, "admission_not_found", "resource not found")
			case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge:
				return RunnerPrivateAdmissionError(c, http.StatusBadRequest, "invalid_admission", "invalid admission request")
			default:
				return RunnerPrivateAdmissionError(c, http.StatusServiceUnavailable, "admission_unavailable", "private admission service is unavailable")
			}
		}
	}
}
