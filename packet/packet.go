// Package packet holds Go types for the packets in ../packets/*.schema.json.
// The JSON schemas are the source of truth; packet_test.go fails when a
// schema property has no matching json tag here, or the other way round.
package packet

import "time"

// Address is an email address with an optional display name.
type Address struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// Approval proves the account owner approved a send in their name.
type Approval struct {
	By  string    `json:"by"`
	At  time.Time `json:"at"`
	Ref string    `json:"ref,omitempty"`
}

type EmailReceived struct {
	MessageID         string    `json:"messageId"`
	ThreadID          string    `json:"threadId"`
	InternetMessageID string    `json:"internetMessageId,omitempty"`
	From              Address   `json:"from"`
	To                []Address `json:"to,omitempty"`
	Cc                []Address `json:"cc,omitempty"`
	ReplyTo           []Address `json:"replyTo,omitempty"`
	Subject           string    `json:"subject"`
	ReceivedAt        time.Time `json:"receivedAt"`
	Snippet           string    `json:"snippet,omitempty"`
	BodyText          string    `json:"bodyText,omitempty"`
	HasAttachments    bool      `json:"hasAttachments,omitempty"`
	IsRead            bool      `json:"isRead,omitempty"`
	Importance        string    `json:"importance,omitempty"`
	Folder            string    `json:"folder,omitempty"`
	Labels            []string  `json:"labels,omitempty"`
	WebLink           string    `json:"webLink,omitempty"`
}

// RecentMailRequested asks mail-list-recent for the newest emails. Zero
// values use the node's settings.
type RecentMailRequested struct {
	Limit  int    `json:"limit,omitempty"`
	Folder string `json:"folder,omitempty"`
}

// RecentMail is the newest emails in a folder, newest first.
type RecentMail struct {
	Folder   string          `json:"folder"`
	Messages []EmailReceived `json:"messages"`
}

type ThreadMessage struct {
	MessageID string    `json:"messageId"`
	From      Address   `json:"from"`
	To        []Address `json:"to,omitempty"`
	Cc        []Address `json:"cc,omitempty"`
	SentAt    time.Time `json:"sentAt"`
	BodyText  string    `json:"bodyText,omitempty"`
	FromOwner bool      `json:"fromOwner,omitempty"`
}

type MailThread struct {
	ThreadID string          `json:"threadId"`
	Messages []ThreadMessage `json:"messages"`
}

type MailChangeRequested struct {
	MessageID      string `json:"messageId"`
	Label          string `json:"label,omitempty"`
	Folder         string `json:"folder,omitempty"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type MailChanged struct {
	MessageID string `json:"messageId"`
	Change    string `json:"change"`
	Label     string `json:"label,omitempty"`
	Folder    string `json:"folder,omitempty"`
}

type DraftRequested struct {
	InReplyTo string `json:"inReplyTo,omitempty"`
	// To may be left empty for a reply: it then goes to the original's
	// Reply-To, else its sender (mail.ReplyRecipients).
	To []Address `json:"to,omitempty"`
	Cc []Address `json:"cc,omitempty"`
	// Subject may be left empty for a reply: it is then "Re: " and the
	// original's subject.
	Subject        string `json:"subject,omitempty"`
	BodyText       string `json:"bodyText"`
	Language       string `json:"language,omitempty"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type DraftSaved struct {
	DraftID  string `json:"draftId"`
	ThreadID string `json:"threadId,omitempty"`
	WebLink  string `json:"webLink,omitempty"`
}

type DraftApproved struct {
	DraftID        string   `json:"draftId"`
	Approval       Approval `json:"approval"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

type ForwardApproved struct {
	MessageID      string    `json:"messageId"`
	To             []Address `json:"to"`
	Comment        string    `json:"comment,omitempty"`
	Approval       Approval  `json:"approval"`
	IdempotencyKey string    `json:"idempotencyKey"`
}

type MailSent struct {
	MessageID string    `json:"messageId"`
	SentAt    time.Time `json:"sentAt"`
}

type TimeRange struct {
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	TimeZone string    `json:"timeZone,omitempty"`
}

type BusySlot struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Status string    `json:"status"`
}

type BusySlots struct {
	Start time.Time  `json:"start"`
	End   time.Time  `json:"end"`
	Busy  []BusySlot `json:"busy"`
}

// EventRequested is an event a flow proposes. An approval step adds the
// owner's approval and makes it an EventApproved.
type EventRequested struct {
	Title           string    `json:"title"`
	Start           time.Time `json:"start"`
	End             time.Time `json:"end"`
	AllDay          bool      `json:"allDay,omitempty"`
	TimeZone        string    `json:"timeZone,omitempty"`
	Location        string    `json:"location,omitempty"`
	Attendees       []Address `json:"attendees,omitempty"`
	Notes           string    `json:"notes,omitempty"`
	SourceMessageID string    `json:"sourceMessageId,omitempty"`
	IdempotencyKey  string    `json:"idempotencyKey"`
}

// EventApproved is an EventRequested with the owner's approval: what
// flowdsl/calendar-create-event takes.
type EventApproved struct {
	Title           string    `json:"title"`
	Start           time.Time `json:"start"`
	End             time.Time `json:"end"`
	AllDay          bool      `json:"allDay,omitempty"`
	TimeZone        string    `json:"timeZone,omitempty"`
	Location        string    `json:"location,omitempty"`
	Attendees       []Address `json:"attendees,omitempty"`
	Notes           string    `json:"notes,omitempty"`
	SourceMessageID string    `json:"sourceMessageId,omitempty"`
	Approval        Approval  `json:"approval"`
	IdempotencyKey  string    `json:"idempotencyKey"`
}

type EventCreated struct {
	EventID string    `json:"eventId"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	AllDay  bool      `json:"allDay,omitempty"`
	WebLink string    `json:"webLink,omitempty"`
	Invited []string  `json:"invited,omitempty"`
}

type EventResponseApproved struct {
	EventID        string     `json:"eventId"`
	Response       string     `json:"response"`
	Comment        string     `json:"comment,omitempty"`
	ProposedStart  *time.Time `json:"proposedStart,omitempty"`
	ProposedEnd    *time.Time `json:"proposedEnd,omitempty"`
	Approval       Approval   `json:"approval"`
	IdempotencyKey string     `json:"idempotencyKey"`
}

type EventResponded struct {
	EventID  string    `json:"eventId"`
	Response string    `json:"response"`
	SentAt   time.Time `json:"sentAt"`
}

// ChatMessageRequested is a message for the chat the owner linked
// (flowdsl/telegram-send). Text is plain: the node escapes it.
type ChatMessageRequested struct {
	Title          string `json:"title,omitempty"`
	Text           string `json:"text"`
	LinkURL        string `json:"linkUrl,omitempty"`
	LinkText       string `json:"linkText,omitempty"`
	Silent         bool   `json:"silent,omitempty"`
	IdempotencyKey string `json:"idempotencyKey"`
}

// ChatMessageSent is what flowdsl/telegram-send delivered.
type ChatMessageSent struct {
	MessageIDs []string `json:"messageIds"`
	Truncated  bool     `json:"truncated"`
}
