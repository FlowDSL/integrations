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

type EventRequested struct {
	Title           string    `json:"title"`
	Start           time.Time `json:"start"`
	End             time.Time `json:"end"`
	TimeZone        string    `json:"timeZone,omitempty"`
	Location        string    `json:"location,omitempty"`
	Attendees       []Address `json:"attendees,omitempty"`
	Notes           string    `json:"notes,omitempty"`
	SourceMessageID string    `json:"sourceMessageId,omitempty"`
	IdempotencyKey  string    `json:"idempotencyKey"`
}

type EventCreated struct {
	EventID string    `json:"eventId"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	WebLink string    `json:"webLink,omitempty"`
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

// OrderLookupRequested asks shop-order-lookup for the order of the person
// who wrote. Email is theirs; the order is returned only when it matches.
type OrderLookupRequested struct {
	Email       string    `json:"email"`
	OrderNumber string    `json:"orderNumber,omitempty"`
	ReplyTo     []Address `json:"replyTo,omitempty"`
}

// Order lookup outcomes.
const (
	OrderMatch         = "match"
	OrderEmailMismatch = "email_mismatch"
	OrderNotFound      = "not_found"
	// OrderReplyElsewhere: the question's Reply-To is not the asker, so
	// nothing was looked up (an answer would go to someone else).
	OrderReplyElsewhere = "reply_elsewhere"
)

// OrderLookup is the order when it belongs to the person who asked. On a
// mismatch or a miss, Order is nil: nothing about any order leaves the
// node.
type OrderLookup struct {
	Match          string     `json:"match"`
	LookedUpBy     string     `json:"lookedUpBy"`
	Email          string     `json:"email"`
	OrderNumber    string     `json:"orderNumber,omitempty"`
	OrdersForEmail int        `json:"ordersForEmail,omitempty"`
	Order          *ShopOrder `json:"order,omitempty"`
}

// ShopOrder is what an answer about an order needs: no address, phone or
// payment details.
type ShopOrder struct {
	Number            string         `json:"number"`
	Status            string         `json:"status"`
	StatusCode        string         `json:"statusCode"`
	PlacedAt          time.Time      `json:"placedAt"`
	UpdatedAt         *time.Time     `json:"updatedAt,omitempty"`
	StoreCode         string         `json:"storeCode,omitempty"`
	StoreName         string         `json:"storeName,omitempty"`
	Currency          string         `json:"currency"`
	GrandTotal        string         `json:"grandTotal"`
	RefundedTotal     string         `json:"refundedTotal,omitempty"`
	CustomerFirstName string         `json:"customerFirstName,omitempty"`
	Items             []OrderItem    `json:"items"`
	Shipments         []ShopShipment `json:"shipments"`
	Tracking          string         `json:"tracking,omitempty"`
}

// Shared order states (ShopOrder.Status).
const (
	StatusPending       = "pending"
	StatusProcessing    = "processing"
	StatusPartlyShipped = "partly_shipped"
	StatusShipped       = "shipped"
	StatusOnHold        = "on_hold"
	StatusCancelled     = "cancelled"
	StatusRefunded      = "refunded"
	StatusUnknown       = "unknown"
	// StatusDelivered only where the shop records delivery (Shopify).
	StatusDelivered = "delivered"
)

type OrderItem struct {
	SKU         string  `json:"sku"`
	Name        string  `json:"name"`
	QtyOrdered  float64 `json:"qtyOrdered"`
	QtyShipped  float64 `json:"qtyShipped,omitempty"`
	QtyRefunded float64 `json:"qtyRefunded,omitempty"`
	Price       string  `json:"price,omitempty"`
}

type ShopShipment struct {
	Number            string      `json:"number,omitempty"`
	ShippedAt         time.Time   `json:"shippedAt"`
	Tracks            []ShopTrack `json:"tracks"`
	EstimatedDelivery *time.Time  `json:"estimatedDelivery,omitempty"`
	DeliveredAt       *time.Time  `json:"deliveredAt,omitempty"`
}

type ShopTrack struct {
	Carrier     string `json:"carrier"`
	CarrierCode string `json:"carrierCode,omitempty"`
	Number      string `json:"number"`
	URL         string `json:"url,omitempty"`
}

// StockRequested asks shop-low-stock for products at or below AtOrBelow.
type StockRequested struct {
	AtOrBelow float64  `json:"atOrBelow"`
	SKUs      []string `json:"skus,omitempty"`
}

type StockLevels struct {
	CheckedAt time.Time   `json:"checkedAt"`
	AtOrBelow float64     `json:"atOrBelow"`
	Inventory string      `json:"inventory,omitempty"`
	Items     []StockItem `json:"items"`
	Truncated bool        `json:"truncated"`
}

type StockItem struct {
	SKU        string            `json:"sku"`
	Name       string            `json:"name,omitempty"`
	Quantity   float64           `json:"quantity"`
	Source     string            `json:"source,omitempty"`
	InStock    bool              `json:"inStock"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

type CustomerLookupRequested struct {
	Email string `json:"email"`
}

type CustomerLookup struct {
	Found    bool          `json:"found"`
	Email    string        `json:"email"`
	Customer *ShopCustomer `json:"customer,omitempty"`
}

type ShopCustomer struct {
	ID        string     `json:"id"`
	FirstName string     `json:"firstName,omitempty"`
	LastName  string     `json:"lastName,omitempty"`
	GroupID   string     `json:"groupId,omitempty"`
	StoreCode string     `json:"storeCode,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	CompanyID string     `json:"companyId,omitempty"`
}
