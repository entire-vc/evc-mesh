package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/acp"
	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const acpPollInterval = 500 * time.Millisecond

type acpChat struct {
	chat  *AgentChatHandler
	scope *chatScope
	token uuid.UUID
	agent uuid.UUID
}

func (a acpChat) authorise(ctx context.Context) error {
	if err := a.chat.repo.CheckACPToken(ctx, a.scope.gate.WorkspaceID, a.scope.user, a.token); err != nil {
		return err
	}
	gate, err := a.chat.repo.Gate(ctx, repository.UserRuntimeActor{UserID: a.scope.user}, a.scope.project)
	if err != nil {
		return err
	}
	if gate.WorkspaceID != a.scope.gate.WorkspaceID || !gate.Project.HasAgent(a.agent) {
		return repository.ChatThreadNotFound()
	}
	return nil
}

// ACP serves one ACP JSON-RPC envelope per authenticated HTTPS POST. Responses
// and notifications are newline-delimited. The stdio shim multiplexes prompts
// and cancellation over separate requests.
func (h *AgentChatHandler) ACP(c echo.Context) error {
	token, ok := mw.GetUserPAT(c)
	if !ok {
		return handleError(c, apierror.Unauthorized("a Mesh personal API token is required"))
	}
	if !token.HasScope(domain.UserTokenScopeRead) || !token.HasScope(domain.UserTokenScopeWrite) {
		return handleError(c, apierror.Forbidden("ACP requires the read and write token scopes"))
	}
	s, err := h.scope(c)
	if err != nil {
		return handleError(c, err)
	}
	agent, err := chatIDParam(c, "acp_agent_id")
	if err != nil || !s.gate.Project.HasAgent(agent) {
		return handleError(c, apierror.NotFound("Chat agent"))
	}

	c.Response().Header().Set("Cache-Control", "no-store")
	raw, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, acp.MaxFrameSize))
	if err != nil {
		return handleError(c, apierror.BadRequest("invalid ACP request body"))
	}
	out := &acpStream{c: c, encoder: json.NewEncoder(c.Response())}
	var req acp.Request
	if json.Unmarshal(raw, &req) != nil {
		return out.write(acp.Failure(nil, acp.ParseError, "invalid JSON"))
	}
	if req.JSONRPC != "2.0" || req.Method == "" || !req.ValidID() {
		return out.write(acp.Failure(nil, acp.InvalidRequest, "invalid JSON-RPC request"))
	}
	a := acpChat{chat: h, scope: s, token: token.ID, agent: agent}
	if req.Notification() {
		if req.Method != acp.Cancel {
			return c.NoContent(http.StatusNoContent)
		}
		return a.cancel(c, req)
	}

	result, err := a.call(c.Request().Context(), req, out)
	if err != nil {
		if c.Request().Context().Err() != nil {
			return nil
		}
		return out.write(acpFailure(req.ID, err))
	}
	return out.write(acp.Result(req.ID, result))
}

func (a acpChat) call(ctx context.Context, req acp.Request, out *acpStream) (any, error) {
	switch req.Method {
	case acp.Initialize:
		var params struct {
			Version int `json:"protocolVersion"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Version < 1 {
			return nil, apierror.BadRequest("protocolVersion is required")
		}
		return map[string]any{
			"protocolVersion": 1,
			"agentInfo":       map[string]string{"name": "evc-mesh-acp", "title": "EVC Mesh", "version": "1.0.0"},
			"agentCapabilities": map[string]any{
				"loadSession": true,
			},
			"authMethods": []any{},
		}, nil
	case acp.New:
		if err := acpSessionSetup(req.Params); err != nil {
			return nil, err
		}
		th, err := a.chat.repo.CreateACPThread(ctx, a.scope.gate, a.scope.project, a.scope.user, a.agent)
		if err != nil {
			return nil, err
		}
		if a.chat.events != nil {
			chatEmit("thread created", a.chat.events.ThreadChanged(ctx, a.chat.ref(a.scope, th.ID), "created", th))
		}
		return acp.SessionParams{SessionID: th.ID.String()}, nil
	case acp.Load:
		if err := acpSessionSetup(req.Params); err != nil {
			return nil, err
		}
		thread, err := a.session(ctx, req.Params)
		if err != nil {
			return nil, err
		}
		return struct{}{}, a.load(ctx, thread.ID, out)
	case acp.Prompt:
		return a.prompt(ctx, req, out)
	default:
		return nil, errACPMethod
	}
}

// The client cwd is protocol metadata. Client MCP definitions are ignored.
func acpSessionSetup(raw json.RawMessage) error {
	var params struct {
		CWD string `json:"cwd"`
	}
	if err := json.Unmarshal(raw, &params); err != nil || params.CWD == "" {
		return apierror.BadRequest("cwd is required")
	}
	return nil
}

func (a acpChat) session(ctx context.Context, raw json.RawMessage) (*repository.ChatThread, error) {
	var params acp.SessionParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, apierror.BadRequest("sessionId is required")
	}
	id, err := uuid.Parse(params.SessionID)
	if err != nil {
		return nil, apierror.BadRequest("invalid sessionId")
	}
	s := a.scope
	thread, err := a.chat.repo.GetThread(ctx, s.gate.WorkspaceID, s.project, s.user, id)
	if err != nil {
		return nil, err
	}
	if !thread.ACPReadOnly || thread.AgentID != a.agent {
		return nil, repository.ChatThreadNotFound()
	}
	return thread, nil
}

func (a acpChat) load(ctx context.Context, thread uuid.UUID, out *acpStream) error {
	through := time.Now().UTC()
	var after *repository.ChatMessage
	for {
		if err := a.authorise(ctx); err != nil {
			return err
		}
		s := a.scope
		messages, err := a.chat.repo.ACPChatHistory(ctx, s.gate.WorkspaceID, s.project, s.user, thread, through, after)
		if err != nil {
			return err
		}
		if len(messages) == 0 {
			return nil
		}
		for _, message := range messages {
			var kind string
			switch message.Role {
			case "user":
				kind = "user_message_chunk"
			case "assistant":
				kind = "agent_message_chunk"
			}
			if kind != "" && message.Body != "" {
				if err := out.text(thread, kind, message.Body); err != nil {
					return err
				}
			}
		}
		after = &messages[len(messages)-1]
	}
}

func (a acpChat) prompt(ctx context.Context, req acp.Request, out *acpStream) (any, error) {
	var params struct {
		Prompt []acp.Text `json:"prompt"`
		Meta   struct {
			PromptID string `json:"mesh.entire.host/promptId"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return nil, apierror.BadRequest("invalid prompt")
	}
	var text strings.Builder
	for _, part := range params.Prompt {
		if part.Type != "text" {
			return nil, apierror.BadRequest("only text prompts are supported")
		}
		text.WriteString(part.Text)
	}
	thread, err := a.session(ctx, req.Params)
	if err != nil {
		return nil, err
	}
	id, _ := req.IDKey()
	key, err := acpPromptKey(out.c.Request().Header.Get(acp.ClientHeader), id, params.Meta.PromptID)
	if err != nil {
		return nil, err
	}
	body := strings.TrimSpace(text.String())
	accepted, err := a.chat.sendChatMessage(ctx, a.scope, thread.ID, repository.SendInput{ClientMessageID: key, Body: body})
	if err != nil {
		return nil, err
	}
	if accepted.Message.Body != body {
		return nil, apierror.Conflict("prompt id was already used with different text")
	}
	out.c.Response().Header().Set(acp.TurnHeader, accepted.Turn.ID.String())
	if err := out.flush(); err != nil {
		return nil, err
	}
	return a.follow(ctx, thread.ID, accepted.Turn.ID, out)
}

func acpPromptKey(client, id, stableID string) (string, error) {
	var input []byte
	if stableID != "" {
		key, err := uuid.Parse(stableID)
		if err != nil || key == uuid.Nil {
			return "", apierror.BadRequest("promptId must be a UUID")
		}
		input = append([]byte("prompt:"), key[:]...)
	} else {
		key, err := uuid.Parse(client)
		if err != nil || key == uuid.Nil {
			return "", apierror.BadRequest("X-Mesh-ACP-Client must be a UUID")
		}
		input = append(append([]byte("client:"), key[:]...), id...)
	}
	hash := sha256.Sum256(input)
	return hex.EncodeToString(hash[:]), nil
}

func (a acpChat) follow(ctx context.Context, thread, turn uuid.UUID, out *acpStream) (any, error) {
	var sent string
	tick := time.NewTicker(acpPollInterval)
	defer tick.Stop()
	keepAlive := time.NewTicker(10 * time.Second)
	defer keepAlive.Stop()
	for {
		if err := a.authorise(ctx); err != nil {
			return nil, err
		}
		s := a.scope
		snapshot, err := a.chat.repo.ACPChatTurn(ctx, s.gate.WorkspaceID, s.project, s.user, thread, turn)
		if err != nil {
			return nil, err
		}
		suffix, ok := strings.CutPrefix(snapshot.Body, sent)
		if !ok {
			return nil, errACPStreamChanged
		}
		if suffix != "" {
			if err := out.text(thread, "agent_message_chunk", suffix); err != nil {
				return nil, err
			}
			sent = snapshot.Body
		}
		switch snapshot.State {
		case "cancelled":
			return map[string]string{"stopReason": "cancelled"}, nil
		case "done":
			return map[string]string{"stopReason": snapshot.StopReason}, nil
		case "failed", "expired":
			return nil, errACPTurnFailed
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		case <-keepAlive.C:
			if _, err := io.WriteString(out.c.Response(), "\n"); err != nil {
				return nil, err
			}
			if err := out.flush(); err != nil {
				return nil, err
			}
		}
	}
}

func (a acpChat) cancel(c echo.Context, req acp.Request) error {
	ctx := c.Request().Context()
	thread, err := a.session(ctx, req.Params)
	if err != nil {
		return handleError(c, err)
	}
	if thread.ActiveTurn == nil {
		return c.NoContent(http.StatusNoContent)
	}
	expected := thread.ActiveTurn.ID
	if raw := c.Request().Header.Get(acp.TurnHeader); raw != "" {
		expected, err = uuid.Parse(raw)
		if err != nil || expected == uuid.Nil {
			return handleError(c, apierror.BadRequest("invalid ACP turn id"))
		}
	}
	s := a.scope
	out, err := a.chat.repo.StopTurnIfCurrent(ctx, s.gate.WorkspaceID, s.project, s.user, thread.ID, expected)
	if err != nil {
		return handleError(c, err)
	}
	if a.chat.events != nil && out.Stopped && out.Turn != nil {
		a.chat.publishTurnState(ctx, s, thread.ID, *out.Turn)
	}
	return c.NoContent(http.StatusNoContent)
}

var (
	errACPMethod        = errors.New("method not found")
	errACPTurnFailed    = errors.New("agent did not complete the prompt")
	errACPStreamChanged = errors.New("the stored response changed, reload the session")
)

func acpFailure(id json.RawMessage, err error) acp.Message {
	var apiErr *apierror.Error
	switch {
	case errors.Is(err, errACPMethod):
		return acp.Failure(id, acp.MethodNotFound, "method not found")
	case errors.Is(err, errACPTurnFailed), errors.Is(err, errACPStreamChanged):
		return acp.Failure(id, acp.InternalError, err.Error())
	case errors.As(err, &apiErr):
		switch apiErr.Code {
		case http.StatusUnauthorized:
			return acp.Failure(id, acp.AuthRequired, "Mesh token is invalid or expired")
		case http.StatusForbidden:
			return acp.Failure(id, acp.InvalidParams, "Mesh chat access denied")
		case http.StatusNotFound:
			return acp.Failure(id, acp.InvalidParams, "Mesh chat session not found")
		case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
			return acp.Failure(id, acp.InvalidParams, apiErr.Message)
		}
	}
	return acp.Failure(id, acp.InternalError, "Mesh chat request failed")
}

type acpStream struct {
	c       echo.Context
	encoder *json.Encoder
}

func (s *acpStream) text(thread uuid.UUID, kind, body string) error {
	// JSON string escaping can expand a byte to six bytes. Leave room for
	// the ACP envelope and split only at rune boundaries.
	const chunkSize = acp.MaxFrameSize / 8
	for len(body) > chunkSize {
		end := chunkSize
		for !utf8.RuneStart(body[end]) {
			end--
		}
		if err := s.write(acp.TextUpdate(thread.String(), kind, body[:end])); err != nil {
			return err
		}
		body = body[end:]
	}
	return s.write(acp.TextUpdate(thread.String(), kind, body))
}

func (s *acpStream) write(message acp.Message) error {
	s.prepare()
	if err := s.encoder.Encode(message); err != nil {
		return err
	}
	return s.flush()
}

func (s *acpStream) prepare() {
	if !s.c.Response().Committed {
		s.c.Response().Header().Set("Content-Type", "application/x-ndjson")
		s.c.Response().Header().Set("X-Accel-Buffering", "no")
		s.c.Response().WriteHeader(http.StatusOK)
	}
}

func (s *acpStream) flush() error {
	s.prepare()
	return http.NewResponseController(s.c.Response()).Flush()
}
