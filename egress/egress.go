// Package egress keeps a connector's requests on the public internet. A
// connector that calls an address the owner typed (a shop's URL, a mail
// server) dials through Dialer, which checks the address actually dialled,
// after DNS, so a name that resolves (or re-resolves) to a loopback,
// private, link-local, carrier-grade NAT or documentation address is
// refused before a byte is sent. A host's runner can't be pointed at its
// own network, its cloud metadata service or a tailnet this way.
package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// ErrBlockedHost means the address is not on the public internet.
var ErrBlockedHost = errors.New("egress: address is not on the public internet")

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT, tailnets
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can reach private IPv4
	netip.MustParsePrefix("2001:db8::/32"),
}

// Public reports whether ip is a public unicast address.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Guard is a net.Dialer Control function: it runs on the address being
// dialled, after DNS, and refuses any that is not Public.
func Guard(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ErrBlockedHost
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !Public(ip) {
		return ErrBlockedHost
	}
	return nil
}

// Dialer returns a dialer that refuses non-public addresses (unless
// allowPrivate, for tests and self-hosted setups).
func Dialer(allowPrivate bool) *net.Dialer {
	d := &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		d.Control = Guard
	}
	return d
}

// HTTPClient returns an HTTP client for calling an address the owner
// typed:
//   - every connection goes through Dialer, so only public addresses are
//     reached;
//   - no proxy from the environment, so the check applies to the real
//     destination;
//   - TLS 1.2 or later, certificates verified;
//   - redirects are not followed: a redirect could lead the request, and
//     its signed credentials, to another host. The caller sees the 3xx.
func HTTPClient(allowPrivate bool, timeout time.Duration) *http.Client {
	d := Dialer(allowPrivate)
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		},
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
