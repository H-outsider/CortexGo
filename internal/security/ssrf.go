package security

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// ErrBlockedAddress is returned when an outbound request targets a scheme or
// network address that is not allowed for server-side fetches.
var ErrBlockedAddress = errors.New("security: destination address is blocked")

// blockedPrefixes lists special-purpose ranges that net.IP's helper methods do
// not cover (RFC 6890 and the IANA special-purpose registries).
var blockedPrefixes = func() []netip.Prefix {
	raw := []string{
		"0.0.0.0/8",       // "this" network
		"100.64.0.0/10",   // carrier-grade NAT; includes Alibaba metadata 100.100.100.200
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"240.0.0.0/4",     // reserved, includes broadcast
		"100::/64",        // discard-only
		"2001:db8::/32",   // documentation
	}
	prefixes := make([]netip.Prefix, 0, len(raw))
	for _, r := range raw {
		prefixes = append(prefixes, netip.MustParsePrefix(r))
	}
	return prefixes
}()

var (
	nat64Prefix  = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local   = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour    = netip.MustParsePrefix("2002::/16")
	teredoPrefix = netip.MustParsePrefix("2001::/32")
	ipv4Compat   = netip.MustParsePrefix("::/96")
)

// IsBlockedIP reports whether ip must not be reached by server-side requests:
// loopback, private, link-local (including cloud metadata), unspecified,
// multicast, CGNAT, reserved ranges, and IPv6 forms that embed such an IPv4
// address (IPv4-mapped, IPv4-compatible, NAT64, 6to4).
func IsBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isBlockedAddr(addr)
}

func isBlockedAddr(addr netip.Addr) bool {
	addr = addr.WithZone("")
	if addr.Is4In6() {
		return isBlockedAddr(addr.Unmap())
	}
	if addr.Is6() && ipv4Compat.Contains(addr) {
		// Deprecated IPv4-compatible addresses (and ::, ::1) have no
		// legitimate public use.
		return true
	}
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	if addr.Is6() {
		b := addr.As16()
		switch {
		case nat64Prefix.Contains(addr):
			return isBlockedAddr(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
		case nat64Local.Contains(addr), teredoPrefix.Contains(addr):
			// Local-use NAT64 and Teredo can tunnel to arbitrary IPv4 hosts.
			return true
		case sixToFour.Contains(addr):
			return isBlockedAddr(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
		}
	}
	return false
}

// ValidateRemoteURL performs a parse-time check of a user-supplied URL. It
// cannot prevent DNS rebinding on its own: callers that subsequently fetch the
// URL should use NewSafeHTTPClient, which re-checks the address at dial time.
func ValidateRemoteURL(raw string) error {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "https" {
		return fmt.Errorf("security: only https URLs are allowed")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("security: URL host is required")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if IsBlockedIP(ip) {
			return fmt.Errorf("security: private network URL is blocked")
		}
	}
	return nil
}

// SafeHTTPClientConfig configures NewSafeHTTPClient.
type SafeHTTPClientConfig struct {
	// AllowHTTP permits plain http URLs. HTTPS is always allowed.
	AllowHTTP bool
	// Timeout bounds the whole request. Zero selects 30 seconds.
	Timeout time.Duration
	// MaxRedirects bounds redirect chains. Zero selects 5.
	MaxRedirects int
}

// NewSafeHTTPClient returns a client for fetching untrusted URLs. Every
// connection is checked after DNS resolution, immediately before connect, so
// DNS rebinding and redirects to internal addresses are rejected. Proxies from
// the environment are disabled because they would bypass the address check.
func NewSafeHTTPClient(config SafeHTTPClientConfig) *http.Client {
	if config.Timeout <= 0 {
		config.Timeout = 30 * time.Second
	}
	if config.MaxRedirects <= 0 {
		config.MaxRedirects = 5
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: safeDialControl}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: config.Timeout,
	}
	checkScheme := func(u *url.URL) error {
		if u.Scheme == "https" || (config.AllowHTTP && u.Scheme == "http") {
			return nil
		}
		return fmt.Errorf("%w: scheme %q is not allowed", ErrBlockedAddress, u.Scheme)
	}
	return &http.Client{
		Timeout:   config.Timeout,
		Transport: schemeCheckingTransport{next: transport, check: checkScheme},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= config.MaxRedirects {
				return fmt.Errorf("security: stopped after %d redirects", len(via))
			}
			return checkScheme(req.URL)
		},
	}
}

type schemeCheckingTransport struct {
	next  http.RoundTripper
	check func(*url.URL) error
}

func (t schemeCheckingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(req)
}

// safeDialControl runs after name resolution with the concrete address being
// connected to, which is what makes it immune to DNS rebinding.
func safeDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBlockedAddress, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || isBlockedAddr(addr) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, host)
	}
	return nil
}

// SafeDialContext dials like net.Dialer.DialContext but refuses blocked
// destination addresses after DNS resolution.
func SafeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: safeDialControl}
	return dialer.DialContext(ctx, network, address)
}
