package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/acp"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func TestACPAgentChatContract(t *testing.T) {
	ctx := context.Background()
	env := newAgentChatEnv(t)
	tokens := service.NewUserAPITokenService(postgres.NewUserAPITokenRepo(env.db), postgres.NewUserRepo(env.db),
		func(ctx context.Context, ws, user uuid.UUID) (bool, error) {
			return mw.UserWorkspaceMembership(ctx, env.db, ws, user)
		})
	issue := func(user uuid.UUID, scopes ...string) *service.IssuedUserAPIToken {
		t.Helper()
		out, err := tokens.Issue(ctx, service.IssueUserAPITokenInput{
			UserID: user, WorkspaceID: env.ws, Label: "ACP contract", Scopes: scopes,
		})
		require.NoError(t, err)
		return out
	}
	owner := issue(env.userA, "read", "write")
	other := issue(env.userB, "read", "write")
	reader := issue(env.userA, "read")

	e := echo.New()
	e.POST("/api/v1/projects/:proj_id/chat/acp/:acp_agent_id", env.h.ACP,
		mw.UserPATAuth(tokens), mw.WorkspaceRLS(env.db, postgres.NewProjectRepo(env.db)),
		mw.RequireWorkspaceMemberScoped(env.db), mw.UserPATGuard(env.db), mw.RequireProjectMember(env.db))
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 10 * time.Second
	clientID := uuid.NewString()
	endpoint := fmt.Sprintf("%s/api/v1/projects/%s/chat/acp/%s", server.URL, env.project, env.agent)
	post := func(t *testing.T, token, payload, expectedTurn string, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(acp.ClientHeader, clientID)
		req.Header.Set(acp.TurnHeader, expectedTurn)
		resp, err := client.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		require.Equal(t, status, resp.StatusCode)
		return resp
	}
	frame := func(t *testing.T, dec *json.Decoder, want string) {
		t.Helper()
		var got json.RawMessage
		require.NoError(t, dec.Decode(&got))
		require.JSONEq(t, want, string(got))
	}
	const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`
	frame(t, json.NewDecoder(post(t, owner.Raw, init, "", 200).Body),
		`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"evc-mesh-acp","title":"EVC Mesh","version":"1.0.0"},"agentCapabilities":{"loadSession":true},"authMethods":[]}}`)
	post(t, "mpat_invalid", init, "", 401)
	post(t, reader.Raw, init, "", 403)
	foreignWorkspace, foreignOwner := seedRuntimeWorkspace(t, env.db)
	foreignAgent := seedOperatorAgent(t, env.db, foreignWorkspace, &foreignOwner)
	configuredEndpoint := endpoint
	endpoint = fmt.Sprintf("%s/api/v1/projects/%s/chat/acp/%s", server.URL, env.project, foreignAgent)
	post(t, owner.Raw, init, "", 404)
	endpoint = configuredEndpoint

	const clientServers = `[{"name":"bb-bridge","command":"/client/bin/bb-bridge","args":["mcp"],"env":[{"name":"BB_BRIDGE_TOKEN","value":"test-only"}]}]`
	const startSession = `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/client/path","mcpServers":` + clientServers + `}}`
	var created struct {
		Result acp.SessionParams `json:"result"`
		Error  *acp.RPCError     `json:"error"`
	}
	require.NoError(t, json.NewDecoder(post(t, owner.Raw, startSession, "", 200).Body).Decode(&created))
	require.Nil(t, created.Error)
	thread, err := uuid.Parse(created.Result.SessionID)
	require.NoError(t, err)
	saved, err := env.h.repo.GetThread(ctx, env.ws, env.project, env.userA, thread)
	require.NoError(t, err)
	require.True(t, saved.ACPReadOnly)
	require.Equal(t, env.agent, saved.AgentID)
	cancel := fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":%q}}`, thread)
	request := func(method, params string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"request-1","method":%q,"params":%s}`, method, params)
	}
	for _, tc := range []struct {
		name, payload, responseID string
		code                      int
		message                   string
	}{
		{"malformed JSON", `{`, `null`, acp.ParseError, "invalid JSON"},
		{"invalid RPC ID", `{"jsonrpc":"2.0","id":true,"method":"initialize"}`, `null`, acp.InvalidRequest, "invalid JSON-RPC request"},
		{"unsupported method", request("session/unsupported", `{}`), `"request-1"`, acp.MethodNotFound, "method not found"},
		{"missing protocol version", request(acp.Initialize, `{}`), `"request-1"`, acp.InvalidParams, "protocolVersion is required"},
		{"new without cwd", request(acp.New, `{}`), `"request-1"`, acp.InvalidParams, "cwd is required"},
		{"load without cwd", request(acp.Load, `{}`), `"request-1"`, acp.InvalidParams, "cwd is required"},
		{"load invalid session UUID", request(acp.Load, `{"cwd":"/client/path","sessionId":"invalid"}`), `"request-1"`, acp.InvalidParams, "invalid sessionId"},
		{"wrong session ID type", request(acp.Prompt, `{"sessionId":42,"prompt":[{"type":"text","text":"Explain"}]}`), `"request-1"`, acp.InvalidParams, "sessionId is required"},
		{"wrong prompt type", request(acp.Prompt, `{"prompt":"Explain"}`), `"request-1"`, acp.InvalidParams, "invalid prompt"},
		{"unsupported content", request(acp.Prompt, fmt.Sprintf(`{"sessionId":%q,"prompt":[{"type":"resource"}]}`, thread)), `"request-1"`, acp.InvalidParams, "only text prompts are supported"},
		{"invalid prompt UUID", request(acp.Prompt, fmt.Sprintf(`{"sessionId":%q,"prompt":[{"type":"text","text":"Explain"}],"_meta":{"mesh.entire.host/promptId":"invalid"}}`, thread)), `"request-1"`, acp.InvalidParams, "promptId must be a UUID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, owner.Raw, tc.payload, "", http.StatusOK)
			require.Empty(t, resp.Header.Get(acp.TurnHeader))
			frame(t, json.NewDecoder(resp.Body), fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, tc.responseID, tc.code, tc.message))
		})
	}
	post(t, owner.Raw, strings.Repeat(" ", acp.MaxFrameSize+1), "", http.StatusBadRequest)
	post(t, owner.Raw, `{"jsonrpc":"2.0","method":"session/unsupported"}`, "", http.StatusNoContent)
	post(t, owner.Raw, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"invalid"}}`, "", http.StatusBadRequest)
	post(t, owner.Raw, cancel, "", http.StatusNoContent)
	var total int
	require.NoError(t, env.db.GetContext(ctx, &total, `SELECT count(*) FROM ext_agent_chat_turns WHERE thread_id=$1`, thread))
	require.Zero(t, total, "rejected requests and idle notifications must leave the session without turns")

	load := func(id string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"session/load","params":{"sessionId":%q,"cwd":"/client/path","mcpServers":%s}}`, id, clientServers)
	}
	const notFound = `{"jsonrpc":"2.0","id":3,"error":{"code":-32602,"message":"Mesh chat session not found"}}`
	frame(t, json.NewDecoder(post(t, other.Raw, load(thread.String()), "", 200).Body), notFound)
	frame(t, json.NewDecoder(post(t, owner.Raw, load(env.createThread(t, env.userA)), "", 200).Body), notFound)

	promptID := uuid.NewString()
	prompt := func(id int, value string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":%q}],"_meta":{"mesh.entire.host/promptId":%q}}}`,
			id, thread, value, promptID)
	}
	stream := post(t, owner.Raw, prompt(4, "Explain"), "", 200)
	turn, err := uuid.Parse(stream.Header.Get(acp.TurnHeader))
	require.NoError(t, err)
	decoder := json.NewDecoder(stream.Body)

	claim := postgres.ChatClaimParams{
		WorkspaceID: env.ws, AgentIDs: []uuid.UUID{env.agent}, RunnerID: uuid.New(),
		Max: 1, LeaseSeconds: 30, MaxAttempts: 3,
	}
	runner := postgres.NewChatRunnerRepo(env.db)
	turns, err := runner.ClaimTurns(ctx, claim)
	require.NoError(t, err)
	require.Empty(t, turns)
	legacy, err := env.db.ExecContext(ctx, `UPDATE ext_agent_chat_turns SET claim_token = 'legacy', state = 'claimed' WHERE id = $1`, turn)
	require.NoError(t, err)
	count, err := legacy.RowsAffected()
	require.NoError(t, err)
	require.Zero(t, count)
	claim.ACPReadOnly = true
	turns, err = runner.ClaimTurns(ctx, claim)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	require.Equal(t, turn, turns[0].TurnID)
	require.True(t, turns[0].ACPReadOnly)

	started, err := runner.StartTurn(ctx, env.ws, claim.AgentIDs, claim.RunnerID, turn, turns[0].ClaimToken, 30)
	require.NoError(t, err)
	require.Equal(t, postgres.ChatTurnStreaming, started.State)
	events := postgres.NewChatTurnEventsRepo(env.db)
	apply := func(event postgres.ChatTurnEvent) *postgres.ChatEventsResult {
		t.Helper()
		res, _, applyErr := events.ApplyEvents(ctx, postgres.ChatEventsInput{
			TurnID: turn, RunnerID: claim.RunnerID, ClaimToken: turns[0].ClaimToken,
			ServesAgent: func(agent uuid.UUID) bool { return agent == env.agent },
			Events:      []postgres.ChatTurnEvent{event},
		})
		require.NoError(t, applyErr)
		return res
	}
	partial := "Часть ответа"
	apply(postgres.ChatTurnEvent{Seq: 1, Type: postgres.ChatEvTextDelta, Text: &partial})
	update := func(kind, value string) string {
		out, marshalErr := json.Marshal(acp.TextUpdate(thread.String(), kind, value))
		require.NoError(t, marshalErr)
		return string(out)
	}
	frame(t, decoder, update("agent_message_chunk", partial))
	post(t, owner.Raw, cancel, turn.String(), 204)
	var cancelRequested bool
	require.NoError(t, env.db.GetContext(ctx, &cancelRequested, `SELECT cancel_requested FROM ext_agent_chat_turns WHERE id=$1`, turn))
	require.True(t, cancelRequested)
	cost := 0.0123
	finished := apply(postgres.ChatTurnEvent{
		Seq: 2, Type: postgres.ChatEvFinal, StopReason: "cancelled",
		Usage: &postgres.ChatTurnUsage{CostUSD: &cost},
	})
	require.Equal(t, postgres.ChatTurnCancelled, finished.State)
	frame(t, decoder, `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"cancelled"}}`)
	_, err = runner.StartTurn(ctx, env.ws, claim.AgentIDs, claim.RunnerID, turn, turns[0].ClaimToken, 30)
	require.Error(t, err)

	clientID = uuid.NewString()
	history := json.NewDecoder(post(t, owner.Raw, load(thread.String()), "", 200).Body)
	frame(t, history, update("user_message_chunk", "Explain"))
	frame(t, history, update("agent_message_chunk", partial))
	frame(t, history, `{"jsonrpc":"2.0","id":3,"result":{}}`)
	replayed := post(t, owner.Raw, prompt(5, "Explain"), "", 200)
	require.Equal(t, turn.String(), replayed.Header.Get(acp.TurnHeader))
	replay := json.NewDecoder(replayed.Body)
	frame(t, replay, update("agent_message_chunk", partial))
	frame(t, replay, `{"jsonrpc":"2.0","id":5,"result":{"stopReason":"cancelled"}}`)
	frame(t, json.NewDecoder(post(t, owner.Raw, prompt(6, "Different"), "", 200).Body),
		`{"jsonrpc":"2.0","id":6,"error":{"code":-32602,"message":"prompt id was already used with different text"}}`)
	require.NoError(t, env.db.GetContext(ctx, &total, `SELECT count(*) FROM ext_agent_chat_turns WHERE thread_id=$1`, thread))
	require.Equal(t, 1, total)
	var reportedCost float64
	require.NoError(t, env.db.QueryRowContext(ctx, `SELECT count(*), COALESCE(sum(estimated_cost), 0)
		FROM agent_sessions WHERE chat_thread_id=$1`, thread).Scan(&total, &reportedCost))
	require.Equal(t, 1, total)
	require.InDelta(t, cost, reportedCost, 1e-9)
	turns, err = runner.ClaimTurns(ctx, claim)
	require.NoError(t, err)
	require.Empty(t, turns)

	withoutPromptID := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"Continue"}]}}`, thread)
	validClient := clientID
	clientID = "invalid"
	frame(t, json.NewDecoder(post(t, owner.Raw, withoutPromptID, "", http.StatusOK).Body),
		`{"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"X-Mesh-ACP-Client must be a UUID"}}`)
	clientID = validClient
	second := post(t, owner.Raw, withoutPromptID, "", http.StatusOK)
	duplicate := post(t, owner.Raw, withoutPromptID, "", http.StatusOK)
	require.Equal(t, second.Header.Get(acp.TurnHeader), duplicate.Header.Get(acp.TurnHeader))
	post(t, owner.Raw, cancel, "invalid", http.StatusBadRequest)
	post(t, owner.Raw, cancel, turn.String(), 204)
	next, err := uuid.Parse(second.Header.Get(acp.TurnHeader))
	require.NoError(t, err)
	saved, err = env.h.repo.GetThread(ctx, env.ws, env.project, env.userA, thread)
	require.NoError(t, err)
	require.NotNil(t, saved.ActiveTurn)
	require.Equal(t, next, saved.ActiveTurn.ID)
	require.Equal(t, postgres.ChatTurnQueued, saved.ActiveTurn.State)
	require.NoError(t, env.db.GetContext(ctx, &total, `SELECT count(*) FROM ext_agent_chat_turns WHERE thread_id=$1`, thread))
	require.Equal(t, 2, total)
	require.NoError(t, tokens.Revoke(ctx, env.userA, owner.Token.ID))
	frame(t, json.NewDecoder(second.Body), `{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"Mesh token is invalid or expired"}}`)
	post(t, owner.Raw, load(thread.String()), "", 401)
}
