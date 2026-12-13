package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Guard bounds (the limits of coded ADR-028 §3.2, §3.3, §5).
const (
	DefaultTimeout      = 10 * time.Second
	MaxTimeout          = 30 * time.Second
	DefaultMaxBytes     = 256 << 10
	MaxBytes            = 1 << 20
	MaxRedirects        = 3
	MaxAllowHosts       = 20
	dialTimeout         = 5 * time.Second
	tlsHandshakeTimeout = 5 * time.Second
)

// Error codes. Retriable reports which ones a run may try again.
const (
	CodeInvalidURL       = "invalid_url"
	CodeInsecureScheme   = "insecure_scheme"
	CodeBlockedAddress   = "blocked_address"
	CodeHostNotAllowed   = "host_not_allowed"
	CodeTooManyRedirects = "too_many_redirects"
	CodeResponseTooLarge = "response_too_large"
	CodeResponseNotText  = "response_not_text"
	CodeDNS              = "dns_failed"
	CodeTimeout          = "timeout"
	CodeConnect          = "connect_failed"
)

// Error is a refusal or failure of the guard, with a stable code. Detail
// names hosts and addresses, never a header value or a body.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return "egress: " + e.Code + ": " + e.Detail }

func fail(code, format string, a ...any) error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, a...)}
}

// CodeOf returns the guard's code for err, or "" when err is not the guard's.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Retriable reports whether a failed call may be tried again: a lookup,
// connect or timeout failure. A refusal by the rules never is.
func Retriable(err error) bool {
	switch CodeOf(err) {
	case CodeDNS, CodeTimeout, CodeConnect:
		return true
	}
	return false
}

// Policy is what one call may do.
type Policy struct {
	// AllowHTTP permits http:// URLs. Only for unit tests and local stacks;
	// the runner never sets it in production.
	AllowHTTP bool
	// AllowHosts, when not empty, is the installation's allowlist: the host
	// of the request and of every redirect must match one entry (exact, or
	// "*.example.com" for any subdomain) or be in AlsoAllow.
	AllowHosts []string
	// AlsoAllow are hosts allowed whatever AllowHosts says: the bound API
	// connection's own host.
	AlsoAllow []string
	// Timeout bounds the whole call, redirects and body included
	// (DefaultTimeout when 0, at most MaxTimeout).
	Timeout time.Duration
	// MaxBytes caps the response body (DefaultMaxBytes when 0, at most
	// MaxBytes).
	MaxBytes int64
	// CredentialOrigin and CredentialHeaders: on a redirect that leaves this
	// origin (scheme://host:port), these headers are removed.
	CredentialOrigin  string
	CredentialHeaders []string
}

func (p Policy) timeout() time.Duration {
	switch {
	case p.Timeout <= 0:
		return DefaultTimeout
	case p.Timeout > MaxTimeout:
		return MaxTimeout
	}
	return p.Timeout
}

func (p Policy) maxBytes() int64 {
	switch {
	case p.MaxBytes <= 0:
		return DefaultMaxBytes
	case p.MaxBytes > MaxBytes:
		return MaxBytes
	}
	return p.MaxBytes
}

// Resolver looks host names up. net.DefaultResolver is one.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Guard is the client for requests whose address and shape a person or a
// flow chose, such as coded's API call step (UseCoded/coded ADR-028 §3.3).
// Where Client follows no redirects, Guard follows a few and checks each one:
//
//   - every resolved address must be Public, and the connection is made to
//     the address that was checked (no second lookup, so DNS rebinding can't
//     reach a private address);
//   - HTTPS only, unless Policy.AllowHTTP (tests and local stacks);
//   - an optional host allowlist, applied to the request and every redirect;
//   - credential headers are removed on a redirect to another origin;
//   - timeouts and an answer size cap; answers are JSON or UTF-8 text.
//
// Errors carry a stable code (Error.Code); Retriable says which may be tried
// again.
//
// The zero value uses the system resolver and a plain dialer.
type Guard struct {
	Resolver Resolver
	// Dial connects to an address the guard checked ("ip:port"). Tests point
	// it at a local server; nil is a net.Dialer with a 5 s timeout.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// TLS is the client TLS config (tests trust their own server with it).
	TLS *tls.Config
}

func (g *Guard) resolver() Resolver {
	if g.Resolver != nil {
		return g.Resolver
	}
	return net.DefaultResolver
}

func (g *Guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if g.Dial != nil {
		return g.Dial(ctx, network, addr)
	}
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, network, addr)
}

// Blocked reports whether a may not be reached: not Public.
// IPv4-mapped IPv6 addresses are unmapped first, so ::ffff:127.0.0.1 is
// 127.0.0.1; a zoned address is link-local, so blocked.
func Blocked(a netip.Addr) bool {
	return !Public(a)
}

// blockedName: names refused before any lookup.
func blockedName(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "localhost" || h == "" {
		return true
	}
	for _, suf := range []string{".localhost", ".internal", ".local"} {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return !strings.Contains(h, ".") // a bare name resolves through the search domain
}

// HostAllowed reports whether host matches one allowlist entry: exact, or
// "*.example.com" for any subdomain of example.com (not example.com itself).
func HostAllowed(host string, list []string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	for _, e := range list {
		e = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(e)), ".")
		if strings.HasPrefix(e, "*.") {
			if strings.HasSuffix(h, e[1:]) && len(h) > len(e)-1 {
				return true
			}
			continue
		}
		if h == e {
			return true
		}
	}
	return false
}

// ValidAllowHost checks one allowlist entry as a person typed it.
func ValidAllowHost(e string) bool {
	e = strings.ToLower(strings.TrimSpace(e))
	e = strings.TrimPrefix(e, "*.")
	if len(e) == 0 || len(e) > 253 || !strings.Contains(e, ".") {
		return false
	}
	for _, label := range strings.Split(e, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// CheckURL applies the rules that need no lookup: the scheme, a parseable
// host, no user info, blocked names and IP literals, and the allowlist.
func CheckURL(u *url.URL, p Policy) error {
	if u == nil {
		return fail(CodeInvalidURL, "no URL")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fail(CodeInsecureScheme, "only https:// URLs are allowed")
	}
	if u.Host == "" {
		return fail(CodeInvalidURL, "the URL has no host")
	}
	if u.User != nil {
		return fail(CodeInvalidURL, "user info in the URL is not allowed")
	}
	host := u.Hostname()
	if a, err := netip.ParseAddr(host); err == nil {
		if Blocked(a) {
			return fail(CodeBlockedAddress, "%s is a private, loopback, link-local or metadata address", host)
		}
	} else if blockedName(host) {
		return fail(CodeBlockedAddress, "%s is a local or internal name", host)
	}
	// The address first: a redirect to http://169.254.169.254 is refused
	// as a metadata address, the more telling reason.
	if u.Scheme == "http" && !p.AllowHTTP {
		return fail(CodeInsecureScheme, "only https:// URLs are allowed")
	}
	if len(p.AllowHosts) > 0 && !HostAllowed(host, p.AllowHosts) && !HostAllowed(host, p.AlsoAllow) {
		return fail(CodeHostNotAllowed, "%s is not on this installation's list of allowed hosts", host)
	}
	return nil
}

// addresses resolves host and checks every address: one blocked address
// refuses the host (a name that answers with a public and a private address
// is a rebinding attempt or a misconfiguration; neither is called).
func (g *Guard) addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		if Blocked(a) {
			return nil, fail(CodeBlockedAddress, "%s is a private, loopback, link-local or metadata address", host)
		}
		return []netip.Addr{a}, nil
	}
	if blockedName(host) {
		return nil, fail(CodeBlockedAddress, "%s is a local or internal name", host)
	}
	addrs, err := g.resolver().LookupNetIP(ctx, "ip", host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fail(CodeTimeout, "looking up %s took too long", host)
		}
		return nil, fail(CodeDNS, "%s could not be looked up", host)
	}
	if len(addrs) == 0 {
		return nil, fail(CodeDNS, "%s has no address", host)
	}
	for _, a := range addrs {
		if Blocked(a) {
			return nil, fail(CodeBlockedAddress, "%s resolves to %s, a private, loopback, link-local or metadata address", host, a.Unmap())
		}
	}
	return addrs, nil
}

// Check is the connect-time check of a URL: the rules of CheckURL and a
// lookup whose every address is public. It makes no request.
func (g *Guard) Check(ctx context.Context, raw string, p Policy) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fail(CodeInvalidURL, "the URL can't be read")
	}
	if err := CheckURL(u, p); err != nil {
		return err
	}
	_, err = g.addresses(ctx, u.Hostname())
	return err
}

// dialChecked resolves, checks and dials the checked address. The transport
// does TLS itself with the URL's host name, so certificates are checked
// against the name, not the address.
func (g *Guard) dialChecked(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fail(CodeInvalidURL, "bad address")
	}
	addrs, err := g.addresses(ctx, host)
	if err != nil {
		return nil, err
	}
	var last error
	for _, a := range addrs {
		c, err := g.dial(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	if ctx.Err() != nil {
		return nil, fail(CodeTimeout, "connecting to %s took too long", host)
	}
	var ne net.Error
	if errors.As(last, &ne) && ne.Timeout() {
		return nil, fail(CodeTimeout, "connecting to %s took too long", host)
	}
	return nil, fail(CodeConnect, "could not connect to %s", host)
}

// Response is what a guarded call returns.
type Response struct {
	Status      int
	ContentType string
	// Body is the parsed JSON value when the response is JSON, the text when
	// it is UTF-8 text, nil when it is empty.
	Body any
}

func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// Origin returns scheme://host:port of a URL, for Policy.CredentialOrigin.
func Origin(u *url.URL) string { return origin(u) }

// Do sends req under p and reads the response.
func (g *Guard) Do(ctx context.Context, req *http.Request, p Policy) (Response, error) {
	if err := CheckURL(req.URL, p); err != nil {
		return Response{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	tr := &http.Transport{
		Proxy:                  nil, // never the environment's proxy
		DialContext:            g.dialChecked,
		TLSClientConfig:        g.TLS,
		TLSHandshakeTimeout:    tlsHandshakeTimeout,
		ResponseHeaderTimeout:  p.timeout(),
		MaxResponseHeaderBytes: 64 << 10,
		ForceAttemptHTTP2:      true,
		DisableKeepAlives:      true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return fail(CodeTooManyRedirects, "more than %d redirects", MaxRedirects)
			}
			if err := CheckURL(next.URL, p); err != nil {
				return err
			}
			if p.CredentialOrigin != "" && origin(next.URL) != p.CredentialOrigin {
				for _, h := range p.CredentialHeaders {
					next.Header.Del(h)
				}
			}
			return nil
		},
	}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		var ge *Error
		if errors.As(err, &ge) {
			return Response{}, ge
		}
		if ctx.Err() != nil {
			return Response{}, fail(CodeTimeout, "the call to %s took longer than %s", req.URL.Hostname(), p.timeout())
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return Response{}, fail(CodeTimeout, "the call to %s took longer than %s", req.URL.Hostname(), p.timeout())
		}
		return Response{}, fail(CodeConnect, "the call to %s failed", req.URL.Hostname())
	}
	defer resp.Body.Close()
	max := p.maxBytes()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, fail(CodeTimeout, "reading the answer of %s took longer than %s", req.URL.Hostname(), p.timeout())
		}
		return Response{}, fail(CodeConnect, "reading the answer of %s failed", req.URL.Hostname())
	}
	if int64(len(raw)) > max {
		return Response{}, fail(CodeResponseTooLarge, "the answer of %s is larger than %d bytes", req.URL.Hostname(), max)
	}
	out := Response{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type")}
	out.Body, err = decode(out.ContentType, raw)
	return out, err
}

// decode reads a body: JSON when the content type says so (or the body looks
// like JSON with no content type), UTF-8 text otherwise.
func decode(contentType string, raw []byte) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	mt, _, _ := mime.ParseMediaType(contentType)
	isJSON := mt == "application/json" || strings.HasSuffix(mt, "+json")
	if isJSON || mt == "" {
		var v any
		if err := jsonUnmarshal(raw, &v); err == nil {
			return v, nil
		} else if isJSON {
			return nil, fail(CodeResponseNotText, "the answer says it is JSON but is not")
		}
	}
	if !utf8.Valid(raw) {
		return nil, fail(CodeResponseNotText, "the answer is not JSON or UTF-8 text")
	}
	return string(raw), nil
}

// jsonUnmarshal parses JSON keeping numbers exact (json.Number), so an
// order id like 9007199254740993 is not rounded on its way through a run.
func jsonUnmarshal(raw []byte, v *any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// ReservedHeader reports whether a header may not be set by a flow or used
// as an API key header: the request's own framing and identity headers.
func ReservedHeader(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "authorization", "cookie", "cookie2", "host", "forwarded", "content-length", "transfer-encoding",
		"connection", "upgrade", "te", "trailer", "keep-alive", "idempotency-key", "content-type", "accept-encoding":
		return true
	}
	return strings.HasPrefix(n, "proxy-") || strings.HasPrefix(n, "x-forwarded-") || strings.HasPrefix(n, "sec-")
}
