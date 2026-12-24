package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type PrechangeHandbackHandler struct {
	svc   *service.PrechangeHandbackService
	tasks taskIDResolver
}

func NewPrechangeHandbackHandler(svc *service.PrechangeHandbackService, tasks taskIDResolver) *PrechangeHandbackHandler {
	return &PrechangeHandbackHandler{svc: svc, tasks: tasks}
}

func (h *PrechangeHandbackHandler) scope(c echo.Context) (taskID, workspaceID, agentID uuid.UUID, err error) {
	_, connector := middleware.GetOAuthConnectorUserID(c)
	if !middleware.IsAgent(c) || connector || middleware.IsExtension(c) || middleware.IsChatSession(c) || middleware.IsUserPAT(c) {
		err = apierror.Forbidden("handback requires the original reviewer's agent key")
		return
	}
	agentID, err = middleware.GetAgentID(c)
	if err != nil {
		err = apierror.Forbidden("an authenticated agent is required")
		return
	}
	workspaceID, err = middleware.GetAgentAuthWorkspaceID(c)
	if err != nil {
		err = apierror.Forbidden("agent authentication must be workspace-scoped")
		return
	}
	taskID, err = resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
	return
}

func (h *PrechangeHandbackHandler) Inspect(c echo.Context) error {
	taskID, workspaceID, reviewerID, err := h.scope(c)
	if err != nil {
		return handleError(c, err)
	}
	key, ok := parsePrechangeReadback(c.Request().URL.RawQuery)
	if !ok {
		return handleError(c, apierror.BadRequest("readback requires head_sha, vcs_link_id and verdict_comment_id together"))
	}
	candidate, receipt, err := h.svc.Inspect(c.Request().Context(), taskID, workspaceID, reviewerID, key)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	if receipt != nil {
		return c.JSON(http.StatusOK, struct {
			State string `json:"state"`
			*domain.PrechangeHandbackReceipt
		}{State: "completed", PrechangeHandbackReceipt: receipt})
	}
	return c.JSON(http.StatusOK, struct {
		State string `json:"state"`
		*domain.PrechangeHandbackCandidate
	}{State: "eligible", PrechangeHandbackCandidate: candidate})
}

func (h *PrechangeHandbackHandler) Commit(c echo.Context) error {
	taskID, workspaceID, reviewerID, err := h.scope(c)
	if err != nil {
		return handleError(c, err)
	}
	req, ok := parsePrechangeRequest(http.MaxBytesReader(c.Response().Writer, c.Request().Body, 4096))
	if !ok || c.Request().URL.RawQuery != "" {
		return handleError(c, apierror.BadRequest("handback needs exactly task_version, snapshot, head_sha, vcs_link_id and verdict_comment_id"))
	}
	receipt, err := h.svc.Commit(c.Request().Context(), taskID, workspaceID, reviewerID, req)
	if err != nil {
		return handleError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, receipt)
}

func parsePrechangeReadback(raw string) (*domain.PrechangeHandbackEvidence, bool) {
	if raw == "" {
		return nil, true
	}
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) != 3 || len(q["head_sha"]) != 1 || len(q["vcs_link_id"]) != 1 || len(q["verdict_comment_id"]) != 1 {
		return nil, false
	}
	link, linkErr := uuid.Parse(q.Get("vcs_link_id"))
	verdict, verdictErr := uuid.Parse(q.Get("verdict_comment_id"))
	key := &domain.PrechangeHandbackEvidence{HeadSHA: q.Get("head_sha"), VCSLinkID: link, VerdictCommentID: verdict}
	return key, linkErr == nil && verdictErr == nil && key.Valid()
}

func parsePrechangeRequest(body io.Reader) (domain.PrechangeHandbackRequest, bool) {
	var req domain.PrechangeHandbackRequest
	fields := map[string]any{
		"task_version": &req.TaskVersion, "snapshot": &req.Snapshot, "head_sha": &req.HeadSHA,
		"vcs_link_id": &req.VCSLinkID, "verdict_comment_id": &req.VerdictCommentID,
	}
	dec := json.NewDecoder(body)
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return req, false
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return req, false
		}
		key, ok := token.(string)
		dst := fields[key]
		if !ok || dst == nil || dec.Decode(dst) != nil {
			return req, false
		}
		delete(fields, key)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return req, false
	}
	_, err := dec.Token()
	return req, err == io.EOF && len(fields) == 0 && req.Valid()
}
