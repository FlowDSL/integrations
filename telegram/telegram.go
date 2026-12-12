// Package telegram is a small client for the Telegram Bot API
// (https://core.telegram.org/bots/api, checked against Bot API 10.5 of
// 2026-11-22): sending a message to one chat, and receiving the updates a
// host needs to link a chat (getUpdates or a webhook).
//
// The bot token is a secret. It is part of every request URL, so this
// package never returns an error whose text could hold it: transport errors
// are reduced to a short, redacted description (see Error), and nothing here
// logs.
//
// What leaves the host: the message text, sent to Telegram's servers. Hosts
// that keep data in one region must tell people so (Telegram does not
// promise where it stores bot chats).
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
)

// DefaultBaseURL is Telegram's Bot API. A host may run its own Bot API
// server (https://github.com/tdlib/telegram-bot-api) and point BaseURL at it.
const DefaultBaseURL = "https://api.telegram.org"

// Client calls the Bot API as one bot.
type Client struct {
	// Token is the bot token from @BotFather. Never logged, never in an error.
	Token string
	// BaseURL defaults to DefaultBaseURL.
	BaseURL string
	// HTTP defaults to a client with a 60 second timeout.
	HTTP *http.Client
	// MaxRetryWait: when Telegram answers 429 with a retry_after no longer
	// than this, Send waits and tries that part once more. Zero never waits:
	// the caller reschedules (Error.RetryAfter).
	MaxRetryWait time.Duration
}

var defaultHTTP = &http.Client{Timeout: 60 * time.Second}

// Error is a Bot API error or a failed request. Its text never contains the
// bot token or the request URL.
type Error struct {
	Method string
	// Code is Telegram's error_code (the HTTP status). 0: the request did not
	// get an answer (network, timeout, unreadable reply).
	Code        int
	Description string
	// RetryAfter is parameters.retry_after on a 429.
	RetryAfter time.Duration
	// MigrateToChatID is parameters.migrate_to_chat_id: a group became a
	// supergroup with this id.
	MigrateToChatID int64
}

func (e *Error) Error() string {
	if e.Code == 0 {
		return fmt.Sprintf("telegram %s: %s", e.Method, e.Description)
	}
	s := fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
	if e.RetryAfter > 0 {
		s += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	return s
}

// RateLimited reports a 429 (flowdsl/integrations classifies it as
// RATE_LIMITED).
func (e *Error) RateLimited() bool { return e.Code == http.StatusTooManyRequests }

// Temporary reports an error worth retrying later: no answer, a 429 or a
// server error.
func (e *Error) Temporary() bool {
	return e.Code == 0 || e.Code == http.StatusTooManyRequests || e.Code >= 500
}

// Blocked reports that the person blocked the bot or deleted the chat:
// Telegram answers 403 ("Forbidden: bot was blocked by the user").
func (e *Error) Blocked() bool { return e.Code == http.StatusForbidden }

// ChatGone reports that messages can't reach the chat any more: blocked,
// or the chat doesn't exist for this bot. The link must be made again.
func (e *Error) ChatGone() bool {
	return e.Blocked() || (e.Code == http.StatusBadRequest && strings.Contains(strings.ToLower(e.Description), "chat not found"))
}

// Unwrap makes a gone chat an connect.ErrNeedsReconnect, so a node tells
// its host the profile is no longer usable.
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

type response struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  *struct {
		RetryAfter      int   `json:"retry_after"`
		MigrateToChatID int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// maxDescription caps what an error carries from Telegram.
const maxDescription = 200

func (c *Client) call(ctx context.Context, method string, params, out any) error {
	if c.Token == "" {
		return &Error{Method: method, Description: "no bot token"}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return &Error{Method: method, Description: "encode request: " + err.Error()}
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+c.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		// The URL holds the token: never pass this error on.
		return &Error{Method: method, Description: "bad base URL"}
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	res, err := hc.Do(req)
	if err != nil {
		// *url.Error carries the URL, and so the token. Keep only the
		// context's own error, which says nothing about the request.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("telegram %s: %w", method, ctxErr)
		}
		return &Error{Method: method, Description: "request failed"}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return &Error{Method: method, Description: "read reply failed"}
	}
	var r response
	if err := json.Unmarshal(raw, &r); err != nil {
		code := res.StatusCode
		if code < 400 {
			code = 0
		}
		return &Error{Method: method, Code: code, Description: "unreadable reply"}
	}
	if !r.OK {
		e := &Error{Method: method, Code: r.ErrorCode, Description: clip(r.Description, maxDescription)}
		if e.Code == 0 {
			e.Code = res.StatusCode
		}
		if r.Parameters != nil {
			e.RetryAfter = time.Duration(r.Parameters.RetryAfter) * time.Second
			e.MigrateToChatID = r.Parameters.MigrateToChatID
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		return &Error{Method: method, Code: 0, Description: "unreadable result"}
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// User is a Telegram user or bot.
type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

// Chat is the chat a message is in. Type is "private", "group",
// "supergroup" or "channel".
type Chat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

// Message is the part of a Telegram message this package reads.
type Message struct {
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from,omitempty"`
	Chat      Chat   `json:"chat"`
	Date      int64  `json:"date"`
	Text      string `json:"text,omitempty"`
}

// GetMe returns the bot itself: a cheap check that the token works.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	var u User
	err := c.call(ctx, "getMe", struct{}{}, &u)
	return u, err
}

// ChatID formats a numeric chat id for the API.
func ChatID(id int64) string { return strconv.FormatInt(id, 10) }
