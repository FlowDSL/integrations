package telegram

import (
	"context"
	"crypto/subtle"
	"net/http"
	"regexp"
	"strings"
)

// Update is one incoming update, with the kinds a host linking chats reads.
type Update struct {
	UpdateID int64 `json:"update_id"`
	// Message is a new message to the bot, e.g. "/start <code>".
	Message *Message `json:"message,omitempty"`
	// MyChatMember is the bot's own membership changing. "For private chats,
	// this update is received only when the bot is blocked or unblocked by
	// the user" (Bot API, Update).
	MyChatMember *ChatMemberUpdated `json:"my_chat_member,omitempty"`
	// CallbackQuery is a press on an inline button with callback data.
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

// ChatMemberUpdated is a change of a member's status in a chat.
type ChatMemberUpdated struct {
	Chat          Chat       `json:"chat"`
	From          User       `json:"from"`
	Date          int64      `json:"date"`
	NewChatMember ChatMember `json:"new_chat_member"`
	OldChatMember ChatMember `json:"old_chat_member"`
}

// ChatMember is the part of a chat member this package reads. Status is
// "creator", "administrator", "member", "restricted", "left" or "kicked".
type ChatMember struct {
	Status string `json:"status"`
	User   User   `json:"user"`
}

// Left reports a status after which the bot can't message the chat: the
// person blocked the bot ("kicked") or left.
func (m ChatMember) Left() bool { return m.Status == "kicked" || m.Status == "left" }

// CallbackQuery is a press on an inline keyboard button.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data,omitempty"`
}

// UpdateKinds are the allowed_updates a chat-linking host asks for.
var UpdateKinds = []string{"message", "my_chat_member", "callback_query"}

// GetUpdates long-polls for updates after offset (the last update_id seen
// plus one), waiting up to timeoutSeconds (0-50). It does not work while a
// webhook is set ("This method will not work if an outgoing webhook is set
// up"), and only one process may poll a bot at a time.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSeconds int) ([]Update, error) {
	if timeoutSeconds < 0 {
		timeoutSeconds = 0
	}
	if timeoutSeconds > 50 {
		timeoutSeconds = 50
	}
	var out []Update
	err := c.call(ctx, "getUpdates", struct {
		Offset         int64    `json:"offset,omitempty"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{offset, timeoutSeconds, UpdateKinds}, &out)
	return out, err
}

// Webhook is a setWebhook request.
type Webhook struct {
	// URL is the HTTPS endpoint; Telegram accepts ports 443, 80, 88 and 8443.
	URL string
	// SecretToken, 1-256 of A-Z a-z 0-9 _ -, comes back in the
	// X-Telegram-Bot-Api-Secret-Token header of every call (CheckSecret).
	SecretToken string
	// DropPending drops the updates waiting on Telegram (kept at most 24
	// hours).
	DropPending bool
	// MaxConnections 1-100, Telegram's default 40 when 0.
	MaxConnections int
}

var secretTokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// ValidSecretToken reports whether s is a valid webhook secret token.
func ValidSecretToken(s string) bool { return secretTokenRE.MatchString(s) }

// SetWebhook sets the bot's webhook for UpdateKinds.
func (c *Client) SetWebhook(ctx context.Context, w Webhook) error {
	if !ValidSecretToken(w.SecretToken) {
		return &Error{Method: "setWebhook", Code: 400, Description: "secret token must be 1-256 of A-Z a-z 0-9 _ -"}
	}
	return c.call(ctx, "setWebhook", struct {
		URL            string   `json:"url"`
		SecretToken    string   `json:"secret_token"`
		AllowedUpdates []string `json:"allowed_updates"`
		DropPending    bool     `json:"drop_pending_updates,omitempty"`
		MaxConnections int      `json:"max_connections,omitempty"`
	}{w.URL, w.SecretToken, UpdateKinds, w.DropPending, w.MaxConnections}, nil)
}

// DeleteWebhook removes the webhook (so GetUpdates works again).
func (c *Client) DeleteWebhook(ctx context.Context, dropPending bool) error {
	return c.call(ctx, "deleteWebhook", struct {
		DropPending bool `json:"drop_pending_updates,omitempty"`
	}{dropPending}, nil)
}

// SecretHeader is the header Telegram sends the webhook's secret token in.
const SecretHeader = "X-Telegram-Bot-Api-Secret-Token"

// CheckSecret reports, in constant time, whether a webhook request carries
// the secret token set with SetWebhook. An empty secret never matches.
func CheckSecret(r *http.Request, secret string) bool {
	got := r.Header.Get(SecretHeader)
	if secret == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
}

// MaxStartPayload is the deep-link parameter's limit: "up to 64 characters
// long", of "A-Z, a-z, 0-9, _ and -" (Bot API, Deep linking).
const MaxStartPayload = 64

var payloadRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidStartPayload reports whether s can be a deep-link start parameter.
func ValidStartPayload(s string) bool { return payloadRE.MatchString(s) }

// StartLink is the deep link that opens the bot and sends "/start payload"
// when the person presses Start.
func StartLink(botUsername, payload string) string {
	return "https://t.me/" + strings.TrimPrefix(botUsername, "@") + "?start=" + payload
}

// StartPayload reads "/start <payload>" (or "/start@bot <payload>"). ok is
// false for any other text; payload is "" for a bare /start. A payload that
// isn't a valid deep-link parameter is returned as is: the caller decides.
func StartPayload(text string) (payload string, ok bool) {
	cmd, rest := Command(text)
	if cmd != "start" {
		return "", false
	}
	return rest, true
}

// Command splits a message into its bot command (without the slash and
// without an @botname suffix, lower case) and the rest, trimmed. cmd is ""
// when the text doesn't start with a command.
func Command(text string) (cmd, rest string) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", ""
	}
	head, rest, _ := strings.Cut(text, " ")
	head = strings.TrimPrefix(head, "/")
	head, _, _ = strings.Cut(head, "@")
	return strings.ToLower(head), strings.TrimSpace(rest)
}
