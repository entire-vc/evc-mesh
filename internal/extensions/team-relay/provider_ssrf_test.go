package teamrelay_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/netutil"
)

func TestValidate_SSRFRejectedURLs(t *testing.T) {
	p := newProvider(nil, nil)
	for _, bad := range []string{
		"file:///etc/passwd",
		"ftp://relay.example.com",
		"https://user:pass@relay.example.com",
		"https://@relay.example.com",
		"https://relay.example.com\n",
	} {
		require.Error(t, p.Validate(extensions.LevelInstance, map[string]any{"relay_url": bad}), bad)
		require.Error(t, p.Validate(extensions.LevelWorkspace, map[string]any{"relay_url": "https://relay.example.com", "web_base_url": bad}), bad)
	}
}

func TestHealth_SSRFBlockedAndOptInAllowed(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "")
	p := newProvider(nil, nil)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rep := p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"relay_url": srv.URL}})
	require.False(t, rep.OK)
	require.Contains(t, rep.Message, netutil.ErrDialAddressRefused.Error())
	require.Zero(t, hits.Load())

	for _, target := range []string{"http://[::1]:1", "http://169.254.169.254/latest/meta-data/", "http://10.0.0.1/", "file:///etc/passwd"} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		rep = p.Health(ctx, extensions.Resolved{Enabled: true, Settings: map[string]any{"relay_url": target}})
		cancel()
		require.False(t, rep.OK, target)
	}

	if ln, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		var v6Hits atomic.Int32
		srv6 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			v6Hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		srv6.Listener = ln
		srv6.Start()
		defer srv6.Close()

		rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"relay_url": srv6.URL}})
		require.False(t, rep.OK)
		require.Zero(t, v6Hits.Load())

		t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
		rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"relay_url": srv6.URL}})
		require.True(t, rep.OK, rep.Message)
		require.EqualValues(t, 1, v6Hits.Load())
		t.Setenv(netutil.AllowCIDRsEnv, "")
	}

	// Redirect -> 127.0.0.1 refused even when 127.0.0.1 is allowlisted.
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/health", http.StatusFound)
	}))
	defer redirSrv.Close()
	rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"relay_url": redirSrv.URL}})
	require.False(t, rep.OK)
	require.Contains(t, rep.Message, netutil.ErrRedirectRefused.Error())
	require.Zero(t, hits.Load())

	rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"relay_url": srv.URL}})
	require.True(t, rep.OK, rep.Message)
	require.EqualValues(t, 1, hits.Load())
}
