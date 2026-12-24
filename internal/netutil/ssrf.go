// Package netutil provides outbound HTTP safety helpers to prevent SSRF across
// external integration clients and validators.
package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const (
	// AllowCIDRsEnv configures an optional comma-separated list of CIDRs that
	// instance administrators explicitly permit outbound SSRF-guarded clients to
	// dial (e.g. an internal self-hosted GitLab or Team Relay instance on LAN).
	AllowCIDRsEnv = "MESH_SSRF_ALLOW_CIDRS"

	// DefaultDialTimeout bounds TCP connection establishment for guarded dials.
	DefaultDialTimeout = 5 * time.Second
)

var (
	// ErrDialAddressRefused marks a connection attempt blocked by the SSRF IP policy.
	ErrDialAddressRefused = errors.New("refusing to dial")
	// ErrRedirectRefused marks an HTTP redirect refused by an SSRF-guarded client.
	ErrRedirectRefused = errors.New("redirects are not allowed")
)

var ssrfDeniedCIDRs = mustParseCIDRs(
	"100.64.0.0/10",   // CGNAT (RFC 6598)
	"0.0.0.0/8",       // "This" network (RFC 1122)
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // TEST-NET-1 documentation
	"198.18.0.0/15",   // Benchmarking
	"198.51.100.0/24", // TEST-NET-2 documentation
	"203.0.113.0/24",  // TEST-NET-3 documentation
	"240.0.0.0/4",     // Reserved for future use + broadcast
	"100::/64",        // Discard-only
	"2001::/32",       // Teredo
	"2001:db8::/32",   // Documentation IPv6
	"64:ff9b::/96",    // NAT64 well-known
	"64:ff9b:1::/48",  // NAT64 local-use
	"2002::/16",       // 6to4
	"::/96",           // Deprecated IPv4-compatible
	"fec0::/10",       // Deprecated site-local
)

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic("netutil: invalid SSRF deny-list CIDR " + c + ": " + err.Error())
		}
		nets = append(nets, n)
	}
	return nets
}

// ValidateHTTPURL validates that raw is an http or https URL with a non-empty
// host and without embedded credentials or ASCII control characters.
func ValidateHTTPURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("URL is required")
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return nil, errors.New("URL must not contain control characters")
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Opaque != "" {
		return nil, errors.New("URL must include authority")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("URL scheme must be http or https, got %q", u.Scheme)
	}
	if u.User != nil || strings.Contains(u.Host, "@") {
		return nil, errors.New("URL must not contain userinfo")
	}
	if u.Hostname() == "" {
		return nil, errors.New("URL must include a non-empty host")
	}
	return u, nil
}

// AllowCIDRsFromEnv parses MESH_SSRF_ALLOW_CIDRS into []*net.IPNet. Empty env
// returns (nil, nil); any malformed entry returns an error so callers fail closed.
func AllowCIDRsFromEnv() ([]*net.IPNet, error) {
	return ParseCIDRList(os.Getenv(AllowCIDRsEnv))
}

// ParseCIDRList parses a comma-separated list of CIDR prefixes, failing closed
// on empty elements or malformed CIDRs.
func ParseCIDRList(raw string) ([]*net.IPNet, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	nets := make([]*net.IPNet, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, fmt.Errorf("empty CIDR entry in %q", raw)
		}
		_, n, err := net.ParseCIDR(token)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", token, err)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

// IsAllowedIP reports whether ip may be dialed under the SSRF policy and
// optional explicit allowlist CIDRs. IPv4-mapped IPv6 addresses are normalized
// to IPv4 before checking so they cannot bypass IPv4 rules.
func IsAllowedIP(ip net.IP, allowCIDRs []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	for _, n := range allowCIDRs {
		if n != nil && (n.Contains(ip) || (ip4 != nil && n.Contains(ip4))) {
			return true
		}
	}
	checkIP := ip
	if ip4 != nil {
		checkIP = ip4
	}
	switch {
	case checkIP.IsLoopback(),
		checkIP.IsPrivate(),
		checkIP.IsLinkLocalUnicast(),
		checkIP.IsLinkLocalMulticast(),
		checkIP.IsUnspecified(),
		checkIP.IsMulticast():
		return false
	}
	for _, n := range ssrfDeniedCIDRs {
		if n.Contains(checkIP) {
			return false
		}
	}
	return true
}

func dialControl(allowProvider func() ([]*net.IPNet, error)) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		d := &net.Dialer{
			Timeout: DefaultDialTimeout,
			Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				ip := net.ParseIP(host)
				if ip == nil {
					return fmt.Errorf("%w non-IP address %q", ErrDialAddressRefused, host)
				}
				allowCIDRs, allowErr := allowProvider()
				if allowErr != nil {
					return fmt.Errorf("%w: invalid %s: %v", ErrDialAddressRefused, AllowCIDRsEnv, allowErr)
				}
				if !IsAllowedIP(ip, allowCIDRs) {
					return fmt.Errorf("%w non-public address %s", ErrDialAddressRefused, ip)
				}
				return nil
			},
		}
		return d.DialContext(ctx, network, address)
	}
}

func refuseRedirect(_ *http.Request, _ []*http.Request) error {
	return ErrRedirectRefused
}

func newGuardedHTTPClient(timeout time.Duration, allowProvider func() ([]*net.IPNet, error)) *http.Client {
	handshakeTimeout := DefaultDialTimeout
	if timeout > 0 && timeout < handshakeTimeout {
		handshakeTimeout = timeout
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:         dialControl(allowProvider),
			TLSHandshakeTimeout: handshakeTimeout,
		},
		CheckRedirect: refuseRedirect,
	}
}

// NewSafeHTTPClient returns an http.Client that refuses non-public IPs at dial
// time (except any allowCIDRs) and refuses all HTTP redirects.
func NewSafeHTTPClient(timeout time.Duration, allowCIDRs []*net.IPNet) *http.Client {
	copied := make([]*net.IPNet, len(allowCIDRs))
	copy(copied, allowCIDRs)
	return newGuardedHTTPClient(timeout, func() ([]*net.IPNet, error) {
		return copied, nil
	})
}

// NewSafeHTTPClientFromEnv returns an http.Client whose dial Control dynamically
// consults MESH_SSRF_ALLOW_CIDRS on each dial and refuses all HTTP redirects.
func NewSafeHTTPClientFromEnv(timeout time.Duration) *http.Client {
	return newGuardedHTTPClient(timeout, AllowCIDRsFromEnv)
}
