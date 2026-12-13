// Package msgraph is the Microsoft 365 / Outlook provider: it implements
// mail.Mailbox and calendar.Calendar on Microsoft Graph with the account's
// delegated access token.
//
// Importing the package registers it for the "microsoft-365" provider:
//
//	import _ "github.com/flowdsl/integrations/msgraph"
//
// Every request asks Graph for immutable ids (Prefer: IdType="ImmutableId"),
// so a message keeps its id when it is moved or sent. That is what makes the
// retry checks in Move, Send and Forward reliable.
package msgraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
)

// DefaultBaseURL is Microsoft Graph v1.0.
const DefaultBaseURL = "https://graph.microsoft.com/v1.0"

func init() {
	mail.Register(connect.Microsoft365, func(_ context.Context, a connect.Account) (mail.Mailbox, error) { return New(a) })
	calendar.Register(connect.Microsoft365, func(_ context.Context, a connect.Account) (calendar.Calendar, error) { return New(a) })
}

// Client talks to Graph as one account. It implements mail.Mailbox and
// calendar.Calendar.
type Client struct {
	acct       connect.Account
	base       *url.URL
	hc         *http.Client
	now        func() time.Time
	maxRetries int
	maxWait    time.Duration
	maxPages   int
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at another Graph endpoint (tests, national clouds).
func WithBaseURL(u string) Option {
	return func(c *Client) { c.base, _ = url.Parse(strings.TrimRight(u, "/")) }
}

// WithHTTPClient sets the HTTP client (timeouts, proxies, tests).
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// WithRetry sets how often a throttled request is retried and the longest
// Retry-After the client will wait.
func WithRetry(times int, maxWait time.Duration) Option {
	return func(c *Client) { c.maxRetries, c.maxWait = times, maxWait }
}

var (
	_ mail.Mailbox      = (*Client)(nil)
	_ calendar.Calendar = (*Client)(nil)
)

// New returns a client for a resolved microsoft-365 account.
func New(acct connect.Account, opts ...Option) (*Client, error) {
	if acct.Provider != connect.Microsoft365 {
		return nil, fmt.Errorf("msgraph: account provider is %q, want %q", acct.Provider, connect.Microsoft365)
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("msgraph: %w: no access token", connect.ErrNeedsReconnect)
	}
	c := &Client{
		acct:       acct,
		hc:         &http.Client{Timeout: 30 * time.Second},
		now:        time.Now,
		maxRetries: 3,
		maxWait:    30 * time.Second,
		maxPages:   10,
	}
	c.base, _ = url.Parse(DefaultBaseURL)
	for _, o := range opts {
		o(c)
	}
	if c.base == nil || c.base.Host == "" {
		return nil, errors.New("msgraph: invalid base URL")
	}
	return c, nil
}

// Error is a Graph error response.
type Error struct {
	Status  int
	Code    string
	Message string
	// RetryAfter is the Retry-After of a 429 or 503 the client did not wait
	// out itself.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	return fmt.Sprintf("msgraph: %d %s: %s", e.Status, e.Code, e.Message)
}

// Unwrap maps a 401 to connect.ErrNeedsReconnect, so callers can tell the
// host the account needs connecting again.
func (e *Error) Unwrap() error {
	if e.Status == http.StatusUnauthorized {
		return connect.ErrNeedsReconnect
	}
	return nil
}

// Temporary reports whether retrying later may succeed: throttling and
// server-side failures. Callers (the FlowDSL node handlers) use it without
// knowing which provider they talk to.
func (e *Error) Temporary() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// RateLimited reports whether Graph throttled the request.
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// IsNotFound reports whether err is a Graph 404.
func IsNotFound(err error) bool {
	var ge *Error
	return errors.As(err, &ge) && ge.Status == http.StatusNotFound
}

// call sends one request. path is relative to the base URL ("/me/messages"),
// or an absolute @odata.nextLink, which must be on the same host: the token
// is never sent anywhere else. A nil out discards the body.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body, out any, prefer ...string) error {
	u, err := c.resolve(path, query)
	if err != nil {
		return err
	}
	var payload []byte
	if body != nil {
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("msgraph: encode request: %w", err)
		}
	}
	prefs := append([]string{`IdType="ImmutableId"`}, prefer...)
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.acct.AccessToken)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Prefer", strings.Join(prefs, ", "))
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return fmt.Errorf("msgraph: %s %s: %w", method, redact(u), err)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("msgraph: read response: %w", err)
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
			if wait, ok := c.retryAfter(resp.Header.Get("Retry-After"), attempt); ok {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
					continue
				}
			}
		}
		if resp.StatusCode >= 400 {
			err := graphError(resp.StatusCode, raw)
			if s, perr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); perr == nil && s > 0 {
				err.(*Error).RetryAfter = time.Duration(s) * time.Second
			}
			return err
		}
		if out != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("msgraph: decode %s: %w", redact(u), err)
			}
		}
		return nil
	}
}

func (c *Client) resolve(path string, query url.Values) (string, error) {
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		u, err := url.Parse(path)
		if err != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host {
			return "", fmt.Errorf("msgraph: refusing to follow a link to another host: %s", redact(path))
		}
		return u.String(), nil
	}
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	if len(query) > 0 {
		// Graph wants %20 for spaces in $filter, not '+'.
		u.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	}
	return u.String(), nil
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

func graphError(status int, raw []byte) error {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	e := &Error{Status: status, Code: body.Error.Code, Message: body.Error.Message}
	if e.Code == "" {
		e.Code = http.StatusText(status)
	}
	return e
}

// redact drops the query string, which can hold message ids and filters.
func redact(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i]
	}
	return u
}

// odataString quotes a value for an OData $filter.
func odataString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
