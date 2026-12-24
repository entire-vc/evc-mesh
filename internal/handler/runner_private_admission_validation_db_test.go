package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/privateadmission"
)

type privateAdmissionUnreadableBody struct{}

func (privateAdmissionUnreadableBody) Read([]byte) (int, error) {
	return 0, errors.New("unreadable request body")
}

func TestRunnerPrivateAdmission_TransportValidationDB(t *testing.T) {
	f := newPAFixture(t, privateadmission.PolicyModeTest)
	checkedAt := f.now()
	f.repo.WithClock(func() time.Time { return checkedAt })
	// Positive control uses the real store and immutable evidence, then reads
	// the stored admission. All rejected requests below must leave it unchanged.
	rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "valid-submit", f.issuer, nil, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var admission privateadmission.AdmissionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &admission))
	params := map[string]string{
		"admission_id": admission.AdmissionID.String(),
		"operation_id": uuid.NewString(), "receipt_id": admission.ReceiptID.String(),
	}
	get := f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.issuer, params, nil)
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	var before privateadmission.AdmissionGetResponse
	require.NoError(t, json.Unmarshal(get.Body.Bytes(), &before))

	for _, route := range []struct {
		name   string
		method string
		bind   func(*RunnerPrivateAdmissionHandler) echo.HandlerFunc
		paths  []string
	}{
		{"submit", http.MethodPost, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.Submit }, []string{"ws_id"}},
		{"get", http.MethodGet, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.GetAdmission }, []string{"ws_id", "admission_id"}},
		{"revoke", http.MethodPost, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.Revoke }, []string{"ws_id", "admission_id"}},
		{"preflight", http.MethodPost, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.Preflight }, []string{"ws_id", "admission_id"}},
		{"begin", http.MethodPost, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.BeginOperation }, []string{"ws_id", "admission_id"}},
		{"operation", http.MethodGet, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.GetOperation }, []string{"ws_id", "admission_id", "operation_id"}},
		{"reconcile", http.MethodPost, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.Reconcile }, []string{"ws_id", "admission_id", "operation_id"}},
		{"rollback", http.MethodPost, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.Rollback }, []string{"ws_id", "admission_id", "operation_id"}},
		{"receipt", http.MethodGet, func(h *RunnerPrivateAdmissionHandler) echo.HandlerFunc { return h.GetReceipt }, []string{"ws_id", "admission_id", "receipt_id"}},
	} {
		t.Run(route.name, func(t *testing.T) {
			call := func(h *RunnerPrivateAdmissionHandler, body string, p map[string]string, mutate func(echo.Context)) *privateadmission.Error {
				t.Helper()
				r := f.call(h, route.bind(h), route.method, "/", body, "valid-key", f.issuer, p, mutate)
				var envelope struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(r.Body.Bytes(), &envelope))
				require.NotEmpty(t, envelope.Error.Code, r.Body.String())
				require.Equal(t, "no-store", r.Header().Get("Cache-Control"))
				return &privateadmission.Error{Status: r.Code, Code: envelope.Error.Code}
			}
			assertError := func(status int, code string, h *RunnerPrivateAdmissionHandler, body string, p map[string]string, mutate func(echo.Context)) {
				t.Helper()
				err := call(h, body, p, mutate)
				require.Equal(t, status, err.Status)
				require.Equal(t, code, err.Code)
			}
			assertError(503, privateadmission.CodeAdmissionUnavailable, NewRunnerPrivateAdmissionHandler(nil), "{}", params, nil)
			for _, auth := range []struct {
				status int
				code   string
				mutate func(echo.Context)
			}{
				{403, privateadmission.CodeActorNotAllowed, func(c echo.Context) { c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser) }},
				{403, privateadmission.CodeActorNotAllowed, func(c echo.Context) { c.Set(mw.ContextKeyOAuthConnectorUserID, f.userID) }},
				{403, privateadmission.CodeActorNotAllowed, func(c echo.Context) { c.Set(mw.ContextKeyUserPAT, &domain.UserAPIToken{}) }},
				{401, privateadmission.CodeUnauthenticated, func(c echo.Context) { c.Set(mw.ContextKeyAgentID, uuid.Nil) }},
				{401, privateadmission.CodeUnauthenticated, func(c echo.Context) { c.Set(mw.ContextKeyAgentID, "invalid-type") }},
			} {
				assertError(auth.status, auth.code, f.handler, "{}", params, auth.mutate)
			}
			for _, key := range route.paths {
				badParams := make(map[string]string, len(params)+1)
				for k, v := range params {
					badParams[k] = v
				}
				badParams[key] = "not-a-uuid"
				assertError(400, privateadmission.CodeInvalidAdmission, f.handler, "{}", badParams, nil)
			}
			if route.method == http.MethodPost {
				for _, body := range []string{"", strings.Repeat("x", maxPrivateAdmissionBodyBytes+1), "{", "{}"} {
					assertError(400, privateadmission.CodeInvalidAdmission, f.handler, body, params, nil)
				}
				assertError(400, privateadmission.CodeInvalidAdmission, f.handler, "{}", params, func(c echo.Context) {
					c.Request().Header.Set("Content-Type", "text/plain")
				})
				assertError(400, privateadmission.CodeInvalidAdmission, f.handler, "{}", params, func(c echo.Context) {
					c.Request().Body = io.NopCloser(privateAdmissionUnreadableBody{})
				})
				if route.name != "preflight" {
					for _, badKey := range []string{strings.Repeat("k", 257), "key\x01", "key\x7f", "key\xff"} {
						assertError(400, privateadmission.CodeInvalidAdmission, f.handler, "{}", params, func(c echo.Context) {
							c.Request().Header.Set("Idempotency-Key", badKey)
						})
					}
					if route.name != "revoke" {
						assertError(400, privateadmission.CodeInvalidAdmission, f.handler, "{}", params, func(c echo.Context) {
							c.Request().Header.Del("Idempotency-Key")
						})
					}
				}
			}
		})
	}
	get = f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.issuer, params, nil)
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	var after privateadmission.AdmissionGetResponse
	require.NoError(t, json.Unmarshal(get.Body.Bytes(), &after))
	require.Equal(t, before, after, "rejected requests must not mutate admission or durable history")
	var admissions, operations, receipts int
	require.NoError(t, f.db.Get(&admissions, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id = $1`, f.wsID))
	require.Equal(t, 1, admissions)
	require.NoError(t, f.db.Get(&operations, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id = $1`, admission.AdmissionID))
	require.Zero(t, operations)
	require.NoError(t, f.db.Get(&receipts, `SELECT count(*) FROM runner_private_admission_receipts WHERE admission_id = $1`, admission.AdmissionID))
	require.Equal(t, 1, receipts)
}
