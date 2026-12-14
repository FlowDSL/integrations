// Package xero reads one Xero organisation's books, read-only, and
// registers as the "xero" accounting provider (package accounting).
//
// Access is the owner's OAuth access token (the host signs in with Xero and
// refreshes it), with Xero's granular read-only scopes only
// (oauth.XeroAccounting): accounting.invoices.read, accounting.contacts.read
// and accounting.payments.read. Xero itself refuses any write with them.
// The connection reads one organisation: its tenant id goes in the
// xero-tenant-id header of every request, and nothing else is ever named.
//
// Every request this package's Client sends is a GET to the Accounting API
// (api.xero.com/api.xro/2.0); the client refuses any other method. The
// identity calls a host makes while connecting and disconnecting
// (identity.go: the organisations a token reaches, removing one, revoking a
// refresh token) are separate functions the nodes never call.
//
// Filters: Xero's "where" parameter is an expression. It is written here
// only from fixed words, dates and ids checked as UUIDs; text from a packet
// (an email address) never goes into it: contacts are searched with
// searchTerm and matched exactly afterwards.
//
// Fields: only the fields in this package's types are decoded; everything
// else in Xero's answer is dropped before anything leaves the package: no
// line items, account codes, tracking, tax lines, attachments, notes,
// history, URLs, addresses, phone numbers, contact persons, bank or tax
// details, balances or the payment's bank account.
//
// Requests go through egress.Client: HTTPS only, no redirects, no proxy
// from the environment, a cap on time and size.
package xero

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/accounting"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/packet"
)

// Provider is the account provider name.
const Provider = connect.Xero

// APIURL is Xero's Accounting API.
const APIURL = "https://api.xero.com/api.xro/2.0"

const (
	maxBody = 8 << 20
	// PageSize is how many items Xero returns on a page.
	PageSize = 100
	// contactBatch is how many contact ids one Contacts?IDs= read asks for.
	contactBatch = 50
)

func init() {
	accounting.Register(Provider, func(_ context.Context, a connect.Account) (accounting.Reader, error) {
		return New(a)
	})
}

// Client is one Xero organisation, read through the owner's access token.
type Client struct {
	token  string
	tenant string
	org    string
	base   string
	http   *http.Client
}

// Option changes a Client.
type Option func(*Client)

// WithHTTPClient replaces the egress client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for a resolved xero accounting-account: AccessToken
// is the owner's access token, TenantID the organisation, Address its name.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != Provider {
		return nil, fmt.Errorf("xero: account provider is %q", a.Provider)
	}
	if strings.TrimSpace(a.AccessToken) == "" {
		return nil, fmt.Errorf("xero: %w: no access token", connect.ErrNeedsReconnect)
	}
	if !IsID(a.TenantID) {
		return nil, fmt.Errorf("xero: %w: the connection names no organisation", connect.ErrNeedsReconnect)
	}
	c := &Client{token: a.AccessToken, tenant: a.TenantID, org: a.Address, base: APIURL, http: egress.Client(egress.Options{})}
	if a.APIURL != "" {
		c.base = strings.TrimRight(a.APIURL, "/")
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Organisation is the organisation's name.
func (c *Client) Organisation() string { return c.org }

var idRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsID reports whether s is a Xero id (a UUID), the only text a filter
// ever carries.
func IsID(s string) bool { return idRE.MatchString(s) }

// Error is a failed request. It never holds the token, the query string or
// Xero's message.
type Error struct {
	Status int
	// RetryAfter is Xero's Retry-After on a 429.
	RetryAfter time.Duration
	// Problem is X-Rate-Limit-Problem on a 429 (minute, day, concurrent, appminute).
	Problem string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("xero: HTTP %d", e.Status)
	if e.Status == http.StatusTooManyRequests {
		s += " rate limited"
		if e.Problem != "" {
			s += " (" + e.Problem + ")"
		}
		if e.RetryAfter > 0 {
			s += fmt.Sprintf(", retry after %s", e.RetryAfter)
		}
	}
	return s
}

// Temporary: Xero failed; try later.
func (e *Error) Temporary() bool { return e.Status >= 500 || e.Status == http.StatusRequestTimeout }

// RateLimited: Xero is throttling (429): 60 a minute, 5 at a time or the
// day's calls for the organisation, or the app's minute.
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// MissingScopeError means the token lacks the scope a read needs: the owner
// connects again from the automation, which asks for it.
type MissingScopeError struct{ Scope string }

func (e *MissingScopeError) Error() string {
	return "xero: the connection was not given " + e.Scope + "; connect it again from the automation"
}

func (e *MissingScopeError) Unwrap() error { return connect.ErrNeedsReconnect }

// ErrNotAllowed means Xero refuses the organisation: the owner removed the
// app in Xero, or the app may no longer reach it.
var ErrNotAllowed = fmt.Errorf("xero: the organisation refuses this connection: %w", connect.ErrNeedsReconnect)

// get reads one page of a resource. scope names what it needs, for the error
// when the token lacks it.
func (c *Client) get(ctx context.Context, path string, q url.Values, scope string, into any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + strings.ReplaceAll(q.Encode(), "+", "%20")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("xero: %w", err)
	}
	body, err := c.do(req)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			switch e.Status {
			case http.StatusUnauthorized:
				if errors.Is(err, errInsufficientScope) {
					return &MissingScopeError{Scope: scope}
				}
				return fmt.Errorf("xero: the access token was not accepted: %w", connect.ErrNeedsReconnect)
			case http.StatusForbidden:
				return ErrNotAllowed
			}
		}
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("xero: the answer to %s is not what Xero sends: %w", path, err)
	}
	return nil
}

var errInsufficientScope = errors.New("insufficient scope")

// scopeError is a 401 for a missing scope: an *Error that is also
// errInsufficientScope.
type scopeError struct{ e *Error }

func (s scopeError) Error() string   { return s.e.Error() + " (insufficient scope)" }
func (s scopeError) Unwrap() []error { return []error{s.e, errInsufficientScope} }

// do sends a GET with the token and the organisation, and returns the body
// of a 2xx answer or an *Error.
func (c *Client) do(req *http.Request) ([]byte, error) {
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("xero: refused %s: the connector only reads", req.Method)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("xero-tenant-id", c.tenant)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "flowdsl-integrations (+https://flowdsl.com)")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL: it carries the query
		}
		if errors.Is(err, egress.ErrBlockedHost) {
			return nil, egress.ErrBlockedHost
		}
		return nil, fmt.Errorf("xero: %w", err)
	}
	if err := egress.CheckRedirect(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	body, err := egress.ReadBody(resp, maxBody)
	if err != nil {
		return nil, fmt.Errorf("xero: %w", err)
	}
	if resp.StatusCode/100 == 2 {
		return body, nil
	}
	e := &Error{Status: resp.StatusCode}
	if resp.StatusCode == http.StatusTooManyRequests {
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		e.Problem = safeWord(resp.Header.Get("X-Rate-Limit-Problem"))
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// Xero spells it "insufficent_scope".
		if w := strings.ToLower(resp.Header.Get("WWW-Authenticate")); strings.Contains(w, "insufficent_scope") || strings.Contains(w, "insufficient_scope") {
			return nil, scopeError{e}
		}
	}
	return nil, e
}

var wordRE = regexp.MustCompile(`^[a-z]{1,20}$`)

func safeWord(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if wordRE.MatchString(s) {
		return s
	}
	return ""
}

// pages reads a list page by page (page=1, 2, …) until a short page or
// limit items are kept. keep filters items; it may be nil. At most
// limit/100 + 2 pages are read, so a filter that keeps few items can't read
// the whole organisation. truncated means Xero may have more.
func pages[T any](ctx context.Context, c *Client, path string, q url.Values, scope, field string, limit int, keep func(T) bool) ([]T, bool, error) {
	var out []T
	maxPages := limit/PageSize + 2
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var p map[string]json.RawMessage
		if err := c.get(ctx, path, q, scope, &p); err != nil {
			return nil, false, err
		}
		var items []T
		if raw, ok := p[field]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, false, fmt.Errorf("xero: an item in %s is not what Xero sends: %w", path, err)
			}
		}
		for _, v := range items {
			if keep != nil && !keep(v) {
				continue
			}
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, v)
		}
		if len(items) < PageSize {
			return out, false, nil
		}
		if page >= maxPages {
			return out, true, nil
		}
	}
}

// ---- dates and amounts ----

var msDateRE = regexp.MustCompile(`^/Date\((-?\d+)([+-]\d{4})?\)/$`)

// day reads Xero's date: "2026-12-14T00:00:00" (DateString) or
// "/Date(1765670400000+0000)/", into YYYY-MM-DD. Empty when neither parses.
func day(s string) string {
	s = strings.TrimSpace(s)
	if m := msDateRE.FindStringSubmatch(s); m != nil {
		ms, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return ""
		}
		return time.UnixMilli(ms).UTC().Format(time.DateOnly)
	}
	if len(s) >= 10 {
		if t, err := time.Parse(time.DateOnly, s[:10]); err == nil {
			return t.Format(time.DateOnly)
		}
	}
	return ""
}

// amount keeps a Xero number as decimal text with two places (no float).
func amount(n json.Number, currency string) packet.Money {
	r, ok := new(big.Rat).SetString(string(n))
	if !ok || n == "" {
		r = new(big.Rat)
	}
	return packet.Money{Amount: r.FloatString(2), Currency: currency}
}

func positive(n json.Number) bool {
	r, ok := new(big.Rat).SetString(string(n))
	return ok && r.Sign() > 0
}

// dateTime is Xero's where-date: DateTime(2026,12,14).
func dateTime(t time.Time) string {
	return fmt.Sprintf("DateTime(%d,%02d,%02d)", t.Year(), int(t.Month()), t.Day())
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
