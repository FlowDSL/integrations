// Package egress is the HTTP client for addresses an account owner typed,
// such as a shop's address. A host runs flows for many owners on its own
// network, so an address must not let one owner reach the host's private
// services (server-side request forgery). The client:
//
//   - speaks HTTPS only;
//   - checks the address it actually connects to, after DNS, and refuses
//     loopback, private, link-local, carrier-grade NAT and documentation
//     ranges, so a name that resolves (or re-resolves) to one is refused;
//   - follows no redirects, so a public address can't hand the request on
//     to a private one or to another host with the credentials;
//   - ignores proxy settings from the environment;
//   - caps the time per request and, with ReadBody, the size of an answer.
//
// AllowPrivateHosts turns the address check off, for tests and self-hosted
// setups; a public deployment never sets it.
//
// Guard (guard.go) is the client for requests a person or a flow shapes,
// such as a call to the owner's own API: the same address rule (Public),
// plus a few redirects that are each checked again, an optional host
// allowlist, credential headers removed when a redirect leaves the origin,
// and error codes a run can act on.
package egress

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlockedHost means the address resolves to one the client won't connect
// to (see Options.AllowPrivateHosts).
var ErrBlockedHost = errors.New("egress: the address is not a public internet address")

// ErrNotHTTPS means a request was not over HTTPS.
var ErrNotHTTPS = errors.New("egress: only https:// addresses are allowed")

// ErrTooLarge means an answer was larger than the limit given to ReadBody.
var ErrTooLarge = errors.New("egress: the answer is too large")

// RedirectError means the server answered with a redirect, which is not
// followed. Location is where it pointed, for telling the owner which
// address to use instead.
type RedirectError struct {
	Status   int
	Location string
}

func (e *RedirectError) Error() string {
	return fmt.Sprintf("egress: the server redirected (%d) to %s; redirects are not followed", e.Status, e.Location)
}

// Options configures Client.
type Options struct {
	// Timeout caps one request, including reading the answer. Default 20s.
	Timeout time.Duration
	// AllowPrivateHosts lets the client connect to any address. Tests and
	// self-hosted setups only.
	AllowPrivateHosts bool
	// RootCAs replaces the system's trusted certificates (tests).
	RootCAs *x509.CertPool
}

// Client returns an HTTP client that keeps the rules above.
func Client(o Options) *http.Client {
	if o.Timeout <= 0 {
		o.Timeout = 20 * time.Second
	}
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !o.AllowPrivateHosts {
		d.Control = guard
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: o.RootCAs},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: o.Timeout,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Timeout:   o.Timeout,
		Transport: httpsOnly{tr},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type httpsOnly struct{ next http.RoundTripper }

func (t httpsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL == nil || r.URL.Scheme != "https" {
		return nil, ErrNotHTTPS
	}
	return t.next.RoundTrip(r)
}

// CheckRedirect turns a 3xx answer into a *RedirectError (the client does
// not follow it). Call it on every response before reading it.
func CheckRedirect(resp *http.Response) error {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		if u, err := url.Parse(loc); err == nil {
			// Never echo a query string: it may hold credentials.
			u.RawQuery, u.Fragment, u.User = "", "", nil
			loc = u.String()
		}
		return &RedirectError{Status: resp.StatusCode, Location: loc}
	}
	return nil
}

// ReadBody reads at most max bytes of the answer and closes it. A longer
// answer is ErrTooLarge.
func ReadBody(resp *http.Response, max int64) ([]byte, error) {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, ErrTooLarge
	}
	return b, nil
}

// StoreURL checks an address an owner typed for a service at their own
// domain: https only, a DNS name (no IP address), the default port, no user
// name, query or fragment. It returns the address without a trailing slash.
// It does not resolve the name: the client checks the address it connects to.
func StoreURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("not a web address: %q", raw)
	}
	if u.Scheme != "https" {
		return "", ErrNotHTTPS
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the address must not have a user name, ? or #")
	}
	if p := u.Port(); p != "" && p != "443" {
		return "", errors.New("the address must use the standard HTTPS port")
	}
	host := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(host); err == nil {
		return "", errors.New("use the shop's name (example.com), not an IP address")
	}
	if !hostname(host) {
		return "", fmt.Errorf("not a host name: %q", host)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return "", ErrBlockedHost
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return "https://" + host + path, nil
}

func hostname(h string) bool {
	if len(h) == 0 || len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// guard runs after DNS resolution, on the address actually dialled.
func guard(_, address string, _ syscall.RawConn) error {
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

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT, tailnets
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("192.88.99.0/24"), // 6to4 relay anycast
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 can reach private IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("100::/64"),       // discard-only
	netip.MustParsePrefix("2001::/23"),      // IETF protocol assignments (Teredo, ORCHIDv2…)
	netip.MustParsePrefix("2001:db8::/32"),  // documentation
	netip.MustParsePrefix("2002::/16"),      // 6to4 can reach private IPv4
	netip.MustParsePrefix("fec0::/10"),      // site-local (deprecated)
}

// Client and Guard both use these ranges, so a shop and an API call are held
// to the same rules (UseCoded/coded ADR-028 §3.3).

// Public reports whether ip is a public unicast address.
func Public(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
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

// Dialer returns a dialer for a TCP service at an address an owner typed,
// such as an SFTP server: the same address rule as Client, checked on the
// address actually dialled after DNS, so a name that resolves to a private,
// loopback or metadata address is refused (ErrBlockedHost) and DNS
// rebinding can't reach one. It ignores proxy settings. allowPrivate turns
// the check off: tests and self-hosted setups only.
func Dialer(timeout time.Duration, allowPrivate bool) *net.Dialer {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		d.Control = guard
	}
	return d
}

// ServerHost checks a server's host name or IP address an owner typed (an
// SFTP server, say) before anything is dialled: a DNS name, or an IP
// address that is public. Names that only mean something on a local
// network (localhost, *.localhost, *.local, *.internal) are ErrBlockedHost.
// It returns the host in lower case. It does not resolve the name: Dialer
// checks the address it connects to.
func ServerHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if a.Zone() != "" || !Public(a) {
			return "", ErrBlockedHost
		}
		return a.String(), nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return "", ErrBlockedHost
	}
	if !hostname(host) {
		return "", fmt.Errorf("not a host name: %q", raw)
	}
	return host, nil
}
