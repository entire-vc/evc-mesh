package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
)

func TestOriginPatternsFromAllowed(t *testing.T) {
	assert.Nil(t, originPatternsFromAllowed(nil))
	assert.Nil(t, originPatternsFromAllowed([]string{"*"}))
	assert.Nil(t, originPatternsFromAllowed([]string{"", " ", "https://*", "http://*"}))

	got := originPatternsFromAllowed([]string{
		"*",
		"https://app.example.test",
		"https://app.example.test/",
		"http://localhost:5173",
		"https://*.example.test",
		"APP.EXAMPLE.TEST",
		"bad[pattern",
	})
	assert.Equal(t, []string{
		"app.example.test",
		"localhost:5173",
		"*.example.test",
	}, got)
}

// httptest.Server.Close stops tracking connections after a WebSocket upgrade.
// Wait for the handlers (including ReadPump) before the next test starts.
func newWSTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	var handlers sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		srv.Close()
		handlers.Wait()
	})
	return srv
}

func startWSOriginTestServer(t *testing.T, allowedOrigins []string) (wsBaseURL, srvHost, jwtToken string) {
	t.Helper()

	member := uuid.New()
	wsID := uuid.New()
	authz := &handshakeAuthorizer{slug: "ws-11111111", wsID: wsID, member: member}
	authService := auth.NewService(nil, nil, nil, nil, testJWTSecret)
	hub := NewHub(nil)

	stop := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-hub.register:
			case c := <-hub.unregister:
				close(c.Send)
			}
		}
	}()

	e := echo.New()
	e.GET("/ws", HandlerWithOrigins(hub, authService, agentKeyFixture(), authz, allowedOrigins))
	srv := newWSTestServer(t, e)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return "ws" + srv.URL[len("http"):], u.Host, mintToken(t, member)
}

func dialWSWithOrigin(t *testing.T, rawURL, origin string, hasOrigin bool) (*http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var opts *websocket.DialOptions
	if hasOrigin {
		opts = &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{origin}},
		}
	}
	conn, resp, err := websocket.Dial(ctx, rawURL, opts) //nolint:bodyclose // handshake response body is drained by websocket.Dial
	if err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
	return resp, err
}

func TestHandler_OriginCheck(t *testing.T) {
	t.Run("configured allowlist", func(t *testing.T) {
		wsBase, srvHost, token := startWSOriginTestServer(t, []string{
			"https://app.example.test",
			"https://*.sub.example.test",
		})
		userURL := wsBase + "/ws?token=" + token + "&workspace=ws-11111111"
		agentURL := wsBase + "/ws?agent_key=" + url.QueryEscape(ordinaryKey)

		t.Run("same-origin allowed", func(t *testing.T) {
			resp, err := dialWSWithOrigin(t, userURL, "http://"+srvHost, true)
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
		})

		t.Run("configured cross-origin allowed", func(t *testing.T) {
			resp, err := dialWSWithOrigin(t, userURL, "https://app.example.test", true)
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
		})

		t.Run("configured wildcard subdomain origin allowed", func(t *testing.T) {
			resp, err := dialWSWithOrigin(t, userURL, "https://tenant.sub.example.test", true)
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
		})

		t.Run("disallowed cross-origin returns 403 for user JWT", func(t *testing.T) {
			resp, err := dialWSWithOrigin(t, userURL, "https://evil.attacker.test", true)
			if err == nil {
				t.Fatal("expected disallowed cross-origin WebSocket handshake to be rejected")
			}
			require.NotNil(t, resp)
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		})

		t.Run("disallowed cross-origin returns 403 for agent key", func(t *testing.T) {
			resp, err := dialWSWithOrigin(t, agentURL, "https://evil.attacker.test", true)
			if err == nil {
				t.Fatal("expected disallowed cross-origin agent WebSocket handshake to be rejected")
			}
			require.NotNil(t, resp)
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		})

		t.Run("non-browser client without Origin header allowed (user and agent)", func(t *testing.T) {
			uResp, uErr := dialWSWithOrigin(t, userURL, "", false)
			require.NoError(t, uErr)
			require.Equal(t, http.StatusSwitchingProtocols, uResp.StatusCode)

			aResp, aErr := dialWSWithOrigin(t, agentURL, "", false)
			require.NoError(t, aErr)
			require.Equal(t, http.StatusSwitchingProtocols, aResp.StatusCode)
		})
	})

	t.Run("default wildcard CORS setting still blocks arbitrary cross-origin WebSockets", func(t *testing.T) {
		wsBase, srvHost, token := startWSOriginTestServer(t, []string{"*"})
		userURL := wsBase + "/ws?token=" + token + "&workspace=ws-11111111"

		// Same-origin still works.
		resp, err := dialWSWithOrigin(t, userURL, "http://"+srvHost, true)
		require.NoError(t, err)
		require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

		// Cross-origin attacker is rejected with 403.
		badResp, badErr := dialWSWithOrigin(t, userURL, "https://evil.attacker.test", true)
		if badErr == nil {
			t.Fatal("default wildcard CORS must not allow arbitrary cross-origin WebSocket connections")
		}
		require.NotNil(t, badResp)
		assert.Equal(t, http.StatusForbidden, badResp.StatusCode)
	})
}
