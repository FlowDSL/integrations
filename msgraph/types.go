package msgraph

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flowdsl/integrations/packet"
)

// IdempotencyProperty is the single-value extended property that stamps a
// draft, forward or event with the packet's idempotencyKey. Before creating
// one, the client looks for an item carrying the same key, so a retried run
// finds what the first attempt made instead of making it twice.
const IdempotencyProperty = "String {3d1f0c6a-8f2b-4e5a-9c7d-1b6e2a4f5c80} Name flowdsl.idempotencyKey"

// GroupProperty stamps an event with the flow's groupKey (one trip's
// flights and hotel), in the same property namespace as
// IdempotencyProperty, so FindEvents finds the events a flow made together.
const GroupProperty = "String {3d1f0c6a-8f2b-4e5a-9c7d-1b6e2a4f5c80} Name flowdslGroupKey"

type emailAddress struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

type recipient struct {
	EmailAddress emailAddress `json:"emailAddress"`
}

type itemBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type extendedProperty struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type message struct {
	ID                string      `json:"id"`
	ConversationID    string      `json:"conversationId"`
	InternetMessageID string      `json:"internetMessageId"`
	From              *recipient  `json:"from"`
	ToRecipients      []recipient `json:"toRecipients"`
	CcRecipients      []recipient `json:"ccRecipients"`
	ReplyTo           []recipient `json:"replyTo"`
	Subject           string      `json:"subject"`
	ReceivedDateTime  time.Time   `json:"receivedDateTime"`
	SentDateTime      time.Time   `json:"sentDateTime"`
	BodyPreview       string      `json:"bodyPreview"`
	Body              *itemBody   `json:"body"`
	HasAttachments    bool        `json:"hasAttachments"`
	IsRead            bool        `json:"isRead"`
	IsDraft           bool        `json:"isDraft"`
	Importance        string      `json:"importance"`
	ParentFolderID    string      `json:"parentFolderId"`
	Categories        []string    `json:"categories"`
	WebLink           string      `json:"webLink"`
}

type messagePage struct {
	Value    []message `json:"value"`
	NextLink string    `json:"@odata.nextLink"`
}

// Fields asked for when listing messages. The body is added only when the
// node's includeBody is on.
const messageSelect = "id,conversationId,internetMessageId,from,toRecipients,ccRecipients,replyTo,subject,receivedDateTime,sentDateTime,bodyPreview,hasAttachments,isRead,importance,parentFolderId,categories,webLink"

// The Prefer value that makes Graph return message bodies as plain text.
const preferText = `outlook.body-content-type="text"`

func addr(r *recipient) packet.Address {
	if r == nil {
		return packet.Address{}
	}
	return packet.Address{Name: r.EmailAddress.Name, Address: r.EmailAddress.Address}
}

func addrs(rs []recipient) []packet.Address {
	if len(rs) == 0 {
		return nil
	}
	out := make([]packet.Address, 0, len(rs))
	for i := range rs {
		out = append(out, addr(&rs[i]))
	}
	return out
}

func recipients(as []packet.Address) []recipient {
	out := make([]recipient, 0, len(as))
	for _, a := range as {
		out = append(out, recipient{EmailAddress: emailAddress{Name: a.Name, Address: a.Address}})
	}
	return out
}

// cut shortens s to at most n characters, on a rune boundary.
func cut(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

func (m *message) emailReceived(folder string, includeBody bool, maxBody int) packet.EmailReceived {
	e := packet.EmailReceived{
		MessageID:         m.ID,
		ThreadID:          m.ConversationID,
		InternetMessageID: m.InternetMessageID,
		From:              addr(m.From),
		To:                addrs(m.ToRecipients),
		Cc:                addrs(m.CcRecipients),
		ReplyTo:           addrs(m.ReplyTo),
		Subject:           m.Subject,
		ReceivedAt:        m.ReceivedDateTime.UTC(),
		Snippet:           cut(m.BodyPreview, 500),
		HasAttachments:    m.HasAttachments,
		IsRead:            m.IsRead,
		Importance:        strings.ToLower(m.Importance),
		Folder:            folder,
		Labels:            m.Categories,
		WebLink:           m.WebLink,
	}
	if includeBody && m.Body != nil {
		e.BodyText = cut(m.Body.Content, maxBody)
	}
	return e
}
