package handler

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Limits of GET /agents/me/decision-requests.
const (
	DefaultDecisionInboxLimit = 100
	MaxDecisionInboxLimit     = 200
)

// decisionRequestInbox is the read the handler needs from
// postgres.DecisionRequestRepo.
type decisionRequestInbox interface {
	ListOpenForAgent(ctx context.Context, agentID, workspaceID uuid.UUID, limit int, after *domain.DecisionInboxCursor) ([]domain.InboxDecisionRequest, error)
}

type decisionInboxPage struct {
	Items      []domain.InboxDecisionRequest `json:"items"`
	NextCursor *string                       `json:"next_cursor"`
}

// DecisionRequestInboxHandler lets an addressee's runner discover the open
// questions other agents asked it, so it answers on the asking card
// (answer_decision) without a separate wake card per question.
type DecisionRequestInboxHandler struct {
	inbox decisionRequestInbox
}

// NewDecisionRequestInboxHandler creates the handler.
func NewDecisionRequestInboxHandler(inbox decisionRequestInbox) *DecisionRequestInboxHandler {
	return &DecisionRequestInboxHandler{inbox: inbox}
}

// ListMine handles GET /agents/me/decision-requests?state=open&limit=N&cursor=....
//
// The workspace is the one the presented agent key authenticated into, never a
// request parameter: a key issued for one workspace lists only that
// workspace's questions, even for an agent that serves several.
func (h *DecisionRequestInboxHandler) ListMine(c echo.Context) error {
	agentIDVal := c.Get(mw.ContextKeyAgentID)
	if agentIDVal == nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("agent API key required"))
	}
	agentID, ok := agentIDVal.(uuid.UUID)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid agent_id in context"))
	}
	workspaceID, err := mw.GetAgentAuthWorkspaceID(c)
	if err != nil || workspaceID == uuid.Nil {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
	}

	params, err := url.ParseQuery(c.Request().URL.RawQuery)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"query": "invalid query encoding"}))
	}
	if state := params.Get("state"); state != "" && state != string(domain.DecisionOpen) {
		return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
			"state": "only open is supported"}))
	}
	limit := DefaultDecisionInboxLimit
	if raw := params.Get("limit"); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n < 1 {
			return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
				"limit": "must be a positive integer"}))
		}
		limit = min(n, MaxDecisionInboxLimit)
	}

	var after *domain.DecisionInboxCursor
	if cursors := params["cursor"]; len(cursors) > 0 {
		after = decodeDecisionInboxCursor(cursors[0])
		if len(cursors) != 1 || after == nil {
			return c.JSON(http.StatusBadRequest, apierror.ValidationError(map[string]string{
				"cursor": "invalid cursor"}))
		}
	}

	// One extra row distinguishes a full last page from a page with more rows.
	items, err := h.inbox.ListOpenForAgent(c.Request().Context(), agentID, workspaceID, limit+1, after)
	if err != nil {
		return handleError(c, err)
	}
	if items == nil {
		items = []domain.InboxDecisionRequest{}
	}
	page := decisionInboxPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		next := encodeDecisionInboxCursor(domain.DecisionInboxCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		page.NextCursor = &next
	}
	return c.JSON(http.StatusOK, page)
}

func encodeDecisionInboxCursor(cursor domain.DecisionInboxCursor) string {
	raw := cursor.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + cursor.ID.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeDecisionInboxCursor(cursor string) *domain.DecisionInboxCursor {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil
	}
	timestamp, requestID, ok := strings.Cut(string(raw), "|")
	if !ok {
		return nil
	}
	at, timeErr := time.Parse(time.RFC3339Nano, timestamp)
	id, idErr := uuid.Parse(requestID)
	if timeErr != nil || idErr != nil {
		return nil
	}
	boundary := domain.DecisionInboxCursor{CreatedAt: at, ID: id}
	if encodeDecisionInboxCursor(boundary) != cursor {
		return nil
	}
	return &boundary
}
