package msgraph

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Microsoft Teams through Graph with the person's delegated token (read
// 2026-12-13, learn.microsoft.com/graph/api/channel-post-messages and
// chat-post-messages): a message is posted as the signed-in person, never as
// a bot; work and school accounts only ("Not supported" for personal
// accounts); Graph can't create a chat, so a chat must already exist.
//
// Scopes, delegated, none needing an administrator's consent:
// ChannelMessage.Send (post in a channel), ChatMessage.Send (post in a
// chat), and to list where: Team.ReadBasic.All (joined teams),
// Channel.ReadBasic.All (their channels), Chat.ReadBasic (chats).

// Team is a team the person is a member of.
type Team struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

// Channel is a channel of a team. MembershipType is "standard", "private"
// or "shared".
type Channel struct {
	ID             string `json:"id"`
	DisplayName    string `json:"displayName"`
	MembershipType string `json:"membershipType,omitempty"`
}

// Chat is a chat the person is in. ChatType is "oneOnOne", "group" or
// "meeting"; Topic is empty for most one-on-one chats.
type Chat struct {
	ID       string `json:"id"`
	Topic    string `json:"topic"`
	ChatType string `json:"chatType"`
}

// JoinedTeams lists the teams the person is a member of
// (GET /me/joinedTeams, Team.ReadBasic.All).
func (c *Client) JoinedTeams(ctx context.Context) ([]Team, error) {
	return list[Team](ctx, c, "/me/joinedTeams", url.Values{"$select": {"id,displayName"}})
}

// Channels lists a team's channels the person can see
// (GET /teams/{id}/channels, Channel.ReadBasic.All).
func (c *Client) Channels(ctx context.Context, teamID string) ([]Channel, error) {
	if teamID == "" {
		return nil, errors.New("msgraph: no team id")
	}
	return list[Channel](ctx, c, "/teams/"+url.PathEscape(teamID)+"/channels", url.Values{"$select": {"id,displayName,membershipType"}})
}

// GroupChats lists the person's group chats (GET /me/chats, Chat.ReadBasic),
// newest pages first, up to the client's page limit. One-on-one and meeting
// chats are left out: a message there would look like the person writing to
// someone else.
func (c *Client) GroupChats(ctx context.Context) ([]Chat, error) {
	all, err := list[Chat](ctx, c, "/me/chats", url.Values{"$select": {"id,topic,chatType"}, "$top": {"50"}})
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, ch := range all {
		if ch.ChatType == "group" {
			out = append(out, ch)
		}
	}
	return out, nil
}

func list[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	var out []T
	for page := 0; page < c.maxPages && path != ""; page++ {
		var p struct {
			Value    []T    `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := c.call(ctx, http.MethodGet, path, q, nil, &p); err != nil {
			return nil, err
		}
		out = append(out, p.Value...)
		path, q = p.NextLink, nil
	}
	return out, nil
}

// ChatText is a message as a sender writes it: plain text, no markup.
// TeamsHTML escapes it.
type ChatText struct {
	// Title, optional, is shown in bold on the first line.
	Title string
	// Body is the message. Required.
	Body string
	// LinkURL, optional, http or https, is a link with LinkText ("Open" when
	// empty) under the message.
	LinkURL  string
	LinkText string
}

// MaxTeamsBody caps a message's body, in characters. Graph's own limit is
// not stated in its reference; this keeps a message well under the size
// Teams shows in full.
const MaxTeamsBody = 12000

// MaxTeamsTitle caps the title, in characters.
const MaxTeamsTitle = 200

// ErrEmpty is returned for a ChatText without a body.
var ErrEmpty = errors.New("msgraph: the message has no text")

// ErrBadLink is returned for a LinkURL that isn't an absolute http(s) URL.
var ErrBadLink = errors.New("msgraph: the link must be an http or https URL")

// TeamsHTML turns t into the HTML body of a chatMessage: the title in bold,
// the body escaped with line breaks kept, the link last. Markup in the text
// shows as typed. truncated reports a body cut at MaxTeamsBody.
func TeamsHTML(t ChatText) (body string, truncated bool, err error) {
	text := strings.TrimSpace(cleanText(t.Body))
	if text == "" {
		return "", false, ErrEmpty
	}
	if t.LinkURL != "" {
		u, err := url.Parse(t.LinkURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", false, ErrBadLink
		}
	}
	if utf8.RuneCountInString(text) > MaxTeamsBody {
		text, truncated = string([]rune(text)[:MaxTeamsBody-1])+"…", true
	}
	var b strings.Builder
	if title := strings.TrimSpace(strings.ReplaceAll(cleanText(t.Title), "\n", " ")); title != "" {
		if utf8.RuneCountInString(title) > MaxTeamsTitle {
			title = string([]rune(title)[:MaxTeamsTitle-1]) + "…"
		}
		b.WriteString("<p><strong>" + html.EscapeString(title) + "</strong></p>")
	}
	b.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</p>")
	if t.LinkURL != "" {
		label := strings.TrimSpace(cleanText(t.LinkText))
		if label == "" {
			label = "Open"
		}
		b.WriteString(`<p><a href="` + html.EscapeString(t.LinkURL) + `">` + html.EscapeString(label) + "</a></p>")
	}
	return b.String(), truncated, nil
}

func cleanText(s string) string {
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

// Posted is a sent chatMessage.
type Posted struct {
	ID        string
	Truncated bool
}

type chatMessageBody struct {
	Body struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body"`
}

func (c *Client) post(ctx context.Context, path string, t ChatText) (Posted, error) {
	content, truncated, err := TeamsHTML(t)
	if err != nil {
		return Posted{}, err
	}
	var in chatMessageBody
	in.Body.ContentType, in.Body.Content = "html", content
	var out struct {
		ID string `json:"id"`
	}
	if err := c.call(ctx, http.MethodPost, path, nil, in, &out); err != nil {
		return Posted{}, err
	}
	return Posted{ID: out.ID, Truncated: truncated}, nil
}

// PostChannelMessage posts t in a channel of a team, as the person
// (POST /teams/{team}/channels/{channel}/messages, ChannelMessage.Send).
func (c *Client) PostChannelMessage(ctx context.Context, teamID, channelID string, t ChatText) (Posted, error) {
	if teamID == "" || channelID == "" {
		return Posted{}, errors.New("msgraph: no team or channel id")
	}
	return c.post(ctx, "/teams/"+url.PathEscape(teamID)+"/channels/"+url.PathEscape(channelID)+"/messages", t)
}

// PostChatMessage posts t in an existing chat, as the person
// (POST /chats/{chat}/messages, ChatMessage.Send).
func (c *Client) PostChatMessage(ctx context.Context, chatID string, t ChatText) (Posted, error) {
	if chatID == "" {
		return Posted{}, errors.New("msgraph: no chat id")
	}
	return c.post(ctx, "/chats/"+url.PathEscape(chatID)+"/messages", t)
}

// TargetGone reports that the channel or chat can't be posted to any more:
// it was deleted (404), or the person left it or lost access (403). The
// account itself may still work: a host links the destination again rather
// than reconnecting the account.
func TargetGone(err error) bool {
	var ge *Error
	return errors.As(err, &ge) && (ge.Status == http.StatusNotFound || ge.Status == http.StatusForbidden)
}
