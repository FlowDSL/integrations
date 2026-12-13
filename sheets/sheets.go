// Package sheets is the Google Sheets provider: it reads the rows of one
// sheet and adds one row, on a spreadsheet the owner picked, with the
// account's OAuth access token.
//
// # Only the spreadsheets the owner picked
//
// The account is a spreadsheet-account whose token carries
// https://www.googleapis.com/auth/drive.file and nothing else of Google
// Drive or Sheets (oauth.GoogleWorkspace). With drive.file, Google lets an
// app open only the files the person chose for it in the Google Picker (or
// that the app created). The client checks the same thing itself before
// every call: the spreadsheet must be in the account's Files, the ids the
// host recorded when the owner picked them. A spreadsheet id that came from
// anywhere else (a packet, a model, an email) is refused without a request.
// It never asks for spreadsheets, drive or drive.readonly.
//
// # What it does
//
//   - ReadRows reads up to 1,000 rows of one sheet (tab), as the sheet
//     shows them (formatted values, never formulas), with the header row
//     apart. Each cell's text is cut to a limit. One request: values:batchGet.
//   - AppendRow adds one row after the sheet's table. Values are written
//     RAW: a text that starts with "=" stays text and never becomes a
//     formula, so a value from outside cannot make the sheet fetch a link or
//     read other cells. Numbers and true/false keep their type. With a key
//     column the key is written in that column and a retry that finds it
//     there adds nothing; without one, a retry after an unclear failure can
//     add the row twice.
//
// The token goes only to the Sheets API host, a fixed address (the egress
// guard is for addresses an owner types, not used here). Errors never
// contain it.
//
// REST, not Google's Sheets MCP server: the MCP server's get_values and
// append_values tools accept drive.file, so the client can move there as a
// second transport behind the same methods (ADR-036 in UseCoded/coded).
package sheets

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
	"time"
	"unicode/utf8"

	"github.com/flowdsl/integrations/connect"
)

// DefaultBaseURL is the Google Sheets API v4.
const DefaultBaseURL = "https://sheets.googleapis.com/v4"

// Limits. Google states no per-cell character limit for the API; these keep
// a run's packets small. MaxReadRows and MaxColumns bound one read to
// 100,000 cells.
const (
	MaxReadRows      = 1000
	MaxColumns       = 100
	MaxCellChars     = 10000 // the most a read may keep per cell
	MaxAppendValues  = 100
	MaxAppendChars   = 5000 // per value written
	MaxSheetNameRune = 100  // Google's longest sheet name
)

// ErrNotPicked: the spreadsheet is not one the owner picked for this account.
var ErrNotPicked = errors.New("sheets: the owner has not picked this spreadsheet for the account")

// InvalidError is a request this client refuses before calling Google.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "sheets: " + e.Reason }

// Client talks to Google Sheets as one spreadsheet-account.
type Client struct {
	acct       connect.Account
	base       *url.URL
	hc         *http.Client
	maxRetries int
	maxWait    time.Duration
}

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

// New returns a client for a resolved Google spreadsheet-account.
func New(acct connect.Account, opts ...Option) (*Client, error) {
	if acct.Provider != connect.Google {
		return nil, fmt.Errorf("sheets: account provider is %q, want %q", acct.Provider, connect.Google)
	}
	if acct.Kind != connect.KindSpreadsheet {
		return nil, &InvalidError{Reason: "the account is a " + acct.Kind + ", not a " + connect.KindSpreadsheet}
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("sheets: %w: no access token", connect.ErrNeedsReconnect)
	}
	c := &Client{acct: acct, hc: &http.Client{Timeout: 30 * time.Second}, maxRetries: 3, maxWait: 30 * time.Second}
	c.base, _ = url.Parse(DefaultBaseURL)
	for _, o := range opts {
		o(c)
	}
	if c.base == nil || c.base.Host == "" {
		return nil, errors.New("sheets: invalid base URL")
	}
	return c, nil
}

// Target is one sheet of a picked spreadsheet.
type Target struct {
	SpreadsheetID string
	Sheet         string // the tab's name, as shown
}

var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]{10,200}$`)

// check refuses a target the owner did not pick, or one that can't be
// written as an A1 range.
func (c *Client) check(t Target) error {
	if !idRE.MatchString(t.SpreadsheetID) {
		return &InvalidError{Reason: "spreadsheet id is not a Google spreadsheet id"}
	}
	picked := false
	for _, id := range c.acct.Files {
		if id == t.SpreadsheetID {
			picked = true
			break
		}
	}
	if !picked {
		return ErrNotPicked
	}
	n := utf8.RuneCountInString(t.Sheet)
	if n == 0 || n > MaxSheetNameRune || !utf8.ValidString(t.Sheet) {
		return &InvalidError{Reason: fmt.Sprintf("sheet name must be 1 to %d characters", MaxSheetNameRune)}
	}
	for _, r := range t.Sheet {
		if r < 0x20 || r == 0x7f {
			return &InvalidError{Reason: "sheet name has a control character"}
		}
	}
	return nil
}

// a1 quotes a sheet name for A1 notation, doubling each single quote in it.
func a1(sheet, cells string) string {
	return "'" + strings.ReplaceAll(sheet, "'", "''") + "'!" + cells
}

// Column turns a 1-based column number into letters: 1 → A, 27 → AA.
func Column(n int) string {
	var b []byte
	for n > 0 {
		n--
		b = append([]byte{byte('A' + n%26)}, b...)
		n /= 26
	}
	return string(b)
}

// ColumnNumber turns column letters into a 1-based number: A → 1, AA → 27.
// It returns 0 for anything that is not 1 to 3 letters.
func ColumnNumber(s string) int {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) == 0 || len(s) > 3 {
		return 0
	}
	n := 0
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return 0
		}
		n = n*26 + int(r-'A'+1)
	}
	return n
}

// Error is a Google Sheets API error response.
type Error struct {
	Status  int
	Reason  string // error.status (PERMISSION_DENIED, NOT_FOUND…) or errors[0].reason
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("sheets: %d %s: %s", e.Status, e.Reason, e.Message)
}

// Unwrap maps a 401, and a 403 for a scope the token no longer carries, to
// connect.ErrNeedsReconnect. A 403 on a file (view-only, or no longer shared
// with the owner) is not a reconnect: Forbidden says so.
func (e *Error) Unwrap() error {
	if e.Status == http.StatusUnauthorized ||
		e.Status == http.StatusForbidden && (e.Reason == "insufficientPermissions" || e.Reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
		return connect.ErrNeedsReconnect
	}
	return nil
}

// NotFound reports that Google does not show the spreadsheet or sheet to
// this app: deleted, renamed tab, or not picked for this app (drive.file).
func (e *Error) NotFound() bool {
	return e.Status == http.StatusNotFound ||
		e.Status == http.StatusBadRequest && strings.Contains(e.Message, "Unable to parse range")
}

// Forbidden reports that the owner may see the spreadsheet but not do this
// (e.g. add a row to one they can only view).
func (e *Error) Forbidden() bool {
	return e.Status == http.StatusForbidden && e.Unwrap() == nil && !e.RateLimited()
}

// RateLimited reports whether Google throttled the request.
func (e *Error) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests || e.Reason == "RESOURCE_EXHAUSTED" ||
		e.Status == http.StatusForbidden && (e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded")
}

// Temporary reports whether retrying later may succeed.
func (e *Error) Temporary() bool { return e.RateLimited() || e.Status >= 500 }

// call sends one request. segs are the path's segments after the base,
// unescaped (an A1 range may hold any character, "/" included); verb is a
// custom method suffix such as ":append".
func (c *Client) call(ctx context.Context, method string, segs []string, verb string, q url.Values, body, out any) error {
	op := opName(segs, verb)
	u := *c.base
	raw := make([]string, len(segs))
	for i, s := range segs {
		raw[i] = url.PathEscape(s)
	}
	u.Path = strings.TrimRight(c.base.Path, "/") + "/" + strings.Join(segs, "/") + verb
	u.RawPath = strings.TrimRight(c.base.EscapedPath(), "/") + "/" + strings.Join(raw, "/") + verb
	u.RawQuery = q.Encode()
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("sheets: encode request: %w", err)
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
			return fmt.Errorf("sheets: %s: %w", op, err)
		}
		rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("sheets: read response: %w", err)
		}
		if resp.StatusCode >= 400 {
			ge := apiError(resp.StatusCode, rawBody)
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
		if out != nil && len(rawBody) > 0 {
			if err := json.Unmarshal(rawBody, out); err != nil {
				return fmt.Errorf("sheets: decode %s: %w", op, err)
			}
		}
		return nil
	}
}

// opName names the call for errors, without the spreadsheet id or range.
func opName(segs []string, verb string) string {
	switch {
	case verb == ":append":
		return "values.append"
	case verb == ":batchGet":
		return "values.batchGet"
	case len(segs) > 2 && segs[2] == "values":
		return "values.get"
	}
	return "spreadsheets.get"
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
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	e := &Error{Status: status, Reason: body.Error.Status, Message: body.Error.Message}
	// The scope reason comes in details (ErrorInfo) on Google's newer APIs.
	for _, d := range body.Error.Details {
		if d.Reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT" {
			e.Reason = d.Reason
		}
	}
	if len(body.Error.Errors) > 0 && body.Error.Errors[0].Reason != "" && e.Reason != "ACCESS_TOKEN_SCOPE_INSUFFICIENT" {
		if r := body.Error.Errors[0].Reason; r == "insufficientPermissions" || r == "rateLimitExceeded" || r == "userRateLimitExceeded" {
			e.Reason = r
		}
	}
	if e.Message == "" {
		e.Message = http.StatusText(status)
	}
	if len(e.Message) > 300 {
		e.Message = e.Message[:300]
	}
	return e
}
