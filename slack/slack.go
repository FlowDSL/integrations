// Package slack is a small client for Slack (https://docs.slack.dev, read
// 2026-12-13): installing a host's app in a workspace with OAuth v2, sending
// a message to a person (chat.postMessage, as the app) or to the channel an
// incoming webhook was made for, revoking the app's token, and checking the
// signature of the events Slack sends a host.
//
// Tokens and webhook URLs are secrets. This package never returns an error
// whose text holds one: transport errors are reduced to a short description
// (see Error), and nothing here logs.
//
// What leaves the host: the message text, sent to Slack's servers, where it
// stays in the workspace under the workspace's own retention settings.
package slack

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
)

// DefaultBaseURL is Slack's Web API.
const DefaultBaseURL = "https://slack.com/api"

// DefaultAuthorizeURL is where a person installs an app (OAuth v2).
const DefaultAuthorizeURL = "https://slack.com/oauth/v2/authorize"

// WebhookHost is the only host an incoming webhook may point at.
const WebhookHost = "hooks.slack.com"

// Scopes a host asks for. Each is a bot scope: the app speaks as itself.
const (
	// ScopeChatWrite lets the app post to a person's direct message with it
	// (chat.postMessage with their member id as the channel).
	ScopeChatWrite = "chat:write"
	// ScopeIncomingWebhook adds a channel picker to Slack's install screen;
	// the install returns a webhook for the channel picked.
	ScopeIncomingWebhook = "incoming-webhook"
)

// Client calls the Web API with one token (an app's bot token).
type Client struct {
	// Token is the bot token (xoxb-…). Never logged, never in an error.
	Token string
	// BaseURL defaults to DefaultBaseURL.
	BaseURL string
	// HTTP defaults to a client with a 30 second timeout.
	HTTP *http.Client
	// MaxRetryWait: when Slack answers 429 with a Retry-After no longer than
	// this, a send waits and tries once more. Zero never waits: the caller
	// reschedules (Error.RetryAfter).
	MaxRetryWait time.Duration
}

var defaultHTTP = &http.Client{Timeout: 30 * time.Second}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func (c *Client) base() string {
	if b := strings.TrimRight(c.BaseURL, "/"); b != "" {
		return b
	}
	return DefaultBaseURL
}

// Error is a Slack error or a failed request. Its text never contains a
// token or a webhook URL.
type Error struct {
	// Method is the Web API method, or "webhook".
	Method string
	// Status is the HTTP status. The Web API answers 200 with ok:false for
	// most errors; 0 means no answer (network, timeout, unreadable reply).
	Status int
	// Code is Slack's error string ("channel_not_found", "invalid_auth"…),
	// or a short description when Slack gave none.
	Code string
	// RetryAfter is the Retry-After of a 429.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	s := fmt.Sprintf("slack %s: %s", e.Method, e.Code)
	if e.Status != 0 && e.Status != http.StatusOK {
		s = fmt.Sprintf("slack %s: %d %s", e.Method, e.Status, e.Code)
	}
	if e.RetryAfter > 0 {
		s += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	return s
}

// RateLimited reports a 429 or Slack's "ratelimited".
func (e *Error) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests || e.Code == "ratelimited" || e.Code == "rate_limited"
}

// Temporary reports an error worth retrying later: no answer, a 429 or a
// server error.
func (e *Error) Temporary() bool {
	return e.Status == 0 || e.RateLimited() || e.Status >= 500 || e.Code == "internal_error" || e.Code == "fatal_error" || e.Code == "service_unavailable" || e.Code == "request_timeout"
}

// gone lists the errors after which messages can't reach the chat any more
// (chat.postMessage and the incoming webhook docs, read 2026-12-13).
var gone = map[string]bool{
	"channel_not_found": true, "is_archived": true, "channel_is_archived": true, "not_in_channel": true,
	"no_service": true, "no_active_hooks": true, "action_prohibited": true, "team_disabled": true,
	"user_not_found": true, "invalid_token": true, "invalid_auth": true, "not_authed": true,
	"account_inactive": true, "token_revoked": true, "token_expired": true,
}

// ChatGone reports that the app was removed, its token revoked, the webhook
// turned off, or the channel is gone or archived: the link must be made
// again.
func (e *Error) ChatGone() bool {
	return gone[e.Code] || (e.Method == "webhook" && (e.Status == http.StatusNotFound || e.Status == http.StatusGone || e.Status == http.StatusForbidden))
}

// Unwrap makes a gone chat a connect.ErrNeedsReconnect, so a node tells its
// host the profile is no longer usable.
func (e *Error) Unwrap() error {
	if e.ChatGone() {
		return connect.ErrNeedsReconnect
	}
	return nil
}

// AsError returns err as an *Error, if it is one.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

func retryAfter(h string) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

// maxCode caps what an error carries from Slack.
const maxCode = 100

// do sends one request and returns the body. token, when set, goes in the
// Authorization header.
func (c *Client) do(ctx context.Context, method, endpoint, token, contentType string, body []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, &Error{Method: method, Code: "bad request URL"}
	}
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.http().Do(req)
	if err != nil {
		// *url.Error carries the URL, which for a webhook is the secret.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, nil, nil, fmt.Errorf("slack %s: %w", method, ctxErr)
		}
		return 0, nil, nil, &Error{Method: method, Code: "request failed"}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return res.StatusCode, res.Header, nil, &Error{Method: method, Status: 0, Code: "read reply failed"}
	}
	return res.StatusCode, res.Header, raw, nil
}

type apiResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// call is a Web API method with a JSON body (or a form, when form is set),
// decoded into out.
func (c *Client) call(ctx context.Context, method string, params any, form url.Values, token string, out any) error {
	var body []byte
	ct := "application/json; charset=utf-8"
	if form != nil {
		body, ct = []byte(form.Encode()), "application/x-www-form-urlencoded"
	} else {
		var err error
		if body, err = json.Marshal(params); err != nil {
			return &Error{Method: method, Code: "encode request: " + err.Error()}
		}
	}
	status, hdr, raw, err := c.do(ctx, method, c.base()+"/"+method, token, ct, body)
	if err != nil {
		return err
	}
	if status == http.StatusTooManyRequests {
		return &Error{Method: method, Status: status, Code: "ratelimited", RetryAfter: retryAfter(hdr.Get("Retry-After"))}
	}
	var r apiResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		if status < 400 {
			status = 0
		}
		return &Error{Method: method, Status: status, Code: "unreadable reply"}
	}
	if !r.OK {
		code := clip(r.Error, maxCode)
		if code == "" {
			code = "unknown_error"
		}
		return &Error{Method: method, Status: status, Code: code, RetryAfter: retryAfter(hdr.Get("Retry-After"))}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return &Error{Method: method, Code: "unreadable result"}
		}
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}

// AuthTest checks the token: the workspace and the app's bot user.
func (c *Client) AuthTest(ctx context.Context) (team, botUserID string, err error) {
	var out struct {
		TeamID string `json:"team_id"`
		UserID string `json:"user_id"`
	}
	if c.Token == "" {
		return "", "", &Error{Method: "auth.test", Code: "no token"}
	}
	err = c.call(ctx, "auth.test", struct{}{}, nil, c.Token, &out)
	return out.TeamID, out.UserID, err
}

// Revoke revokes the client's token (auth.revoke). For a bot token Slack
// deactivates the bot user, takes it out of its channels and removes the
// incoming webhooks made with it. The token is shared by every person who
// installed the app in that workspace: a host revokes it only when the last
// of them unlinks.
func (c *Client) Revoke(ctx context.Context) error {
	if c.Token == "" {
		return &Error{Method: "auth.revoke", Code: "no token"}
	}
	err := c.call(ctx, "auth.revoke", nil, url.Values{}, c.Token, nil)
	if e, ok := AsError(err); ok && (e.Code == "invalid_auth" || e.Code == "token_revoked" || e.Code == "account_inactive") {
		return nil // already gone
	}
	return err
}
