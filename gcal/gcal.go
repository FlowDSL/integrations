// Package gcal is the Google Calendar provider: it implements
// calendar.Calendar on the Google Calendar API with the account's OAuth
// access token (scopes from oauth.GoogleWorkspace).
//
// Importing the package registers it for the "google" provider:
//
//	import _ "github.com/flowdsl/integrations/gcal"
//
// What is built:
//
//   - FreeBusy, on freebusy.query, with the calendar.freebusy scope. Google
//     answers with busy intervals only (no titles, attendees or status), and
//     the client keeps start and end, so nothing else about the owner's day
//     can reach a flow.
//   - CreateEvent, on events.insert, with the calendar.events scope (see
//     events.go). It needs the owner's approval and invites the attendees.
//     calendar.events is a sensitive scope Google reviews separately, so
//     connect.Providers lists "write" on a Google calendar-account as
//     Pending: a host offers it only once it has Google's approval.
//   - ListEvents, on events.list, with the calendar.events.readonly scope
//     (see list.go): the owner's own calendars only, private events as
//     times only. Also Pending on Google until it reviews the scope.
//   - FindEvents and UpdateEvent (see update.go), with calendar.events:
//     only events a flow stamped with a group key are read, an event is
//     changed only with the owner's approval and never when it has guests.
//     Pending on Google like "write".
//   - Respond is not built yet. It returns ErrNotBuilt, and connect.Providers
//     does not offer "send" on a Google calendar-account.
//
// REST, not Google's Calendar MCP server: its create_event tool takes no
// event id and no private properties, so a retry could not find the event
// the first try made and would invite everyone twice. ADR-027 in coded
// plans MCP as a second transport behind calendar.Calendar; CreateEvent
// moves there only with a way to stay idempotent.
//
// The token goes only to the Calendar API host. Errors never contain it.
package gcal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// DefaultBaseURL is the Google Calendar API v3.
const DefaultBaseURL = "https://www.googleapis.com/calendar/v3"

// PrimaryCalendar is Google's keyword for the signed-in user's own calendar.
const PrimaryCalendar = "primary"

func init() {
	calendar.Register(connect.Google, func(_ context.Context, a connect.Account) (calendar.Calendar, error) { return New(a) })
}

// ErrNotBuilt is returned by the Calendar methods this provider does not
// implement yet.
var ErrNotBuilt = errors.New("gcal: not built yet for Google Calendar")

// Client talks to Google Calendar as one account. It implements
// calendar.Calendar.
type Client struct {
	acct       connect.Account
	base       *url.URL
	hc         *http.Client
	maxRetries int
	maxWait    time.Duration
}

var _ calendar.Calendar = (*Client)(nil)

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at another endpoint (tests).
func WithBaseURL(u string) Option {
	return func(c *Client) { c.base, _ = url.Parse(strings.TrimRight(u, "/")) }
}

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// WithRetry sets how often a throttled request is retried and the longest
// wait the client accepts.
func WithRetry(times int, maxWait time.Duration) Option {
	return func(c *Client) { c.maxRetries, c.maxWait = times, maxWait }
}

// New returns a client for a resolved google account.
func New(acct connect.Account, opts ...Option) (*Client, error) {
	if acct.Provider != connect.Google {
		return nil, fmt.Errorf("gcal: account provider is %q, want %q", acct.Provider, connect.Google)
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("gcal: %w: no access token", connect.ErrNeedsReconnect)
	}
	c := &Client{acct: acct, hc: &http.Client{Timeout: 30 * time.Second}, maxRetries: 3, maxWait: 30 * time.Second}
	c.base, _ = url.Parse(DefaultBaseURL)
	for _, o := range opts {
		o(c)
	}
	if c.base == nil || c.base.Host == "" {
		return nil, errors.New("gcal: invalid base URL")
	}
	return c, nil
}

// FreeBusy returns the busy times of the owner's primary calendar in the
// range. Every slot has status "busy": Google's free/busy answer does not
// tell tentative or out-of-office apart.
func (c *Client) FreeBusy(ctx context.Context, r packet.TimeRange) (packet.BusySlots, error) {
	if !r.End.After(r.Start) {
		return packet.BusySlots{}, errors.New("gcal: time range end must be after start")
	}
	start, end := r.Start.UTC(), r.End.UTC()
	body := map[string]any{
		"timeMin":  start.Format(time.RFC3339),
		"timeMax":  end.Format(time.RFC3339),
		"timeZone": "UTC",
		"items":    []map[string]string{{"id": PrimaryCalendar}},
	}
	var resp struct {
		Calendars map[string]struct {
			Busy []struct {
				Start time.Time `json:"start"`
				End   time.Time `json:"end"`
			} `json:"busy"`
			Errors []struct {
				Domain string `json:"domain"`
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"calendars"`
	}
	if err := c.call(ctx, http.MethodPost, "/freeBusy", nil, body, &resp); err != nil {
		return packet.BusySlots{}, err
	}
	cal, ok := resp.Calendars[PrimaryCalendar]
	if !ok {
		return packet.BusySlots{}, errors.New("gcal: freeBusy answered without the primary calendar")
	}
	if len(cal.Errors) > 0 {
		e := cal.Errors[0]
		return packet.BusySlots{}, &Error{Status: http.StatusOK, Reason: e.Reason, Message: "freeBusy: " + e.Domain + " " + e.Reason}
	}
	out := packet.BusySlots{Start: start, End: end, Busy: []packet.BusySlot{}}
	for _, b := range cal.Busy {
		s, e := b.Start.UTC(), b.End.UTC()
		if s.Before(start) {
			s = start
		}
		if e.After(end) {
			e = end
		}
		if !e.After(s) {
			continue
		}
		out.Busy = append(out.Busy, packet.BusySlot{Start: s, End: e, Status: "busy"})
	}
	sort.Slice(out.Busy, func(i, j int) bool { return out.Busy[i].Start.Before(out.Busy[j].Start) })
	return out, nil
}

// Respond is not built yet for Google Calendar. Like every provider it
// refuses a packet without the owner's approval first.
func (c *Client) Respond(_ context.Context, req packet.EventResponseApproved) (packet.EventResponded, error) {
	if req.Approval.By == "" || req.Approval.At.IsZero() {
		return packet.EventResponded{}, connect.ErrNotApproved
	}
	return packet.EventResponded{}, ErrNotBuilt
}

// Error is a Google Calendar API error response, or a per-calendar error in
// a freeBusy answer.
type Error struct {
	Status  int
	Reason  string // errors[0].reason, e.g. rateLimitExceeded, notFound
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("gcal: %d %s: %s", e.Status, e.Reason, e.Message) }

// Unwrap maps a 401, and a 403 for a scope the token no longer carries (the
// owner unticked or removed calendar access), to connect.ErrNeedsReconnect.
func (e *Error) Unwrap() error {
	if e.Status == http.StatusUnauthorized ||
		e.Status == http.StatusForbidden && (e.Reason == "insufficientPermissions" || e.Reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
		return connect.ErrNeedsReconnect
	}
	return nil
}

// RateLimited reports whether Google throttled the request.
func (e *Error) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests ||
		e.Status == http.StatusForbidden && (e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded")
}

// Temporary reports whether retrying later may succeed.
func (e *Error) Temporary() bool {
	return e.RateLimited() || e.Status >= 500 || e.Reason == "internalError" || e.Reason == "backendError"
}

func (c *Client) call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	u.RawQuery = q.Encode()
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("gcal: encode request: %w", err)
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
			return fmt.Errorf("gcal: %s %s: %w", method, u.Path, err)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("gcal: read response: %w", err)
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
				return fmt.Errorf("gcal: decode %s: %w", u.Path, err)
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
