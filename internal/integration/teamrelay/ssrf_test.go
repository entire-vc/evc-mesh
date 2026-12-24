package teamrelay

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

func TestTeamRelayClients_SSRFBlockedAndOptInAllowed(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			_, _ = w.Write([]byte(`{"sync_url":"https://relay.example.com/s","web_url":"https://web.example.com/a","path":"a"}`))
		default:
			_, _ = w.Write([]byte(`{"web_folder_items":[]}`))
		}
	}))
	defer srv.Close()

	// 127.0.0.1, ::1, metadata, RFC1918, file:// are refused by default across relayHTTPClient and probeHTTPClient.
	for _, target := range []string{
		srv.URL,
		"http://[::1]:1",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1",
		"file:///etc/passwd",
		"https://user:pass@relay.example.com",
		"https://relay.example.com\n",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, err := transport(ctx, target, "share-id", "a.md", []byte("x"), "text/plain", "key")
		require.Error(t, err, "transport %s", target)
		_, err = ListShareFiles(ctx, target, "share-id", "key")
		require.Error(t, err, "ListShareFiles %s", target)
		_, err = SyncFilesIndex(ctx, target, "share-id", "key")
		require.Error(t, err, "SyncFilesIndex %s", target)
		_, err = SyncDownload(ctx, target, "share-id", "a.md", "key")
		require.Error(t, err, "SyncDownload %s", target)
		_, _, err = RequestFileToken(ctx, target, "share-id", "a.png", "key", "", 0)
		require.Error(t, err, "RequestFileToken %s", target)
		_, err = SyncWrite(ctx, target, "share-id", "a.md", "key", "h", []byte("x"))
		require.Error(t, err, "SyncWrite %s", target)
		_, err = FetchDocument(ctx, target, "share-id", "a.md", "key")
		require.Error(t, err, "FetchDocument %s", target)
		_, err = SearchDocs(ctx, target, "share-id", "key", "a", 10)
		require.Error(t, err, "SearchDocs %s", target)
		_, err = SearchDocsByShareID(ctx, target, "share-id", "share-id", "key", "a", 10)
		require.Error(t, err, "SearchDocsByShareID %s", target)
		_, err = DescribeAgentKey(ctx, target, "share-id", "key")
		require.Error(t, err, "DescribeAgentKey %s", target)
		_, err = ShareOfAgentKey(ctx, target, "key")
		require.Error(t, err, "ShareOfAgentKey %s", target)
		_, err = FetchAttachment(ctx, target, "tok")
		require.Error(t, err, "FetchAttachment %s", target)
		require.False(t, confirmProbeOnce(ctx, target, true), "confirmProbeOnce %s", target)
		cancel()
	}
	require.Zero(t, hits.Load())

	if ln, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		var v6Hits atomic.Int32
		srv6 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			v6Hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		srv6.Listener = ln
		srv6.Start()
		defer srv6.Close()

		require.False(t, confirmProbeOnce(context.Background(), srv6.URL, true))
		require.Zero(t, v6Hits.Load())

		t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
		require.True(t, confirmProbeOnce(context.Background(), srv6.URL, true))
		require.EqualValues(t, 1, v6Hits.Load())
		t.Setenv(netutil.AllowCIDRsEnv, "")
	}

	// Redirect -> 127.0.0.1 refused even when 127.0.0.1 is allowlisted.
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/v1/web/shares/share-id", http.StatusFound)
	}))
	defer redirSrv.Close()
	_, err := ListShareFiles(context.Background(), redirSrv.URL, "share-id", "key")
	require.ErrorIs(t, err, netutil.ErrRedirectRefused)
	require.False(t, confirmProbeOnce(context.Background(), redirSrv.URL, true))
	require.Zero(t, hits.Load())

	// FetchAttachment rejects a malicious presigned downloadUrl returned by a relay.
	maliciousPresigned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"downloadUrl":"file:///etc/passwd"}`))
	}))
	defer maliciousPresigned.Close()
	_, err = FetchAttachment(context.Background(), maliciousPresigned.URL, "tok")
	require.Error(t, err)

	// Opt-in allowlist allows direct calls.
	webURL, err := transport(context.Background(), srv.URL, "share-id", "a.md", []byte("x"), "text/plain", "key")
	require.NoError(t, err)
	require.Equal(t, "https://web.example.com/a", webURL)
	require.EqualValues(t, 1, hits.Load())
}
