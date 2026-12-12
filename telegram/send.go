package telegram

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"
)

// MaxText is the Bot API's limit for one message: "1-4096 characters after
// entities parsing" (sendMessage). Lengths here are counted in UTF-16 code
// units, the unit Telegram counts entity offsets in, which is never fewer
// than the characters: a text that fits by this count fits Telegram's.
const MaxText = 4096

// MaxParts is how many messages one Text becomes at most. What doesn't fit
// is cut and ends with "…".
const MaxParts = 4

// MaxTitle is the longest title, in UTF-16 code units.
const MaxTitle = 200

// Text is one message as a sender writes it: plain text, no markup. Send
// escapes it, puts the title in bold, splits text longer than MaxText into
// up to MaxParts messages and adds the link as a button under the last one.
type Text struct {
	// Title, optional, is shown in bold on the first line.
	Title string
	// Body is the message. Required.
	Body string
	// LinkURL, optional, http or https, becomes a button with LinkText
	// ("Open" when empty) under the last message.
	LinkURL  string
	LinkText string
	// Silent delivers without a sound.
	Silent bool
}

// Sent is what Send delivered: one message id per part, in order.
type Sent struct {
	MessageIDs []int64
	// Truncated reports that the body did not fit in MaxParts messages.
	Truncated bool
}

// ErrEmpty is returned for a Text without a body.
var ErrEmpty = errors.New("telegram: the message has no text")

// ErrBadLink is returned for a LinkURL that isn't an absolute http(s) URL.
var ErrBadLink = errors.New("telegram: the link must be an http or https URL")

// Units counts s in UTF-16 code units.
func Units(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// EscapeHTML escapes text for parse_mode HTML: "All <, > and & symbols that
// are not a part of a tag or an HTML entity must be replaced with the
// corresponding HTML entities" (Bot API, Formatting options). Quotes are
// escaped too, so the result is also safe inside an attribute.
func EscapeHTML(s string) string {
	if !strings.ContainsAny(s, `<>&"`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		switch r {
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '&':
			b.WriteString("&amp;")
		case '"':
			b.WriteString("&quot;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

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

// Split cuts plain text into pieces of at most max UTF-16 code units each.
// It cuts after a blank line, else after a line break, else after a space,
// when one lies in the second half of the piece; otherwise between two
// characters. Pieces are never empty and never split a character.
func Split(s string, max int) []string {
	if max < 2 {
		max = 2
	}
	var out []string
	for s != "" {
		if Units(s) <= max {
			out = append(out, s)
			break
		}
		// end: the byte index where max units are reached.
		end, units := 0, 0
		for i, r := range s {
			u := utf16.RuneLen(r)
			if units+u > max {
				end = i
				break
			}
			units += u
		}
		cut := end
		window := s[:end]
		half := len(window) / 2
		for _, sep := range []string{"\n\n", "\n", " "} {
			if i := strings.LastIndex(window, sep); i >= half && i > 0 {
				cut = i + len(sep)
				break
			}
		}
		piece := strings.TrimRight(s[:cut], " \n")
		if piece == "" {
			piece = s[:cut]
		}
		out = append(out, piece)
		s = strings.TrimLeft(s[cut:], " \n")
	}
	return out
}

// Render turns t into the HTML texts Send sends, at most MaxParts of them,
// each within MaxText after entity parsing.
func Render(t Text) (parts []string, truncated bool, err error) {
	body := strings.TrimSpace(clean(t.Body))
	if body == "" {
		return nil, false, ErrEmpty
	}
	title := strings.TrimSpace(strings.ReplaceAll(clean(t.Title), "\n", " "))
	if Units(title) > MaxTitle {
		title = cutUnits(title, MaxTitle-1) + "…"
	}
	// Every piece leaves room for the title line, so the first one fits
	// with it.
	room := MaxText
	if title != "" {
		room -= Units(title) + 1
	}
	pieces := Split(body, room)
	if len(pieces) > MaxParts {
		pieces = pieces[:MaxParts]
		last := pieces[MaxParts-1]
		if Units(last) > room-1 {
			last = cutUnits(last, room-1)
		}
		pieces[MaxParts-1] = last + "…"
		truncated = true
	}
	for i, p := range pieces {
		h := EscapeHTML(p)
		if i == 0 && title != "" {
			h = "<b>" + EscapeHTML(title) + "</b>\n" + h
		}
		parts = append(parts, h)
	}
	return parts, truncated, nil
}

func cutUnits(s string, max int) string {
	units := 0
	for i, r := range s {
		u := utf16.RuneLen(r)
		if units+u > max {
			return s[:i]
		}
		units += u
	}
	return s
}

type linkPreview struct {
	IsDisabled bool `json:"is_disabled"`
}

type button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	// CallbackData is up to 64 bytes the bot gets back in a callback_query.
	CallbackData string `json:"callback_data,omitempty"`
}

type keyboard struct {
	InlineKeyboard [][]button `json:"inline_keyboard"`
}

type sendMessage struct {
	ChatID              string       `json:"chat_id"`
	Text                string       `json:"text"`
	ParseMode           string       `json:"parse_mode"`
	LinkPreviewOptions  *linkPreview `json:"link_preview_options,omitempty"`
	DisableNotification bool         `json:"disable_notification,omitempty"`
	ReplyMarkup         *keyboard    `json:"reply_markup,omitempty"`
}

func checkLink(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(raw) > 2048 {
		return ErrBadLink
	}
	return nil
}

// Send sends t to the chat as one or more messages (Render), in order, with
// link previews off. On an error, Sent holds the parts already delivered:
// sending again repeats them. A 429 is waited out once per part when its
// retry_after is within MaxRetryWait.
func (c *Client) Send(ctx context.Context, chatID string, t Text) (Sent, error) {
	if chatID == "" {
		return Sent{}, &Error{Method: "sendMessage", Code: 400, Description: "no chat id"}
	}
	if err := checkLink(t.LinkURL); err != nil {
		return Sent{}, err
	}
	parts, truncated, err := Render(t)
	if err != nil {
		return Sent{}, err
	}
	out := Sent{Truncated: truncated}
	for i, p := range parts {
		req := sendMessage{ChatID: chatID, Text: p, ParseMode: "HTML", LinkPreviewOptions: &linkPreview{IsDisabled: true},
			DisableNotification: t.Silent || i > 0}
		if i == len(parts)-1 && t.LinkURL != "" {
			label := strings.TrimSpace(clean(t.LinkText))
			if label == "" {
				label = "Open"
			}
			req.ReplyMarkup = &keyboard{InlineKeyboard: [][]button{{{Text: cutUnits(label, 64), URL: t.LinkURL}}}}
		}
		m, err := c.sendOne(ctx, req)
		if err != nil {
			return out, err
		}
		out.MessageIDs = append(out.MessageIDs, m.MessageID)
	}
	return out, nil
}

func (c *Client) sendOne(ctx context.Context, req sendMessage) (Message, error) {
	var m Message
	err := c.call(ctx, "sendMessage", req, &m)
	if e, ok := AsError(err); ok && e.RateLimited() && e.RetryAfter > 0 && e.RetryAfter <= c.MaxRetryWait {
		t := time.NewTimer(e.RetryAfter)
		select {
		case <-ctx.Done():
			t.Stop()
			return m, err
		case <-t.C:
		}
		err = c.call(ctx, "sendMessage", req, &m)
	}
	return m, err
}

// SendPlain sends one short message without a title or link, e.g. a bot's
// reply to /start.
func (c *Client) SendPlain(ctx context.Context, chatID, text string) error {
	_, err := c.Send(ctx, chatID, Text{Body: text})
	return err
}
