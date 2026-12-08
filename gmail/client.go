// Package gmail is the Gmail provider: it implements mail.Mailbox on the
// Gmail API with the account's OAuth access token (scopes from
// oauth.GoogleWorkspace).
//
// Importing the package registers it for the "google" provider:
//
//	import _ "github.com/flowdsl/integrations/gmail"
//
// How it keeps the rules every provider follows:
//
//   - New mail comes from the history API: the cursor is a historyId, so a
//     poll reads only what changed. An empty cursor starts from the
//     mailbox's current historyId and reads nothing. When Google has
//     expired an old historyId (404), the poll falls back to a search for
//     mail received since the last poll.
//   - Labels are Gmail labels. A move is a label plus leaving the inbox;
//     "Archive" leaves the inbox, "Trash" trashes.
//   - Drafts carry a Message-ID made from the idempotency key; a retry finds
//     the draft (rfc822msgid: search) instead of making another. Forwards
//     are made as such a draft, then sent, so a retry sends once.
//   - Sends check whether the draft is still a draft before sending.
//   - The token goes only to the Gmail API host. Errors never contain it.
package gmail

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

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
)

// DefaultBaseURL is the Gmail API for the signed-in user.
const DefaultBaseURL = "https://gmail.googleapis.com/gmail/v1/users/me"

func init() {
	mail.Register(connect.Google, func(_ context.Context, a connect.Account) (mail.Mailbox, error) { return New(a) })
}

// Client talks to Gmail as one account. It implements mail.Mailbox.
type Client struct {
	acct       connect.Account
	base       *url.URL
	hc         *http.Client
	now        func() time.Time
	maxRetries int
	maxWait    time.Duration
	maxPages   int
	labels     map[string]label // by id, loaded once per client
}

var _ mail.Mailbox = (*Client)(nil)

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at another endpoint (tests).
func WithBaseURL(u string) Option {
	return func(c *Client) { c.base, _ = url.Parse(strings.TrimRight(u, "/")) }
}

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// WithRetry sets how often a throttled request is retried and the longest
// wait the client accepts.
func WithRetry(times int, maxWait time.Duration) Option {
	return func(c *Client) { c.maxRetries, c.maxWait = times, maxWait }
}

// New returns a client for a resolved google account.
func New(acct connect.Account, opts ...Option) (*Client, error) {
	if acct.Provider != connect.Google {
		return nil, fmt.Errorf("gmail: account provider is %q, want %q", acct.Provider, connect.Google)
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("gmail: %w: no access token", connect.ErrNeedsReconnect)
	}
	c := &Client{acct: acct, hc: &http.Client{Timeout: 30 * time.Second}, now: time.Now, maxRetries: 3, maxWait: 30 * time.Second, maxPages: 10}
	c.base, _ = url.Parse(DefaultBaseURL)
	for _, o := range opts {
		o(c)
	}
	if c.base == nil || c.base.Host == "" {
		return nil, errors.New("gmail: invalid base URL")
	}
	return c, nil
}

// Error is a Gmail API error response.
type Error struct {
	Status  int
	Reason  string // errors[0].reason, e.g. rateLimitExceeded
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("gmail: %d %s: %s", e.Status, e.Reason, e.Message) }

// Unwrap maps a 401 to connect.ErrNeedsReconnect.
func (e *Error) Unwrap() error {
	if e.Status == http.StatusUnauthorized {
		return connect.ErrNeedsReconnect
	}
	return nil
}

// RateLimited reports whether Gmail throttled the request.
func (e *Error) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests ||
		e.Status == http.StatusForbidden && (e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded")
}

// Temporary reports whether retrying later may succeed.
func (e *Error) Temporary() bool { return e.RateLimited() || e.Status >= 500 }

// IsNotFound reports whether err is a Gmail 404.
func IsNotFound(err error) bool {
	var ge *Error
	return errors.As(err, &ge) && ge.Status == http.StatusNotFound
}

// call sends one request to path under the base URL. A nil out discards
// the body.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	u.RawQuery = query.Encode()
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("gmail: encode request: %w", err)
		}
	}
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.acct.AccessToken)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return fmt.Errorf("gmail: %s %s: %w", method, u.Path, scrub(err))
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("gmail: read response: %w", err)
		}
		if resp.StatusCode >= 400 {
			ge := apiError(resp.StatusCode, raw)
			if ge.RateLimited() || resp.StatusCode == http.StatusServiceUnavailable {
				if wait, ok := c.retryAfter(resp.Header.Get("Retry-After"), attempt); ok {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(wait):
						continue
					}
				}
			}
			return ge
		}
		if out != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("gmail: decode %s: %w", u.Path, err)
			}
		}
		return nil
	}
}

// scrub drops the query string from a url.Error: it can hold search terms.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if i := strings.IndexByte(ue.URL, '?'); i >= 0 {
			ue.URL = ue.URL[:i]
		}
	}
	return err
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

func apiError(status int, raw []byte) *Error {
	var body struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Status string `json:"status"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	e := &Error{Status: status, Message: body.Error.Message}
	if len(body.Error.Errors) > 0 {
		e.Reason = body.Error.Errors[0].Reason
	}
	if e.Reason == "" {
		e.Reason = body.Error.Status
	}
	if e.Reason == "" {
		e.Reason = http.StatusText(status)
	}
	return e
}
