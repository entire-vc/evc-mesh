package netutil

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidateHTTPURL(t *testing.T) {
	valid := []string{
		"https://git.example.com",
		"http://spark.example.com:8080/api",
		"https://relay.example.com/",
	}
	for _, raw := range valid {
		u, err := ValidateHTTPURL(raw)
		require.NoError(t, err, raw)
		require.NotEmpty(t, u.Hostname())
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"newline", "https://git.example.com\n"},
		{"nul", "https://git.example.com/\x00"},
		{"file scheme", "file:///etc/passwd"},
		{"ftp scheme", "ftp://git.example.com"},
		{"javascript scheme", "javascript:alert(1)"},
		{"opaque", "http:opaque"},
		{"no host", "https:///path"},
		{"userinfo", "https://user:pass@git.example.com"},
		{"empty user at", "https://@git.example.com"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateHTTPURL(tc.raw)
			require.Error(t, err)
		})
	}
}

func TestIsAllowedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"127.255.255.1",
		"::1",
		"::ffff:127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"::ffff:10.0.0.1",
		"fc00::1",
		"fd12:3456:789a::1",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"fe80::1",
		"100.64.0.1",
		"100.127.255.254",
		"0.0.0.0",
		"::",
		"224.0.0.1",
		"ff02::1",
		"192.0.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"240.0.0.1",
		"100::1",
		"2001::1",
		"2001:db8::1",
		"64:ff9b::1",
		"64:ff9b:1::1",
		"2002::1",
		"::10.0.0.1",
		"fec0::1",
	}
	for _, s := range blocked {
		ip := net.ParseIP(s)
		require.NotNil(t, ip, s)
		require.False(t, IsAllowedIP(ip, nil), "expected blocked: %s", s)
	}

	allowed := []string{
		"8.8.8.8",
		"1.1.1.1",
		"2606:4700:4700::1111",
	}
	for _, s := range allowed {
		ip := net.ParseIP(s)
		require.NotNil(t, ip, s)
		require.True(t, IsAllowedIP(ip, nil), "expected allowed: %s", s)
	}

	// Explicit allowlist overrides blocklist for matching CIDRs only.
	cidrs, err := ParseCIDRList("10.10.0.0/16, ::ffff:127.0.0.1/128")
	require.NoError(t, err)
	require.True(t, IsAllowedIP(net.ParseIP("10.10.5.4"), cidrs))
	require.False(t, IsAllowedIP(net.ParseIP("10.20.5.4"), cidrs))
	require.True(t, IsAllowedIP(net.ParseIP("127.0.0.1"), cidrs))
}

func TestAllowCIDRsFromEnv_FailsClosedOnMalformed(t *testing.T) {
	t.Setenv(AllowCIDRsEnv, "")
	cidrs, err := AllowCIDRsFromEnv()
	require.NoError(t, err)
	require.Nil(t, cidrs)

	for _, bad := range []string{"not-a-cidr", "10.0.0.0/8,", ",10.0.0.0/8", "127.0.0.1"} {
		t.Run(bad, func(t *testing.T) {
			t.Setenv(AllowCIDRsEnv, bad)
			_, err := AllowCIDRsFromEnv()
			require.Error(t, err)
		})
	}
}

func TestNewSafeHTTPClientFromEnv_BlocksLoopbackAndRedirectsAndAllowsOptIn(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewSafeHTTPClientFromEnv(2 * time.Second)

	// Default unset env blocks loopback before TCP handshake.
	t.Setenv(AllowCIDRsEnv, "")
	_, err := client.Get(srv.URL + "/ok")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDialAddressRefused), "got %v", err)
	require.False(t, hit)

	// Malformed env fails closed even if a valid CIDR appears alongside it.
	t.Setenv(AllowCIDRsEnv, "127.0.0.1/32,bogus")
	_, err = client.Get(srv.URL + "/ok")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDialAddressRefused), "got %v", err)
	require.False(t, hit)

	// Opt-in loopback CIDR allows direct request, still refuses redirects.
	t.Setenv(AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	resp, err := client.Get(srv.URL + "/ok")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, hit)

	_, err = client.Get(srv.URL + "/redirect")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrRedirectRefused), "got %v", err)
}
