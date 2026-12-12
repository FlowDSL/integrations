package packet

import "time"

// The owner's own reads of their shop (shop-orders-review, shop-stock-low,
// shop-sales-summary, shop-returns-list, shop-company-accounts). They go to
// the shop's owner, never to a customer, and change nothing. They carry no
// customer address, phone or payment details; a B2B company's name and
// registration numbers are business data the owner needs to act.

// ShopReportRequested asks a shop for one of the owner's reads. Since and
// Until bound the period (Until defaults to now). Each node says which
// period it reads when they are empty.
type ShopReportRequested struct {
	Since *time.Time `json:"since,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

// Money is an amount as the shop reports it, in decimal text, never a float.
type Money struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency,omitempty"` // ISO 4217 when the shop says
}

// Reasons an order needs the owner (OwnerOrder.Reasons).
const (
	ReasonUnpaid       = "unpaid_too_long"     // awaiting payment past the owner's limit
	ReasonNotShipped   = "not_shipped_in_time" // paid or processing past the owner's limit
	ReasonPaymentError = "payment_error"       // the payment failed
	ReasonBackorder    = "backorder"           // waiting for stock
	ReasonOnHold       = "on_hold"             // the shop put it on hold
	ReasonCreditLimit  = "over_credit_limit"   // a B2B customer's unpaid total is over their limit
)

// OwnerOrder is one order as the owner sees it in a report.
type OwnerOrder struct {
	Number     string     `json:"number"`
	Status     string     `json:"status"`               // shared words, as ShopOrder.Status
	ShopStatus string     `json:"shopStatus,omitempty"` // the shop's own status name
	PlacedAt   *time.Time `json:"placedAt,omitempty"`
	UpdatedAt  *time.Time `json:"updatedAt,omitempty"`
	Total      *Money     `json:"total,omitempty"`
	Paid       bool       `json:"paid"`
	Company    string     `json:"company,omitempty"` // B2B: the customer's company
	Items      int        `json:"items,omitempty"`   // number of units
	Reasons    []string   `json:"reasons,omitempty"`
	AgeHours   int        `json:"ageHours,omitempty"` // since it was placed, at CheckedAt
}

// OrdersToReview is the open orders that need the owner, oldest first.
type OrdersToReview struct {
	CheckedAt time.Time    `json:"checkedAt"`
	Orders    []OwnerOrder `json:"orders"`
	Open      int          `json:"open"`      // open orders read
	Truncated bool         `json:"truncated"` // more open orders than were read
}

// StockItem is one product (or one combination of it) at or below its
// low-stock level.
type StockItem struct {
	SKU       string `json:"sku,omitempty"`
	Name      string `json:"name"`
	Variant   string `json:"variant,omitempty"`
	Quantity  int    `json:"quantity"`
	Threshold int    `json:"threshold"`
	Supplier  string `json:"supplier,omitempty"`
}

// LowStock is the items at or below their low-stock level, lowest first.
type LowStock struct {
	CheckedAt time.Time   `json:"checkedAt"`
	Items     []StockItem `json:"items"`
	Truncated bool        `json:"truncated"`
}

// SalesLine is one product's units and takings in a period.
type SalesLine struct {
	SKU      string `json:"sku,omitempty"`
	Name     string `json:"name"`
	Quantity int    `json:"quantity"`
}

// SalesSummary is a period's orders in numbers. Totals are per currency and
// count only valid orders (not cancelled, failed or awaiting payment).
type SalesSummary struct {
	Since     time.Time      `json:"since"`
	Until     time.Time      `json:"until"`
	Orders    int            `json:"orders"` // all orders placed in the period
	Valid     int            `json:"valid"`
	Totals    []Money        `json:"totals"`
	ByStatus  map[string]int `json:"byStatus"`
	TopItems  []SalesLine    `json:"topItems"`
	Customers int            `json:"customers"` // distinct customers
	Truncated bool           `json:"truncated"`
}

// Return statuses every shop shares (ShopReturn.Status).
const (
	ReturnRequested = "requested"
	ReturnApproved  = "approved" // waiting for the parcel
	ReturnReceived  = "received"
	ReturnDenied    = "denied"
	ReturnCompleted = "completed"
	ReturnUnknown   = "unknown"
)

// ShopReturn is one merchandise return request.
type ShopReturn struct {
	ID          string     `json:"id"`
	OrderNumber string     `json:"orderNumber"`
	Status      string     `json:"status"`
	ShopStatus  string     `json:"shopStatus,omitempty"`
	RequestedAt *time.Time `json:"requestedAt,omitempty"`
	UpdatedAt   *time.Time `json:"updatedAt,omitempty"`
	// CustomerText is what the customer wrote. It is the customer's text,
	// not the shop's: a host screens it before any model reads it.
	CustomerText string `json:"customerText,omitempty"`
	Company      string `json:"company,omitempty"`
}

// ReturnsToReview is the returns opened or changed in the period, oldest
// first. Supported is false when the shop does not expose returns at all.
type ReturnsToReview struct {
	CheckedAt time.Time    `json:"checkedAt"`
	Supported bool         `json:"supported"`
	Returns   []ShopReturn `json:"returns"`
	Truncated bool         `json:"truncated"`
}

// Risk levels (CompanyAccount.Risk).
const (
	RiskNone    = "none"
	RiskLow     = "low"
	RiskMedium  = "medium"
	RiskHigh    = "high"
	RiskUnknown = "unknown"
)

// CompanyAccount is one B2B customer account: the company, its terms and
// what it owes on open orders.
type CompanyAccount struct {
	ID                 string     `json:"id"`
	Company            string     `json:"company"`
	RegistrationNumber string     `json:"registrationNumber,omitempty"` // SIRET in PrestaShop
	ActivityCode       string     `json:"activityCode,omitempty"`       // APE in PrestaShop
	Website            string     `json:"website,omitempty"`
	Group              string     `json:"group,omitempty"`
	CreatedAt          *time.Time `json:"createdAt,omitempty"`
	Active             bool       `json:"active"`
	CreditLimit        *Money     `json:"creditLimit,omitempty"`
	PaymentDays        int        `json:"paymentDays,omitempty"`
	Risk               string     `json:"risk"`
	// Unpaid is the total of the account's valid orders not yet paid, from
	// the orders the shop lists; OldestUnpaidDays is the oldest one's age.
	Unpaid           *Money `json:"unpaid,omitempty"`
	UnpaidOrders     int    `json:"unpaidOrders"`
	OldestUnpaidDays int    `json:"oldestUnpaidDays,omitempty"`
	OverLimit        bool   `json:"overLimit"`
	Overdue          bool   `json:"overdue"` // an unpaid order is older than PaymentDays
}

// CompanyAccounts is the B2B accounts the owner asked about: new ones in
// the period, and every account over its limit, overdue or high risk.
type CompanyAccounts struct {
	CheckedAt time.Time        `json:"checkedAt"`
	New       []CompanyAccount `json:"new"`
	Attention []CompanyAccount `json:"attention"`
	Truncated bool             `json:"truncated"`
}
