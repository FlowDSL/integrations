// Package packet holds Go types for the packets in ../packets/*.schema.json.
// The JSON schemas are the source of truth; packet_test.go fails when a
// schema property has no matching json tag here, or the other way round.
package packet

import (
	"encoding/json"
	"time"
)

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

// MailListRequested asks mail-list for the emails of a time window. Zero
// values use the node's settings; after and before are RFC 3339 times.
type MailListRequested struct {
	After         string   `json:"after,omitempty"`
	Before        string   `json:"before,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	Folder        string   `json:"folder,omitempty"`
	ExcludeLabels []string `json:"excludeLabels,omitempty"`
}

// MailList is the emails of a window, in the order asked. More says the
// window may hold others the limit left out.
type MailList struct {
	Folder   string          `json:"folder"`
	Messages []EmailReceived `json:"messages"`
	More     bool            `json:"more"`
}

// MailBatchRequested is a list of changes to the owner's mailbox, applied
// in order by mail-batch. Each change's key is IdempotencyKey, its position
// and its op, so a retried batch repeats none of them.
type MailBatchRequested struct {
	Changes        []MailBatchChange `json:"changes"`
	IdempotencyKey string            `json:"idempotencyKey"`
}

// MailBatchChange is one change: move the email to a folder ("Archive"
// archives it), label it, save a reply draft in its thread, or save a new
// draft to one address (compose). A change may
// carry fields of its own for the flow (a line the person read); mail-batch
// ignores them.
type MailBatchChange struct {
	MessageID string `json:"messageId,omitempty"`
	Op        string `json:"op"` // move · label · draft · compose
	Folder    string `json:"folder,omitempty"`
	Label     string `json:"label,omitempty"`
	BodyText  string `json:"bodyText,omitempty"`
	// compose: a new draft (not a reply) to one address, with a subject.
	// Ref is the flow's own id for it (a payment, an invoice), which makes
	// its idempotency key: a retried batch finds the draft again.
	To      string `json:"to,omitempty"`
	ToName  string `json:"toName,omitempty"`
	Subject string `json:"subject,omitempty"`
	Ref     string `json:"ref,omitempty"`
}

// UnmarshalJSON reads a change and ignores fields it doesn't know (a change
// comes from a list the flow built for the person), so the strict decode of
// the request stops at the list.
func (c *MailBatchChange) UnmarshalJSON(b []byte) error {
	type plain MailBatchChange
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*c = MailBatchChange(p)
	return nil
}

// MailBatchDone says what mail-batch did: how many changes went through,
// and the ones that failed with a code (never the email's content).
type MailBatchDone struct {
	Changed int               `json:"changed"`
	Drafts  int               `json:"drafts"`
	Failed  []MailBatchFailed `json:"failed"`
}

type MailBatchFailed struct {
	MessageID string `json:"messageId"`
	Ref       string `json:"ref,omitempty"`
	Op        string `json:"op"`
	Code      string `json:"code"`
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

// CalendarEvents is what flowdsl/calendar-list-events returns: the events
// of the owner's own calendars that overlap [Start, End), earliest first.
// Calendars lists the calendar ids read. Truncated is true when there were
// more events than the node's maxEvents; the earliest ones are kept.
type CalendarEvents struct {
	Start     time.Time       `json:"start"`
	End       time.Time       `json:"end"`
	TimeZone  string          `json:"timeZone,omitempty"`
	Calendars []string        `json:"calendars"`
	Events    []CalendarEvent `json:"events"`
	Truncated bool            `json:"truncated,omitempty"`
}

// CalendarEvent is one event (one occurrence of a recurring one). A private
// event carries only its id, calendar, times, showAs and myResponse: its
// title, place, people and text are never read into the packet.
//
// Title, Location, Attendees and Description are text other people wrote
// (an invitation is text from outside): a host screens them before a model
// sees them.
type CalendarEvent struct {
	EventID    string `json:"eventId"`
	CalendarID string `json:"calendarId"`
	// Start and End are instants. For an all-day event they are the first
	// instants of its first day and of the day after its last day, in the
	// range's time zone; StartDate and EndDate name those days (EndDate is
	// exclusive, as Google and Graph write it).
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	AllDay    bool      `json:"allDay,omitempty"`
	StartDate string    `json:"startDate,omitempty"`
	EndDate   string    `json:"endDate,omitempty"`
	Private   bool      `json:"private"`
	// ShowAs: busy, free, tentative, outOfOffice or workingElsewhere.
	ShowAs string `json:"showAs"`
	// MyResponse is the owner's answer: organizer, accepted, tentative,
	// declined or none (not answered).
	MyResponse    string     `json:"myResponse"`
	Title         string     `json:"title,omitempty"`
	Location      string     `json:"location,omitempty"`
	Organizer     *Address   `json:"organizer,omitempty"`
	Attendees     []Attendee `json:"attendees,omitempty"`
	AttendeeCount int        `json:"attendeeCount,omitempty"`
	// OnlineMeeting says the event has a video call. The join link is never
	// returned: it lets anyone who has it into the call.
	OnlineMeeting bool   `json:"onlineMeeting,omitempty"`
	Recurring     bool   `json:"recurring,omitempty"`
	SeriesID      string `json:"seriesId,omitempty"`
	// Description is the event's text, plain, cut to the node's
	// maxDescriptionChars. Only when the node's includeDescription is on.
	Description string `json:"description,omitempty"`
	WebLink     string `json:"webLink,omitempty"`
}

// Attendee is a guest other than the owner. Response: accepted, tentative,
// declined or none.
type Attendee struct {
	Name     string `json:"name,omitempty"`
	Address  string `json:"address"`
	Response string `json:"response"`
	Optional bool   `json:"optional,omitempty"`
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
	// GroupKey is an optional key shared by events a flow makes together
	// (one trip's flights and hotel); stamped on the event so
	// flowdsl/calendar-find-events can find them. 8–200 chars when set.
	GroupKey       string `json:"groupKey,omitempty"`
	IdempotencyKey string `json:"idempotencyKey"`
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
	// GroupKey: see EventRequested.
	GroupKey       string   `json:"groupKey,omitempty"`
	Approval       Approval `json:"approval"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

type EventCreated struct {
	EventID string    `json:"eventId"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	AllDay  bool      `json:"allDay,omitempty"`
	WebLink string    `json:"webLink,omitempty"`
	Invited []string  `json:"invited,omitempty"`
}

// EventGroupsRequested asks flowdsl/calendar-find-events for the events a
// flow made with these group keys (EventApproved.groupKey).
type EventGroupsRequested struct {
	GroupKeys []string `json:"groupKeys"`
}

// FoundEvent is one event a flow made, found by its group key. Never its
// description, never its guests' addresses.
type FoundEvent struct {
	EventID string `json:"eventId"`
	// EventKey is the event's idempotency stamp: the idempotencyKey it was
	// created with. flowdsl/calendar-update-event finds the event by it.
	EventKey string `json:"eventKey"`
	GroupKey string `json:"groupKey"`
	Title    string `json:"title"`
	// Start and End are instants. For an all-day event they are the first
	// instants of its first day and of the day after its last day, in
	// TimeZone (UTC when TimeZone is empty).
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	AllDay bool      `json:"allDay"`
	// TimeZone is the event's IANA zone when the provider says it, else "".
	TimeZone string `json:"timeZone,omitempty"`
	Location string `json:"location,omitempty"`
	// ShowAs: busy, free, tentative, outOfOffice or workingElsewhere.
	ShowAs string `json:"showAs"`
	// HasGuests: the event has attendees other than the owner.
	// flowdsl/calendar-update-event refuses to change it.
	HasGuests bool `json:"hasGuests"`
	// Removed: the owner deleted the event (Google keeps deleted events;
	// Graph never reports them).
	Removed bool   `json:"removed,omitempty"`
	WebLink string `json:"webLink,omitempty"`
}

// EventsFound is what flowdsl/calendar-find-events returns, earliest first.
type EventsFound struct {
	Events []FoundEvent `json:"events"`
}

// EventUpdateApproved is a change to an event a flow made, with the owner's
// approval: what flowdsl/calendar-update-event takes. The event becomes
// what the packet says (title, times, location, notes, showAs); its guests
// are never touched, and an event with guests is refused.
type EventUpdateApproved struct {
	// EventKey names the event: the one whose idempotency stamp it is.
	EventKey string    `json:"eventKey"`
	Title    string    `json:"title"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	AllDay   bool      `json:"allDay,omitempty"`
	TimeZone string    `json:"timeZone,omitempty"`
	Location string    `json:"location,omitempty"`
	// Notes replace the event's description; empty clears it.
	Notes string `json:"notes,omitempty"`
	// ShowAs is busy (the default) or free.
	ShowAs         string   `json:"showAs,omitempty"`
	Approval       Approval `json:"approval"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

// EventUpdated is what flowdsl/calendar-update-event did. Updated is false
// when no event carries the stamp (or the owner deleted it): nothing was
// changed, and Start, End and WebLink are empty.
type EventUpdated struct {
	EventID string     `json:"eventId,omitempty"`
	Updated bool       `json:"updated"`
	Start   *time.Time `json:"start,omitempty"`
	End     *time.Time `json:"end,omitempty"`
	AllDay  bool       `json:"allDay,omitempty"`
	WebLink string     `json:"webLink,omitempty"`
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

// OrderLookupRequested is a customer's question about an order. An order is
// shown only when its email is Email, and every ReplyTo address is Email too.
type OrderLookupRequested struct {
	Email       string    `json:"email"`
	ReplyTo     []Address `json:"replyTo,omitempty"`
	OrderNumber string    `json:"orderNumber,omitempty"`
}

// Match values of OrderLookup.
const (
	OrderMatch          = "match"
	OrderNotFound       = "not_found"
	OrderEmailMismatch  = "email_mismatch"
	OrderReplyElsewhere = "reply_elsewhere"
)

// OrderLookup is what the shop says about the asker's orders. Orders is
// empty unless Match is OrderMatch.
type OrderLookup struct {
	Match       string      `json:"match"`
	LookedUpBy  string      `json:"lookedUpBy"`
	OrderNumber string      `json:"orderNumber,omitempty"`
	Orders      []ShopOrder `json:"orders"`
}

// Order statuses every shop shares (ShopOrder.Status).
const (
	OrderPendingPayment = "pending_payment"
	OrderProcessing     = "processing"
	OrderOnHold         = "on_hold"
	OrderShipped        = "shipped"
	OrderPartlyShipped  = "partly_shipped"
	OrderDelivered      = "delivered"
	OrderCancelled      = "cancelled"
	OrderRefunded       = "refunded"
	OrderFailed         = "failed"
	OrderUnknown        = "unknown"
)

// ShopOrder is one order, as much as a customer may be told about it.
type ShopOrder struct {
	Number         string      `json:"number"`
	Status         string      `json:"status"`
	ShopStatus     string      `json:"shopStatus,omitempty"`
	PlacedAt       *time.Time  `json:"placedAt,omitempty"`
	Items          []OrderItem `json:"items,omitempty"`
	ShippingMethod string      `json:"shippingMethod,omitempty"`
	Shipments      []Shipment  `json:"shipments,omitempty"`
}

type OrderItem struct {
	Name     string `json:"name"`
	Quantity int    `json:"quantity"`
}

// Shipment is one parcel with its tracking.
type Shipment struct {
	Carrier           string     `json:"carrier,omitempty"`
	TrackingNumber    string     `json:"trackingNumber,omitempty"`
	TrackingURL       string     `json:"trackingUrl,omitempty"`
	ShippedAt         *time.Time `json:"shippedAt,omitempty"`
	EstimatedDelivery *time.Time `json:"estimatedDelivery,omitempty"`
	DeliveredAt       *time.Time `json:"deliveredAt,omitempty"`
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
