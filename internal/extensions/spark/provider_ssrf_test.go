package spark_test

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
		"ftp://spark.example.com",
		"https://user:pass@spark.example.com",
		"https://@spark.example.com",
		"https://spark.example.com/\npath",
	} {
		require.Error(t, p.Validate(extensions.LevelInstance, map[string]any{"spark_url": bad}), bad)
	}
}

func TestHealth_SSRFBlockedAndOptInAllowed(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "")
	p := newProvider(nil, nil)

	var v4Hits atomic.Int32
	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v4Hits.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/health", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv4.Close()

	// 127.0.0.1 refused by default.
	rep := p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": srv4.URL}})
	require.False(t, rep.OK)
	require.Contains(t, rep.Message, netutil.ErrDialAddressRefused.Error())
	require.Zero(t, v4Hits.Load())

	// ::1 refused by default.
	rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": "http://[::1]:1"}})
	require.False(t, rep.OK)
	require.Contains(t, rep.Message, netutil.ErrDialAddressRefused.Error())
	if ln, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		var v6Hits atomic.Int32
		srv6 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			v6Hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		srv6.Listener = ln
		srv6.Start()
		defer srv6.Close()

		rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": srv6.URL}})
		require.False(t, rep.OK)
		require.Zero(t, v6Hits.Load())

		t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
		rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": srv6.URL}})
		require.True(t, rep.OK, rep.Message)
		require.EqualValues(t, 1, v6Hits.Load())
		t.Setenv(netutil.AllowCIDRsEnv, "")
	}

	// Metadata, RFC1918, and file:// refused before TCP dial.
	for _, target := range []string{"http://169.254.169.254/latest/meta-data/", "http://10.0.0.1/", "file:///etc/passwd"} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		rep = p.Health(ctx, extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": target}})
		cancel()
		require.False(t, rep.OK, target)
	}

	// Redirect -> 127.0.0.1 refused even when 127.0.0.1 is allowlisted.
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv4.URL+"/health", http.StatusFound)
	}))
	defer redirSrv.Close()
	rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": redirSrv.URL}})
	require.False(t, rep.OK)
	require.Contains(t, rep.Message, netutil.ErrRedirectRefused.Error())
	require.Zero(t, v4Hits.Load())

	// Configured CIDR allows direct request.
	rep = p.Health(context.Background(), extensions.Resolved{Enabled: true, Settings: map[string]any{"spark_url": srv4.URL}})
	require.True(t, rep.OK, rep.Message)
	require.EqualValues(t, 1, v4Hits.Load())
}
