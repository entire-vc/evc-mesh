package spark

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/netutil"
)

func TestClient_SSRFBlockedAndOptInAllowed(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"a1","type":"agent","title":"Test","slug":"test"}`))
	}))
	defer srv.Close()

	// Loopback (127.0.0.1 and ::1), metadata, RFC1918, and file:// are refused.
	for _, target := range []string{
		srv.URL,
		"http://[::1]:1",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1",
		"file:///etc/passwd",
		"https://user:pass@example.com",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, err := NewClient(target).GetByID(ctx, "a1")
		cancel()
		require.Error(t, err, target)
	}
	require.Zero(t, hits.Load())

	if ln, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		var v6Hits atomic.Int32
		srv6 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			v6Hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"a1","type":"agent","title":"Test6","slug":"test6"}`))
		}))
		srv6.Listener = ln
		srv6.Start()
		defer srv6.Close()

		_, err = NewClient(srv6.URL).GetByID(context.Background(), "a1")
		require.ErrorIs(t, err, netutil.ErrDialAddressRefused)
		require.Zero(t, v6Hits.Load())

		t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
		m, err := NewClient(srv6.URL).GetByID(context.Background(), "a1")
		require.NoError(t, err)
		require.Equal(t, "Test6", m.Name)
		t.Setenv(netutil.AllowCIDRsEnv, "")
	}

	// Redirect -> 127.0.0.1 refused even when 127.0.0.1 is allowlisted.
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/api/v1/assets/a1", http.StatusFound)
	}))
	defer redirSrv.Close()
	_, err := NewClient(redirSrv.URL).GetByID(context.Background(), "a1")
	require.ErrorIs(t, err, netutil.ErrRedirectRefused)
	require.Zero(t, hits.Load())

	// Opt-in allowlist permits direct call.
	m, err := NewClient(srv.URL).GetByID(context.Background(), "a1")
	require.NoError(t, err)
	require.Equal(t, "Test", m.Name)
	require.EqualValues(t, 1, hits.Load())
}
