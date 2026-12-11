// Package magento is the Magento Open Source / Adobe Commerce provider: it
// implements shop.Shop on the store's REST API (Magento 2.4), with the keys
// of an Integration the store owner creates in the Magento admin.
//
// Importing the package registers it for the "magento" provider:
//
//	import _ "github.com/flowdsl/integrations/magento"
//
// How it keeps the rules:
//
//   - Read-only. The client sends GET requests only; call refuses any
//     other method, so no setting, packet or bug can change an order, a
//     refund, stock or a customer through it.
//   - The store's address is checked: HTTPS, a domain name (not an IP
//     address), no user name, query or fragment (ParseBaseURL). Requests go
//     through egress.HTTPClient: public addresses only, checked after DNS;
//     no proxy; redirects are not followed, so the signed request never
//     reaches another host.
//   - Requests are signed with the Integration's four keys (OAuth 1.0a,
//     HMAC-SHA256, Authorization header). Integration tokens don't expire;
//     nothing is refreshed. An account with only an access token is sent
//     as a Bearer token, for stores that allow that.
//   - An order reaches a flow only when its email matches the email of the
//     person who asked (shop.SameEmail). On a mismatch, nothing about the
//     order is returned. Addresses, phone numbers and payment details are
//     never read into a packet.
//   - Errors carry the store's status and its message template, never the
//     keys, the signature or the query string. A 401 for the keys is
//     connect.ErrNeedsReconnect; a 401 for a resource the Integration may
//     not use is ErrNotAllowed, naming the resource.
//   - 429 and 503 are retried after Retry-After, up to a limit.
package magento

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/shop"
)

func init() {
	shop.Register(connect.Magento, func(_ context.Context, a connect.Account) (shop.Shop, error) { return New(a) })
}

// MaxPageSize is the largest page the client asks for. Adobe documents 300
// as the maximum page size when a store turns on its REST input limits
// (developer.adobe.com/commerce/webapi/get-started/api-security, read
// 2026-12-11), so a request never fails on a store that has them on.
const MaxPageSize = 300

// maxBody bounds a response read into memory.
const maxBody = 8 << 20

// ErrNotAllowed means the Integration may not use the resource the request
// needs (the store answered "The consumer isn't authorized to access
// <resource>"). The owner ticks it in the Integration's API tab, or goes
// without that part.
var ErrNotAllowed = fmt.Errorf("magento: %w", connect.ErrNotAllowed)

// ErrBadAddress is returned by ParseBaseURL.
var ErrBadAddress = errors.New("magento: not a usable store address")

// ErrRedirected means the store answered with a redirect, which is not
// followed: the owner enters the address it points to.
var ErrRedirected = errors.New("magento: the store address redirects")

// Client talks to one store as one Integration. It implements shop.Shop.
type Client struct {
	acct       connect.Account
	base       *url.URL
	hc         *http.Client
	maxRetries int
	maxWait    time.Duration
	now        func() time.Time
	nonce      func() string

	storesOnce sync.Once
	stores     map[int]StoreView
}

var _ shop.Shop = (*Client)(nil)

// Option configures a Client.
type Option func(*options)

type options struct {
	hc           *http.Client
	allowPrivate bool
	maxRetries   int
	maxWait      time.Duration
	now          func() time.Time
	nonce        func() string
	timeout      time.Duration
}

// WithHTTPClient sets the HTTP client (tests). It replaces the egress
// guard, so use it only with a client that has its own.
func WithHTTPClient(hc *http.Client) Option { return func(o *options) { o.hc = hc } }

// AllowPrivateHosts lets the client reach loopback and private addresses:
// for tests and for a host that runs next to the store on its own network.
func AllowPrivateHosts() Option { return func(o *options) { o.allowPrivate = true } }

// WithRetry sets how often a throttled request is retried and the longest
// wait the client accepts.
func WithRetry(times int, maxWait time.Duration) Option {
	return func(o *options) { o.maxRetries, o.maxWait = times, maxWait }
}

// WithClock sets the clock and nonce source used for signing (tests).
func WithClock(now func() time.Time, nonce func() string) Option {
	return func(o *options) { o.now, o.nonce = now, nonce }
}

// New returns a client for a resolved magento account.
func New(acct connect.Account, opts ...Option) (*Client, error) {
	if acct.Provider != connect.Magento {
		return nil, fmt.Errorf("magento: account provider is %q, want %q", acct.Provider, connect.Magento)
	}
	base, err := ParseBaseURL(acct.BaseURL)
	if err != nil {
		return nil, err
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("magento: %w: no access token", connect.ErrNeedsReconnect)
	}
	if (acct.ConsumerKey == "") != (acct.ConsumerSecret == "") || acct.ConsumerKey != "" && acct.TokenSecret == "" {
		return nil, fmt.Errorf("magento: %w: the integration's keys are incomplete", connect.ErrNeedsReconnect)
	}
	if acct.StoreCode != "" && !storeCodeRE.MatchString(acct.StoreCode) {
		return nil, fmt.Errorf("%w: store code %q", ErrBadAddress, acct.StoreCode)
	}
	o := options{maxRetries: 3, maxWait: 30 * time.Second, now: time.Now, nonce: randomNonce, timeout: 30 * time.Second}
	for _, opt := range opts {
		opt(&o)
	}
	hc := o.hc
	if hc == nil {
		hc = egress.HTTPClient(o.allowPrivate, o.timeout)
	}
	return &Client{acct: acct, base: base, hc: hc, maxRetries: o.maxRetries, maxWait: o.maxWait, now: o.now, nonce: o.nonce}, nil
}

var (
	hostRE      = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	pathRE      = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*$`)
	storeCodeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	restSuffix  = regexp.MustCompile(`(?i)/rest(/[a-z0-9_]+)?(/v1)?/?$`)
)

// ParseBaseURL checks the store address an owner typed and returns it
// without a trailing slash: https, a domain name (not an IP address, not
// localhost), no user name, query or fragment, and a plain path. A pasted
// REST address (…/rest/V1, …/rest/default/V1) is cut back to the store's
// base. Stores without URL rewrites keep /index.php in the path.
func ParseBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("%w: empty", ErrBadAddress)
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadAddress, err)
	}
	switch {
	case !strings.EqualFold(u.Scheme, "https"):
		return nil, fmt.Errorf("%w: the address must start with https://", ErrBadAddress)
	case u.User != nil:
		return nil, fmt.Errorf("%w: no user name or password in the address", ErrBadAddress)
	case u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return nil, fmt.Errorf("%w: no ? or # part in the address", ErrBadAddress)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if net.ParseIP(host) != nil {
		return nil, fmt.Errorf("%w: use the store's domain name, not an IP address", ErrBadAddress)
	}
	if !hostRE.MatchString(host) || len(host) > 253 || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, fmt.Errorf("%w: %q is not a domain name", ErrBadAddress, host)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%w: port %q", ErrBadAddress, p)
		}
		if n != 443 {
			host = net.JoinHostPort(host, p)
		}
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	path = restSuffix.ReplaceAllString(path, "")
	if !pathRE.MatchString(path) || len(path) > 200 || strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") {
		return nil, fmt.Errorf("%w: the path %q", ErrBadAddress, path)
	}
	return &url.URL{Scheme: "https", Host: host, Path: path}, nil
}

// Error is an error answer from the store.
type Error struct {
	Status   int
	Message  string // the store's message, with its %placeholders filled
	Resource string // for ErrNotAllowed: the ACL resource the store named
	Location string // for ErrRedirected: where it pointed (scheme, host and path only)
}

func (e *Error) Error() string {
	switch {
	case e.Location != "":
		return fmt.Sprintf("magento: %d: the store redirects to %s", e.Status, e.Location)
	case e.Message != "":
		return fmt.Sprintf("magento: %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("magento: %d %s", e.Status, http.StatusText(e.Status))
}

// Unwrap maps the answers a host acts on:
//   - a 401 naming a resource is ErrNotAllowed;
//   - any other 401 (wrong, revoked or reset keys) is connect.ErrNeedsReconnect;
//   - a 3xx is ErrRedirected.
func (e *Error) Unwrap() error {
	switch {
	case e.Resource != "":
		return ErrNotAllowed
	case e.Status == http.StatusUnauthorized:
		return connect.ErrNeedsReconnect
	case e.Status >= 300 && e.Status < 400:
		return ErrRedirected
	}
	return nil
}

// RateLimited reports whether the store throttled the request.
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// Temporary reports whether retrying later may succeed.
func (e *Error) Temporary() bool { return e.RateLimited() || e.Status >= 500 }

// NotFound reports a 404: an unknown id, or a route the store doesn't have
// (a module that is off or absent).
func (e *Error) NotFound() bool { return e.Status == http.StatusNotFound }

// get calls GET <base>/rest[/<store>]/V1<path>?<q> and decodes the answer
// into out. It is the only way the client reaches the store.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.call(ctx, http.MethodGet, path, q, out)
}

func (c *Client) endpoint(path string) *url.URL {
	u := *c.base
	prefix := "/rest/V1"
	if c.acct.StoreCode != "" {
		prefix = "/rest/" + c.acct.StoreCode + "/V1"
	}
	u.Path = c.base.Path + prefix + path
	u.RawPath = ""
	return &u
}

func (c *Client) call(ctx context.Context, method, path string, q url.Values, out any) error {
	if method != http.MethodGet {
		return fmt.Errorf("magento: %s refused: this connector only reads", method)
	}
	u := c.endpoint(path)
	u.RawQuery = q.Encode()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", c.authorization(method, u))
		resp, err := c.hc.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err // drop the URL: it carries the query
			}
			if errors.Is(err, egress.ErrBlockedHost) {
				return fmt.Errorf("magento: %s: %w", u.Host, egress.ErrBlockedHost)
			}
			return fmt.Errorf("magento: GET %s: %w", u.Path, err)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("magento: read response: %w", err)
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return &Error{Status: resp.StatusCode, Location: safeLocation(u, resp.Header.Get("Location"))}
		}
		if resp.StatusCode >= 400 {
			me := apiError(resp.StatusCode, raw)
			if me.RateLimited() || resp.StatusCode == http.StatusServiceUnavailable {
				if wait, ok := c.retryAfter(resp.Header.Get("Retry-After"), attempt); ok {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(wait):
						continue
					}
				}
			}
			return me
		}
		if out != nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(out); err != nil {
				return fmt.Errorf("magento: decode %s: %w (is this a Magento 2 store?)", u.Path, err)
			}
		}
		return nil
	}
}

func (c *Client) retryAfter(h string, attempt int) (time.Duration, bool) {
	if attempt >= c.maxRetries {
		return 0, false
	}
	wait := time.Duration(1<<attempt) * time.Second
	if s, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && s >= 0 {
		wait = time.Duration(s) * time.Second
	}
	if wait > c.maxWait {
		return 0, false
	}
	return wait, true
}

// safeLocation keeps scheme, host and path of a redirect target.
func safeLocation(from *url.URL, loc string) string {
	l, err := from.Parse(loc)
	if err != nil || loc == "" {
		return "another address"
	}
	return (&url.URL{Scheme: l.Scheme, Host: l.Host, Path: l.Path}).String()
}

// apiError reads Magento's error body: {"message": "... %resources ...",
// "parameters": {"resources": "Magento_Sales::actions_view"}} (parameters
// is an object or a list).
func apiError(status int, raw []byte) *Error {
	var body struct {
		Message    string          `json:"message"`
		Parameters json.RawMessage `json:"parameters"`
	}
	_ = json.Unmarshal(raw, &body)
	e := &Error{Status: status}
	msg := body.Message
	var named map[string]any
	var listed []any
	switch {
	case json.Unmarshal(body.Parameters, &named) == nil:
		for k, v := range named {
			msg = strings.ReplaceAll(msg, "%"+k, fmt.Sprint(v))
		}
		if r, ok := named["resources"]; ok {
			e.Resource = fmt.Sprint(r)
		}
	case json.Unmarshal(body.Parameters, &listed) == nil:
		for i, v := range listed {
			msg = strings.ReplaceAll(msg, "%"+strconv.Itoa(i+1), fmt.Sprint(v))
		}
	}
	if status == http.StatusUnauthorized && e.Resource == "" && strings.Contains(body.Message, "authorized to access") {
		e.Resource = "unknown"
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	e.Message = msg
	return e
}
