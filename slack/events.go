package slack

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxSkew is how old a signed request may be (Slack's guidance: five
// minutes), so a captured request can't be replayed later.
const MaxSkew = 5 * time.Minute

// ErrBadSignature means a request did not come from Slack, or came too late.
var ErrBadSignature = errors.New("slack: request signature does not match")

// Sign is the X-Slack-Signature of body sent at ts under the app's signing
// secret: "v0=" + hex(HMAC-SHA256("v0:" + ts + ":" + body)).
func Sign(signingSecret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(signingSecret))
	m.Write([]byte("v0:" + ts + ":"))
	m.Write(body)
	return "v0=" + hex.EncodeToString(m.Sum(nil))
}

// Verify checks a request Slack sent the host (Events API): its
// X-Slack-Request-Timestamp is within MaxSkew of now and its
// X-Slack-Signature matches body.
func Verify(signingSecret string, h http.Header, body []byte, now time.Time) error {
	if signingSecret == "" {
		return ErrBadSignature
	}
	ts := strings.TrimSpace(h.Get("X-Slack-Request-Timestamp"))
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	if d := now.Sub(time.Unix(sec, 0)); d > MaxSkew || d < -MaxSkew {
		return ErrBadSignature
	}
	if !hmac.Equal([]byte(Sign(signingSecret, ts, body)), []byte(strings.TrimSpace(h.Get("X-Slack-Signature")))) {
		return ErrBadSignature
	}
	return nil
}

// Event is the part of an Events API request a host linking chats reads.
type Event struct {
	// Type is "url_verification" (answer with Challenge) or "event_callback".
	Type      string `json:"type"`
	Challenge string `json:"challenge,omitempty"`
	TeamID    string `json:"team_id,omitempty"`
	APIAppID  string `json:"api_app_id,omitempty"`
	Event     struct {
		// Type is "app_uninstalled" or "tokens_revoked" for the events a
		// host needs.
		Type   string `json:"type"`
		Tokens struct {
			OAuth []string `json:"oauth"`
			Bot   []string `json:"bot"`
		} `json:"tokens"`
	} `json:"event"`
}

// ParseEvent reads an Events API body.
func ParseEvent(body []byte) (Event, error) {
	var e Event
	err := json.Unmarshal(body, &e)
	return e, err
}

// Removed reports an event after which the app can't post in the workspace
// any more: the app was uninstalled, or its bot token was revoked.
func (e Event) Removed() bool {
	return e.Type == "event_callback" && (e.Event.Type == "app_uninstalled" || (e.Event.Type == "tokens_revoked" && len(e.Event.Tokens.Bot) > 0))
}
