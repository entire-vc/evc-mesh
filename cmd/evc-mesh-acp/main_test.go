package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/acp"
)

func TestShimStreamsAndFencesCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, turn := uuid.NewString(), uuid.NewString()
	bearer := "mpat_fixture_" + uuid.NewString()
	promptSeen := make(chan struct{})
	accept := make(chan struct{})
	cancelSeen := make(chan string, 1)
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req acp.Request
		if r.Header.Get("Authorization") != "Bearer "+bearer || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch req.Method {
		case acp.Prompt:
			close(promptSeen)
			select {
			case <-r.Context().Done():
				return
			case <-accept:
			}
			w.Header().Set(acp.TurnHeader, turn)
			if json.NewEncoder(w).Encode(acp.TextUpdate(session, "agent_message_chunk", "first")) != nil {
				return
			}
			if http.NewResponseController(w).Flush() != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-release:
				_ = json.NewEncoder(w).Encode(acp.Result(req.ID, map[string]string{"stopReason": "cancelled"}))
			}
		case acp.Cancel:
			cancelSeen <- r.Header.Get(acp.TurnHeader)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer func() {
		cancel()
		server.Close()
	}()
	stdin, input := io.Pipe()
	output, stdout := io.Pipe()
	defer func() {
		_ = input.Close()
		_ = output.Close()
	}()
	shim := newShim(config{endpoint: server.URL, token: bearer}, server.Client(), stdout)
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdout.Close() }()
		done <- shim.run(ctx, stdin)
	}()
	go func() {
		<-ctx.Done()
		_ = output.CloseWithError(ctx.Err())
		_ = stdin.CloseWithError(ctx.Err())
	}()

	_, err := fmt.Fprintf(input, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"session/prompt\",\"params\":{\"sessionId\":%q}}\n", session)
	require.NoError(t, err)
	select {
	case <-promptSeen:
	case <-ctx.Done():
		t.Fatal("Mesh did not receive the prompt")
	}
	_, err = fmt.Fprintf(input, "{\"jsonrpc\":\"2.0\",\"method\":\"session/cancel\",\"params\":{\"sessionId\":%q}}\n", session)
	require.NoError(t, err)
	close(accept)
	dec := json.NewDecoder(output)
	var frame json.RawMessage
	require.NoError(t, dec.Decode(&frame))
	want, err := json.Marshal(acp.TextUpdate(session, "agent_message_chunk", "first"))
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(frame))
	select {
	case got := <-cancelSeen:
		require.Equal(t, turn, got)
	case <-ctx.Done():
		t.Fatal("Mesh did not receive the cancellation")
	}
	close(release)
	require.NoError(t, dec.Decode(&frame))
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":{"stopReason":"cancelled"}}`, string(frame))
	require.NoError(t, input.Close())
	require.NoError(t, <-done)
	require.ErrorIs(t, dec.Decode(&frame), io.EOF)
}

func TestShimKeepsClientMCPServerConfigLocal(t *testing.T) {
	sessionID := uuid.NewString()
	for _, method := range []string{acp.New, acp.Load} {
		t.Run(method, func(t *testing.T) {
			received := make(chan acp.Request, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req acp.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				received <- req
				_ = json.NewEncoder(w).Encode(acp.Result(req.ID, struct{}{}))
			}))
			defer server.Close()

			var sessionParam string
			if method == acp.Load {
				sessionParam = fmt.Sprintf(`"sessionId":%q,`, sessionID)
			}
			params := `{` + sessionParam + `"cwd":"/client/path","_meta":{"example":true},`
			input := params + `"mcpServers":[{"name":"bb-bridge","command":"/client/bin/bb-bridge","args":["mcp"],"env":[{"name":"BB_BRIDGE_TOKEN","value":"test-only"}]}]}`
			var stdout strings.Builder
			shim := newShim(config{endpoint: server.URL}, server.Client(), &stdout)
			stdin := strings.NewReader(fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":%q,\"params\":%s}\n", method, input))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, shim.run(ctx, stdin))
			require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":{}}`, stdout.String())
			req := <-received
			require.Equal(t, method, req.Method)
			require.JSONEq(t, params+`"mcpServers":[]}`, string(req.Params))
		})
	}
}

func TestShimDoesNotRelayHTTPErrorBody(t *testing.T) {
	bearer := "mpat_fixture_" + uuid.NewString()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer server.Close()
	var stdout strings.Builder
	shim := newShim(config{endpoint: server.URL, token: bearer}, server.Client(), &stdout)
	stdin := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"initialize\",\"params\":{\"protocolVersion\":1}}\n")
	require.NoError(t, shim.run(context.Background(), stdin))
	require.False(t, strings.Contains(stdout.String(), bearer), "credential leaked into stdio")
	require.JSONEq(t, `{"jsonrpc":"2.0","id":3,"error":{"code":-32000,"message":"Mesh token is invalid or expired"}}`, stdout.String())
}

func TestShimRequiresHTTPSOrigin(t *testing.T) {
	bearer := "mpat_fixture_" + uuid.NewString()
	env := map[string]string{
		"MESH_PROJECT_ID": uuid.NewString(),
		"MESH_AGENT_ID":   uuid.NewString(),
		"MESH_API_TOKEN":  bearer,
	}
	get := func(key string) string { return env[key] }
	for _, invalid := range []string{"http://mesh.example.test", "https://mesh.example.test/a", "https://user:" + bearer + "@mesh.example.test"} {
		env["MESH_URL"] = invalid
		_, err := loadConfig(get)
		require.EqualError(t, err, "MESH_URL must be an HTTPS origin")
	}
	env["MESH_URL"] = "https://mesh.example.test/"
	cfg, err := loadConfig(get)
	require.NoError(t, err)
	require.Equal(t, "https://mesh.example.test/api/v1/projects/"+env["MESH_PROJECT_ID"]+"/chat/acp/"+env["MESH_AGENT_ID"], cfg.endpoint)
}
