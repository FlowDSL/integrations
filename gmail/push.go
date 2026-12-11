package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/mail"
)

// Gmail push (Pub/Sub) is a wake-up for the cursor read, never the work:
// users.watch makes Gmail publish "this mailbox changed" to a topic, the
// host's webhook receives it and polls that mailbox sooner. Nothing about
// the mail travels in the notification, and how the poll then reads mail
// (history.list today) is not touched by it.
const (
	// WatchRenewEvery is how often the host should renew a watch. Gmail
	// expires a watch after about 7 days and recommends renewing daily.
	WatchRenewEvery = 24 * time.Hour
	// PushPublisher is the account Gmail publishes from. It needs the Pub/Sub
	// Publisher role on the topic.
	PushPublisher = "gmail-api-push@system.gserviceaccount.com"
)

var _ mail.Pusher = (*Client)(nil)

// Watch implements mail.Pusher: users.watch on the folder's label. The
// notifications are limited to that label, so mail that never reaches the
// folder (sent mail, drafts, other labels) doesn't wake the poll.
func (c *Client) Watch(ctx context.Context, opt mail.WatchOptions) (mail.Watch, error) {
	if !validTopic(opt.Topic) {
		return mail.Watch{}, errors.New("gmail: watch topic must be projects/<project>/topics/<topic>")
	}
	body := map[string]any{"topicName": opt.Topic}
	lid, err := c.labelID(ctx, opt.Folder, false)
	if err != nil {
		return mail.Watch{}, err
	}
	if lid != archive { // Archive has no label to filter by: watch everything
		body["labelIds"] = []string{lid}
		body["labelFilterBehavior"] = "INCLUDE"
	}
	var resp struct {
		Expiration string `json:"expiration"` // milliseconds since the epoch, as a string
	}
	if err := c.call(ctx, http.MethodPost, "/watch", nil, body, &resp); err != nil {
		return mail.Watch{}, err
	}
	ms, err := strconv.ParseInt(resp.Expiration, 10, 64)
	if err != nil {
		return mail.Watch{}, fmt.Errorf("gmail: watch answered with an unreadable expiration")
	}
	now := c.now().UTC()
	w := mail.Watch{ExpiresAt: time.UnixMilli(ms).UTC(), RenewAfter: now.Add(WatchRenewEvery)}
	if w.RenewAfter.After(w.ExpiresAt) {
		w.RenewAfter = now // already about to expire: renew at once
	}
	return w, nil
}

// Unwatch implements mail.Pusher: users.stop.
func (c *Client) Unwatch(ctx context.Context) error {
	return c.call(ctx, http.MethodPost, "/stop", nil, nil, nil)
}

func validTopic(t string) bool {
	p := strings.Split(t, "/")
	return len(p) == 4 && p[0] == "projects" && p[2] == "topics" && p[1] != "" && p[3] != ""
}

// Notification is what Gmail publishes: whose mailbox changed, and its
// historyId at that moment. The host uses only EmailAddress, to find the
// installations to wake; the poll's own cursor decides what is new.
type Notification struct {
	EmailAddress string `json:"emailAddress"`
	HistoryID    uint64 `json:"historyId"`
}

// ParsePush reads the body of a Pub/Sub push request (the envelope with
// message.data) and returns the Gmail notification in it. It does not
// authenticate the request: the host checks that first.
func ParsePush(body []byte) (Notification, error) {
	var env struct {
		Message struct {
			Data string `json:"data"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Message.Data == "" {
		return Notification{}, errors.New("gmail: not a Pub/Sub push message")
	}
	raw, err := base64.StdEncoding.DecodeString(env.Message.Data)
	if err != nil {
		if raw, err = base64.URLEncoding.DecodeString(env.Message.Data); err != nil {
			return Notification{}, errors.New("gmail: push data is not base64")
		}
	}
	var n Notification
	if err := json.Unmarshal(raw, &n); err != nil || n.EmailAddress == "" {
		return Notification{}, errors.New("gmail: push data is not a Gmail notification")
	}
	return n, nil
}
