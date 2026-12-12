// Package magento is the Magento Open Source / Adobe Commerce provider: it
// implements shop.Shop (order lookup) on the store's REST API (Magento 2.4),
// with the keys of an Integration the store owner creates in the Magento
// admin, and reads stock and customers for the owner's own flows.
//
// Importing the package registers it for the "magento" provider:
//
//	import _ "github.com/flowdsl/integrations/magento"
//
// How it keeps the rules:
//
//   - Reads are GET. Every other request goes through send, which knows
//     a fixed list of routes (writeRoutes): cancel or hold an order, save a
//     product's texts or an image's label, save base or special prices, and
//     read prices (Magento's price reads are POSTs that change nothing).
//     Only the write nodes call it, each after the owner's OK (shopops
//     writes.go); no refund, credit, payment, shipment or customer write
//     exists here.
//   - The store's address is checked by egress.StoreURL (HTTPS, a domain
//     name, the standard port, no user name, query or fragment); a pasted
//     REST address (…/rest/V1) is cut back first (ParseStoreURL). Requests
//     go through egress.Client: public addresses only, checked after DNS;
//     no proxy; redirects are not followed, so the signed request never
//     reaches another host.
//   - Requests are signed with the Integration's four keys (OAuth 1.0a,
//     HMAC-SHA256, Authorization header). Integration tokens don't expire;
//     nothing is refreshed. An account with only an access token is sent
//     as a Bearer token, for stores that allow that.
//   - Which order may be shown is shop.Lookup's decision (the buyer check);
//     this package returns orders with their email for it. Addresses, phone
//     numbers and payment details are never decoded.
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
var ErrNotAllowed = errors.New("magento: the integration is not allowed to use this")

// ErrBadAddress is returned by ParseStoreURL and New.
var ErrBadAddress = errors.New("magento: not a usable store address")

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

// WithHTTPClient sets the HTTP client (tests). It replaces egress.Client,
// so use it only with a client that keeps the same rules.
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
	base, err := ParseStoreURL(acct.StoreURL)
	if err != nil {
		return nil, err
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("magento: %w: no access token", connect.ErrNeedsReconnect)
	}
	if (acct.APIKey == "") != (acct.APISecret == "") || acct.APIKey != "" && acct.TokenSecret == "" {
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
		hc = egress.Client(egress.Options{AllowPrivateHosts: o.allowPrivate, Timeout: o.timeout})
	}
	return &Client{acct: acct, base: base, hc: hc, maxRetries: o.maxRetries, maxWait: o.maxWait, now: o.now, nonce: o.nonce}, nil
}

var (
	storeCodeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	restSuffix  = regexp.MustCompile(`(?i)/rest(/[a-z0-9_]+)?(/v1)?/?$`)
)

// ParseStoreURL checks the store address an owner typed (egress.StoreURL:
// https, a domain name, the standard port, no user name, query or
// fragment) after cutting a pasted REST address (…/rest/V1,
// …/rest/default/V1) back to the store's base. Stores without URL
// rewrites keep /index.php in the path.
func ParseStoreURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	if u, err := url.Parse(raw); err == nil && u.RawQuery == "" && u.Fragment == "" {
		u.Path = restSuffix.ReplaceAllString(strings.TrimRight(u.Path, "/"), "")
		u.RawPath = ""
		raw = u.String()
	}
	clean, err := egress.StoreURL(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadAddress, err)
	}
	u, err := url.Parse(clean)
	if err != nil || strings.Contains(u.Path, "/../") || strings.HasSuffix(u.Path, "/..") || len(u.Path) > 200 {
		return nil, fmt.Errorf("%w: the path", ErrBadAddress)
	}
	return u, nil
}

// Error is an error answer from the store.
type Error struct {
	Status   int
	Message  string // the store's message, with its %placeholders filled
	Resource string // for ErrNotAllowed: the ACL resource the store named
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("magento: %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("magento: %d %s", e.Status, http.StatusText(e.Status))
}

// Unwrap maps the answers a host acts on:
//   - a 401 naming a resource is ErrNotAllowed;
//   - any other 401 (wrong, revoked or reset keys) is connect.ErrNeedsReconnect.
//
// A redirect is an *egress.RedirectError.
func (e *Error) Unwrap() error {
	switch {
	case e.Resource != "":
		return ErrNotAllowed
	case e.Status == http.StatusUnauthorized:
		return connect.ErrNeedsReconnect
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
// into out. It is how the client reads; send is the only other way out.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.call(ctx, http.MethodGet, path, q, out)
}

func (c *Client) endpoint(path string) *url.URL { return c.endpointIn(c.acct.StoreCode, path) }

// endpointIn is the address of path in one store view ("" for none).
func (c *Client) endpointIn(storeCode, path string) *url.URL {
	u := *c.base
	prefix := "/rest/V1"
	if storeCode != "" {
		prefix = "/rest/" + storeCode + "/V1"
	}
	u.Path = c.base.Path + prefix + path
	u.RawPath = ""
	return &u
}

func (c *Client) call(ctx context.Context, method, path string, q url.Values, out any) error {
	return c.callIn(ctx, method, c.acct.StoreCode, path, q, out)
}

// getIn reads path in one store view (a code storeCodeRE accepts).
func (c *Client) getIn(ctx context.Context, storeCode, path string, q url.Values, out any) error {
	return c.callIn(ctx, http.MethodGet, storeCode, path, q, out)
}

func (c *Client) callIn(ctx context.Context, method, storeCode, path string, q url.Values, out any) error {
	if method != http.MethodGet {
		return fmt.Errorf("magento: %s refused: reads are GET; writes go through send", method)
	}
	return c.do(ctx, method, c.endpointIn(storeCode, path), q, nil, out)
}

// writeRoutes are the only requests the client sends that are not GET, as
// in magento/magento2 2.4-develop's Sales and Catalog webapi.xml (read
// 2026-12-12). The SKU and id segments are path-escaped by send's callers.
var writeRoutes = []struct {
	method string
	path   *regexp.Regexp
}{
	{http.MethodPost, regexp.MustCompile(`^/orders/[0-9]+/cancel$`)},               // Magento_Sales::cancel
	{http.MethodPost, regexp.MustCompile(`^/orders/[0-9]+/hold$`)},                 // Magento_Sales::hold
	{http.MethodPut, regexp.MustCompile(`^/products/[^/?#]+$`)},                    // Magento_Catalog::products
	{http.MethodPut, regexp.MustCompile(`^/products/[^/?#]+/media/[0-9]+$`)},       // Magento_Catalog::catalog
	{http.MethodPost, regexp.MustCompile(`^/products/base-prices$`)},               // Magento_Catalog::catalog
	{http.MethodPost, regexp.MustCompile(`^/products/special-price$`)},             // Magento_Catalog::catalog
	{http.MethodPost, regexp.MustCompile(`^/products/base-prices-information$`)},   // a read
	{http.MethodPost, regexp.MustCompile(`^/products/special-price-information$`)}, // a read
}

// send sends body as JSON with method to one of writeRoutes, in a store
// view (storeCode; "all" is the values every store view shares). rawPath
// is the escaped path after /V1.
func (c *Client) send(ctx context.Context, method, storeCode, rawPath string, body, out any) error {
	allowed := false
	for _, r := range writeRoutes {
		if r.method == method && r.path.MatchString(rawPath) {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("magento: %s refused: not a route this connector writes to", method)
	}
	path, err := url.PathUnescape(rawPath)
	if err != nil {
		return fmt.Errorf("magento: bad path: %w", err)
	}
	u := c.endpointIn(storeCode, path)
	u.RawPath = c.endpointIn(storeCode, "").EscapedPath() + rawPath
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.do(ctx, method, u, nil, raw, out)
}

func (c *Client) do(ctx context.Context, method string, u *url.URL, q url.Values, body []byte, out any) error {
	u.RawQuery = q.Encode()
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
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
			return fmt.Errorf("magento: %s %s: %w", method, u.Path, err)
		}
		if err := egress.CheckRedirect(resp); err != nil {
			resp.Body.Close()
			return fmt.Errorf("magento: %w", err)
		}
		raw, err := egress.ReadBody(resp, maxBody)
		if err != nil {
			return fmt.Errorf("magento: read response: %w", err)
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
