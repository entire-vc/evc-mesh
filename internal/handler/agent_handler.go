package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/redis/go-redis/v9"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/presence"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

const (
	// agentNotifyChannelPrefix is the Redis pub/sub channel prefix for agent notifications.
	agentNotifyChannelPrefix = "agent-notify:"
	// agentSSEKeepaliveInterval is how often a keepalive comment is sent on SSE streams.
	agentSSEKeepaliveInterval = 30 * time.Second
	// agentPollDefaultTimeout is the default long-poll timeout in seconds.
	agentPollDefaultTimeout = 30
	// agentPollMaxTimeout is the maximum allowed long-poll timeout in seconds.
	agentPollMaxTimeout = 120
)

// AgentHandler handles HTTP requests for agent management.
type AgentHandler struct {
	agentService    service.AgentService
	taskService     service.TaskService                  // optional, used for GetMyTasks and PollTasks
	statusService   service.TaskStatusService            // optional, used for status_category filtering
	rdb             *redis.Client                        // optional, used for SSE and long-poll
	agentEventsRepo repository.AgentEventsRepository     // optional, enables Last-Event-ID SSE replay
	sessionRepo     repository.AgentSessionRepository    // optional, enables POST /agents/me/sessions/report
	shutdown        <-chan struct{}                      // optional, closed on server shutdown to end SSE streams and long-polls
	workspaceSvc    service.WorkspaceService             // optional, resolves the workspace slug for Agent.URL
	controllers     repository.AgentControllerRepository // optional, heartbeat renews the controller lease
	repoAccess      RepositoryAccessReader               // optional, adds repository_access to Me and GetByID
}

// SetRepositoryAccessReader makes GET /agents/me and GET /agents/{id} carry
// repository_access. Without it the field is absent.
func (h *AgentHandler) SetRepositoryAccessReader(r RepositoryAccessReader) { h.repoAccess = r }

// loadRepositoryAccess fills agent.RepositoryAccess. A failed read fails the
// request: an absent field means "not configured" and would hand the runner
// its legacy list, so a read error must never look like that.
func (h *AgentHandler) loadRepositoryAccess(ctx context.Context, agent *domain.Agent) error {
	if h.repoAccess == nil || agent == nil {
		return nil
	}
	access, err := h.repoAccess.Get(ctx, agent.ID)
	if err != nil {
		return err
	}
	agent.RepositoryAccess = access
	return nil
}

// SetControllerRepo lets Heartbeat renew the agent's controller lease. Without
// it heartbeats behave exactly as before.
func (h *AgentHandler) SetControllerRepo(r repository.AgentControllerRepository) { h.controllers = r }

// SetWorkspaceService enables Agent.URL on agent responses. Without it the
// field is simply absent (omitempty).
func (h *AgentHandler) SetWorkspaceService(ws service.WorkspaceService) { h.workspaceSvc = ws }

// decorateAgentURLs sets the canonical deep-link on each agent in place. The
// workspace slug is resolved once per call; every agent in one response is
// linked under the same workspace (workspaceID), which for /agents/me is the
// workspace the key authenticated into, not the agent's home row. A failed
// lookup leaves URL empty rather than failing a response whose data is valid.
func (h *AgentHandler) decorateAgentURLs(ctx context.Context, r *http.Request, workspaceID uuid.UUID, agents ...*domain.Agent) {
	if h.workspaceSvc == nil {
		return
	}
	ws, err := h.workspaceSvc.GetByID(ctx, workspaceID)
	if err != nil || ws == nil {
		return
	}
	scheme, host := requestOrigin(r)
	for _, a := range agents {
		if a == nil || a.Slug == "" {
			continue
		}
		a.URL = fmt.Sprintf("%s://%s/w/%s/team/agent/%s", scheme, host, ws.Slug, a.Slug)
	}
}

// SetShutdownSignal registers a channel that is closed when the server starts
// shutting down. Long-lived handlers (SSE stream, task long-poll) return as
// soon as it is closed; otherwise http.Server.Shutdown waits for them until
// its deadline. A nil channel (the default) never fires.
func (h *AgentHandler) SetShutdownSignal(ch <-chan struct{}) { h.shutdown = ch }

// NewAgentHandler creates a new AgentHandler with the given service.
func NewAgentHandler(as service.AgentService) *AgentHandler {
	return &AgentHandler{agentService: as}
}

// NewAgentHandlerWithTaskService creates an AgentHandler that also supports
// the GET /agents/me/tasks endpoint.
func NewAgentHandlerWithTaskService(as service.AgentService, ts service.TaskService) *AgentHandler {
	return &AgentHandler{agentService: as, taskService: ts}
}

// NewAgentHandlerFull creates an AgentHandler with full support for task queries,
// SSE streaming and long-polling via Redis pub/sub.
func NewAgentHandlerFull(as service.AgentService, ts service.TaskService, ss service.TaskStatusService, rdb *redis.Client) *AgentHandler {
	return &AgentHandler{agentService: as, taskService: ts, statusService: ss, rdb: rdb}
}

// NewAgentHandlerWithEvents creates an AgentHandler with full SSE support plus
// durable event replay via Last-Event-ID cursor (backed by agentEventsRepo) and
// session cost tracking (backed by sessionRepo). sessionRepo may be nil; in that
// case POST /agents/me/sessions/report returns 501 Not Implemented.
func NewAgentHandlerWithEvents(as service.AgentService, ts service.TaskService, ss service.TaskStatusService, rdb *redis.Client, evRepo repository.AgentEventsRepository, sessionRepo repository.AgentSessionRepository) *AgentHandler {
	return &AgentHandler{agentService: as, taskService: ts, statusService: ss, rdb: rdb, agentEventsRepo: evRepo, sessionRepo: sessionRepo}
}

// registerAgentRequest represents the JSON body for registering a new agent.
type registerAgentRequest struct {
	Name               string           `json:"name"`
	AgentType          domain.AgentType `json:"agent_type"`
	Capabilities       map[string]any   `json:"capabilities"`
	ParentAgentID      *uuid.UUID       `json:"parent_agent_id,omitempty"`
	Role               *string          `json:"role,omitempty"`
	ResponsibilityZone *string          `json:"responsibility_zone,omitempty"`
	EscalationTo       *string          `json:"escalation_to,omitempty"`
	AcceptsFrom        json.RawMessage  `json:"accepts_from,omitempty"`
	MaxConcurrentTasks *int             `json:"max_concurrent_tasks,omitempty"`
	WorkingHours       *string          `json:"working_hours,omitempty"`
}

// listAgentsQuery represents query parameters for listing agents.
type listAgentsQuery struct {
	Status    string `query:"status"`
	AgentType string `query:"agent_type"`
	Search    string `query:"search"`
}

// List handles GET /workspaces/:ws_id/agents
func (h *AgentHandler) List(c echo.Context) error {
	wsIDStr := c.Param("ws_id")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid workspace_id"))
	}

	var q listAgentsQuery
	if err = c.Bind(&q); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid query parameters"))
	}

	var pg pagination.Params
	if err = c.Bind(&pg); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid pagination parameters"))
	}
	pg.Normalize()

	filter := repository.AgentFilter{
		Search:         q.Search,
		IncludeGranted: true,
	}

	if q.Status != "" {
		s := domain.AgentStatus(q.Status)
		filter.Status = &s
	}
	if q.AgentType != "" {
		at := domain.AgentType(q.AgentType)
		filter.AgentType = &at
	}

	page, err := h.agentService.List(c.Request().Context(), wsID, filter, pg)
	if err != nil {
		return handleError(c, err)
	}
	agents := make([]*domain.Agent, len(page.Items))
	for i := range page.Items {
		agents[i] = &page.Items[i]
	}
	h.decorateAgentURLs(c.Request().Context(), c.Request(), wsID, agents...)

	return c.JSON(http.StatusOK, page)
}

// Register handles POST /workspaces/:ws_id/agents
func (h *AgentHandler) Register(c echo.Context) error {
	wsIDStr := c.Param("ws_id")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid workspace_id"))
	}

	var req registerAgentRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if req.Name == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"name": "name is required",
		}))
	}

	input := service.RegisterAgentInput{
		WorkspaceID:        wsID,
		Name:               req.Name,
		AgentType:          req.AgentType,
		Capabilities:       req.Capabilities,
		ParentAgentID:      req.ParentAgentID,
		Role:               req.Role,
		ResponsibilityZone: req.ResponsibilityZone,
		EscalationTo:       req.EscalationTo,
		AcceptsFrom:        req.AcceptsFrom,
		MaxConcurrentTasks: req.MaxConcurrentTasks,
		WorkingHours:       req.WorkingHours,
	}

	output, err := h.agentService.Register(c.Request().Context(), input)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusCreated, output)
}

// GetByID handles GET /agents/:agent_id
func (h *AgentHandler) GetByID(c echo.Context) error {
	agentIDStr := c.Param("agent_id")
	agentID, err := uuid.Parse(agentIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}
	if err = h.loadRepositoryAccess(c.Request().Context(), agent); err != nil {
		return handleError(c, err)
	}
	h.decorateAgentURLs(c.Request().Context(), c.Request(), agent.WorkspaceID, agent)

	return c.JSON(http.StatusOK, agent)
}

// updateAgentRequest represents the JSON body for updating an agent.
type updateAgentRequest struct {
	Name               *string           `json:"name"`
	AgentType          *domain.AgentType `json:"agent_type"`
	Capabilities       map[string]any    `json:"capabilities"`
	ProfileDescription *string           `json:"profile_description"`
	CallbackURL        *string           `json:"callback_url"`
	CurrentTaskID      *uuid.UUID        `json:"current_task_id"`
	ParentAgentID      *string           `json:"parent_agent_id"`    // UUID string or "" to clear
	SupervisorUserID   *string           `json:"supervisor_user_id"` // UUID string or "" to clear
	Role               *string           `json:"role"`
	Model              *string           `json:"model"` // "" clears (NULL)
	// ShortTag binds as RawMessage, not *string, because encoding/json
	// treats a JSON null as a no-op on a pointer — exactly like an absent
	// field — while the contract (Mesh aa1b4845) distinguishes them: absent
	// preserves the stored value, null clears it. RawMessage keeps the two
	// apart: nil = absent, "null" = explicit clear.
	ShortTag json.RawMessage `json:"short_tag"`
}

// normalizeAgentModel trims a self-reported model string. ok=false means it is
// longer than domain.AgentModelMaxLen. The returned pointer is nil for "" so the
// column goes back to NULL ("not reported").
func normalizeAgentModel(raw string) (model *string, ok bool) {
	m := strings.TrimSpace(raw)
	if len(m) > domain.AgentModelMaxLen {
		return nil, false
	}
	if m == "" {
		return nil, true
	}
	return &m, true
}

// normalizeAgentShortTag trims a human-authored role label (Mesh aa1b4845).
// ok=false means it is longer than domain.AgentShortTagMaxLen CHARACTERS —
// runes, not bytes: the label is human-authored UI text («разработчик» is 12
// chars but 24 bytes), so a byte budget would reject legal values. The
// returned pointer is nil for a value that trims to empty, so the column goes
// back to NULL ("no label") — same convention as normalizeAgentModel.
func normalizeAgentShortTag(raw string) (tag *string, ok bool) {
	s := strings.TrimSpace(raw)
	if utf8.RuneCountInString(s) > domain.AgentShortTagMaxLen {
		return nil, false
	}
	if s == "" {
		return nil, true
	}
	return &s, true
}

// Update handles PATCH /agents/:agent_id
func (h *AgentHandler) Update(c echo.Context) error {
	agentIDStr := c.Param("agent_id")
	agentID, err := uuid.Parse(agentIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	var req updateAgentRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	// Fetch existing agent to apply partial updates.
	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}

	if req.Name != nil {
		agent.Name = *req.Name
	}
	if req.AgentType != nil {
		agent.AgentType = *req.AgentType
	}
	if req.Model != nil {
		m, ok := normalizeAgentModel(*req.Model)
		if !ok {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest(fmt.Sprintf("model must be <=%d chars", domain.AgentModelMaxLen)))
		}
		agent.Model = m
	}
	if req.ShortTag != nil {
		// Field present: JSON null clears, a string is normalized (trim,
		// <=24, "" clears). Anything else is a type error.
		if strings.TrimSpace(string(req.ShortTag)) == "null" {
			agent.ShortTag = nil
		} else {
			var raw string
			if unmarshalErr := json.Unmarshal(req.ShortTag, &raw); unmarshalErr != nil {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("short_tag must be a string or null"))
			}
			tag, ok := normalizeAgentShortTag(raw)
			if !ok {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest(fmt.Sprintf("short_tag must be <=%d chars", domain.AgentShortTagMaxLen)))
			}
			agent.ShortTag = tag
		}
	}
	if req.Capabilities != nil {
		var capBytes []byte
		capBytes, err = json.Marshal(req.Capabilities)
		if err != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid capabilities"))
		}
		agent.Capabilities = capBytes
	}
	if req.ProfileDescription != nil {
		agent.ProfileDescription = *req.ProfileDescription
	}
	if req.CallbackURL != nil {
		agent.CallbackURL = *req.CallbackURL
	}
	if req.CurrentTaskID != nil {
		agent.CurrentTaskID = req.CurrentTaskID
	}
	if req.Role != nil {
		agent.Role = *req.Role
	}
	if req.ParentAgentID != nil {
		if *req.ParentAgentID == "" {
			agent.ParentAgentID = nil
		} else {
			var parentID uuid.UUID
			parentID, err = uuid.Parse(*req.ParentAgentID)
			if err != nil {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid parent_agent_id"))
			}
			agent.ParentAgentID = &parentID
			agent.SupervisorUserID = nil // mutual exclusion
		}
	}
	if req.SupervisorUserID != nil {
		if *req.SupervisorUserID == "" {
			agent.SupervisorUserID = nil
		} else {
			var supervisorID uuid.UUID
			supervisorID, err = uuid.Parse(*req.SupervisorUserID)
			if err != nil {
				return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid supervisor_user_id"))
			}
			agent.SupervisorUserID = &supervisorID
			agent.ParentAgentID = nil // mutual exclusion
		}
	}

	if err := h.agentService.Update(c.Request().Context(), agent); err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, agent)
}

// Delete handles DELETE /agents/:agent_id
func (h *AgentHandler) Delete(c echo.Context) error {
	agentIDStr := c.Param("agent_id")
	agentID, err := uuid.Parse(agentIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	if err = h.agentService.Delete(c.Request().Context(), agentID); err != nil {
		return handleError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// RegenerateKey handles POST /agents/:agent_id/regenerate-key
func (h *AgentHandler) RegenerateKey(c echo.Context) error {
	agentIDStr := c.Param("agent_id")
	agentID, err := uuid.Parse(agentIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	newKey, err := h.agentService.RotateAPIKey(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}

	// Re-fetch agent so the response includes the updated record.
	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]any{
		"agent":   agent,
		"api_key": newKey,
	})
}

// heartbeatRequest represents the optional JSON body for heartbeat.
type heartbeatRequest struct {
	Status        string         `json:"status"`
	Message       string         `json:"message"`
	Metadata      map[string]any `json:"metadata"`
	CurrentTaskID *string        `json:"current_task_id"`
	// Optional self-report of harness / model (same rules as PATCH /agents/me).
	AgentType *domain.AgentType `json:"agent_type"`
	Model     *string           `json:"model"`
}

// heartbeatStatusMaxLen mirrors the DB column width for agents.heartbeat_status
// (VARCHAR(20), migration 20260314039_agent_monitoring.sql). A status longer than
// this fails the INSERT/UPDATE at the DB layer with an unhelpful 500 unless
// rejected here first.
const heartbeatStatusMaxLen = 20

// Heartbeat handles POST /agents/heartbeat
// The agent_id is expected to be set in the context by auth middleware.
func (h *AgentHandler) Heartbeat(c echo.Context) error {
	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent_id not found in context"))
	}

	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	var req heartbeatRequest
	_ = c.Bind(&req) // optional body; empty body is fine

	if len(req.Status) > heartbeatStatusMaxLen {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(fmt.Sprintf(
			"status must be <=%d chars; use message for free-form text (got %d chars)",
			heartbeatStatusMaxLen, len(req.Status),
		)))
	}

	var hbAgentType domain.AgentType
	if req.AgentType != nil && *req.AgentType != "" {
		if !domain.IsValidAgentType(*req.AgentType) {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_type"))
		}
		hbAgentType = *req.AgentType
	}
	var hbModel *string
	hasModel := false
	if req.Model != nil {
		m, ok := normalizeAgentModel(*req.Model)
		if !ok {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest(fmt.Sprintf("model must be <=%d chars", domain.AgentModelMaxLen)))
		}
		hasModel = true
		if m == nil {
			empty := ""
			hbModel = &empty // "" tells the repo to clear
		} else {
			hbModel = m
		}
	}

	// Auto-set status to "busy" when processing a task (unless explicitly set otherwise).
	if req.CurrentTaskID != nil && *req.CurrentTaskID != "" && req.Status == "" {
		req.Status = "busy"
	}

	var input *service.HeartbeatInput
	if req.Status != "" || req.Message != "" || req.Metadata != nil || req.CurrentTaskID != nil || hbAgentType != "" || hasModel {
		input = &service.HeartbeatInput{
			Status:    req.Status,
			Message:   req.Message,
			AgentType: hbAgentType,
			Model:     hbModel,
		}
		if req.Metadata != nil {
			b, _ := json.Marshal(req.Metadata)
			input.Metadata = b
		}
		if req.CurrentTaskID != nil {
			if id, err := uuid.Parse(*req.CurrentTaskID); err == nil {
				input.CurrentTaskID = &id
			}
		}
	}

	if err := h.agentService.Heartbeat(c.Request().Context(), agentID, input); err != nil {
		return handleError(c, err)
	}

	// Best-effort: a lease hiccup never fails the heartbeat itself.
	if h.controllers != nil {
		_ = h.controllers.Renew(c.Request().Context(), agentID, c.Request().Header.Get(RunnerInstanceHeader), AgentControllerLease)
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// GetAgentHeartbeat handles GET /agents/:agent_id/heartbeat
func (h *AgentHandler) GetAgentHeartbeat(c echo.Context) error {
	agentID, err := uuid.Parse(c.Param("agent_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}
	if agent == nil {
		return c.JSON(http.StatusNotFound, apierror.NotFound("Agent"))
	}

	return c.JSON(http.StatusOK, map[string]any{
		"agent_id":                agent.ID,
		"status":                  agent.HeartbeatStatus,
		"message":                 agent.HeartbeatMessage,
		"metadata":                agent.HeartbeatMetadata,
		"last_heartbeat_at":       agent.LastHeartbeat,
		"seconds_since_heartbeat": agent.SecondsSinceHeartbeat(),
		"is_stale":                agent.IsHeartbeatStale(),
	})
}

// ListAgentActivity handles GET /agents/:agent_id/activity
func (h *AgentHandler) ListAgentActivity(c echo.Context) error {
	agentID, err := uuid.Parse(c.Param("agent_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	var pg pagination.Params
	if err = c.Bind(&pg); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid pagination parameters"))
	}
	pg.Normalize()

	filter := repository.AgentActivityLogFilter{
		EventType: c.QueryParam("event_type"),
	}
	if since := c.QueryParam("since"); since != "" {
		var t time.Time
		if t, err = time.Parse(time.RFC3339, since); err == nil {
			filter.Since = &t
		}
	}
	if until := c.QueryParam("until"); until != "" {
		var t time.Time
		if t, err = time.Parse(time.RFC3339, until); err == nil {
			filter.Until = &t
		}
	}

	page, err := h.agentService.ListActivityLog(c.Request().Context(), agentID, filter, pg)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, page)
}

// CreateAgentActivity handles POST /agents/:agent_id/activity
func (h *AgentHandler) CreateAgentActivity(c echo.Context) error {
	agentID, err := uuid.Parse(c.Param("agent_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}
	if agent == nil {
		return c.JSON(http.StatusNotFound, apierror.NotFound("Agent"))
	}

	var req struct {
		EventType string         `json:"event_type"`
		TaskID    *string        `json:"task_id"`
		Message   string         `json:"message"`
		Metadata  map[string]any `json:"metadata"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	if req.EventType == "" {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"event_type": "event_type is required",
		}))
	}
	if req.EventType == domain.AgentRepositoryAccessChangedEvent {
		// Written only by PUT /agents/{id}/repository-access, in the same
		// transaction as the change: a hand-made entry would forge the audit.
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"event_type": "event_type " + domain.AgentRepositoryAccessChangedEvent + " is reserved",
		}))
	}

	entry := &domain.AgentActivityLog{
		AgentID:     agentID,
		WorkspaceID: agent.WorkspaceID,
		EventType:   req.EventType,
		Message:     req.Message,
	}
	if req.TaskID != nil {
		if tid, err := uuid.Parse(*req.TaskID); err == nil {
			entry.TaskID = &tid
		}
	}
	if req.Metadata != nil {
		b, _ := json.Marshal(req.Metadata)
		entry.Metadata = b
	}

	if err := h.agentService.CreateActivityLog(c.Request().Context(), entry); err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusCreated, entry)
}

// GetAgentsStatus handles GET /workspaces/:ws_id/agents/status
func (h *AgentHandler) GetAgentsStatus(c echo.Context) error {
	wsID, err := uuid.Parse(c.Param("ws_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid workspace_id"))
	}

	pg := pagination.Params{Page: 1, PageSize: 200}
	agents, err := h.agentService.List(c.Request().Context(), wsID, repository.AgentFilter{}, pg)
	if err != nil {
		return handleError(c, err)
	}

	type agentStatus struct {
		ID                    uuid.UUID  `json:"id"`
		Name                  string     `json:"name"`
		AgentType             string     `json:"agent_type"`
		Status                string     `json:"status"`
		HeartbeatStatus       string     `json:"heartbeat_status"`
		LastHeartbeatAt       *time.Time `json:"last_heartbeat_at"`
		SecondsSinceHeartbeat *int       `json:"seconds_since_heartbeat"`
		IsStale               bool       `json:"is_stale"`
		HeartbeatMessage      string     `json:"heartbeat_message,omitempty"`
		CurrentTaskID         *uuid.UUID `json:"current_task_id,omitempty"`
		CurrentTaskTitle      string     `json:"current_task_title,omitempty"`
	}

	// An agent's current task is shown only to a caller who may reach that
	// task's project: the workspace guard admits every member, but the task
	// may sit in a project the caller is not in (or no longer in), and its id
	// and title must not leak through the agent list. The agent itself stays
	// listed, without the task.
	taskVisible := map[uuid.UUID]bool{}
	for _, a := range agents.Items {
		if a.CurrentTaskID != nil {
			if _, seen := taskVisible[*a.CurrentTaskID]; !seen {
				taskVisible[*a.CurrentTaskID] = mw.MayAccessTask(c, *a.CurrentTaskID)
			}
		}
	}

	// Resolve titles of the visible current tasks.
	taskTitles := map[uuid.UUID]string{}
	if h.taskService != nil {
		for taskID, visible := range taskVisible {
			if !visible {
				continue
			}
			if t, terr := h.taskService.GetByID(c.Request().Context(), taskID); terr == nil && t != nil {
				taskTitles[taskID] = t.Title
			}
		}
	}

	var working, stale int
	statuses := make([]agentStatus, 0, len(agents.Items))
	for _, a := range agents.Items {
		isStale := a.IsHeartbeatStale()
		if isStale {
			stale++
		}
		if a.Status == domain.AgentStatusOnline || a.Status == domain.AgentStatusBusy {
			working++
		}
		entry := agentStatus{
			ID:                    a.ID,
			Name:                  a.Name,
			AgentType:             string(a.AgentType),
			Status:                string(a.Status),
			HeartbeatStatus:       a.HeartbeatStatus,
			LastHeartbeatAt:       a.LastHeartbeat,
			SecondsSinceHeartbeat: a.SecondsSinceHeartbeat(),
			IsStale:               isStale,
			HeartbeatMessage:      a.HeartbeatMessage,
		}
		if a.CurrentTaskID != nil && taskVisible[*a.CurrentTaskID] {
			entry.CurrentTaskID = a.CurrentTaskID
			entry.CurrentTaskTitle = taskTitles[*a.CurrentTaskID]
		}
		statuses = append(statuses, entry)
	}

	return c.JSON(http.StatusOK, map[string]any{
		"agents":        statuses,
		"stale_count":   stale,
		"working_count": working,
		"total_count":   len(statuses),
	})
}

// meResponse embeds an agent row with WorkspaceID replaced by the workspace
// the PRESENTED key actually authenticated into, and additionally carries
// HomeWorkspaceID — the value at rest on the agents row (agent.WorkspaceID
// before the swap). Shared by Me and UpdateMe.
//
// The swap is what makes "workspace_id" on this response match this
// handler's own doc comment ("based on the API key used for auth") for a
// guest key: authWorkspaceID is the grant's workspace
// (agentService.authenticateViaGrant already resolves this correctly, see
// ContextKeyAgentAuthWorkspaceID's doc comment in middleware/auth.go) — a
// DIFFERENT tenant than agent.WorkspaceID (the home row) whenever the key is
// a guest grant, not the agent's own home connection. For a home key the two
// are equal, so this is a no-op for the entire existing fleet — only guest
// keys, whose current value is wrong today, change.
//
// HomeWorkspaceID is additive: nothing that read workspace_id before loses
// access to the home value, it just reads it under the new name.
func meResponse(agent *domain.Agent, authWorkspaceID uuid.UUID) any {
	home := agent.WorkspaceID
	resp := *agent
	resp.WorkspaceID = authWorkspaceID
	return struct {
		domain.Agent
		HomeWorkspaceID uuid.UUID `json:"home_workspace_id"`
	}{Agent: resp, HomeWorkspaceID: home}
}

// Me handles GET /agents/me
// Returns the current agent's profile based on the API key used for auth.
func (h *AgentHandler) Me(c echo.Context) error {
	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}

	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}

	// This route is only reachable via the agent branch of DualAuth (it 401s
	// above otherwise), which always sets ContextKeyAgentAuthWorkspaceID
	// alongside agent_id — an error here means that invariant broke, not a
	// legitimate "unknown workspace" case. Fail closed rather than falling
	// back to agent.WorkspaceID (the home row), which is exactly the bug
	// this handler exists to fix.
	authWsID, err := mw.GetAgentAuthWorkspaceID(c)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, apierror.InternalError("agent auth workspace not resolved"))
	}

	if err = h.loadRepositoryAccess(c.Request().Context(), agent); err != nil {
		return handleError(c, err)
	}
	h.decorateAgentURLs(c.Request().Context(), c.Request(), authWsID, agent)

	return c.JSON(http.StatusOK, meResponse(agent, authWsID))
}

// updateMeRequest represents the JSON body for self-service agent profile updates.
// Only safe fields — no name/capabilities changes (those require admin).
// agent_type (harness) and model are self-reported: the agent knows what it runs on.
type updateMeRequest struct {
	ProfileDescription *string           `json:"profile_description"`
	CallbackURL        *string           `json:"callback_url"`
	AgentType          *domain.AgentType `json:"agent_type"`
	Model              *string           `json:"model"` // "" clears (NULL)
}

// UpdateMe handles PATCH /agents/me
// Allows an agent to update its own profile (callback_url, profile_description)
// without requiring admin permissions.
func (h *AgentHandler) UpdateMe(c echo.Context) error {
	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}
	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	var req updateMeRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	// A callback URL makes the server POST event payloads to an address the
	// caller chose, through a plain HTTP client with no SSRF guard. A trusted
	// X-Agent-Key agent is one we issued a key to; an OAuth connector is
	// whichever third-party client a member consented to, so it does not get to
	// name a URL the server will call. Clearing one ("") stays allowed, and so
	// does everything else on this route.
	if req.CallbackURL != nil && *req.CallbackURL != "" {
		if _, isConnector := mw.GetOAuthConnectorUserID(c); isConnector {
			return c.JSON(http.StatusForbidden, apierror.Forbidden("an OAuth connector cannot register a callback URL — read events through the event stream or by polling"))
		}
	}

	// Validate before the read so a bad value is a 400, not a silent 200.
	if req.AgentType != nil && !domain.IsValidAgentType(*req.AgentType) {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_type"))
	}
	var newModel *string
	if req.Model != nil {
		m, ok := normalizeAgentModel(*req.Model)
		if !ok {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest(fmt.Sprintf("model must be <=%d chars", domain.AgentModelMaxLen)))
		}
		newModel = m
	}

	agent, err := h.agentService.GetByID(c.Request().Context(), agentID)
	if err != nil {
		return handleError(c, err)
	}

	if req.ProfileDescription != nil {
		agent.ProfileDescription = *req.ProfileDescription
	}
	if req.CallbackURL != nil {
		agent.CallbackURL = *req.CallbackURL
	}
	if req.AgentType != nil {
		agent.AgentType = *req.AgentType
	}
	if req.Model != nil {
		agent.Model = newModel
	}

	if updateErr := h.agentService.Update(c.Request().Context(), agent); updateErr != nil {
		return handleError(c, updateErr)
	}

	// Swap AFTER persisting, never before: agentRepo.Update's column list
	// does not include workspace_id today, but the ordering here means this
	// stays safe even if that ever changes — the row is written from the
	// unmodified agent first, and only the in-memory copy returned below is
	// touched. Same fix as Me, see meResponse's doc comment.
	authWsID, err := mw.GetAgentAuthWorkspaceID(c)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, apierror.InternalError("agent auth workspace not resolved"))
	}

	return c.JSON(http.StatusOK, meResponse(agent, authWsID))
}

// reportSessionRequest is the JSON body for POST /agents/me/sessions/report.
// All fields are optional; semantics are additive — the reported usage is
// accumulated onto the agent's active session (one Mesh session may span
// several agent spawns reported separately by the dispatcher).
//
// ToolBreakdown is a client-computed running count of MCP tool calls (e.g.
// a dispatcher/fiddler's own tally from the spawn it just reaped) and is
// MERGED ADDITIVELY into the session's tool_breakdown, same as every other
// field on this request — there is no idempotency key, so a retried report
// double-counts here exactly as a retry already double-counts tokens_in/
// tokens_out/estimated_cost today. That's a pre-existing property of this
// endpoint (it's called once per reaped spawn, not retried in normal
// operation), not a new risk introduced by this field. Values are likewise
// unverified: like every other number on this request, they're trusted
// because the caller authenticated as the agent whose session they're
// reporting on — Mesh has no independent count to check a self-report
// against. Non-positive counts and empty keys are dropped rather than
// erroring (see AgentSessionRepository.IncrementToolBreakdown).
type reportSessionRequest struct {
	// Pointers tell "not sent" from a sent 0: the session still adds a missing
	// number as a known 0 (as before), the usage journal stores it as NULL.
	TokensIn      *int64           `json:"tokens_in"`
	TokensOut     *int64           `json:"tokens_out"`
	Model         string           `json:"model"`
	EstimatedCost *float64         `json:"estimated_cost"`
	TaskID        *string          `json:"task_id"`
	ToolBreakdown map[string]int64 `json:"tool_breakdown"`
	// Unknown names the measures the caller has no figure for, each separately:
	// "tokens_in", "tokens_out", "estimated_cost", "cache_read", "cache_write". A named
	// measure adds nothing and marks the session's total for it incomplete for good;
	// sending a non-zero number for a measure named here is a 400, not a silent pick.
	// Absent or empty = every measure is a known figure, as before (an omitted session
	// number is a known 0 on the session, NULL in the journal).
	Unknown []string `json:"unknown"`

	// Optional turn fields (usage journal, agent_usage_turns). Not sent = NULL.
	// TurnID is the runner's id of the turn: a repeat with the same id adds
	// nothing, the same as a repeat with the same Idempotency-Key.
	TurnID    *string    `json:"turn_id"`
	StartedAt *time.Time `json:"started_at"`
	// EndedAt picks the hour the turn counts in (UTC); without it the report time does.
	EndedAt *time.Time `json:"ended_at"`
	// Provider without a value is derived from the model.
	Provider *string `json:"provider"`
	// AccountRef is the opaque limit-pool label "<harness>/<account>"
	// (claude/bob-team); never a secret and never an email.
	AccountRef  *string `json:"account_ref"`
	BillingMode *string `json:"billing_mode"`
	// CacheRead and CacheWrite are "of which" parts of tokens_in; CacheWrite1h
	// is the part of CacheWrite written with the 1 h TTL.
	CacheRead    *int64 `json:"cache_read"`
	CacheWrite   *int64 `json:"cache_write"`
	CacheWrite1h *int64 `json:"cache_write_1h"`
}

const maxUsageRefLen = 200

func derefOr[T any](p *T, zero T) T {
	if p == nil {
		return zero
	}
	return *p
}

// sessionUsageFromRequest reads the report as a domain.SessionUsage (with its
// journal turn), refusing an unknown measure name, a figure sent for a measure
// declared unknown and a malformed turn field.
func sessionUsageFromRequest(req reportSessionRequest) (domain.SessionUsage, error) {
	u := domain.SessionUsage{
		TokensIn: derefOr(req.TokensIn, 0), TokensOut: derefOr(req.TokensOut, 0), Cost: derefOr(req.EstimatedCost, 0),
	}
	turn := &domain.UsageTurn{
		ID:       uuid.New(),
		TokensIn: req.TokensIn, TokensOut: req.TokensOut, CostReported: req.EstimatedCost,
		CacheRead: req.CacheRead, CacheWrite: req.CacheWrite, CacheWrite1h: req.CacheWrite1h,
		StartedAt: req.StartedAt, EndedAt: req.EndedAt,
	}
	for _, name := range req.Unknown {
		switch name {
		case "tokens_in":
			if u.TokensIn != 0 {
				return u, fmt.Errorf("tokens_in is listed as unknown but a figure was sent")
			}
			u.TokensInUnknown = true
			turn.TokensIn = nil
		case "tokens_out":
			if u.TokensOut != 0 {
				return u, fmt.Errorf("tokens_out is listed as unknown but a figure was sent")
			}
			u.TokensOutUnknown = true
			turn.TokensOut = nil
		case "estimated_cost":
			if u.Cost != 0 {
				return u, fmt.Errorf("estimated_cost is listed as unknown but a figure was sent")
			}
			u.CostUnknown = true
			turn.CostReported = nil
		case "cache_read":
			if derefOr(req.CacheRead, 0) != 0 {
				return u, fmt.Errorf("cache_read is listed as unknown but a figure was sent")
			}
			turn.CacheRead = nil
		case "cache_write":
			if derefOr(req.CacheWrite, 0) != 0 {
				return u, fmt.Errorf("cache_write is listed as unknown but a figure was sent")
			}
			turn.CacheWrite = nil
		default:
			return u, fmt.Errorf("unknown measure %q: use tokens_in, tokens_out, estimated_cost, cache_read or cache_write", name)
		}
	}
	for name, v := range map[string]*int64{"cache_read": turn.CacheRead, "cache_write": turn.CacheWrite, "cache_write_1h": turn.CacheWrite1h} {
		if v != nil && *v < 0 {
			return u, fmt.Errorf("%s must not be negative", name)
		}
	}
	if turn.CacheWrite1h != nil {
		if turn.CacheWrite == nil {
			return u, fmt.Errorf("cache_write_1h is a part of cache_write: send cache_write too")
		}
		if *turn.CacheWrite1h > *turn.CacheWrite {
			return u, fmt.Errorf("cache_write_1h must not exceed cache_write")
		}
	}
	if turn.StartedAt != nil && turn.EndedAt != nil && turn.EndedAt.Before(*turn.StartedAt) {
		return u, fmt.Errorf("ended_at is before started_at")
	}
	if req.TurnID != nil {
		ref := strings.TrimSpace(*req.TurnID)
		if len(ref) > maxUsageRefLen {
			return u, fmt.Errorf("turn_id is longer than %d characters", maxUsageRefLen)
		}
		if ref != "" {
			turn.TurnRef = &ref
		}
	}
	if req.Provider != nil {
		p := strings.ToLower(strings.TrimSpace(*req.Provider))
		if len(p) > 64 {
			return u, fmt.Errorf("provider is longer than 64 characters")
		}
		turn.Provider = p
	}
	if req.AccountRef != nil {
		ref := strings.TrimSpace(*req.AccountRef)
		if len(ref) > maxUsageRefLen {
			return u, fmt.Errorf("account_ref is longer than %d characters", maxUsageRefLen)
		}
		if strings.ContainsAny(ref, "@ \t\n") {
			return u, fmt.Errorf("account_ref is an opaque pool label like claude/bob-team, not an email")
		}
		if ref != "" {
			turn.AccountRef = &ref
		}
	}
	if req.BillingMode != nil && *req.BillingMode != "" {
		switch *req.BillingMode {
		case "subscription", "api":
			mode := *req.BillingMode
			turn.BillingMode = &mode
		default:
			return u, fmt.Errorf("billing_mode must be subscription or api")
		}
	}
	u.Turn = turn
	return u, nil
}

// ReportSession handles POST /agents/me/sessions/report
// Accumulates token/cost usage onto the calling agent's active session, creating
// a new active session if none exists. Intended to be called by the dispatcher
// after reaping an agent spawn (with usage summed from the spawn's session log),
// using the agent's own API key for auth.
//
// The addition is one atomic statement (SessionRepo.AddUsage). The route is
// mounted behind the Idempotency middleware (docs/idempotency.md): a repeat
// with the same Idempotency-Key adds nothing and gets the first answer.
func (h *AgentHandler) ReportSession(c echo.Context) error {
	if h.sessionRepo == nil {
		return c.JSON(http.StatusNotImplemented, apierror.InternalError("session tracking not configured"))
	}

	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}
	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	var req reportSessionRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	usage, uerr := sessionUsageFromRequest(req)
	if uerr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(uerr.Error()))
	}

	ctx := c.Request().Context()

	// Parse optional task_id FIRST so we can scope the session lookup per-task.
	var reqTaskID *uuid.UUID
	if req.TaskID != nil && *req.TaskID != "" {
		if parsed, perr := uuid.Parse(*req.TaskID); perr == nil {
			reqTaskID = &parsed
		}
	}

	// A keyed repeat of a report that was added answers with the session it
	// landed on and adds nothing. The receipt's task is the
	// report's task_id, or none.
	receiptTask := uuid.Nil
	if reqTaskID != nil {
		receiptTask = *reqTaskID
	}
	replay := func(raw json.RawMessage) error {
		var sess domain.AgentSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			return handleError(c, err)
		}
		return c.JSON(http.StatusOK, sessionReportAnswer(&sess))
	}
	if done, rerr := replayWritten(c, domain.IdemRouteSessionReport, receiptTask, replay); done {
		return rerr
	}
	usage.Receipt = idemReceipt(c, domain.IdemRouteSessionReport, receiptTask)

	agent, gerr := h.agentService.GetByID(ctx, agentID)
	if gerr != nil {
		return handleError(c, gerr)
	}
	if agent == nil {
		return c.JSON(http.StatusNotFound, apierror.NotFound("Agent"))
	}

	// One atomic addition onto the task-scoped (or, without task_id, the
	// agent-wide) active session, created when none exists: concurrent reports
	// sum exactly. A retry with an Idempotency-Key never reaches this call
	// twice (middleware replays the first answer).
	active, err := h.sessionRepo.ReportUsage(ctx, agentID, agent.WorkspaceID, reqTaskID, usage, req.Model)
	// A turn this agent already reported (same turn_id) added nothing: answer
	// with the session the first report landed on, and add no tool counts.
	var repeat *domain.UsageTurnRepeat
	if errors.As(err, &repeat) {
		answer := map[string]any{"session_id": nil}
		if repeat.Session != nil {
			answer = sessionReportAnswer(repeat.Session)
		}
		answer["turn"] = map[string]any{"id": repeat.TurnID, "repeat": true}
		return c.JSON(http.StatusOK, answer)
	}
	if err != nil {
		if done, answer := replayAfterRefusal(c, err, domain.IdemRouteSessionReport, receiptTask, replay); done {
			return answer
		}
		return handleError(c, err)
	}

	// Merge client-reported tool_breakdown, if any, onto whichever session
	// row tokens/cost just landed on above (freshly created or the existing
	// active one) — via the same atomic increment the per-request
	// ToolBreakdownTracker flush uses, not a field on active.ToolBreakdown:
	// SessionRepo.Update above intentionally never writes that column (see
	// its doc comment), so setting it on the in-memory active struct here
	// would have no effect on the row.
	if len(req.ToolBreakdown) > 0 {
		if err := h.sessionRepo.IncrementToolBreakdown(ctx, agentID, active.WorkspaceID, active.TaskID, req.ToolBreakdown); err != nil {
			return handleError(c, err)
		}
	}

	answer := sessionReportAnswer(active)
	if usage.Turn != nil {
		answer["turn"] = map[string]any{"id": usage.Turn.ID, "repeat": false}
	}
	return c.JSON(http.StatusOK, answer)
}

// sessionReportAnswer is the answer of POST /agents/me/sessions/report: the
// session the report landed on and its totals.
func sessionReportAnswer(active *domain.AgentSession) map[string]any {
	return map[string]any{
		"session_id": active.ID,
		"totals": map[string]any{
			// A measure with no known figure is null, never 0; *_incomplete is true when any
			// report said the figure is unknown (or none ever gave one).
			"tokens_in":                 knownOrNil(active.TokensInKnown, active.TokensIn),
			"tokens_out":                knownOrNil(active.TokensOutKnown, active.TokensOut),
			"estimated_cost":            knownOrNil(active.CostKnown, active.EstimatedCost),
			"tokens_in_incomplete":      active.TokensInUnknown || !active.TokensInKnown,
			"tokens_out_incomplete":     active.TokensOutUnknown || !active.TokensOutKnown,
			"estimated_cost_incomplete": active.CostUnknown || !active.CostKnown,
			"model_used":                active.ModelUsed,
		},
	}
}

func knownOrNil[T any](known bool, v T) any {
	if !known {
		return nil
	}
	return v
}

// ListSubAgents handles GET /agents/:agent_id/sub-agents
// Returns child agents of the specified agent.
// Query parameter ?recursive=true returns all descendants up to 10 levels deep.
func (h *AgentHandler) ListSubAgents(c echo.Context) error {
	agentIDStr := c.Param("agent_id")
	agentID, err := uuid.Parse(agentIDStr)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id"))
	}

	recursive := c.QueryParam("recursive") == "true"

	agents, err := h.agentService.ListSubAgents(c.Request().Context(), agentID, recursive)
	if err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, map[string]any{
		"agents": agents,
		"count":  len(agents),
	})
}

// agentFeedWorkspace resolves the workspace an agent's own task feed is confined
// to, from the AUTHENTICATED key rather than from anything in the request.
//
// /agents/me/tasks and its long-poll twin carry no path parameter, so the only
// workspace in play is the one the agent's API key resolved to — which is the
// property that makes the scoping meaningful. Taking it from a query parameter
// instead would hand the caller back the very choice this guard removes.
//
// Fails closed: an unresolvable workspace yields no feed rather than an
// unscoped one.
func agentFeedWorkspace(c echo.Context) (uuid.UUID, error) {
	wsID, err := mw.GetWorkspaceID(c)
	if err != nil || wsID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("workspace unresolved for agent key")
	}
	return wsID, nil
}

// validStatusCategories is the closed set accepted by the ?status_category
// filter. An unrecognised value is rejected rather than quietly matching
// nothing: an agent that mistypes the category and receives {"tasks":[]}
// concludes it has no work, which is indistinguishable from being idle.
var validStatusCategories = map[domain.StatusCategory]struct{}{
	domain.StatusCategoryBacklog:    {},
	domain.StatusCategoryTodo:       {},
	domain.StatusCategoryInProgress: {},
	domain.StatusCategoryReview:     {},
	domain.StatusCategoryDone:       {},
	domain.StatusCategoryCancelled:  {},
	domain.StatusCategoryTriage:     {},
}

// parseAgentFeedFilter reads the feed's query parameters into a repository
// filter applied in SQL.
//
// limit is accepted under both names: the MCP client has always sent page_size
// (evc-mesh-mcp, internal/mcp/tools.go, get_my_tasks), and "limit" is what a hand-written
// caller reaches for. Neither was read before this change, so an agent asking
// for 50 tasks was served all of them.
func parseAgentFeedFilter(c echo.Context) (repository.AssigneeTaskFilter, error) {
	var filter repository.AssigneeTaskFilter

	if raw := c.QueryParam("status_category"); raw != "" {
		var cats []domain.StatusCategory
		for _, part := range strings.Split(raw, ",") {
			cat := domain.StatusCategory(strings.TrimSpace(part))
			if _, ok := validStatusCategories[cat]; !ok {
				return filter, fmt.Errorf("unknown status_category %q", part)
			}
			cats = append(cats, cat)
		}
		if len(cats) == 1 {
			filter.StatusCategory = &cats[0]
		} else {
			filter.StatusCategories = cats
		}
	}

	if raw := c.QueryParam("project_id"); raw != "" {
		projID, err := uuid.Parse(raw)
		if err != nil {
			return filter, fmt.Errorf("project_id must be a UUID")
		}
		filter.ProjectID = &projID
	}

	rawLimit := c.QueryParam("limit")
	if rawLimit == "" {
		rawLimit = c.QueryParam("page_size")
	}
	if rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			return filter, fmt.Errorf("limit must be a positive integer")
		}
		filter.Limit = n
	}

	return filter, nil
}

// GetMyTasks handles GET /agents/me/tasks
// Returns tasks assigned to the current agent.
//
// Optional query params, all applied in SQL:
//   - status_category — backlog|todo|in_progress|review|done|cancelled|triage,
//     or a comma-separated list of them
//   - project_id      — restrict to one project
//   - limit/page_size — cap the number of rows; omit for the whole feed
//
// When a limit truncates the result the response carries total_count and
// has_more, so a partial feed is never mistaken for an empty one.
func (h *AgentHandler) GetMyTasks(c echo.Context) error {
	if h.taskService == nil {
		return c.JSON(http.StatusNotImplemented, apierror.InternalError("task service not configured"))
	}

	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}

	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	workspaceID, wsErr := agentFeedWorkspace(c)
	if wsErr != nil {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
	}

	filter, filterErr := parseAgentFeedFilter(c)
	if filterErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(filterErr.Error()))
	}

	tasks, total, err := h.taskService.GetMyTasks(
		c.Request().Context(), workspaceID, agentID, domain.AssigneeTypeAgent, filter)
	if err != nil {
		return handleError(c, err)
	}

	// The feed has no include_description contract, so only the computed
	// fields are added — the description text always travels in full (the
	// dispatcher's dependency-park gate scans it).
	for i := range tasks {
		decorateTask(c, &tasks[i])
	}

	return c.JSON(http.StatusOK, map[string]any{
		"tasks":       tasks,
		"count":       len(tasks),
		"total_count": total,
		"has_more":    len(tasks) < total,
	})
}

// sseReplayLimit is the max number of events fetched per replay query.
const sseReplayLimit = 500

// EventStream handles GET /agents/me/events/stream
// Server-Sent Events endpoint for agents to receive real-time notifications.
//
// When the client sends a Last-Event-ID header and agentEventsRepo is wired,
// the handler replays all missed events before switching to live mode.
// If the cursor is expired or unknown, returns 410 Gone so the client can
// perform a full state recovery (get_my_tasks across all categories).
//
// Without Last-Event-ID (or without agentEventsRepo), behaves exactly as before:
// subscribe and stream live events only.
func (h *AgentHandler) EventStream(c echo.Context) error {
	if h.rdb == nil {
		return c.JSON(http.StatusNotImplemented, apierror.InternalError("event streaming not configured"))
	}

	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}
	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	// Parse Last-Event-ID cursor before subscribing so we can return 410 before SSE headers.
	lastEventIDStr := c.Request().Header.Get("Last-Event-ID")
	var lastEventID uuid.UUID
	wantReplay := false
	if lastEventIDStr != "" && h.agentEventsRepo != nil {
		parsed, parseErr := uuid.Parse(lastEventIDStr)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid Last-Event-ID: must be a UUID"))
		}
		// Validate cursor exists and hasn't expired.
		existing, lookupErr := h.agentEventsRepo.Lookup(c.Request().Context(), parsed)
		if lookupErr != nil {
			return c.JSON(http.StatusInternalServerError, apierror.InternalError("cursor lookup failed"))
		}
		if existing == nil {
			// Cursor unknown or expired — client must do full recovery.
			return c.JSON(http.StatusGone, map[string]string{
				"error":      "cursor_expired",
				"error_code": "cursor_expired",
				"code":       "cursor_expired",
				"message":    "Last-Event-ID cursor expired or unknown; perform full state recovery via get_my_tasks",
			})
		}
		lastEventID = parsed
		wantReplay = true
	}

	channel := fmt.Sprintf("%s%s", agentNotifyChannelPrefix, agentID.String())

	// Subscribe BEFORE querying the DB to avoid the race where an event is published
	// between the DB query end and subscription start.
	sub := h.rdb.Subscribe(c.Request().Context(), channel)
	defer func() { _ = sub.Close() }()
	subCh := sub.Channel()

	// Track SSE connection in presence registry.
	presence.Register(agentID)
	defer presence.Unregister(agentID)
	_ = h.agentService.TouchLastSeen(c.Request().Context(), agentID)

	// Write SSE response headers now that we've validated the cursor (if any).
	c.Response().Header().Set("Content-Type", "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("Connection", "keep-alive")
	c.Response().Header().Set("X-Accel-Buffering", "no")
	c.Response().WriteHeader(http.StatusOK)
	c.Response().Flush()

	// maxReplayed tracks the highest event_id sent during DB replay so we can
	// deduplicate events that arrived in the Redis buffer during that window.
	var maxReplayed uuid.UUID

	if wantReplay {
		replayed, err := h.agentEventsRepo.ListAfter(c.Request().Context(), agentID, lastEventID, sseReplayLimit)
		if err != nil {
			// Non-fatal: stream is open, just switch to live mode.
			slog.Warn("sse-replay ListAfter failed", "agent_id", agentID, "error", err)
		} else {
			for _, ev := range replayed {
				eventType := ev.EventType
				if eventType == "" {
					eventType = "message"
				}
				if _, writeErr := fmt.Fprintf(c.Response(), "id: %s\nevent: %s\ndata: %s\n\n",
					ev.EventID.String(), eventType, string(ev.Payload)); writeErr != nil {
					return nil
				}
				maxReplayed = ev.EventID
			}
			if len(replayed) > 0 {
				c.Response().Flush()
			}
		}
	}

	keepalive := time.NewTicker(agentSSEKeepaliveInterval)
	defer keepalive.Stop()
	reqCtx := c.Request().Context()

	for {
		select {
		case <-reqCtx.Done():
			return nil

		case <-h.shutdown:
			return nil

		case msg, ok := <-subCh:
			if !ok {
				return nil
			}
			var notif map[string]any
			eventType := "message"
			eventIDStr := ""
			if err := json.Unmarshal([]byte(msg.Payload), &notif); err == nil {
				if et, ok := notif["event_type"].(string); ok && et != "" {
					eventType = et
				}
				if eid, ok := notif["event_id"].(string); ok && eid != "" {
					eventIDStr = eid
				}
			}
			// Deduplicate: skip events already sent during DB replay.
			if wantReplay && eventIDStr != "" {
				if incomingID, parseErr := uuid.Parse(eventIDStr); parseErr == nil {
					// UUID v7 bytes are time-ordered so byte comparison is correct.
					if incomingID.String() <= maxReplayed.String() {
						continue
					}
				}
			}
			idLine := ""
			if eventIDStr != "" {
				idLine = fmt.Sprintf("id: %s\n", eventIDStr)
			}
			if _, err := fmt.Fprintf(c.Response(), "%sevent: %s\ndata: %s\n\n", idLine, eventType, msg.Payload); err != nil {
				return nil
			}
			c.Response().Flush()

		case <-keepalive.C:
			if _, err := fmt.Fprintf(c.Response(), ": ping\n\n"); err != nil {
				return nil
			}
			c.Response().Flush()
		}
	}
}

// PollTasks handles GET /agents/me/tasks/poll?timeout=30
// Long-polling endpoint: blocks until a new task notification arrives or timeout.
// Returns the current list of tasks assigned to this agent plus a changed flag.
func (h *AgentHandler) PollTasks(c echo.Context) error {
	if h.rdb == nil || h.taskService == nil {
		return c.JSON(http.StatusNotImplemented, apierror.InternalError("long-polling not configured"))
	}

	agentIDVal := c.Get("agent_id")
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}
	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}

	// Resolved up front, before the caller is parked on a long poll: refusing
	// after a 30-second wait would report an authorization outcome as a timeout.
	workspaceID, wsErr := agentFeedWorkspace(c)
	if wsErr != nil {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
	}

	// Parsed before parking the caller for up to two minutes: a malformed filter
	// is a client bug and must be reported immediately, not after the timeout.
	filter, filterErr := parseAgentFeedFilter(c)
	if filterErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(filterErr.Error()))
	}

	// Parse timeout query parameter (default 30s, max 120s).
	timeoutSecs := agentPollDefaultTimeout
	if raw := c.QueryParam("timeout"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			timeoutSecs = parsed
		}
	}
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}
	if timeoutSecs > agentPollMaxTimeout {
		timeoutSecs = agentPollMaxTimeout
	}

	channel := fmt.Sprintf("%s%s", agentNotifyChannelPrefix, agentID.String())

	// Subscribe before entering the wait loop to avoid a race where a notification
	// arrives between the subscription setup and the blocking select.
	sub := h.rdb.Subscribe(c.Request().Context(), channel)
	defer func() { _ = sub.Close() }()

	subCh := sub.Channel()
	timer := time.NewTimer(time.Duration(timeoutSecs) * time.Second)
	defer timer.Stop()

	reqCtx := c.Request().Context()
	changed := false

	select {
	case <-reqCtx.Done():
		// Client disconnected before timeout.
		return nil

	case _, ok := <-subCh:
		if ok {
			changed = true
		}

	case <-timer.C:
		// Timeout reached — return current tasks with changed=false.

	case <-h.shutdown:
		// Server is shutting down — answer now with changed=false; the client re-polls.
	}

	// Fetch current tasks for this agent. The same filters as the non-polling
	// twin apply, so a long-poller can ask for just its todo queue instead of
	// re-downloading the whole feed on every wake-up.
	ctx := context.Background()
	tasks, total, err := h.taskService.GetMyTasks(ctx, workspaceID, agentID, domain.AssigneeTypeAgent, filter)
	if err != nil {
		return handleError(c, err)
	}

	// Same computed fields as the non-polling twin — the poll response must
	// not disagree with a plain get_my_tasks about the same tasks.
	for i := range tasks {
		decorateTask(c, &tasks[i])
	}

	return c.JSON(http.StatusOK, map[string]any{
		"tasks":       tasks,
		"count":       len(tasks),
		"total_count": total,
		"has_more":    len(tasks) < total,
		"changed":     changed,
	})
}
