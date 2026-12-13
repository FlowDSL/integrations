// Package stripe reads a Stripe account, read-only, and registers as the
// "stripe" billing provider (package billing).
//
// Access is a restricted API key (rk_live_… or rk_test_…) the account owner
// makes in their own Stripe Dashboard, with Read on exactly the resources
// the nodes read (Permissions below) and None on everything else. The key is
// sent as a Bearer token, over HTTPS, to api.stripe.com only, never in a
// query string and never with a Stripe-Account header.
//
// What a key may do: Stripe gives a key no way to read its own permissions
// (docs.stripe.com/keys/restricted-api-keys, read 2026-12-13). So:
//
//   - New refuses a secret key (sk_…), which can do everything, and a
//     publishable key (pk_…), which reads nothing. Only rk_ keys are used.
//   - Check (check.go) proves the reads work with one GET per resource, and
//     asks Stripe to change objects that do not exist (WriteProbes): a key
//     without Write gets 403, a key with Write gets 404. Anything but 403 is
//     refused, so a key whose permissions can't be told apart is refused
//     too. A host calls Check before it saves the key and again from time
//     to time; the nodes don't.
//   - Every read is a GET. The only other requests are Check's probes, with
//     an empty body, on ids that can't exist.
//
// Fields: Stripe objects come whole (the API has no field selection), so
// the client decodes only the fields in this package's types and drops the
// rest before anything leaves the package: no card or bank details (Stripe
// never returns full numbers, and the connector asks for no more), billing
// details, addresses, phone numbers, metadata, descriptions, receipt links
// or dispute evidence.
//
// Requests go through egress.Client: HTTPS only, no redirects, no proxy
// from the environment, a cap on time and size.
package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
)

// Provider is the account provider name.
const Provider = connect.Stripe

// APIVersion pins the shape of Stripe's answers (Stripe-Version header). It
// is the version docs.stripe.com/api/versioning named current on
// 2026-12-13; the fields read here have the same shape in every version
// since 2022.
const APIVersion = "2026-11-18.endive"

const (
	apiBase = "https://api.stripe.com"
	maxBody = 8 << 20 // a page of 100 invoices is far smaller
	// pageSize is Stripe's largest list page.
	pageSize = 100
)

func init() {
	billing.Register(Provider, func(_ context.Context, a connect.Account) (billing.Reader, error) {
		return New(a)
	})
}

// Key errors: New refuses these keys before any request.
var (
	ErrSecretKey      = fmt.Errorf("stripe: a secret key (sk_) can change everything in the account; make a restricted key with Read only: %w", connect.ErrNeedsReconnect)
	ErrPublishableKey = fmt.Errorf("stripe: a publishable key (pk_) can't read the account; make a restricted key with Read only: %w", connect.ErrNeedsReconnect)
	ErrNotAKey        = fmt.Errorf("stripe: this is not a Stripe restricted key (rk_live_ or rk_test_): %w", connect.ErrNeedsReconnect)
	// ErrModeMismatch means Stripe answered with objects of the other mode
	// than the key's prefix says. It should never happen; the data is not
	// used.
	ErrModeMismatch = errors.New("stripe: the answer's mode does not match the key's")
)

// KeyMode reads a key's prefix: livemode true for rk_live_, false for
// rk_test_ (test mode and sandboxes). Any other key is refused.
func KeyMode(key string) (livemode bool, err error) {
	switch {
	case strings.HasPrefix(key, "rk_live_") && len(key) > len("rk_live_"):
		return true, nil
	case strings.HasPrefix(key, "rk_test_") && len(key) > len("rk_test_"):
		return false, nil
	case strings.HasPrefix(key, "sk_"):
		return false, ErrSecretKey
	case strings.HasPrefix(key, "pk_"):
		return false, ErrPublishableKey
	}
	return false, ErrNotAKey
}

// Client is one Stripe account, read through one restricted key.
type Client struct {
	key      string
	livemode bool
	base     string
	http     *http.Client
}

// Option changes a Client.
type Option func(*Client)

// WithHTTPClient replaces the egress client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for a resolved stripe billing-account: the
// restricted key is AccessToken.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != Provider {
		return nil, fmt.Errorf("stripe: account provider is %q", a.Provider)
	}
	key := strings.TrimSpace(a.AccessToken)
	if key == "" {
		return nil, fmt.Errorf("stripe: %w: the restricted key is missing", connect.ErrNeedsReconnect)
	}
	live, err := KeyMode(key)
	if err != nil {
		return nil, err
	}
	c := &Client{key: key, livemode: live, base: apiBase, http: egress.Client(egress.Options{})}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Livemode reports whether the key is a live one.
func (c *Client) Livemode() bool { return c.livemode }

// Error is a failed request. It never holds the key, the query string or
// Stripe's message (which can quote part of the key).
type Error struct {
	Status int
	Type   string // Stripe's error type, e.g. invalid_request_error
	Code   string // Stripe's error code, e.g. resource_missing
	// Reason is Stripe-Rate-Limited-Reason on a 429, e.g. global-rate.
	Reason string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("stripe: HTTP %d", e.Status)
	if e.Type != "" || e.Code != "" {
		s += fmt.Sprintf(" (%s)", strings.Trim(e.Type+" "+e.Code, " "))
	}
	if e.Reason != "" {
		s += " rate limited: " + e.Reason
	}
	return s
}

// Temporary: Stripe failed; try later.
func (e *Error) Temporary() bool { return e.Status >= 500 || e.Status == http.StatusRequestTimeout }

// RateLimited: Stripe is throttling (429). Stripe documents no Retry-After;
// the node's retry policy backs off.
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// MissingReadError means the key may not read a resource the node needs:
// the owner gives the key Read on it.
type MissingReadError struct{ Permission string }

func (e *MissingReadError) Error() string {
	return fmt.Sprintf("stripe: the key may not read %s; give it Read on %s in the Stripe Dashboard", e.Permission, PermissionTitle(e.Permission))
}

func (e *MissingReadError) Unwrap() error { return connect.ErrNeedsReconnect }

type stripeError struct {
	Error struct {
		Type string `json:"type"`
		Code string `json:"code"`
	} `json:"error"`
}

// get reads one resource or list. perm names the permission it needs, for
// the error when the key lacks it.
func (c *Client) get(ctx context.Context, path string, q url.Values, perm string, into any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("stripe: %w", err)
	}
	status, body, e, err := c.do(req)
	if err != nil {
		return err
	}
	if e != nil {
		switch status {
		case http.StatusUnauthorized:
			return fmt.Errorf("stripe: the key was not accepted (deleted, expired or rolled): %w: %v", connect.ErrNeedsReconnect, e)
		case http.StatusForbidden:
			return &MissingReadError{Permission: perm}
		}
		return e
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("stripe: the answer is not what Stripe sends: %w", err)
	}
	return nil
}

// do sends a request with the key and returns the status and body, or a
// Stripe *Error for a status other than 2xx.
func (c *Client) do(req *http.Request) (int, []byte, *Error, error) {
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Stripe-Version", APIVersion)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "flowdsl-integrations (+https://flowdsl.com)")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL: it carries the query
		}
		if errors.Is(err, egress.ErrBlockedHost) {
			return 0, nil, nil, egress.ErrBlockedHost
		}
		return 0, nil, nil, fmt.Errorf("stripe: %w", err)
	}
	if err := egress.CheckRedirect(resp); err != nil {
		resp.Body.Close()
		return 0, nil, nil, err
	}
	body, err := egress.ReadBody(resp, maxBody)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("stripe: %w", err)
	}
	if resp.StatusCode/100 == 2 {
		return resp.StatusCode, body, nil, nil
	}
	var se stripeError
	_ = json.Unmarshal(body, &se)
	e := &Error{Status: resp.StatusCode, Type: se.Error.Type, Code: se.Error.Code}
	if resp.StatusCode == http.StatusTooManyRequests {
		e.Reason = resp.Header.Get("Stripe-Rate-Limited-Reason")
	}
	return resp.StatusCode, body, e, nil
}

// list reads a Stripe list endpoint page by page (limit 100, starting_after
// the last id) until limit objects are read or Stripe says there are no
// more. keep filters objects; it may be nil. truncated means Stripe has
// more that were not read.
func list[T interface{ objectID() string }](ctx context.Context, c *Client, path string, q url.Values, perm string, limit int, keep func(T) bool) ([]T, bool, error) {
	if q == nil {
		q = url.Values{}
	}
	var out []T
	// Pages are capped too, so a filter that keeps few objects can't read
	// the whole account: at most limit/100 + 5 pages.
	maxPages := limit/pageSize + 5
	for page := 0; ; page++ {
		q.Set("limit", strconv.Itoa(pageSize))
		var p struct {
			Object  string            `json:"object"`
			Data    []json.RawMessage `json:"data"`
			HasMore bool              `json:"has_more"`
		}
		if err := c.get(ctx, path, q, perm, &p); err != nil {
			return nil, false, err
		}
		if p.Object != "list" {
			return nil, false, fmt.Errorf("stripe: %s did not answer with a list", path)
		}
		var last string
		for _, raw := range p.Data {
			var v T
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, false, fmt.Errorf("stripe: an object in %s is not what Stripe sends: %w", path, err)
			}
			var lm struct {
				Livemode *bool `json:"livemode"`
			}
			_ = json.Unmarshal(raw, &lm)
			if lm.Livemode != nil && *lm.Livemode != c.livemode {
				return nil, false, ErrModeMismatch
			}
			last = v.objectID()
			if keep != nil && !keep(v) {
				continue
			}
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, v)
		}
		if !p.HasMore || last == "" {
			return out, false, nil
		}
		if page+1 >= maxPages {
			return out, true, nil
		}
		q.Set("starting_after", last)
	}
}

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
