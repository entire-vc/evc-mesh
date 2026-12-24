package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/privateadmission"
)

const maxPrivateAdmissionBodyBytes = 256 << 10

// RunnerPrivateAdmissionStore is the transactional persistence contract for the
// private bootstrap admission API.
type RunnerPrivateAdmissionStore interface {
	Submit(ctx context.Context, wsID, actorID uuid.UUID, idempKey string, subj privateadmission.Subject, reqSHA string) (*privateadmission.AdmissionResponse, int, error)
	GetAdmission(ctx context.Context, wsID, actorID, admissionID uuid.UUID) (*privateadmission.AdmissionGetResponse, error)
	Revoke(ctx context.Context, wsID, actorID, admissionID uuid.UUID, idempKey string, req privateadmission.RevokeRequest, reqSHA string) (*privateadmission.RevokeResponse, error)
	Preflight(ctx context.Context, wsID, actorID, admissionID uuid.UUID, req privateadmission.PreflightRequest) (*privateadmission.PreflightResponse, error)
	BeginOperation(ctx context.Context, wsID, actorID, admissionID uuid.UUID, idempKey string, req privateadmission.BeginRequest, reqSHA string) (*privateadmission.BeginOperationResponse, int, error)
	GetOperation(ctx context.Context, wsID, actorID, admissionID, operationID uuid.UUID) (*privateadmission.OperationResponse, error)
	Reconcile(ctx context.Context, wsID, actorID, admissionID, operationID uuid.UUID, idempKey string, req privateadmission.ReconcileRequest, reqSHA string) (*privateadmission.OperationResponse, error)
	Rollback(ctx context.Context, wsID, actorID, admissionID, operationID uuid.UUID, idempKey string, req privateadmission.RollbackRequest, reqSHA string) (*privateadmission.OperationResponse, error)
	GetReceipt(ctx context.Context, wsID, actorID, admissionID, receiptID uuid.UUID) (*privateadmission.ReceiptGetResponse, error)
}

// RunnerPrivateAdmissionHandler serves /api/v1/workspaces/:ws_id/runner-private-admissions*.
type RunnerPrivateAdmissionHandler struct {
	store RunnerPrivateAdmissionStore
}

func NewRunnerPrivateAdmissionHandler(store RunnerPrivateAdmissionStore) *RunnerPrivateAdmissionHandler {
	return &RunnerPrivateAdmissionHandler{store: store}
}

func (h *RunnerPrivateAdmissionHandler) writeJSON(c echo.Context, status int, body any) error {
	middleware.MarkRunnerPrivateAdmissionOwn(c)
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(status, body)
}

func (h *RunnerPrivateAdmissionHandler) fail(c echo.Context, err error) error {
	var pe *privateadmission.Error
	if errors.As(err, &pe) {
		return middleware.RunnerPrivateAdmissionError(c, pe.Status, pe.Code, pe.Message)
	}
	return middleware.RunnerPrivateAdmissionError(c, http.StatusServiceUnavailable, privateadmission.CodeAdmissionUnavailable, "private admission service is unavailable")
}

func (h *RunnerPrivateAdmissionHandler) plainAgentActor(c echo.Context) (uuid.UUID, error) {
	if !middleware.IsAgent(c) {
		return uuid.Nil, privateadmission.ActorNotAllowed("plain agent key authentication is required")
	}
	if _, isConn := middleware.GetOAuthConnectorUserID(c); isConn {
		return uuid.Nil, privateadmission.ActorNotAllowed("oauth connectors are not allowed")
	}
	if middleware.IsExtension(c) || middleware.IsChatSession(c) || middleware.IsUserPAT(c) {
		return uuid.Nil, privateadmission.ActorNotAllowed("plain agent key authentication is required")
	}
	agentID, err := middleware.GetAgentID(c)
	if err != nil || agentID == uuid.Nil {
		return uuid.Nil, privateadmission.Unauthenticated("agent authentication required")
	}
	return agentID, nil
}

func (h *RunnerPrivateAdmissionHandler) parsePathUUID(c echo.Context, param string) (uuid.UUID, error) {
	return privateadmission.ParseCanonicalUUID(param, c.Param(param))
}

func (h *RunnerPrivateAdmissionHandler) readJSONBody(c echo.Context) ([]byte, error) {
	ct := strings.TrimSpace(strings.Split(c.Request().Header.Get("Content-Type"), ";")[0])
	if !strings.EqualFold(ct, "application/json") {
		return nil, privateadmission.Invalid("Content-Type must be application/json")
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request().Body, maxPrivateAdmissionBodyBytes+1))
	if err != nil {
		return nil, privateadmission.Invalid("request body is unreadable")
	}
	if len(raw) == 0 || len(raw) > maxPrivateAdmissionBodyBytes {
		return nil, privateadmission.Invalid("request body is empty or exceeds size limit")
	}
	return raw, nil
}

func parseIdempotencyHeader(c echo.Context, required bool) (string, error) {
	val := strings.TrimSpace(c.Request().Header.Get("Idempotency-Key"))
	if val == "" {
		if required {
			return "", privateadmission.Invalid("Idempotency-Key header is required")
		}
		return "", nil
	}
	if len(val) > 256 || !utf8.ValidString(val) {
		return "", privateadmission.Invalid("Idempotency-Key header is invalid")
	}
	for _, r := range val {
		if r < 0x20 || r == 0x7f {
			return "", privateadmission.Invalid("Idempotency-Key header contains control characters")
		}
	}
	return val, nil
}

func (h *RunnerPrivateAdmissionHandler) checkStore() error {
	if h == nil || h.store == nil {
		return privateadmission.Unavailable("runner private admission policy is disabled or unavailable")
	}
	return nil
}

// Submit handles POST /workspaces/:ws_id/runner-private-admissions.
func (h *RunnerPrivateAdmissionHandler) Submit(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	idempKey, err := parseIdempotencyHeader(c, true)
	if err != nil {
		return h.fail(c, err)
	}
	raw, err := h.readJSONBody(c)
	if err != nil {
		return h.fail(c, err)
	}
	subj, reqSHA, err := privateadmission.ParseSubmitRequest(raw)
	if err != nil {
		return h.fail(c, err)
	}
	resp, status, err := h.store.Submit(c.Request().Context(), wsID, actorID, idempKey, subj, reqSHA)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, status, resp)
}

// GetAdmission handles GET /workspaces/:ws_id/runner-private-admissions/:admission_id.
func (h *RunnerPrivateAdmissionHandler) GetAdmission(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.GetAdmission(c.Request().Context(), wsID, actorID, admID)
	if err != nil {
		return h.fail(c, err)
	}
	c.Response().Header().Set("ETag", fmt.Sprintf(`"%d"`, resp.Revision))
	return h.writeJSON(c, http.StatusOK, resp)
}

// Revoke handles POST /workspaces/:ws_id/runner-private-admissions/:admission_id/revoke.
func (h *RunnerPrivateAdmissionHandler) Revoke(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	idempKey, err := parseIdempotencyHeader(c, false)
	if err != nil {
		return h.fail(c, err)
	}
	raw, err := h.readJSONBody(c)
	if err != nil {
		return h.fail(c, err)
	}
	req, reqSHA, err := privateadmission.ParseRevokeRequest(raw)
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.Revoke(c.Request().Context(), wsID, actorID, admID, idempKey, req, reqSHA)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, http.StatusOK, resp)
}

// Preflight handles POST /workspaces/:ws_id/runner-private-admissions/:admission_id/preflight.
func (h *RunnerPrivateAdmissionHandler) Preflight(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	raw, err := h.readJSONBody(c)
	if err != nil {
		return h.fail(c, err)
	}
	req, _, err := privateadmission.ParsePreflightRequest(raw)
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.Preflight(c.Request().Context(), wsID, actorID, admID, req)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, http.StatusOK, resp)
}

// BeginOperation handles POST /workspaces/:ws_id/runner-private-admissions/:admission_id/operations.
func (h *RunnerPrivateAdmissionHandler) BeginOperation(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	idempKey, err := parseIdempotencyHeader(c, true)
	if err != nil {
		return h.fail(c, err)
	}
	raw, err := h.readJSONBody(c)
	if err != nil {
		return h.fail(c, err)
	}
	req, reqSHA, err := privateadmission.ParseBeginRequest(raw)
	if err != nil {
		return h.fail(c, err)
	}
	resp, status, err := h.store.BeginOperation(c.Request().Context(), wsID, actorID, admID, idempKey, req, reqSHA)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, status, resp)
}

// GetOperation handles GET /workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id.
func (h *RunnerPrivateAdmissionHandler) GetOperation(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	opID, err := h.parsePathUUID(c, "operation_id")
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.GetOperation(c.Request().Context(), wsID, actorID, admID, opID)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, http.StatusOK, resp)
}

// Reconcile handles POST /workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id/reconcile.
func (h *RunnerPrivateAdmissionHandler) Reconcile(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	opID, err := h.parsePathUUID(c, "operation_id")
	if err != nil {
		return h.fail(c, err)
	}
	idempKey, err := parseIdempotencyHeader(c, true)
	if err != nil {
		return h.fail(c, err)
	}
	raw, err := h.readJSONBody(c)
	if err != nil {
		return h.fail(c, err)
	}
	req, reqSHA, err := privateadmission.ParseReconcileRequest(raw)
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.Reconcile(c.Request().Context(), wsID, actorID, admID, opID, idempKey, req, reqSHA)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, http.StatusOK, resp)
}

// Rollback handles POST /workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id/rollback.
func (h *RunnerPrivateAdmissionHandler) Rollback(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	opID, err := h.parsePathUUID(c, "operation_id")
	if err != nil {
		return h.fail(c, err)
	}
	idempKey, err := parseIdempotencyHeader(c, true)
	if err != nil {
		return h.fail(c, err)
	}
	raw, err := h.readJSONBody(c)
	if err != nil {
		return h.fail(c, err)
	}
	req, reqSHA, err := privateadmission.ParseRollbackRequest(raw)
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.Rollback(c.Request().Context(), wsID, actorID, admID, opID, idempKey, req, reqSHA)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, http.StatusOK, resp)
}

// GetReceipt handles GET /workspaces/:ws_id/runner-private-admissions/:admission_id/receipts/:receipt_id.
func (h *RunnerPrivateAdmissionHandler) GetReceipt(c echo.Context) error {
	actorID, err := h.plainAgentActor(c)
	if err != nil {
		return h.fail(c, err)
	}
	if serr := h.checkStore(); serr != nil {
		return h.fail(c, serr)
	}
	wsID, err := h.parsePathUUID(c, "ws_id")
	if err != nil {
		return h.fail(c, err)
	}
	admID, err := h.parsePathUUID(c, "admission_id")
	if err != nil {
		return h.fail(c, err)
	}
	receiptID, err := h.parsePathUUID(c, "receipt_id")
	if err != nil {
		return h.fail(c, err)
	}
	resp, err := h.store.GetReceipt(c.Request().Context(), wsID, actorID, admID, receiptID)
	if err != nil {
		return h.fail(c, err)
	}
	return h.writeJSON(c, http.StatusOK, resp)
}
