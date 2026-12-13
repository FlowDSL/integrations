package slack

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits from Block Kit (read 2026-12-13): a section's text is at most 3000
// characters, a header's 150, a button's 75 and its URL 3000; a message has
// at most 50 blocks. chat.postMessage recommends a top-level text of at most
// 4000 characters.
const (
	MaxSection  = 3000
	MaxTitle    = 150
	MaxLinkText = 75
	MaxLinkURL  = 3000
	// MaxParts is how many sections one Text's body becomes at most. What
	// doesn't fit is cut and ends with "…".
	MaxParts = 4
	// MaxFallback caps the top-level text (notifications, old clients).
	MaxFallback = 3000
)

// Text is one message as a sender writes it: plain text, no markup. It is
// sent as Block Kit plain_text, so markup and mentions in it show as typed
// and never ping anyone.
type Text struct {
	// Title, optional, is a header on top.
	Title string
	// Body is the message. Required.
	Body string
	// LinkURL, optional, http or https, becomes a button with LinkText
	// ("Open" when empty) under the message.
	LinkURL  string
	LinkText string
}

// Sent is what a send delivered.
type Sent struct {
	// TS is the message's timestamp id (chat.postMessage only; a webhook
	// returns none).
	TS string
	// Channel is the conversation it went to (chat.postMessage only).
	Channel string
	// Truncated reports that the body did not fit in MaxParts sections.
	Truncated bool
}

// ErrEmpty is returned for a Text without a body.
var ErrEmpty = errors.New("slack: the message has no text")

// ErrBadLink is returned for a LinkURL that isn't an absolute http(s) URL.
var ErrBadLink = errors.New("slack: the link must be an http or https URL")

// ErrBadWebhook is returned for a webhook URL that isn't on hooks.slack.com.
var ErrBadWebhook = errors.New("slack: not a Slack incoming webhook URL")

// clean makes text safe to send: valid UTF-8, no NUL or other control
// characters except newline and tab, CRLF folded to LF.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// escape escapes the three characters Slack's text formatting reserves
// (&, <, >), for the top-level fallback text.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// cut returns s cut to at most max characters, with "…" when it was cut.
func cut(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// Split cuts plain text into pieces of at most max characters each. It cuts
// after a line break, else after a space, when one lies in the second half
// of the piece; otherwise between two characters.
func Split(s string, max int) []string {
	if max < 2 {
		max = 2
	}
	var out []string
	r := []rune(s)
	for len(r) > 0 {
		if len(r) <= max {
			out = append(out, string(r))
			break
		}
		end := max
		for i := max; i > max/2; i-- {
			if r[i-1] == '\n' || r[i-1] == ' ' {
				end = i
				break
			}
		}
		out = append(out, string(r[:end]))
		r = r[end:]
	}
	return out
}

type textObject struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Emoji *bool  `json:"emoji,omitempty"`
}

type element struct {
	Type     string     `json:"type"`
	Text     textObject `json:"text"`
	URL      string     `json:"url,omitempty"`
	ActionID string     `json:"action_id,omitempty"`
}

type block struct {
	Type     string      `json:"type"`
	Text     *textObject `json:"text,omitempty"`
	Elements []element   `json:"elements,omitempty"`
}

// Payload is the message body for chat.postMessage or a webhook.
type Payload struct {
	Channel     string  `json:"channel,omitempty"`
	Text        string  `json:"text"`
	Blocks      []block `json:"blocks"`
	UnfurlLinks bool    `json:"unfurl_links"`
	UnfurlMedia bool    `json:"unfurl_media"`
}

// Build turns t into a message: a header with the title, the body as up to
// MaxParts plain-text sections and the link as a button, link previews off.
func Build(t Text) (Payload, bool, error) {
	body := strings.TrimSpace(clean(t.Body))
	if body == "" {
		return Payload{}, false, ErrEmpty
	}
	if t.LinkURL != "" {
		u, err := url.Parse(t.LinkURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(t.LinkURL) > MaxLinkURL {
			return Payload{}, false, ErrBadLink
		}
	}
	no := false
	var p Payload
	title := strings.TrimSpace(strings.ReplaceAll(clean(t.Title), "\n", " "))
	if title != "" {
		p.Blocks = append(p.Blocks, block{Type: "header", Text: &textObject{Type: "plain_text", Text: cut(title, MaxTitle), Emoji: &no}})
	}
	parts := Split(body, MaxSection)
	truncated := false
	if len(parts) > MaxParts {
		parts, truncated = parts[:MaxParts], true
		last := []rune(parts[MaxParts-1])
		if len(last) >= MaxSection {
			last = last[:MaxSection-1]
		}
		parts[MaxParts-1] = string(last) + "…"
	}
	for _, s := range parts {
		p.Blocks = append(p.Blocks, block{Type: "section", Text: &textObject{Type: "plain_text", Text: s, Emoji: &no}})
	}
	if t.LinkURL != "" {
		label := strings.TrimSpace(clean(t.LinkText))
		if label == "" {
			label = "Open"
		}
		p.Blocks = append(p.Blocks, block{Type: "actions", Elements: []element{{
			Type: "button", Text: textObject{Type: "plain_text", Text: cut(label, MaxLinkText), Emoji: &no},
			URL: t.LinkURL, ActionID: "open",
		}}})
	}
	fallback := body
	if title != "" {
		fallback = title + "\n" + body
	}
	p.Text = escape(cut(fallback, MaxFallback))
	return p, truncated, nil
}

// PostMessage sends t to channel as the app (chat.postMessage, scope
// chat:write). channel is a channel id the app is in, or a person's member
// id: Slack then opens the app's direct message with them.
func (c *Client) PostMessage(ctx context.Context, channel string, t Text) (Sent, error) {
	p, truncated, err := Build(t)
	if err != nil {
		return Sent{}, err
	}
	if c.Token == "" {
		return Sent{}, &Error{Method: "chat.postMessage", Code: "no token"}
	}
	if channel == "" {
		return Sent{}, &Error{Method: "chat.postMessage", Code: "channel_not_found"}
	}
	p.Channel = channel
	var out struct {
		TS      string `json:"ts"`
		Channel string `json:"channel"`
	}
	err = c.retrying(ctx, func() error { return c.call(ctx, "chat.postMessage", p, nil, c.Token, &out) })
	if err != nil {
		return Sent{}, err
	}
	return Sent{TS: out.TS, Channel: out.Channel, Truncated: truncated}, nil
}

// PostWebhook sends t to the channel an incoming webhook was made for. The
// webhook answers "ok" with 200, or an error string (invalid_payload,
// channel_not_found, no_service…) with a 4xx status.
func (c *Client) PostWebhook(ctx context.Context, webhookURL string, t Text) (Sent, error) {
	if !ValidWebhookURL(webhookURL) {
		return Sent{}, ErrBadWebhook
	}
	p, truncated, err := Build(t)
	if err != nil {
		return Sent{}, err
	}
	body, err := json.Marshal(p)
	if err != nil {
		return Sent{}, &Error{Method: "webhook", Code: "encode request: " + err.Error()}
	}
	target := webhookURL
	if c.BaseURL != "" {
		// Tests: the same path on a fake server.
		u, _ := url.Parse(webhookURL)
		target = strings.TrimRight(c.BaseURL, "/") + u.Path
	}
	err = c.retrying(ctx, func() error {
		status, hdr, raw, err := c.do(ctx, "webhook", target, "", "application/json", body)
		if err != nil {
			return err
		}
		if status == http.StatusOK {
			return nil
		}
		code := strings.TrimSpace(clip(string(raw), maxCode))
		if code == "" || strings.ContainsAny(code, " <{") {
			code = http.StatusText(status)
		}
		return &Error{Method: "webhook", Status: status, Code: code, RetryAfter: retryAfter(hdr.Get("Retry-After"))}
	})
	if err != nil {
		return Sent{}, err
	}
	return Sent{Truncated: truncated}, nil
}

// retrying runs send, and once more after a 429 whose Retry-After is within
// MaxRetryWait.
func (c *Client) retrying(ctx context.Context, send func() error) error {
	err := send()
	e, ok := AsError(err)
	if !ok || !e.RateLimited() || c.MaxRetryWait <= 0 || e.RetryAfter > c.MaxRetryWait {
		return err
	}
	wait := e.RetryAfter
	if wait <= 0 {
		wait = time.Second
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
	}
	return send()
}
